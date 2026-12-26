package coding

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// The session owns the rules for when work may start: one run at a time, no
// run while a compaction is replacing the transcript, and no session swap or
// model change in the middle of either. They used to live in the TUI, where
// any other frontend would have bypassed them.

var (
	// ErrStreaming is returned for a prompt sent while the agent is running
	// without saying whether to steer the run or follow it up.
	ErrStreaming = errors.New("the agent is already running; send this as a steer or a follow-up")
	// ErrBusy is returned for work that cannot start until a run or a
	// compaction has finished.
	ErrBusy = errors.New("session is busy")
)

// Streaming behaviours for Submit while a run is in progress.
const (
	BehaviorSteer    = "steer"    // inject before the run's next provider call
	BehaviorFollowUp = "followUp" // send when the run would otherwise stop
)

// RunState is a snapshot of what the session is doing.
type RunState struct {
	Running    bool // a prompt is being worked on (including end-of-turn compaction)
	Compacting bool // a summary is being written, and work waits for it
	// Summarizing is set while a summary is written, or waits to be put in
	// place, in the background. Work may start meanwhile. One prepared
	// before it is needed does not show.
	Summarizing bool
	// HeldPrompt is a prompt submitted during a manual compaction, sent when
	// it finishes.
	HeldPrompt string
	Steering   int // messages queued to steer the run
	FollowUp   int // messages queued to follow it up
}

// State reports what the session is doing right now.
func (s *Session) State() RunState {
	s.runMu.Lock()
	st := RunState{Running: s.running, Compacting: s.compacting, Summarizing: s.summary != nil && s.summary.due, HeldPrompt: s.held}
	s.runMu.Unlock()
	steer, follow := s.Harness.Queued()
	st.Steering, st.FollowUp = len(steer), len(follow)
	return st
}

// busyLocked explains why work cannot start now, or returns nil. Callers hold
// runMu.
func (s *Session) busyLocked() error {
	switch {
	case s.running:
		return fmt.Errorf("%w: wait for the current run to finish (or abort it)", ErrBusy)
	case s.compacting:
		return fmt.Errorf("%w: wait for the compaction to finish (or abort it)", ErrBusy)
	case s.changing:
		return fmt.Errorf("%w: wait for the setting change to finish", ErrBusy)
	case s.execCancel != nil:
		return fmt.Errorf("%w: wait for the command to finish (or abort it)", ErrBusy)
	}
	return nil
}

// claimChange takes the session for a setter that changes it. It refuses as
// busyLocked does, so a claim and a run cannot both be granted. Every
// successful claimChange must be paired with releaseChange, normally by defer.
func (s *Session) claimChange() error {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if err := s.busyLocked(); err != nil {
		return err
	}
	s.changing = true
	return nil
}

// releaseChange gives back a claim taken by claimChange.
func (s *Session) releaseChange() {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.changing = false
	s.placeIfIdleLocked()
}

// SetAutoCompaction turns automatic end-of-turn compaction on or off, as well
// as recovery when the provider rejects a request for size. It is on by
// default. Turning it off drops a summary being written in the background.
func (s *Session) SetAutoCompaction(enabled bool) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.autoCompactOff = !enabled
	if !enabled {
		s.dropSummaryLocked()
	}
}

// AutoCompactionEnabled reports whether automatic compaction is on.
func (s *Session) AutoCompactionEnabled() bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return !s.autoCompactOff
}

// RunOptions ask more of one run than its prompt.
type RunOptions struct {
	// Answer asks the run for its result as data, as Options.Answer asks
	// every run, in its place for this run only. Nil leaves Options.Answer
	// in force.
	Answer *AnswerSpec
}

// ErrAnswerNeedsRun refuses an AnswerSpec sent with a message that would
// not start a run of its own: a steer, a follow-up, or a prompt held
// through a compaction.
var ErrAnswerNeedsRun = errors.New("an answer can be asked for only by a prompt that starts a run, not a steer, a follow-up or a prompt held through a compaction")

