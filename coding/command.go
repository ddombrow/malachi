package coding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/ddombrow/malachi/sandbox"
)

// CommandOptions describe a command a program runs on the agent's behalf,
// outside any session: a project's tests or quality gate, say. It runs
// under the sandbox a session in Cwd would have, built from the same
// settings, overrides and repository roots, so the user's policy holds for
// it as for the agent's own commands.
type CommandOptions struct {
	Cwd      string
	Home     string    // malachi's home; default Home()
	Settings *Settings // default LoadSettings(Home)
	// Sandbox, Network and Loopback override the settings as Options'
	// fields do: "on", "off", or empty for the settings; Sandbox may also
	// be "vm" (see runInVM).
	Sandbox, Network, Loopback string
	// VMVolumes choose whose volumes a VM gets; see Options.
	VMVolumes VMVolumeKeys
	// Readable are more directories the command may read, as
	// Session.AddReadableRoot would allow; hidden paths stay hidden.
	Readable []string
	// Env names environment variables to pass besides the few every
	// command gets and settings' commandEnvAllowlist. API keys and .env
	// names stay out even when named.
	Env []string
	// Timeout ends the command; 0 means DefaultBashTimeout.
	Timeout time.Duration
	// Output receives stdout and stderr as they arrive. Nil collects them
	// into CommandResult.Output.
	Output io.Writer
	// Stderr, when set with Output, receives stderr apart from stdout.
	Stderr io.Writer
	// Notice receives lines for the user as the command runs in a VM: an
	// image being made, a connection refused.
	Notice func(string)
	// PrivateTmp gives the command a temp directory of its own, which
	// TMPDIR, TMP and TEMP point at and which is removed when it ends, in
	// place of the shared ones (/tmp and the system's), which it may then
	// not write. Commands run one after another do not see each other's
	// leftovers there. The tools' caches stay shared.
	PrivateTmp bool
}

// CommandResult is how a command ended. A non-zero exit is a result, not an
// error.
type CommandResult struct {
	ExitCode int    // -1 when it was killed
	Signal   int    // the signal that killed it, where the OS says
	Output   []byte // stdout and stderr, when CommandOptions.Output is nil
	TimedOut bool
	// Synced is what came back from the VM's clone, or was held, when the
	// command ran in a VM and anything did; nil otherwise.
	Synced *WorkspaceSyncedEvent
	// FilesChanged is what the command changed in the project that runs
	// outside the sandbox, when it ran in a VM in place and changed any.
	FilesChanged *ProjectFilesChangedEvent
}

// RunCommand runs name with args in o.Cwd under the sandbox. Its error is
// for a command that could not start (no sandbox here, say) or was
// cancelled through ctx.
func RunCommand(ctx context.Context, o CommandOptions, name string, args ...string) (CommandResult, error) {
	var res CommandResult
	if o.Cwd == "" {
		return res, errors.New("a command needs a working directory")
	}
	cwd := resolvePath(".", o.Cwd)
	home := o.Home
	if home == "" {
		home = Home()
	}
	settings := o.Settings
	if settings == nil {
		var err error
		if settings, err = LoadSettings(home); err != nil {
			return res, err
		}
	}
	cfg := settings.SandboxConfig(cwd, home)
	addRepoRoots(&cfg, cwd)
	if err := applySandboxOverrides(&cfg, o.Sandbox, o.Network, o.Loopback); err != nil {
		return res, err
	}
	for _, r := range o.Readable {
		cfg.Readable = append(cfg.Readable, resolvePath(cwd, r))
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = DefaultBashTimeout
	}
	pol := sandbox.Build(cfg)
	if pol.VM && !cfg.Disabled {
		return runInVM(ctx, o, settings, home, timeout, cwd, name, args)
	}
	var tmpEnv []string
	if o.PrivateTmp {
		tmp, err := privateTmp(&pol, cwd)
		if err != nil {
			return res, err
		}
		defer os.RemoveAll(tmp)
		tmpEnv = []string{"TMPDIR=" + tmp, "TMP=" + tmp, "TEMP=" + tmp}
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd, err := sandbox.Command(runCtx, pol, name, args...)
	if err != nil {
		return res, err
	}
	var buf bytes.Buffer
	out := o.Output
	if out == nil {
		out = &buf
	}
	tools := settings.ToolOptions()
	cmd.Dir = cwd
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = out, out
	if o.Output != nil && o.Stderr != nil {
		cmd.Stderr = o.Stderr
	}
	cmd.Env = append(commandEnv(append(tools.AllowEnv, o.Env...), tools.HideEnv), tmpEnv...)
	configureProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Start()
	sandbox.Started(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	if o.Output == nil {
		res.Output = buf.Bytes()
	}
	res.ExitCode = -1
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
		res.Signal = exitSignal(cmd.ProcessState)
	}
	switch {
	case ctx.Err() != nil:
		return res, ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		res.TimedOut = true
		return res, nil
	case cmd.ProcessState != nil:
		return res, nil // it ran; its exit code says how it went
	}
	return res, fmt.Errorf("run %s: %w", name, err)
}

// privateTmp makes a temp directory for one command and makes it pol's
// writable temp directory in place of the shared ones, unless one of those
// is the command's working directory. It returns the directory, which the
// caller removes.
func privateTmp(pol *sandbox.Policy, cwd string) (string, error) {
	tmp, err := os.MkdirTemp("", "malachi-exec-")
	if err != nil {
		return "", fmt.Errorf("cannot make a temp directory: %w", err)
	}
	tmp = sandbox.Canonical(tmp)
	shared := []string{sandbox.Canonical("/tmp"), sandbox.Canonical(os.TempDir())}
	cwd = sandbox.Canonical(cwd)
	pol.Writable = slices.DeleteFunc(pol.Writable, func(w string) bool {
		return w != cwd && slices.Contains(shared, w)
	})
	pol.Writable = append(pol.Writable, tmp)
	return tmp, nil
}

// applySandboxOverrides applies "on"/"off" ("vm" too for the sandbox) overrides of the sandbox, its
// network and private loopback to c; empty keeps the setting.
func applySandboxOverrides(c *sandbox.Config, sb, network, loopback string) error {
	switch sb {
	case "":
	case "on":
		c.Disabled, c.VM, c.VMInPlace = false, false, false
	case "off":
		c.Disabled = true
	case "vm":
		c.Disabled, c.VM, c.VMInPlace = false, true, false
	case "vm-in-place":
		c.Disabled, c.VM, c.VMInPlace = false, true, true
	default:
		return fmt.Errorf("sandbox must be \"on\", \"off\", \"vm\" or \"vm-in-place\", not %q", sb)
	}
	switch network {
	case "":
	case "on":
		c.NoNet = false
	case "off":
		c.NoNet = true
	default:
		return fmt.Errorf("network must be \"on\" or \"off\", not %q", network)
	}
	switch loopback {
	case "":
	case "on":
		c.Loopback, c.LoopbackAsked = true, true
	case "off":
		c.Loopback, c.LoopbackAsked = false, false
	default:
		return fmt.Errorf("loopback must be \"on\" or \"off\", not %q", loopback)
	}
	return nil
}
