package ai

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

// TestBuilderConcurrentSnapshotReads verifies that snapshots emitted while
// streaming text and thinking deltas remain immutable and race-free when read
// concurrently by another goroutine (as the TUI and RPC frontends do).
func TestBuilderConcurrentSnapshotReads(t *testing.T) {
	ch := make(chan *agent.AssistantMessage, 64)
	var wg sync.WaitGroup
	wg.Go(func() {
		prevLen := 0
		for snap := range ch {
			txt := snap.Text()
			if len(txt) < prevLen {
				t.Errorf("text shrank: %d < %d", len(txt), prevLen)
			}
			// Exercise full byte reads and JSON encoding of each snapshot.
			if _, err := json.Marshal(snap); err != nil {
				t.Errorf("marshal snapshot: %v", err)
			}
			prevLen = len(txt)
		}
	})

	msg := agent.NewAssistantMessage("m")
	b := NewBuilder(msg, func(ev agent.AssistantEvent) bool {
		switch e := ev.(type) {
		case *agent.TextDelta:
			ch <- e.Partial
		case *agent.ThinkingDelta:
			ch <- e.Partial
		}
		return true
	})

	const n = 2000
	for i := range n {
		if i < 50 {
			b.Thinking("t")
		} else {
			b.Text("word ")
		}
	}
	b.Done(agent.StopStop)
	close(ch)
	wg.Wait()

	if got, want := msg.Text(), strings.Repeat("word ", n-50); got != want {
		t.Fatalf("final text len = %d, want %d", len(got), len(want))
	}
	if got, want := msg.ThinkingText(), strings.Repeat("t", 50); got != want {
		t.Fatalf("final thinking = %q, want %q", got, want)
	}
}
