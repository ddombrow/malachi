package coding

import (
	"errors"
	"testing"
)

func TestGoalMachineLifecycleTransitions(t *testing.T) {
	m := newGoalMachine(GoalState{})
	if m.state.Exists() || m.phase != goalPhaseIdle || m.gen != 0 {
		t.Fatalf("empty init: %+v", m)
	}

	// StartGoal: None -> Active(starting)
	r, err := m.step(goalEvStart{objective: "fix tests", maxCycles: 2})
	if err != nil || !r.applied || !r.persist || !r.refreshPrompt || !r.emitChanged {
		t.Fatalf("start: %+v err=%v", r, err)
	}
	if r.state.Status != GoalActive || r.phase != goalPhaseStarting || r.gen == 0 {
		t.Fatalf("after start: %+v", r)
	}

	// Wrong phase events are rejected.
	if bad, err := m.step(goalEvBeginReview{gen: r.gen}); err != nil || bad.applied {
		t.Fatalf("BeginReview from starting should not apply: %+v err=%v", bad, err)
	}
	if bad, err := m.step(goalEvBeginContinuation{gen: r.gen}); err != nil || bad.applied {
		t.Fatalf("BeginContinuation from starting should not apply: %+v err=%v", bad, err)
	}

	// BeginInitialPrompt: starting -> working
	r, err = m.step(goalEvBeginInitialPrompt{gen: r.gen})
	if err != nil || !r.applied || r.phase != goalPhaseWorking || r.persist {
		t.Fatalf("BeginInitialPrompt: %+v err=%v", r, err)
	}

	// BeginReview: working -> reviewing
	r, err = m.step(goalEvBeginReview{gen: r.gen})
	if err != nil || !r.applied || r.phase != goalPhaseReviewing {
		t.Fatalf("BeginReview: %+v err=%v", r, err)
	}

	// Continue verdict under cap: reviewing -> compacting, cycles=1
	r, err = m.step(goalEvApplyVerdict{
		gen: r.gen, reviewCycle: 1,
		verdict: goalVerdict{Verdict: "continue", Reason: "run tests", NextStep: "go test"},
	})
	if err != nil || !r.applied || r.phase != goalPhaseCompacting || r.state.Cycles != 1 || !r.persist || r.reviewEnd == nil || r.reviewEnd.Verdict != "continue" {
		t.Fatalf("continue verdict: %+v err=%v", r, err)
	}

	// BeginContinuation: compacting -> working
	r, err = m.step(goalEvBeginContinuation{gen: r.gen})
	if err != nil || !r.applied || r.phase != goalPhaseWorking {
		t.Fatalf("BeginContinuation: %+v err=%v", r, err)
	}

	// Review -> Complete: working -> reviewing -> completed(idle)
	r, err = m.step(goalEvBeginReview{gen: r.gen})
	if err != nil || !r.applied {
		t.Fatalf("BeginReview 2: %+v err=%v", r, err)
	}
	r, err = m.step(goalEvApplyVerdict{
		gen: r.gen, reviewCycle: 2,
		verdict: goalVerdict{Verdict: "complete", Reason: "tests green"},
	})
	if err != nil || !r.applied || r.state.Status != GoalCompleted || r.phase != goalPhaseIdle || !r.persist || !r.refreshPrompt {
		t.Fatalf("complete verdict: %+v err=%v", r, err)
	}

	// Completed goal refuses PauseUser and Resume.
	if _, err := m.step(goalEvPauseUser{reason: "late"}); err == nil {
		t.Fatal("PauseUser on completed goal should fail")
	}
	if _, err := m.step(goalEvResume{batchCycles: 5}); err == nil {
		t.Fatal("Resume on completed goal should fail")
	}
}