// Submit sends text to the agent and returns without waiting for it.
//
//   - Idle: a run starts. If the conversation crosses the threshold, a
//     summary is written in the background, during the run or after it.
//     AgentSettledEvent marks the end of all its other work. A run with
//     limits, or one that fills the window, compacts before it settles.
//   - Running: behavior decides. BehaviorSteer or BehaviorFollowUp queues the
//     text; an empty behavior returns ErrStreaming rather than guessing.
//   - Compacting: the text is held and sent once the compaction finishes, or
//     handed back in CompactionEndEvent.HeldPrompt if it is aborted. Only one
//     prompt is held; a second returns ErrBusy.
//
// ctx bounds the run's lifetime; Abort also stops it.
func (s *Session) Submit(ctx context.Context, text, behavior string) error {
	return s.SubmitRun(ctx, text, behavior, RunOptions{})
}

// SubmitRun is Submit with RunOptions for the run it starts. Options that
// cannot apply, such as an answer asked for by a steer, are refused.
func (s *Session) SubmitRun(ctx context.Context, text, behavior string, opts RunOptions) error {
	switch behavior {
	case "", BehaviorSteer, BehaviorFollowUp:
	default:
		return fmt.Errorf("unknown streaming behavior %q (want %q or %q)", behavior, BehaviorSteer, BehaviorFollowUp)
	}
	ans, err := s.runAnswer(opts)
	if err != nil {
		return err
	}
	// A queued /skill:<name> goes as the skill, as a prompt does (in run); a
	// held prompt is expanded when it is sent, so an aborted compaction hands
	// back what was typed. Expanded before taking runMu: it reads files.
	var queued agent.Message
	if behavior != "" {
		expanded, _ := expandSkill(s.Skills().Skills, text)
		queued = agent.NewUserText(expanded)
	}
	limitsErr := s.limitsUsable() // read before runMu, which is held as briefly as can be
	s.runMu.Lock()
	switch {
	case s.running:
		if opts.Answer != nil {
			s.runMu.Unlock()
			return ErrAnswerNeedsRun
		}
		// Queued under runMu: the run settles under it too (endRunIfIdle),
		// so the message goes either to this run or, if it has settled,
		// starts a new one below. It cannot land in a queue nobody drains.
		switch behavior {
		case BehaviorSteer:
			s.Harness.Steer(queued)
		case BehaviorFollowUp:
			s.Harness.FollowUp(queued)
		default:
			s.runMu.Unlock()
			return ErrStreaming
		}
		s.runMu.Unlock()
		s.emitQueue()
		return nil
	case s.compacting:
		defer s.runMu.Unlock()
		if opts.Answer != nil {
			return fmt.Errorf("%w: %w", ErrBusy, ErrAnswerNeedsRun)
		}
		if s.held != "" {
			return fmt.Errorf("%w: a prompt is already waiting for the compaction", ErrBusy)
		}
		s.held = text
		return nil
	}
	if err := s.busyLocked(); err != nil {
		s.runMu.Unlock()
		return err
	}
	if limitsErr != nil {
		s.runMu.Unlock()
		return limitsErr
	}
	runCtx := s.startRunLocked(ctx)
	s.runMu.Unlock()
	go s.run(runCtx, text, ans, 0)
	return nil
}

// runAnswer is the answer spec a run with opts asks for, checked.
func (s *Session) runAnswer(opts RunOptions) (*answerState, error) {
	if opts.Answer == nil {
		return s.baseAnswer, nil
	}
	return s.newAnswer(opts.Answer)
}

// Prompt sends text and waits until all the work it started has finished. It
// is Submit for callers that want to block, such as print mode.
func (s *Session) Prompt(ctx context.Context, text string) error {
	return s.PromptRun(ctx, text, RunOptions{})
}

