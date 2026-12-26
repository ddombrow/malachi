package coding

import (
	"context"
	"fmt"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// Automatic compaction writes its summary in the background: the model call
// takes minutes, and nothing it needs changes meanwhile, because a
// conversation only grows. What waits is putting the summary in place, which
// must not happen under a model call. That is done between the turns of a
// run, as a run settles, or at once when the session is idle.

// backgroundSummary is a summary being written, or written and waiting to be
// put in place. runMu guards its fields, except those set when it is made.
type backgroundSummary struct {
	plan    compactionPlan
	cancel  context.CancelFunc
	done    chan struct{}   // closed once its goroutine is finished with the session
	written *writtenSummary // set once it is written
}

// closeSummaryWait bounds how long Close waits for a cancelled summary to stop.
const closeSummaryWait = 2 * time.Second

type backgroundKey struct{}

// inBackground reports that ctx is a background summary's.
func inBackground(ctx context.Context) bool { return ctx.Value(backgroundKey{}) != nil }

// startSummary starts writing a summary in the background, unless one is
// under way or one has failed in this run: see summaryHeldRun.
func (s *Session) startSummary(plan compactionPlan, instructions string) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.summary != nil || s.compacting || s.autoCompactOff || s.summaryHeldRun {
		return
	}
	// The session's lifetime, not the run's, which it may outlive.
	ctx, cancel := context.WithCancel(context.WithValue(s.life, backgroundKey{}, true))
	bg := &backgroundSummary{plan: plan, cancel: cancel, done: make(chan struct{})}
	s.summary = bg
	s.emit(CompactionStartEvent{Reason: CompactionThreshold, Background: true})
	go s.writeInBackground(ctx, bg, instructions)
}

func (s *Session) writeInBackground(ctx context.Context, bg *backgroundSummary, instructions string) {
	defer close(bg.done)
	defer bg.cancel()
	written, err := s.writeSummary(ctx, bg.plan, instructions, func(phase string) {
		s.runMu.Lock()
		defer s.runMu.Unlock()
		if s.summary == bg { // nothing follows the end
			s.emit(CompactionProgressEvent{Reason: CompactionThreshold, Phase: phase, Background: true})
		}
	})
	s.runMu.Lock()
	defer s.runMu.Unlock()
	switch {
	case s.summary != bg: // dropped, and that is reported
	case ctx.Err() != nil:
		s.endSummaryLocked(CompactionEndEvent{Aborted: true})
	case err != nil:
		s.endSummaryLocked(CompactionEndEvent{ErrorMessage: err.Error()})
	default:
		bg.written = written
		s.placeIfIdleLocked()
	}
}

// endSummaryLocked reports how the background summary ended and forgets it.
// Callers hold runMu.
func (s *Session) endSummaryLocked(end CompactionEndEvent) {
	s.summary = nil
	if end.ErrorMessage != "" {
		s.holdSummariesLocked()
	}
	end.Reason, end.Background = CompactionThreshold, true
	s.emit(end)
}

// holdSummariesLocked puts off the next summary after one failed or the user
// cancelled it: trying again at the next turn would most likely fail again,
// or overrule them. The end of a run is soon enough, and not the end of this
// one. Callers hold runMu.
func (s *Session) holdSummariesLocked() {
	s.summaryHeldTurns, s.summaryHeldRun = true, s.running
}

// resumeSummariesLocked ends that. Callers hold runMu.
func (s *Session) resumeSummariesLocked() {
	s.summaryHeldTurns, s.summaryHeldRun = false, false
}

// placeSummaryLocked puts a summary that has been written in place, and
// returns the result; nil if there is none or it no longer fits. Callers hold
// runMu, so no run starts meanwhile, and know that no model call is in
// progress for the conversation.
func (s *Session) placeSummaryLocked() *SummarizeResult {
	bg := s.summary
	if bg == nil || bg.written == nil {
		return nil
	}
	res, err := s.applySummary(bg.plan, bg.written)
	end := CompactionEndEvent{Result: res}
	if err != nil {
		end.ErrorMessage = err.Error()
	}
	s.endSummaryLocked(end)
	return res
}

// placeIfIdleLocked is placeSummaryLocked if nothing is going on. Whatever
// ends work that is not a run calls it. Callers hold runMu.
func (s *Session) placeIfIdleLocked() {
	if s.busyLocked() == nil && s.life.Err() == nil {
		s.placeSummaryLocked()
	}
}

