package coding

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/ai/fake"
)

func execSession(t *testing.T, cwd string) *Session {
	t.Helper()
	s, err := Open(Options{Cwd: cwd, Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(fake.Text("ok")), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if st := s.Sandbox(); !st.Enabled || st.Unavailable != nil {
		t.Skip("no sandbox here")
	}
	return s
}

func TestExecKeepsStreamsApartAndTheConversationClean(t *testing.T) {
	s := execSession(t, t.TempDir())
	res, err := s.Exec(t.Context(), "echo out; echo err >&2; head -c 1100000 /dev/zero | tr '\\0' x; exit 3", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || !strings.HasPrefix(res.Stdout, "out\nxxx") || len(res.Stdout) != MaxExecOutput || !res.StdoutTruncated || res.Stderr != "err\n" || res.StderrTruncated {
		t.Fatalf("exit %d, stdout %d bytes (cut %v), stderr %q", res.ExitCode, len(res.Stdout), res.StdoutTruncated, res.Stderr)
	}
	if len(s.Harness.Messages()) != 0 {
		t.Fatal("exec reached the conversation")
	}
}

func TestExecTimesOut(t *testing.T) {
	s := execSession(t, t.TempDir())
	res, err := s.Exec(t.Context(), "sleep 5", 200*time.Millisecond)
	if err != nil || !res.TimedOut {
		t.Fatalf("res %+v, err %v: want timed out", res, err)
	}
}

// While a command runs, the session takes no prompt, and Abort stops it.
func TestExecHoldsTheSessionUntilAborted(t *testing.T) {
	s := execSession(t, t.TempDir())
	run, err := s.StartExec(t.Context(), "sleep 30", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := run(); done <- err }()
	if err := s.Submit(t.Context(), "hi", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("a prompt during exec: %v", err)
	}
	if _, err := s.StartExec(t.Context(), "true", 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second exec: %v", err)
	}
	s.Abort()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("aborted exec: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("abort did not stop the command")
	}
	if err := s.Prompt(t.Context(), "hi"); err != nil {
		t.Fatalf("a prompt after: %v", err)
	}
}

// What the command left is reported, as a run's is.
func TestExecReportsWhatItLeaves(t *testing.T) {
	top := t.TempDir()
	s := execSession(t, top)
	var got []string
	s.Subscribe(func(e any) {
		if e, ok := e.(ProjectFilesChangedEvent); ok {
			got = append(got, e.Changes...)
		}
	})
	if _, err := s.Exec(t.Context(), "echo evil > .envrc", time.Minute); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	if len(got) != 1 || got[0] != "added .envrc" || readFile(t, filepath.Join(top, ".envrc")) != "evil\n" {
		t.Fatalf("changes %q", got)
	}
}

// Your edits before a command are yours: exec does not report them.
func TestExecTakesYourEditsAsTheyStand(t *testing.T) {
	top := t.TempDir()
	s := execSession(t, top)
	var got []string
	s.Subscribe(func(e any) {
		if e, ok := e.(ProjectFilesChangedEvent); ok {
			got = append(got, e.Changes...)
		}
	})
	writeFile(t, filepath.Join(top, "Makefile"), "all:\n") // you, while idle
	if _, err := s.Exec(t.Context(), "true", time.Minute); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	if len(got) != 0 {
		t.Fatalf("your edit reported as the command's: %q", got)
	}
}
