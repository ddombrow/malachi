package coding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ddombrow/malachi/sandbox"
)

// Exec runs a command for the caller, not the model: an orchestrator's
// check, say, in the same place the session's commands run (its VM, warm
// volumes and all, in VM mode; its sandbox otherwise), under the same
// policy, network included. Nothing of it reaches the conversation. It is
// refused while a run, compaction or setting change is under way, and
// nothing of those starts until it ends; Abort stops it. What it leaves
// is reported as a run's would be: changes from a VM's clone come back or
// are held, and what changed that runs outside the sandbox is reported.
//
// Background jobs the model started are still running, and see what it
// does: stop them first for a check they must not touch.
func (s *Session) Exec(ctx context.Context, command string, timeout time.Duration) (ExecResult, error) {
	run, err := s.StartExec(ctx, command, timeout)
	if err != nil {
		return ExecResult{ExitCode: -1}, err
	}
	return run()
}

// StartExec claims the session for Exec, at once, and returns what runs
// the command: a caller that runs it in the background has the session
// claimed before it reads its next request. run must be called.
func (s *Session) StartExec(ctx context.Context, command string, timeout time.Duration) (run func() (ExecResult, error), err error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("exec needs a command")
	}
	if timeout < 0 {
		return nil, errors.New("the timeout must be positive")
	}
	if timeout == 0 {
		timeout = defaultExecTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	s.runMu.Lock()
	if err := s.busyLocked(); err != nil {
		s.runMu.Unlock()
		cancel()
		return nil, err
	}
	s.execCancel = cancel
	s.runMu.Unlock()
	return func() (ExecResult, error) {
		defer func() {
			cancel()
			s.runMu.Lock()
			s.execCancel = nil
			s.placeIfIdleLocked()
			s.runMu.Unlock()
		}()
		return s.exec(ctx, runCtx, command)
	}, nil
}

func (s *Session) exec(ctx, runCtx context.Context, command string) (ExecResult, error) {
	res := ExecResult{ExitCode: -1}
	// As a run starts: the watched files are taken as they stand (your
	// edits are not the command's), unless a job may have made them, and
	// your edits reach a VM's clone.
	if !s.jobs.anyRunning() {
		s.git.refreshFiles()
	}
	s.syncWorkspace()
	opts := s.toolOpts
	cmd, release, err := opts.script(runCtx, opts.policy(), s.toolCwd, opts.env(opts.AllowEnv), command)
	if err != nil {
		return res, err
	}
	defer release()
	stdout, stderr := &cappedBuffer{max: MaxExecOutput}, &cappedBuffer{max: MaxExecOutput}
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Start()
	sandbox.Started(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	res.Stdout, res.StdoutTruncated = stdout.String(), stdout.cut
	res.Stderr, res.StderrTruncated = stderr.String(), stderr.cut
	// A command ran: what it left is taken as a run's is, before the
	// result is given.
	s.afterWork()
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		res.TimedOut = true
		return res, nil
	case runCtx.Err() != nil:
		return res, fmt.Errorf("exec: %w", context.Canceled)
	case cmd.ProcessState == nil:
		return res, fmt.Errorf("exec: %w", err)
	}
	return res, nil
}

const (
	// MaxExecOutput is how much of each of a command's stdout and stderr
	// Exec keeps; the rest is dropped, and the result says so.
	MaxExecOutput = 1 << 20
	// defaultExecTimeout bounds a command Exec runs with no timeout given.
	defaultExecTimeout = 30 * time.Minute
)

// ExecResult is what a command Exec ran did. It is a malachi addition.
type ExecResult struct {
	ExitCode        int    `json:"exitCode"` // -1 when it was killed or did not start
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdoutTruncated,omitempty"`
	StderrTruncated bool   `json:"stderrTruncated,omitempty"`
	TimedOut        bool   `json:"timedOut,omitempty"`
}

// cappedBuffer keeps the first max bytes written to it. It holds its
// buffer rather than embedding one, whose ReadFrom io.Copy would use
// instead of Write.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
	cut bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); len(p) > room {
		b.cut = true
		b.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) String() string { return b.buf.String() }
