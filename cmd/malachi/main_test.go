package main

import (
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
	if code := printRun(s, "go", "text"); code != exitLimit {
		t.Fatalf("exit %d, want %d", code, exitLimit)
	}
}