// dropSummaryLocked cancels the background summary, reports that at once,
// so nothing that comes next overlaps it, and returns it; nil when there is
// none. Its call may take a moment more to stop. Callers hold runMu.
func (s *Session) dropSummaryLocked() *backgroundSummary {
	bg := s.summary
	if bg == nil {
		return nil
	}
	bg.cancel()
	s.endSummaryLocked(CompactionEndEvent{Aborted: true})
	return bg
}

// cancelSummary drops the background summary and waits for its call to stop,
// so that what it cost is counted by then.
func (s *Session) cancelSummary() {
	s.runMu.Lock()
	bg := s.dropSummaryLocked()
	s.runMu.Unlock()
	if bg != nil {
		<-bg.done
	}
}

// closeSummary is cancelSummary for Close, which does not wait forever.
func (s *Session) closeSummary() {
	s.runMu.Lock()
	bg := s.dropSummaryLocked()
	s.runMu.Unlock()
	if bg != nil {
		select {
		case <-bg.done:
		case <-time.After(closeSummaryWait):
		}
	}
}

// joinSummary waits for the background summary and puts it in place. joined
// is false when there is none, and res is nil when it failed or ctx ended
// first. Only a run calls it, between its model calls.
func (s *Session) joinSummary(ctx context.Context) (joined bool, res *SummarizeResult) {
	s.runMu.Lock()
	bg := s.summary
	s.runMu.Unlock()
	if bg == nil {
		return false, nil
	}
	select {
	case <-bg.done:
	case <-ctx.Done():
		return true, nil
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return true, s.placeSummaryLocked()
}

// betweenTurns is the harness's History, asked before each model call of a
// run. It puts a finished summary in place, returning the transcript to go on
// from, and starts one when the conversation has passed the threshold.
func (s *Session) betweenTurns() []agent.Message {
	s.runMu.Lock()
	placed := s.placeSummaryLocked()
	idle := s.summary == nil && !s.autoCompactOff && !s.summaryHeldTurns
	s.runMu.Unlock()
	if idle {
		s.summarizeBetweenTurns()
	}
	if placed == nil {
		return nil
	}
	return s.Harness.Messages()
}

func (s *Session) summarizeBetweenTurns() {
	messages := s.Harness.Messages()
	if len(messages) == 0 {
		return
	}
	// Only in the middle of the run's work. What a prompt brings past the
	// threshold is seen to after its reply, which may be all there is to do.
	if _, ok := messages[len(messages)-1].(*agent.ToolResultMessage); !ok {
		return
	}
	plan, err := planCompaction(messages)
	if err != nil {
		return
	}
	// When what the last summary left is itself near the threshold, there
	// would be one every turn, each for a message or two.
	if _, again := messages[0].(*agent.CompactionSummaryMessage); again && plan.keepFrom < compactKeepMessages {
		return
	}
	s.refreshEstimate()
	if estimated, threshold, needed := s.NeedsCompaction(); needed {
		s.startSummary(plan, fmt.Sprintf(autoCompactNote, estimated, threshold))
	}
}

// makeRoom compacts a conversation past the threshold between a run's
// prompts: in the background, unless wait is set or the window is already
// full, when the next prompt would only be rejected. compacted reports that
// it waited for a compaction, and aborted that that was cancelled.
func (s *Session) makeRoom(ctx context.Context, wait bool) (compacted, aborted bool) {
	for {
		// Asked again after waiting: the summary waited for may have failed,
		// or been dropped because automatic compaction was turned off.
		s.runMu.Lock()
		s.placeSummaryLocked()
		stop := s.autoCompactOff || s.summaryHeldRun
		s.runMu.Unlock()
		if stop {
			return compacted, false
		}
		s.estimateContext()
		estimated, threshold, needed := s.NeedsCompaction()
		if !needed {
			return compacted, false
		}
		note := fmt.Sprintf(autoCompactNote, estimated, threshold)
		if !wait && estimated < s.ContextWindow() {
			if plan, err := planCompaction(s.Harness.Messages()); err == nil {
				s.startSummary(plan, note)
			}
			return compacted, false
		}
		joined, _ := s.joinSummary(ctx)
		if !joined {
			_, aborted, _ = s.compactDuring(ctx, CompactionThreshold, note, "")
			return true, aborted
		}
		if ctx.Err() != nil {
			return true, true
		}
		compacted = true
	}
}
