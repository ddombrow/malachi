package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// Print mode reports the compactions that happen, when they happen, and
// nothing for the rest.
func TestCompactionNotice(t *testing.T) {
	done := &coding.SummarizeResult{Replaced: 30, Kept: 20, Warnings: []string{"the summary may have dropped scan.go"}}
	for _, tc := range []struct {
		event any
		want  []string // each must appear; none means silence
	}{
		{coding.CompactionStartEvent{Reason: coding.CompactionThreshold}, []string{"compacting the conversation for the next turn"}},
		{coding.CompactionStartEvent{Reason: coding.CompactionThreshold, Background: true}, []string{"compacting the conversation in the background"}},
		{coding.CompactionStartEvent{Reason: coding.CompactionOverflow}, []string{"rejected the request for size"}},
		{coding.CompactionEndEvent{Reason: coding.CompactionThreshold, Result: done}, []string{"compacted 30 messages into a summary, kept 20", "warning: the summary may have dropped scan.go"}},
		{coding.CompactionEndEvent{Reason: coding.CompactionThreshold, ErrorMessage: "the model returned an empty summary"}, []string{"compaction failed", "unchanged", "empty summary"}},
		{coding.CompactionEndEvent{Reason: coding.CompactionOverflow, Aborted: true}, []string{"cancelled"}},
		{coding.CompactionEndEvent{Reason: coding.CompactionThreshold}, nil}, // nothing to compact
		{coding.CompactionStartEvent{Reason: coding.CompactionManual}, nil},
		{coding.AgentSettledEvent{}, nil},
	} {
		got := compactionNotice(tc.event)
		if len(tc.want) == 0 {
			if got != "" {
				t.Errorf("%T%+v: %q, want nothing", tc.event, tc.event, got)
			}
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%T: %q, want it to contain %q", tc.event, got, w)
			}
		}
	}
}

// A run stopped at a limit exits with its own status, after saying why.
func TestPrintRunExitsAtALimit(t *testing.T) {
	p := fake.New(fake.ToolCalls("", fake.Call{ID: "c1", Name: "glob", Args: map[string]any{"pattern": "*"}}), fake.Text("partial"))
	s, err := coding.Open(coding.Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{}, Provider: p, NoSession: true, Limits: coding.RunLimits{MaxTurns: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if code := printRun(s, "go", "text", nil); code != exitLimit {
		t.Fatalf("exit %d, want %d", code, exitLimit)
	}
}

func TestPrintRunGoalExits(t *testing.T) {
	// Completed goal exits 0 and emits goal events in JSON mode.
	pDone := fake.New(
		fake.Text("done"),
		fake.Text(`{"verdict":"complete","reason":"verified"}`),
	)
	sDone, err := coding.Open(coding.Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{},
		Provider: pDone, NoSession: true, Goal: "finish task",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sDone.Close()
	var code int
	out := stdoutOf(t, func() { code = printRun(sDone, "finish task", "json", nil) })
	if code != 0 {
		t.Fatalf("completed goal exit %d, want 0", code)
	}
	for _, want := range []string{`"type":"goal_review_start"`, `"type":"goal_review_end"`, `"type":"goal_changed"`} {
		if !strings.Contains(out, want) {
			t.Errorf("JSON output missing %s:\n%s", want, out)
		}
	}

	// Blocked goal exits exitGoalIncomplete (5).
	pBlocked := fake.New(
		fake.Text("cannot access prod"),
		fake.Text(`{"verdict":"blocked","reason":"missing credentials"}`),
	)
	sBlocked, err := coding.Open(coding.Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{},
		Provider: pBlocked, NoSession: true, Goal: "deploy prod",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sBlocked.Close()
	if code := printRun(sBlocked, "deploy prod", "text", nil); code != exitGoalIncomplete {
		t.Fatalf("blocked goal exit %d, want %d", code, exitGoalIncomplete)
	}
}

func TestGoalFlagRejectedInRPCMode(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "malachi-test")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "-mode", "rpc", "-goal", "fix tests")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected error exit for -mode rpc -goal, got 0\n%s", out)
	}
	var exitErr *exec.ExitError
	if !strings.Contains(string(out), "set_goal") {
		t.Fatalf("stderr did not explain set_goal alternative: %q", string(out))
	}
	if ee, ok := err.(*exec.ExitError); ok {
		exitErr = ee
	}
	if exitErr == nil || exitErr.ExitCode() != 2 {
		t.Fatalf("exit code = %v, want 2 (output: %q)", err, string(out))
	}
}

// stdoutOf runs f with os.Stdout captured, returning what it wrote.
func stdoutOf(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = saved }()
	f()
	w.Close()
	return <-done
}

// With -answer-schema, stdout holds the answer alone, as JSON; a run that
// gives none exits with its own status.
func TestPrintRunAnswers(t *testing.T) {
	dir := t.TempDir()
	schemaFile := filepath.Join(dir, "verdict.json")
	if err := os.WriteFile(schemaFile, []byte(`{"type":"object","description":"The verdict.","properties":{"verdict":{"enum":["pass","fail"]}},"required":["verdict"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err := loadAnswerSpec(schemaFile)
	if err != nil || spec.Description != "The verdict." || spec.Tool != "" {
		t.Fatalf("spec %+v, %v", spec, err)
	}
	specFile := filepath.Join(dir, "spec.json")
	if err := os.WriteFile(specFile, []byte(`{"tool":"verdict","schema":{"type":"object"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if s2, err := loadAnswerSpec(specFile); err != nil || s2.Tool != "verdict" || s2.Schema["type"] != "object" {
		t.Fatalf("spec form: %+v, %v", s2, err)
	}

	open := func(scripts ...fake.Script) *coding.Session {
		s, err := coding.Open(coding.Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{}, Provider: fake.New(scripts...), NoSession: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	s := open(fake.ToolCalls("Judging.", fake.Call{ID: "a", Name: "answer", Args: map[string]any{"verdict": "pass"}}))
	var code int
	out := stdoutOf(t, func() { code = printRun(s, "judge", "text", spec) })
	if code != 0 || out != `{"verdict":"pass"}`+"\n" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}

	s = open(fake.Text("pass"), fake.Text("pass"), fake.Text("pass"))
	out = stdoutOf(t, func() { code = printRun(s, "judge", "text", spec) })
	if code != exitNoAnswer || out != "" {
		t.Fatalf("no answer: exit %d, stdout %q", code, out)
	}

	// With an answer asked for, the status says whether there is one, a
	// limit or not: 4 for none at a limit, 0 for one given on the last turn.
	limited := func(scripts ...fake.Script) *coding.Session {
		s, err := coding.Open(coding.Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{}, Provider: fake.New(scripts...), NoSession: true,
			Limits: coding.RunLimits{MaxTurns: 1}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	s = limited(fake.Text("pass"))
	out = stdoutOf(t, func() { code = printRun(s, "judge", "text", spec) })
	if code != exitNoAnswer || out != "" {
		t.Fatalf("no answer at a limit: exit %d, stdout %q", code, out)
	}
	s = limited(fake.ToolCalls("", fake.Call{ID: "a", Name: "answer", Args: map[string]any{"verdict": "fail"}}))
	out = stdoutOf(t, func() { code = printRun(s, "judge", "text", spec) })
	if code != 0 || out != `{"verdict":"fail"}`+"\n" {
		t.Fatalf("answer at a limit: exit %d, stdout %q", code, out)
	}
}