func TestGoalMachineStaleGenerationAndInterrupts(t *testing.T) {
	m := newGoalMachine(GoalState{})

	// SetGoal -> AttachRun -> BeginReview
	r, err := m.step(goalEvSet{objective: "ship it", maxCycles: 1})
	if err != nil || r.phase != goalPhaseIdle {
		t.Fatalf("set: %+v err=%v", r, err)
	}
	r, err = m.step(goalEvAttachRun{})
	if err != nil || !r.applied || r.phase != goalPhaseWorking {
		t.Fatalf("attach: %+v err=%v", r, err)
	}
	r, err = m.step(goalEvBeginReview{gen: r.gen})
	if err != nil || !r.applied {
		t.Fatalf("review: %+v err=%v", r, err)
	}
	reviewGen := r.gen

	// PauseUser interrupts review -> Paused(idle)
	p, err := m.step(goalEvPauseUser{reason: "user paused"})
	if err != nil || !p.applied || p.state.Status != GoalPaused || p.phase != goalPhaseIdle {
		t.Fatalf("pause: %+v err=%v", p, err)
	}

	// Late verdict with stale reviewGen is rejected without touching paused state.
	stale, err := m.step(goalEvApplyVerdict{
		gen: reviewGen, reviewCycle: 1,
		verdict: goalVerdict{Verdict: "complete", Reason: "done"},
	})
	if err != nil || stale.applied || m.state.Status != GoalPaused || m.state.Reason != "user paused" {
		t.Fatalf("stale verdict mutated paused state: res=%+v machine=%+v", stale, m)
	}

	// Generation 0 PauseRun is always rejected even when active.
	resumed, err := m.step(goalEvResume{batchCycles: 5})
	if err != nil || !resumed.applied || resumed.phase != goalPhaseStarting {
		t.Fatalf("resume: %+v err=%v", resumed, err)
	}
	if noop, err := m.step(goalEvPauseRun{gen: 0, reason: "wildcard"}); err != nil || noop.applied || !m.state.Active() {
		t.Fatalf("gen 0 paused active goal: res=%+v machine=%+v", noop, m)
	}

	// Resume while already in-flight returns ErrBusy.
	if _, err := m.step(goalEvResume{batchCycles: 5}); !errors.Is(err, ErrBusy) {
		t.Fatalf("Resume while starting: err=%v, want ErrBusy", err)
	}

	// Clear wipes state and rejects stale BeginInitialPrompt.
	cleared, err := m.step(goalEvClear{})
	if err != nil || !cleared.applied || m.state.Exists() || m.phase != goalPhaseIdle {
		t.Fatalf("clear: %+v machine=%+v", cleared, m)
	}
	if stale, err := m.step(goalEvBeginInitialPrompt{gen: resumed.gen}); err != nil || stale.applied {
		t.Fatalf("stale initial prompt applied after clear: %+v", stale)
	}
}

func TestGoalMachineCycleCapAndResumeExtension(t *testing.T) {
	m := newGoalMachine(GoalState{})
	r, _ := m.step(goalEvStart{objective: "work", maxCycles: 1})
	r, _ = m.step(goalEvBeginInitialPrompt{gen: r.gen})
	r, _ = m.step(goalEvBeginReview{gen: r.gen})
	// Cycle 0 -> 1 (compacting)
	r, _ = m.step(goalEvApplyVerdict{gen: r.gen, reviewCycle: 1, verdict: goalVerdict{Verdict: "continue", Reason: "more"}})
	if !r.applied || r.state.Cycles != 1 || r.phase != goalPhaseCompacting {
		t.Fatalf("cycle 1: %+v", r)
	}
	r, _ = m.step(goalEvBeginContinuation{gen: r.gen})
	r, _ = m.step(goalEvBeginReview{gen: r.gen})
	// Cycle 1 >= maxCycles(1) -> Paused(idle)
	r, _ = m.step(goalEvApplyVerdict{gen: r.gen, reviewCycle: 2, verdict: goalVerdict{Verdict: "continue", Reason: "still more"}})
	if !r.applied || r.state.Status != GoalPaused || r.phase != goalPhaseIdle || r.reviewEnd == nil || r.reviewEnd.Verdict != "paused" {
		t.Fatalf("cap pause: %+v", r)
	}
	// Resume extends maxCycles by batchCycles
	r, err := m.step(goalEvResume{batchCycles: 10})
	if err != nil || !r.applied || r.state.Status != GoalActive || r.state.MaxCycles != 11 || r.phase != goalPhaseStarting {
		t.Fatalf("resume after cap: %+v err=%v", r, err)
	}
}