// PromptRun is Prompt with RunOptions for the run.
func (s *Session) PromptRun(ctx context.Context, text string, opts RunOptions) error {
	ans, err := s.runAnswer(opts)
	if err != nil {
		return err
	}
	limitsErr := s.limitsUsable() // read before runMu, which is held as briefly as can be
	s.runMu.Lock()
	if err := s.busyLocked(); err != nil {
		s.runMu.Unlock()
		return err
	}
	if limitsErr != nil {
		s.runMu.Unlock()
		return limitsErr
	}
	runCtx := s.startRunLocked(ctx)
	s.runWaits = true
	s.runMu.Unlock()
	s.run(runCtx, text, ans, 0)
	return nil
}

// startRunLocked marks the session running and returns the run's context.
// Callers hold runMu.
func (s *Session) startRunLocked(ctx context.Context) context.Context {
	runCtx, cancelCause := context.WithCancelCause(ctx)
	var stopTimer func() bool
	var timerDone chan struct{}
	if d := s.limits.Timeout; d > 0 {
		done := make(chan struct{})
		var stopOnce sync.Once
		var stopped bool
		t := time.AfterFunc(d, func() {
			cancelCause(errRunTimedOut)
			close(done)
		})
		stopTimer = func() bool {
			stopOnce.Do(func() { stopped = t.Stop() })
			return stopped
		}
		timerDone = done
	}
	cancel := func() {
		if stopTimer != nil {
			stopTimer()
		}
		cancelCause(context.Canceled)
	}
	s.running, s.runCancel, s.runCtx = true, cancel, runCtx
	s.runAborted, s.runStopTimer, s.runTimerDone = false, stopTimer, timerDone
	// Limits cover what a summary costs and how long it takes, so it cannot
	// outlive the run.
	s.runWaits = !s.limits.IsZero()
	if !s.limits.IsZero() {
		s.budget.Store(newRunBudget(s.limits))
	}
	return runCtx
}

// Limits are the limits each run of the session works within.
func (s *Session) Limits() RunLimits { return s.limits }

// limitsUsable refuses to start a run whose limits cannot be enforced: a
// cost limit on a provider that does not report cost.
func (s *Session) limitsUsable() error {
	if s.limits.MaxCostUSD > 0 {
		if rc := s.Provider().ReportsCost; rc == nil || !*rc {
			return ErrCostNotReported
		}
	}
	return nil
}

