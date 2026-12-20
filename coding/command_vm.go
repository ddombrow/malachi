package coding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ddombrow/malachi/egress"
	"github.com/ddombrow/malachi/sandbox"
)

// runInVM runs name with args as RunCommand does, in a VM that works on a
// clone of the project, as a VM-mode session's commands do: the clone is
// made, the command runs in a VM of its own (the project's image, setup
// and volumes, its way out through malachi's proxy), and what it changed
// comes back to the project as when a session's run settles. What a
// session would hold (conflicts, held paths, commits that cannot
// fast-forward) is held: no one is there to apply it, so the clone is kept
// and named in CommandResult.Synced. In place (vm-in-place) there is no
// clone: the VM works on the project, and CommandResult.FilesChanged says
// what it changed there that runs outside the sandbox.
func runInVM(ctx context.Context, o CommandOptions, settings *Settings, home string, timeout time.Duration, cwd, name string, args []string) (CommandResult, error) {
	res := CommandResult{ExitCode: -1}
	// move takes a root to where the VM sees it: once there is a clone, a
	// root in the project is the clone's, which the VM sees at the
	// project's path, never the project itself.
	move := func(p string) string { return p }
	config := func(dir string) (sandbox.Config, error) {
		c := settings.SandboxConfig(dir, home)
		addRepoRoots(&c, dir)
		for _, r := range o.Readable {
			c.Readable = append(c.Readable, move(resolvePath(cwd, r)))
		}
		return c, applySandboxOverrides(&c, o.Sandbox, o.Network, o.Loopback)
	}
	cfg, err := config(cwd)
	if err != nil {
		return res, err
	}
	if err := sandbox.VMAvailable(); err != nil {
		return res, err
	}
	if err := o.VM.check(); err != nil {
		return res, err
	}
	creds, standIns, err := settings.credentials()
	if err != nil {
		return res, err
	}
	var (
		work  *workspace // working on a clone
		watch *gitWatch  // in place
		pol   sandbox.Policy
		dir   = cwd
	)
	cleanup := func() {
		if work != nil {
			_ = os.RemoveAll(work.dir)
		}
	}
	if cfg.VMInPlace {
		pol = sandbox.Build(cfg)
		configureInPlace(&pol, cwd, settings, o.VM)
		watch = newGitWatch(cwd, append(slices.Clone(DefaultHeldPaths), settings.Sandbox.VMHeldPaths...))
	} else {
		if work, err = openWorkspace(nil, cwd, sandbox.Build(cfg).Hidden, settings); err != nil {
			return res, err
		}
		dir = work.toClone(cwd)
		move = func(p string) string { return work.toClone(sandbox.Canonical(p)) }
		if cfg, err = config(dir); err != nil {
			cleanup()
			return res, err
		}
		pol = sandbox.Build(cfg)
		work.configureVM(&pol, settings, o.VM)
	}
	pol.VMEnv = standIns

	jobsDir, err := os.MkdirTemp("", "malachi-exec-vm-")
	if err != nil {
		cleanup()
		return res, err
	}
	defer os.RemoveAll(jobsDir)
	m := newJobManager(jobsDir)
	m.vms.store = vmStore(home)
	tools := settings.ToolOptions()
	notice := func(string) {}
	if o.Notice != nil {
		notice = o.Notice
	}
	m.bindVM(func() egress.Rules {
		return egress.Rules{Enabled: pol.Network, Hosts: tools.FetchHosts, Credentials: creds}
	}, func(e egress.Event) {
		if !e.Allowed {
			notice(NetworkEvent{e}.Notice())
		}
	}, notice)

	runErr := func() error {
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		env := commandEnv(append(tools.AllowEnv, o.Env...), tools.HideEnv)
		cmd, release, err := m.script(runCtx, pol, dir, env, "exec "+shellWords(append([]string{name}, args...)))
		if err != nil {
			return err
		}
		defer release()
		var buf bytes.Buffer
		out := o.Output
		if out == nil {
			out = &buf
		}
		cmd.Stdin = nil
		cmd.Stdout, cmd.Stderr = out, out
		if o.Output != nil && o.Stderr != nil {
			cmd.Stderr = o.Stderr
		}
		err = cmd.Start()
		if err == nil {
			err = cmd.Wait()
		}
		if o.Output == nil {
			res.Output = buf.Bytes()
		}
		if cmd.ProcessState != nil {
			res.ExitCode = cmd.ProcessState.ExitCode()
			res.Signal = exitSignal(cmd.ProcessState)
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			res.TimedOut = true
			return nil
		case cmd.ProcessState != nil:
			return nil
		}
		return fmt.Errorf("run %s: %w", name, err)
	}()

	// The VM stops before its changes are taken, so nothing changes under
	// the sync; what the command did before it ended, or was stopped,
	// comes back either way, as from a session's run.
	m.Close()
	if work == nil {
		// In place nothing is synced or held; what the command changed
		// that runs outside the sandbox is reported.
		watch.bind(func(ev ProjectFilesChangedEvent) { res.FilesChanged = &ev })
		watch.checkFiles()
		return res, runErr
	}
	applied, commits, _ := work.sync()
	kept := work.close()
	if st := work.state(); len(applied) > 0 || commits > 0 || kept != "" {
		res.Synced = &WorkspaceSyncedEvent{Applied: applied, Commits: commits, Held: st.Held, HeldCommits: st.Commits, Kept: kept}
	}
	return res, runErr
}

// shellWords quotes words for a POSIX shell, each as one word.
func shellWords(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}
