package coding

import (
	"errors"
	"fmt"
	"strings"
)

// goalPhase is the in-flight execution phase of an active goal.
// Any non-active status (none, paused, completed, blocked) always has
// goalPhaseIdle.
type goalPhase string

const (
	goalPhaseIdle       goalPhase = ""
	goalPhaseStarting   goalPhase = "starting"   // StartGoal/ResumeGoal claimed, awaiting initial prompt handoff
	goalPhaseWorking    goalPhase = "working"    // agent turns executing for this goal
	goalPhaseReviewing  goalPhase = "reviewing"  // reviewer pass in flight
	goalPhaseCompacting goalPhase = "compacting" // continue verdict accepted, awaiting compaction + continuation handoff
)

// goalMachine is a pure finite state machine governing the persistent goal's
// lifecycle and its in-flight execution phase. It performs no I/O, locking, or
// event emission; callers execute the returned goalStepResult effects under
// Session.goalOpMu.
//
// State invariant:
//   - Status != GoalActive  ==>  phase == goalPhaseIdle
//   - Status == GoalNone    ==>  Objective == ""
//   - Status != GoalNone    ==>  gen >= 1
//
// Every accepted transition increments gen so stale in-flight operations from
// an earlier phase or earlier goal are rejected deterministically.
type goalMachine struct {
	state GoalState
	phase goalPhase
	gen   uint64
}

func newGoalMachine(initial GoalState) goalMachine {
	m := goalMachine{state: initial, phase: goalPhaseIdle}
	if initial.Exists() {
		m.gen = 1
	}
	return m
}

// goalEvent is a tagged input to goalMachine.step.
type goalEvent interface{ isGoalEvent() }

type goalEvSet struct {
	objective string
	maxCycles int
}

type goalEvStart struct {
	objective string
	maxCycles int
}

type goalEvResume struct {
	batchCycles int
}

type goalEvAttachRun struct{}

type goalEvBeginInitialPrompt struct {
	gen uint64
}

type goalEvBeginReview struct {
	gen uint64
}

type goalEvApplyVerdict struct {
	gen         uint64
	reviewCycle int
	verdict     goalVerdict
}

type goalEvBeginContinuation struct {
	gen uint64
}

type goalEvPauseUser struct {
	reason string
}

type goalEvPauseRun struct {
	gen         uint64
	reason      string
	reviewCycle int    // when > 0, also emit a GoalReviewEndEvent with reviewVerdict
	reviewKind  string // "paused", "aborted", "error"
	reviewErr   string
}

type goalEvClear struct{}

type goalEvRunSettled struct {
	gen uint64
}

func (goalEvSet) isGoalEvent()                {}
func (goalEvStart) isGoalEvent()              {}
func (goalEvResume) isGoalEvent()             {}
func (goalEvAttachRun) isGoalEvent()          {}
func (goalEvBeginInitialPrompt) isGoalEvent() {}
func (goalEvBeginReview) isGoalEvent()        {}
func (goalEvApplyVerdict) isGoalEvent()       {}
func (goalEvBeginContinuation) isGoalEvent()  {}
func (goalEvPauseUser) isGoalEvent()          {}
func (goalEvPauseRun) isGoalEvent()           {}
func (goalEvClear) isGoalEvent()              {}
func (goalEvRunSettled) isGoalEvent()         {}

// goalStepResult describes the post-transition state and the side effects the
// session must execute atomically under goalOpMu.
type goalStepResult struct {
	state         GoalState
	phase         goalPhase
	gen           uint64
	applied       bool
	persist       bool
	refreshPrompt bool
	emitChanged   bool
	reviewEnd     *GoalReviewEndEvent
}