// run does the work for one submitted prompt; ans is the answer it asks
// for, or nil. goalRunGen, when non-zero, is the goal generation that started
// this run (StartGoal / ResumeGoal); if paused or cleared before the prompt
// goes out, the run settles without sending it.
func (s *Session) run(ctx context.Context, text string, ans *answerState, goalRunGen uint64) {
	budget := s.budget.Load()
	s.runMu.Lock()
	waits := s.runWaits
	s.runMu.Unlock()
	activeGoalGen := goalRunGen
	if activeGoalGen == 0 {
		if res, _ := s.stepGoal(goalEvAttachRun{}); res.applied {
			activeGoalGen = res.gen
		}
	}
	// The answer spec goes in force (and the last run's answer is
	// forgotten) whatever happens, so a run that ends early still reports
	// that it gave none.
	s.useAnswer(ans)
	settled := false
	defer func() {
		// An early return (aborted, cancelled before it began, or stopped
		// at a limit) ends the run whatever is queued; Abort keeps the
		// queue for the next prompt. Pause an active goal before settling so
		// frontends observe the paused state alongside AgentSettledEvent.
		if !settled {
			if waits {
				s.cancelSummary()
			}
			s.afterWork() // reported before the run is said to be over
			for {
				if budget.stopped(ctx) {
					s.pauseGoalIfGen(activeGoalGen, "paused: reached "+budget.limitReason(ctx))
					activeGoalGen = 0
				} else if s.isRunAborted(ctx) {
					s.pauseGoalIfGen(activeGoalGen, "paused: run aborted")
					activeGoalGen = 0
				}
				if s.endRunIfIdle(ctx, true, activeGoalGen != 0) {
					break
				}
			}
			_, _ = s.stepGoal(goalEvRunSettled{gen: activeGoalGen})
			return
		}
		_, _ = s.stepGoal(goalEvRunSettled{gen: activeGoalGen})
		s.afterWork()
		s.endRunIfIdle(ctx, true, false)
	}()

	if s.isRunAborted(ctx) {
		return
	}
	if goalRunGen != 0 && !s.goalMatchesActive(goalRunGen) {
		return
	}
	// What changed in the watched files while no command ran is yours, not
	// a command's: it is taken as it stands, unless a background job may
	// have made it.
	if !s.jobs.anyRunning() {
		s.git.refreshFiles()
	}
	// Servers whose tools are offered directly get to start first, so the
	// run sees their tools.
	if s.mcp.await(ctx, false) > 0 {
		s.syncMCPTools()
	}
	if s.isRunAborted(ctx) {
		return
	}
	// The VM sees what you changed since the last run.
	s.syncWorkspace()
	s.diag.NewRun()
	if ans != nil {
		budget.setAnswerTool(ans.tool.Name)
	}
	// /skill:<name> brings the skill's text in; a skill whose file cannot
	// be read leaves the prompt as typed, which says so to the model.
	text, _ = expandSkill(s.Skills().Skills, text)
	goalProgress, goalLastMsg := s.goalProgressSnapshot(nil)
	goalStalled := 0
	if goalRunGen != 0 {
		newGen, ok := s.promptForGoal(ctx, goalEvBeginInitialPrompt{gen: goalRunGen}, text)
		if !ok {
			return
		}
		activeGoalGen = newGen
	} else {
		_ = s.Harness.Prompt(ctx, agent.NewUserText(text))
	}
	compactedThisCycle := false
	for reminders := 0; ; {
		// A steer or follow-up queued as the run was finishing would
		// otherwise wait for the next prompt. Keep going while anything is
		// queued.
		for !s.isRunAborted(ctx) && !budget.stopped(ctx) {
			if st := s.State(); st.Steering+st.FollowUp == 0 {
				break
			}
			_ = s.Harness.Continue(ctx)
		}
		// A run stopped at a limit does nothing more: no reminder, no
		// compaction, nothing queued. What is queued waits for the next
		// prompt. An active goal is paused so it can be resumed later.
		if budget.stopped(ctx) {
			s.pauseGoalIfGen(activeGoalGen, "paused: reached "+budget.limitReason(ctx))
			return
		}
		if s.isRunAborted(ctx) {
			s.pauseGoalIfGen(activeGoalGen, "paused: run aborted")
			return
		}
		// When a persistent session goal is active, run the reviewer pass
		// before settling (and before answer reminders), injecting a
		// continuation prompt when more work or verification is needed.
		if cont, nextPrompt, contGen := s.maybeContinueGoal(ctx, budget, &activeGoalGen, &goalProgress, &goalLastMsg, &goalStalled); cont {
			if budget.stopped(ctx) {
				s.pauseGoalIfGen(activeGoalGen, "paused: reached "+budget.limitReason(ctx))
				return
			}
			if s.isRunAborted(ctx) {
				s.pauseGoalIfGen(activeGoalGen, "paused: run aborted")
				return
			}
			if !compactedThisCycle {
				// Never waiting because the run's caller does: the run goes
				// on, and waits for the summary at its end.
				var aborted bool
				if compactedThisCycle, aborted = s.makeRoom(ctx, false); aborted {
					s.pauseGoalIfGen(activeGoalGen, "paused: run aborted")
					return
				}
			}
			// Recheck and hand off atomically under goalOpMu: PauseGoal or
			// ClearGoal may have arrived during compaction or right before
			// prompt injection.
			if s.isRunAborted(ctx) || budget.stopped(ctx) {
				continue
			}
			compactedThisCycle = false
			// A goal can keep one run going for hours: a failure counts for
			// its cycle.
			s.runMu.Lock()
			s.resumeSummariesLocked()
			s.runMu.Unlock()
			if newGen, ok := s.promptForGoal(ctx, goalEvBeginContinuation{gen: contGen}, nextPrompt); ok {
				activeGoalGen = newGen
			}
			continue
		}
		if budget.stopped(ctx) {
			s.pauseGoalIfGen(activeGoalGen, "paused: reached "+budget.limitReason(ctx))
			return
		}
		if s.isRunAborted(ctx) {
			s.pauseGoalIfGen(activeGoalGen, "paused: run aborted")
			return
		}
		if reminders < AnswerReminders && s.remindToAnswer(ctx) {
			reminders++
			continue
		}
		// Once the run has no queued work, compact an overgrown transcript
		// before announcing it settled. Refresh the estimate first: the last
		// provider measurement predates the assistant's final response.
		// Usually that only starts a summary, and the run settles.
		// One only prepared is left for when it is needed.
		if waits && s.State().Summarizing {
			if joined, _ := s.joinSummary(ctx); joined {
				continue // a steer or follow-up may have arrived meanwhile
			}
		}
		if !compactedThisCycle && ctx.Err() == nil {
			var aborted bool
			if compactedThisCycle, aborted = s.makeRoom(ctx, waits); aborted {
				return
			}
			if compactedThisCycle {
				continue // as above
			}
		}
		s.afterWork() // reported before the run is said to be over
		if h := s.hooks; h != nil && h.beforeSettle != nil {
			h.beforeSettle()
		}
		// A late abort or run limit may have landed during afterWork or
		// beforeSettle: pause the active goal before settling so the goal
		// never remains active across a cancelled or limited run.
		if budget.stopped(ctx) {
			s.pauseGoalIfGen(activeGoalGen, "paused: reached "+budget.limitReason(ctx))
			return
		}
		if s.isRunAborted(ctx) {
			s.pauseGoalIfGen(activeGoalGen, "paused: run aborted")
			return
		}
		// Settle only if nothing was queued since the look above (and no
		// late abort/limit arrived while a goal is active); checked and
		// settled under runMu, which Submit queues under.
		if s.endRunIfIdle(ctx, false, activeGoalGen != 0) {
			settled = true
			return
		}
	}
}

