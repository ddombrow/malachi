package coding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	// fields do: "on", "off", or empty for the settings.
	Sandbox, Network, Loopback string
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
}

// CommandResult is how a command ended. A non-zero exit is a result, not an
// error.
type CommandResult struct {
	ExitCode int    // -1 when it was killed
	Signal   int    // the signal that killed it, where the OS says
	Output   []byte // stdout and stderr, when CommandOptions.Output is nil
	TimedOut bool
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
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd, err := sandbox.Command(runCtx, sandbox.Build(cfg), name, args...)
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
	cmd.Env = commandEnv(append(tools.AllowEnv, o.Env...), tools.HideEnv)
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

// applySandboxOverrides applies "on"/"off" overrides of the sandbox, its
// network and private loopback to c; empty keeps the setting.
func applySandboxOverrides(c *sandbox.Config, sb, network, loopback string) error {
	switch sb {
	case "":
	case "on":
		c.Disabled = false
	case "off":
		c.Disabled = true
	default:
		return fmt.Errorf("sandbox must be \"on\" or \"off\", not %q", sb)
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
