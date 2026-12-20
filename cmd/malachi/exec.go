package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	vm                coding.VMOptions
	json              bool
}

// execReport is -exec -json's one line on stdout, in place of the
// command's output, which it holds: a caller reads what the command wrote
// and what malachi says apart, and never mixed.
type execReport struct {
	// Status is what malachi exits with: the command's, or one of
	// -exec's own (exitExec...).
	Status   int  `json:"status"`
	ExitCode int  `json:"exitCode"` // the command's, -1 when it has none
	Signal   int  `json:"signal,omitempty"`
	TimedOut bool `json:"timedOut,omitempty"`
	// Stdout and Stderr are the command's, up to coding.MaxExecOutput
	// bytes each.
	Stdout          string                           `json:"stdout"`
	Stderr          string                           `json:"stderr"`
	StdoutTruncated bool                             `json:"stdoutTruncated,omitempty"`
	StderrTruncated bool                             `json:"stderrTruncated,omitempty"`
	Synced          *coding.WorkspaceSyncedEvent     `json:"synced,omitempty"`
	FilesChanged    *coding.ProjectFilesChangedEvent `json:"filesChanged,omitempty"`
	Notices         []string                         `json:"notices,omitempty"` // malachi's, as stderr has them without -json
	Error           string                           `json:"error,omitempty"`   // why malachi could not run it, or gave up
}

// say is a message of malachi's: on stderr, or a notice in the report.
func (r *execReport) say(o execOptions, text string) {
	if o.json {
		r.Notices = append(r.Notices, text)
		return
	}
	fmt.Fprintln(os.Stderr, "malachi:", text)
}

// cappedWriter keeps the first max bytes written to it.
type cappedWriter struct {
	buf bytes.Buffer
	max int
	cut bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); len(p) > room {
		w.cut = true
		w.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return w.buf.Write(p)
}

// execRun runs one command under the sandbox a session in o.cwd would
// have (coding.RunCommand), without a model, and returns its exit status.
// stdout and stderr pass through as they arrive, each to its own. It gets a
// temp directory of its own in place of the shared ones, removed when it
// ends, so commands run one after another do not see each other's files.
//
// With -json, stdout is one JSON object (execReport) instead, written when
// the command ends, whatever became of it.
func execRun(o execOptions, argv []string) int {
	r := execReport{ExitCode: -1}
	r.Status = execRunInto(o, argv, &r)
	if o.json {
		b, err := json.Marshal(r)
		if err != nil {
			fmt.Fprintln(os.Stderr, "malachi: -exec:", err)
			return exitExecCannotRun
		}
		os.Stdout.Write(append(b, '\n')) //nolint:errcheck
	}
	return r.Status
}

func execRunInto(o execOptions, argv []string, r *execReport) int {
	fail := func(format string, a ...any) int {
		msg := fmt.Sprintf(format, a...)
		if o.json {
			r.Error = msg
		} else {
			fmt.Fprintln(os.Stderr, "malachi: -exec:", msg)
		}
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
	var stdout, stderr io.Writer = os.Stdout, os.Stderr
	capOut, capErr := &cappedWriter{max: coding.MaxExecOutput}, &cappedWriter{max: coding.MaxExecOutput}
	if o.json {
		stdout, stderr = capOut, capErr
		defer func() {
			r.Stdout, r.StdoutTruncated = capOut.buf.String(), capOut.cut
			r.Stderr, r.StderrTruncated = capErr.buf.String(), capErr.cut
		}()
	}
	res, err := coding.RunCommand(ctx, coding.CommandOptions{
		Cwd:        cwd,
		Sandbox:    sb,
		Network:    o.network,
		Loopback:   o.loopback,
		VM:         o.vm,
		Readable:   o.readable,
		Env:        o.env,
		Timeout:    o.timeout,
		Output:     stdout,
		Stderr:     stderr,
		PrivateTmp: true,
		Notice:     func(s string) { r.say(o, s) },
	}, argv[0], argv[1:]...)
	r.ExitCode, r.Signal, r.TimedOut = res.ExitCode, res.Signal, res.TimedOut
	r.Synced, r.FilesChanged = res.Synced, res.FilesChanged
	held := false
	if s := res.Synced; s != nil {
		// What came back from the VM, and what did not, whatever became of
		// the command: it is in the project, or in the clone, either way.
		r.say(o, s.Notice())
		held = len(s.Held) > 0 || s.HeldCommits != nil
	}
	if fc := res.FilesChanged; fc != nil {
		r.say(o, fc.Notice())
	}
	switch {
	case ctx.Err() != nil:
		r.Error = "interrupted"
		r.say(o, "-exec: interrupted")
		return exitExecInterrupt
	case err != nil && errors.Is(err, context.Canceled):
		r.Error = "interrupted"
		return exitExecInterrupt
	case err != nil:
		return fail("%v", err)
	case res.TimedOut:
		r.say(o, fmt.Sprintf("-exec: %s timed out", argv[0]))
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