// endRunIfIdle marks the run over and reports true, unless force is false,
// the run is still live and messages are queued for it, or deferAbortForGoal
// is true and a late abort or run limit arrived (so the caller pauses the
// active goal before settling). It holds runMu across the check and the
// change, so Submit cannot queue in between.
//
// It ends only the run whose context ctx is: once that run has ended, a call
// for it does nothing, even if another run has started since. The run's
// AgentSettledEvent is published in the same step, so anyone who finds the
// session idle (State) and then flushes its events receives the settle; so
// is its AnswerEvent, if it asked for an answer, which says why there is
// none with noAnswer unless a limit says it.
func (s *Session) endRunIfIdle(ctx context.Context, force, deferAbortForGoal bool) bool {
	s.runMu.Lock()
	if s.runCtx != ctx {
		s.runMu.Unlock()
		return true // already ended
	}
	if !force && !s.runAborted && ctx.Err() == nil {
		if steer, follow := s.Harness.Queued(); len(steer)+len(follow) > 0 {
			s.runMu.Unlock()
			return false
		}
	}
	// Disarm the timeout timer before checking cancellation/limits so a
	// deadline cannot expire between the check and settlement: if Stop returns
	// true the timeout can never fire; if Stop returns false it already fired
	// and waiting on runTimerDone guarantees errRunTimedOut is set on ctx.
	if s.runStopTimer != nil {
		stop, done := s.runStopTimer, s.runTimerDone
		s.runStopTimer, s.runTimerDone = nil, nil
		if !stop() && done != nil {
			<-done
		}
	}
	// Check the live context state (with timer disarmed and Abort synchronized
	// via s.runAborted under runMu) and atomically report any run limit.
	abortedOrCancelled := s.runAborted || ctx.Err() != nil
	timedOut := errors.Is(context.Cause(ctx), errRunTimedOut)
	b := s.budget.Load()
	ev, limited, emitLimit := b.tryReport(timedOut, deferAbortForGoal)
	if deferAbortForGoal && (abortedOrCancelled || limited) {
		var cancelToFinish context.CancelFunc
		if s.runAborted && ctx.Err() == nil {
			cancelToFinish = s.runCancel
		}
		s.runMu.Unlock()
		if cancelToFinish != nil {
			cancelToFinish()
		}
		return false
	}
	s.placeSummaryLocked()
	s.resumeSummariesLocked()
	cancel := s.runCancel
	s.running, s.runCancel, s.runCtx, s.runAborted = false, nil, nil, false
	s.budget.Store(nil)
	var limit *RunLimitReachedEvent
	if emitLimit {
		limit = &ev
		s.emit(ev)
	}
	if aev, ok := s.answerEvent(ctx, limit); ok {
		s.emit(aev)
	}
	s.emit(AgentSettledEvent{})
	s.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return true
}