func (m *goalMachine) step(ev goalEvent) (goalStepResult, error) {
	switch e := ev.(type) {
	case goalEvSet:
		obj := strings.TrimSpace(e.objective)
		if obj == "" {
			return goalStepResult{}, errors.New("goal objective cannot be empty")
		}
		if e.maxCycles < 0 {
			return goalStepResult{}, fmt.Errorf("goal max cycles cannot be negative: %d", e.maxCycles)
		}
		m.state = GoalState{
			Objective: obj,
			Status:    GoalActive,
			Cycles:    0,
			MaxCycles: e.maxCycles,
		}
		m.phase = goalPhaseIdle
		m.gen++
		return goalStepResult{
			state:         m.state,
			phase:         m.phase,
			gen:           m.gen,
			applied:       true,
			persist:       true,
			refreshPrompt: true,
			emitChanged:   true,
		}, nil

	case goalEvStart:
		obj := strings.TrimSpace(e.objective)
		if obj == "" {
			return goalStepResult{}, errors.New("goal objective cannot be empty")
		}
		if e.maxCycles < 0 {
			return goalStepResult{}, fmt.Errorf("goal max cycles cannot be negative: %d", e.maxCycles)
		}
		m.state = GoalState{
			Objective: obj,
			Status:    GoalActive,
			Cycles:    0,
			MaxCycles: e.maxCycles,
		}
		m.phase = goalPhaseStarting
		m.gen++
		return goalStepResult{
			state:         m.state,
			phase:         m.phase,
			gen:           m.gen,
			applied:       true,
			persist:       true,
			refreshPrompt: true,
			emitChanged:   true,
		}, nil

	case goalEvResume:
		if !m.state.Exists() {
			return goalStepResult{}, errors.New("no goal is set")
		}
		if m.state.Status == GoalCompleted {
			return goalStepResult{}, errors.New("goal is already completed; set a new goal with /goal <objective>")
		}
		if m.phase != goalPhaseIdle {
			return goalStepResult{}, fmt.Errorf("%w: goal is already running", ErrBusy)
		}
		batch := e.batchCycles
		if batch <= 0 {
			batch = DefaultGoalMaxCycles
		}
		if m.state.MaxCycles <= 0 {
			m.state.MaxCycles = batch
		}
		if m.state.Cycles >= m.state.MaxCycles {
			m.state.MaxCycles = m.state.Cycles + batch
		}
		m.state.Status = GoalActive
		m.state.Reason = ""
		m.phase = goalPhaseStarting
		m.gen++
		return goalStepResult{
			state:         m.state,
			phase:         m.phase,
			gen:           m.gen,
			applied:       true,
			persist:       true,
			refreshPrompt: true,
			emitChanged:   true,
		}, nil

	case goalEvAttachRun:
		if !m.state.Active() || m.phase != goalPhaseIdle {
			return goalStepResult{state: m.state, phase: m.phase, gen: 0, applied: false}, nil
		}
		m.phase = goalPhaseWorking
		m.gen++
		return goalStepResult{
			state:   m.state,
			phase:   m.phase,
			gen:     m.gen,
			applied: true,
		}, nil

	case goalEvBeginInitialPrompt:
		if e.gen == 0 || !m.state.Active() || m.phase != goalPhaseStarting || m.gen != e.gen {
			return goalStepResult{state: m.state, phase: m.phase, gen: m.gen, applied: false}, nil
		}
		m.phase = goalPhaseWorking
		m.gen++
		return goalStepResult{
			state:   m.state,
			phase:   m.phase,
			gen:     m.gen,
			applied: true,
		}, nil

	case goalEvBeginReview:
		if e.gen == 0 || !m.state.Active() || m.phase != goalPhaseWorking || m.gen != e.gen {
			return goalStepResult{state: m.state, phase: m.phase, gen: m.gen, applied: false}, nil
		}
		m.phase = goalPhaseReviewing
		m.gen++
		return goalStepResult{
			state:   m.state,
			phase:   m.phase,
			gen:     m.gen,
			applied: true,
		}, nil

	case goalEvApplyVerdict:
		if e.gen == 0 || !m.state.Active() || m.phase != goalPhaseReviewing || m.gen != e.gen {
			return goalStepResult{
				state:   m.state,
				phase:   m.phase,
				gen:     m.gen,
				applied: false,
			}, nil
		}
		switch e.verdict.Verdict {
		case "complete":
			m.state.Status = GoalCompleted
			m.state.Reason = e.verdict.Reason
			m.state.LastVerdict = "complete"
			m.phase = goalPhaseIdle
			m.gen++
			ev := GoalReviewEndEvent{
				Cycle:     e.reviewCycle,
				MaxCycles: m.state.MaxCycles,
				Verdict:   "complete",
				Reason:    e.verdict.Reason,
			}
			return goalStepResult{
				state:         m.state,
				phase:         m.phase,
				gen:           m.gen,
				applied:       true,
				persist:       true,
				refreshPrompt: true,
				emitChanged:   true,
				reviewEnd:     &ev,
			}, nil

		case "blocked":
			m.state.Status = GoalBlocked
			m.state.Reason = e.verdict.Reason
			m.state.LastVerdict = "blocked"
			m.phase = goalPhaseIdle
			m.gen++
			ev := GoalReviewEndEvent{
				Cycle:     e.reviewCycle,
				MaxCycles: m.state.MaxCycles,
				Verdict:   "blocked",
				Reason:    e.verdict.Reason,
			}
			return goalStepResult{
				state:         m.state,
				phase:         m.phase,
				gen:           m.gen,
				applied:       true,
				persist:       true,
				refreshPrompt: true,
				emitChanged:   true,
				reviewEnd:     &ev,
			}, nil

		default: // "continue"
			if m.state.MaxCycles > 0 && m.state.Cycles >= m.state.MaxCycles {
				reason := fmt.Sprintf("reached max continuation cycles (%d)", m.state.MaxCycles)
				if e.verdict.Reason != "" {
					reason += ": " + e.verdict.Reason
				}
				m.state.Status = GoalPaused
				m.state.Reason = reason
				m.state.LastVerdict = "continue"
				m.phase = goalPhaseIdle
				m.gen++
				ev := GoalReviewEndEvent{
					Cycle:     e.reviewCycle,
					MaxCycles: m.state.MaxCycles,
					Verdict:   "paused",
					Reason:    reason,
				}
				return goalStepResult{
					state:         m.state,
					phase:         m.phase,
					gen:           m.gen,
					applied:       true,
					persist:       true,
					refreshPrompt: true,
					emitChanged:   true,
					reviewEnd:     &ev,
				}, nil
			}
			m.state.Cycles++
			m.state.Reason = e.verdict.Reason
			m.state.LastVerdict = "continue"
			m.phase = goalPhaseCompacting
			m.gen++
			ev := GoalReviewEndEvent{
				Cycle:     m.state.Cycles,
				MaxCycles: m.state.MaxCycles,
				Verdict:   "continue",
				Reason:    e.verdict.Reason,
				NextStep:  e.verdict.NextStep,
			}
			return goalStepResult{
				state:       m.state,
				phase:       m.phase,
				gen:         m.gen,
				applied:     true,
				persist:     true,
				emitChanged: true,
				reviewEnd:   &ev,
			}, nil
		}

	case goalEvBeginContinuation:
		if e.gen == 0 || !m.state.Active() || m.phase != goalPhaseCompacting || m.gen != e.gen {
			return goalStepResult{state: m.state, phase: m.phase, gen: m.gen, applied: false}, nil
		}
		m.phase = goalPhaseWorking
		m.gen++
		return goalStepResult{
			state:   m.state,
			phase:   m.phase,
			gen:     m.gen,
			applied: true,
		}, nil

	case goalEvPauseUser:
		reason := strings.TrimSpace(e.reason)
		if reason == "" {
			reason = "paused by user"
		}
		if !m.state.Exists() {
			return goalStepResult{}, errors.New("no goal is set")
		}
		if m.state.Status == GoalCompleted {
			return goalStepResult{state: m.state, phase: m.phase, gen: m.gen}, errors.New("goal is already completed")
		}
		if m.state.Status == GoalPaused {
			if m.state.Reason == "" {
				m.state.Reason = reason
				m.phase = goalPhaseIdle
				m.gen++
				return goalStepResult{
					state:       m.state,
					phase:       m.phase,
					gen:         m.gen,
					applied:     true,
					persist:     true,
					emitChanged: true,
				}, nil
			}
			return goalStepResult{state: m.state, phase: m.phase, gen: m.gen, applied: false}, nil
		}
		m.state.Status = GoalPaused
		m.state.Reason = reason
		m.phase = goalPhaseIdle
		m.gen++
		return goalStepResult{
			state:         m.state,
			phase:         m.phase,
			gen:           m.gen,
			applied:       true,
			persist:       true,
			refreshPrompt: true,
			emitChanged:   true,
		}, nil

	case goalEvPauseRun:
		if e.gen == 0 || !m.state.Active() || m.gen != e.gen {
			return goalStepResult{state: m.state, phase: m.phase, gen: m.gen, applied: false}, nil
		}
		maxCycles := m.state.MaxCycles
		m.state.Status = GoalPaused
		m.state.Reason = e.reason
		m.phase = goalPhaseIdle
		m.gen++
		res := goalStepResult{
			state:         m.state,
			phase:         m.phase,
			gen:           m.gen,
			applied:       true,
			persist:       true,
			refreshPrompt: true,
			emitChanged:   true,
		}
		if e.reviewCycle > 0 {
			kind := e.reviewKind
			if kind == "" {
				kind = "paused"
			}
			ev := GoalReviewEndEvent{
				Cycle:        e.reviewCycle,
				MaxCycles:    maxCycles,
				Verdict:      kind,
				Reason:       e.reason,
				ErrorMessage: e.reviewErr,
			}
			res.reviewEnd = &ev
		}
		return res, nil

	case goalEvClear:
		if !m.state.Exists() {
			return goalStepResult{state: GoalState{}, phase: goalPhaseIdle, gen: m.gen, applied: false}, nil
		}
		m.state = GoalState{}
		m.phase = goalPhaseIdle
		m.gen++
		return goalStepResult{
			state:         GoalState{},
			phase:         goalPhaseIdle,
			gen:           m.gen,
			applied:       true,
			persist:       true,
			refreshPrompt: true,
			emitChanged:   true,
		}, nil

	case goalEvRunSettled:
		if e.gen == 0 || !m.state.Active() || m.phase == goalPhaseIdle || m.gen != e.gen {
			return goalStepResult{state: m.state, phase: m.phase, gen: m.gen, applied: false}, nil
		}
		m.phase = goalPhaseIdle
		m.gen++
		return goalStepResult{
			state:   m.state,
			phase:   m.phase,
			gen:     m.gen,
			applied: true,
		}, nil
	}
	return goalStepResult{}, fmt.Errorf("unknown goal event %T", ev)
}
