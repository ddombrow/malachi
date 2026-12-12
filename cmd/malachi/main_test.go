package main

import (
	"strings"
	"testing"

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