// runHooks are test-only callbacks inside the run lifecycle's windows.
type runHooks struct {
	// beforeSettle runs after a run's last look at its queue, just before it
	// settles.
	beforeSettle func()
	// afterCompactionState runs once a compaction has given back the
	// session, before its end is reported.
	afterCompactionState func()
	// retryDelay replaces the wait before a dead stream is retried.
	retryDelay func(attempt int) time.Duration
	// subagentTimeout replaces a subagent's time limit.
	subagentTimeout time.Duration
}

// Compact replaces the conversation's prefix with a summary the model writes,
// reporting progress as session events. It refuses while a run or another
// compaction is in progress; a prompt submitted while it runs is held and
// sent when it finishes. A summary being written in the background is dropped
// for this one, which may have been given instructions.
func (s *Session) Compact(ctx context.Context, instructions string) (*SummarizeResult, error) {
	s.runMu.Lock()
	if err := s.busyLocked(); err != nil {
		s.runMu.Unlock()
		return nil, err
	}
	// Nothing to fold is a refusal, not a compaction that failed: no start
	// or end is reported for it.
	if _, err := compactBoundary(s.Harness.Messages()); err != nil {
		s.runMu.Unlock()
		return nil, err
	}
	cctx := s.startCompactingLocked(ctx)
	s.dropSummaryLocked()
	s.runMu.Unlock()
	res, _, err := s.finishCompaction(cctx, CompactionManual, instructions, "")
	return res, err
}

// compactDuring compacts inside a run (at turn end, or rescuing a rejected
// request). pending is the prompt waiting on it, handed back if the compaction
// is aborted.
func (s *Session) compactDuring(ctx context.Context, reason CompactionReason, instructions, pending string) (*SummarizeResult, bool, error) {
	s.runMu.Lock()
	cctx := s.startCompactingLocked(ctx)
	s.runMu.Unlock()
	return s.finishCompaction(cctx, reason, instructions, pending)
}

// startCompactingLocked marks the session compacting and returns a context
// Abort can cancel. Callers hold runMu.
func (s *Session) startCompactingLocked(ctx context.Context) context.Context {
	cctx, cancel := context.WithCancel(ctx)
	s.compacting, s.compactCancel = true, cancel
	return cctx
}

