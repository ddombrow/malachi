package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/ddombrow/malachi/coding"
)

// Exit statuses of -exec when the command's own cannot be given, chosen as
// timeout(1) and env(1) choose theirs, so a caller can tell them apart from
// what the command returned in all but the rarest cases.
const (
	// The command succeeded in a VM, but some of what it changed was held
	// from the project, in the clone malachi names (-sandbox vm).
	exitExecHeld      = 122
	exitExecTimedOut  = 124 // the command ran past -timeout and was killed
	exitExecCannotRun = 125 // malachi could not run it: bad flags, no sandbox here
	// 126, the command could not be started (not found, say), comes from
	// the sandbox helper as the command's own status.
	exitExecSignal    = 128 // plus the signal that killed it
	exitExecInterrupt = 130 // malachi itself was interrupted
)

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// execOptions are -exec's flags.
type execOptions struct {
	cwd               string
	sandbox           string
	network, loopback string
	readable, env     []string
	timeout           time.Duration
	vmVolumes         coding.VMVolumeKeys
}

// execRun runs one command under the sandbox a session in o.cwd would
// have (coding.RunCommand), without a model, and returns its exit status.
// stdout and stderr pass through as they arrive, each to its own. It gets a
// temp directory of its own in place of the shared ones, removed when it
// ends, so commands run one after another do not see each other's files.
func execRun(o execOptions, argv []string) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "malachi: -exec: "+format+"\n", a...)
		return exitExecCannotRun
	}
	if len(argv) == 0 {
		return fail("no command: put it after --, as in malachi -exec -- make check")
	}
	// The point of -exec is confinement: it never runs a command without
	// the sandbox, whatever the settings say. A VM is only when asked for.
	sb := "on"
	switch o.sandbox {
	case "", "on":
	case "vm", "vm-in-place":
		sb = o.sandbox
	default:
		return fail("the sandbox cannot be turned off: run the command directly instead")
	}
	cwd := o.cwd
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return fail("%v", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	res, err := coding.RunCommand(ctx, coding.CommandOptions{
		Cwd:        cwd,
		Sandbox:    sb,
		Network:    o.network,
		Loopback:   o.loopback,
		VMVolumes:  o.vmVolumes,
		Readable:   o.readable,
		Env:        o.env,
		Timeout:    o.timeout,
		Output:     os.Stdout,
		Stderr:     os.Stderr,
		PrivateTmp: true,
		Notice:     func(s string) { fmt.Fprintln(os.Stderr, "malachi:", s) },
	}, argv[0], argv[1:]...)
	held := false
	if s := res.Synced; s != nil {
		// What came back from the VM, and what did not, whatever became of
		// the command: it is in the project, or in the clone, either way.
		fmt.Fprintln(os.Stderr, "malachi:", s.Notice())
		held = len(s.Held) > 0 || s.HeldCommits != nil
	}
	if fc := res.FilesChanged; fc != nil {
		fmt.Fprintln(os.Stderr, "malachi:", fc.Notice())
	}
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(os.Stderr, "malachi: -exec: interrupted")
		return exitExecInterrupt
	case err != nil && errors.Is(err, context.Canceled):
		return exitExecInterrupt
	case err != nil:
		return fail("%v", err)
	case res.TimedOut:
		fmt.Fprintf(os.Stderr, "malachi: -exec: %s timed out\n", argv[0])
		return exitExecTimedOut
	case res.Signal != 0:
		return exitExecSignal + res.Signal
	case res.ExitCode < 0:
		return fail("%s ended without an exit status", argv[0])
	case res.ExitCode == 0 && held:
		return exitExecHeld
	}
	return res.ExitCode
}