// finishCompaction runs the summary and reports it, returning the result and
// whether it was aborted. A prompt held during a
// manual compaction that was not aborted starts its run here, in the same
// step that ends the compaction, so nothing else can take the session first.
func (s *Session) finishCompaction(ctx context.Context, reason CompactionReason, instructions, pending string) (*SummarizeResult, bool, error) {
	s.emit(CompactionStartEvent{Reason: reason})
	res, err := s.Summarize(ctx, instructions, func(phase string) {
		s.emit(CompactionProgressEvent{Reason: reason, Phase: phase})
	})

	s.runMu.Lock()
	// A result means the transcript was replaced, even if an abort arrived
	// while it was being written.
	aborted := res == nil && (errors.Is(err, context.Canceled) || ctx.Err() != nil)
	cancel := s.compactCancel
	s.compacting, s.compactCancel = false, nil
	if res != nil {
		s.resumeSummariesLocked() // whatever stood in the way does not now
	}
	held := s.held
	s.held = ""
	// Only a manual compaction holds prompts: one inside a run leaves
	// s.running set, so Submit queues instead.
	var heldCtx context.Context
	if held != "" && !aborted && reason == CompactionManual {
		// The session's own lifetime, not the compaction's, which is over.
		heldCtx = s.startRunLocked(s.life)
	}
	s.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if h := s.hooks; h != nil && h.afterCompactionState != nil {
		h.afterCompactionState()
	}

	end := CompactionEndEvent{Reason: reason, Result: res}
	switch {
	case aborted:
		end.Aborted = true
		end.HeldPrompt = pending
		if held != "" {
			end.HeldPrompt = held
		}
	case err != nil:
		end.ErrorMessage = err.Error()
	case reason == CompactionOverflow:
		end.WillRetry = true
	}
	s.emit(end)
	if heldCtx != nil {
		go s.run(heldCtx, held, s.baseAnswer, 0)
	}
	return res, aborted, err
}

// isRunAborted reports whether ctx is cancelled or Abort() has already marked
// this run aborted under runMu (even before runCancel() has executed).
func (s *Session) isRunAborted(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	s.runMu.Lock()
	aborted := s.runCtx == ctx && s.runAborted
	s.runMu.Unlock()
	return aborted
}

// Abort stops whatever the session is doing: a compaction, a run, or both. A
// summary being written in the background goes on when there was something
// else to stop, and is cancelled when there was not.
// Messages queued to steer or follow up the run are kept; ClearQueue drops
// them.
func (s *Session) Abort() {
	s.runMu.Lock()
	if s.running {
		s.runAborted = true
	}
	runCancel, compactCancel, execCancel := s.runCancel, s.compactCancel, s.execCancel
	// One prepared and written costs nothing more to keep.
	stoppable := s.summary != nil && (s.summary.due || s.summary.written == nil)
	if !s.running && !s.compacting && execCancel == nil && stoppable {
		due := s.summary.due
		s.dropSummaryLocked()
		if due { // else you never saw it, and did not refuse the next
			s.holdSummariesLocked()
		}
	}
	s.runMu.Unlock()
	if execCancel != nil {
		execCancel()
	}
	if compactCancel != nil {
		compactCancel()
	}
	if runCancel != nil {
		runCancel()
	}
	s.Harness.Cancel()
}

// ClearQueue drops queued steering and follow-up messages.
func (s *Session) ClearQueue() {
	s.Harness.ClearQueues()
	s.emitQueue()
}

// emitQueue reports the queue when it has changed since it was last reported.
func (s *Session) emitQueue() {
	steer, follow := s.Harness.Queued()
	ev := QueueUpdateEvent{Steering: texts(steer), FollowUp: texts(follow)}
	s.runMu.Lock()
	// An empty queue keys as "", the starting value, so a run does not open
	// with a report that nothing is queued.
	key := ""
	if len(ev.Steering)+len(ev.FollowUp) > 0 {
		key = fmt.Sprint(ev.Steering, ev.FollowUp)
	}
	changed := key != s.lastQueue
	s.lastQueue = key
	s.runMu.Unlock()
	if changed {
		s.emit(ev)
	}
}

func texts(ms []agent.Message) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, agent.MessageText(m))
	}
	return out
}
