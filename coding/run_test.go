package coding

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
)

// events collects everything a session reports, for waiting on.
type events struct {
	t  *testing.T
	ch chan any
}

func watch(t *testing.T, s *Session) *events {
	t.Helper()
	e := &events{t: t, ch: make(chan any, 1024)}
	s.Subscribe(func(v any) { e.ch <- v })
	return e
}

// next returns the first event satisfying match, failing after a timeout.
func (e *events) next(what string, match func(any) bool) any {
	e.t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case v := <-e.ch:
			if match(v) {
				return v
			}
		case <-timeout:
			e.t.Fatalf("timed out waiting for %s", what)
			return nil
		}
	}
}

func (e *events) settled() {
	e.t.Helper()
	e.next("agent_settled", func(v any) bool { _, ok := v.(AgentSettledEvent); return ok })
}

func (e *events) compactionEnd() CompactionEndEvent {
	e.t.Helper()
	return e.next("compaction_end", func(v any) bool { _, ok := v.(CompactionEndEvent); return ok }).(CompactionEndEvent)
}

// blockingReply answers text once release is closed, so a test can act while
// the run is in progress.
func blockingReply(release <-chan struct{}, text string) fake.Script {
	return func(ctx context.Context, _ agent.Request, b *ai.Builder) {
		select {
		case <-release:
		case <-ctx.Done():
			return
		}
		b.Text(text)
		b.Done(agent.StopStop)
	}
}

func openRunSession(t *testing.T, p agent.Provider) *Session {
	t.Helper()
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: p, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func userTexts(msgs []agent.Message) []string {
	var out []string
	for _, m := range msgs {
		if u, ok := m.(*agent.UserMessage); ok {
			out = append(out, u.Content.String())
		}
	}
	return out
}

func TestSubmitRunsAndSettles(t *testing.T) {
	s := openRunSession(t, fake.New(fake.Text("hi")))
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "hello", ""); err != nil {
		t.Fatal(err)
	}
	// Nothing was ever queued, so nothing about the queue is reported.
	if q, ok := ev.next("queue_update or agent_settled", func(v any) bool {
		_, q := v.(QueueUpdateEvent)
		_, settled := v.(AgentSettledEvent)
		return q || settled
	}).(QueueUpdateEvent); ok {
		t.Fatalf("a run with an empty queue reported it: %+v", q)
	}
	if st := s.State(); st.Running || st.Compacting {
		t.Fatalf("state after settling: %+v", st)
	}
	if msgs := s.Harness.Messages(); len(msgs) != 2 {
		t.Fatalf("transcript has %d messages", len(msgs))
	}
}

func TestSubmitWhileRunningNeedsABehavior(t *testing.T) {
	release := make(chan struct{})
	p := fake.New(blockingReply(release, "first"), fake.Text("after steer"))
	s := openRunSession(t, p)
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "start", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(context.Background(), "again", ""); !errors.Is(err, ErrStreaming) {
		t.Fatalf("want ErrStreaming, got %v", err)
	}
	if err := s.Submit(context.Background(), "steer this", BehaviorSteer); err != nil {
		t.Fatal(err)
	}
	q := ev.next("queue_update", func(v any) bool { q, ok := v.(QueueUpdateEvent); return ok && len(q.Steering) == 1 }).(QueueUpdateEvent)
	if q.Steering[0] != "steer this" {
		t.Fatalf("queue: %+v", q)
	}
	close(release)
	ev.settled()
	if got := userTexts(s.Harness.Messages()); strings.Join(got, "|") != "start|steer this" {
		t.Fatalf("user turns: %v", got)
	}
	// The queue emptied when the steer was injected, and that was reported.
	if st := s.State(); st.Steering != 0 {
		t.Fatalf("steer still queued: %+v", st)
	}
}

func TestPromptDuringCompactionIsHeldThenSent(t *testing.T) {
	release := make(chan struct{})
	p := fake.New(blockingReply(release, goodSummary), fake.Text("answer to held"))
	s := openRunSession(t, p)
	s.Harness.ReplaceMessages(longConversation(15))
	ev := watch(t, s)

	done := make(chan error, 1)
	go func() { _, err := s.Compact(context.Background(), ""); done <- err }()
	ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok })

	if err := s.Submit(context.Background(), "typed during the summary", ""); err != nil {
		t.Fatal(err)
	}
	if st := s.State(); st.Running || st.HeldPrompt != "typed during the summary" {
		t.Fatalf("prompt not held: %+v", st)
	}
	if err := s.Submit(context.Background(), "second", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second held prompt should be refused, got %v", err)
	}
	if _, err := s.Reopen(""); !errors.Is(err, ErrBusy) {
		t.Fatalf("Reopen during a compaction: %v", err)
	}
	if err := s.SetModel("glm-5.2"); !errors.Is(err, ErrBusy) {
		t.Fatalf("SetModel during a compaction: %v", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ev.settled()
	got := userTexts(s.Harness.Messages())
	if got[len(got)-1] != "typed during the summary" {
		t.Fatalf("held prompt was not sent after the compaction: %v", got)
	}
}

func TestAbortedCompactionHandsTheHeldPromptBack(t *testing.T) {
	release := make(chan struct{})
	p := fake.New(blockingReply(release, goodSummary))
	s := openRunSession(t, p)
	s.Harness.ReplaceMessages(longConversation(15))
	before := len(s.Harness.Messages())
	ev := watch(t, s)

	go func() { _, _ = s.Compact(context.Background(), "") }()
	ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok })
	_ = s.Submit(context.Background(), "keep me", "")
	s.Abort()

	end := ev.compactionEnd()
	if !end.Aborted || end.HeldPrompt != "keep me" {
		t.Fatalf("end event: %+v", end)
	}
	if st := s.State(); st.Running || st.Compacting || st.HeldPrompt != "" {
		t.Fatalf("state after abort: %+v", st)
	}
	if len(s.Harness.Messages()) != before {
		t.Fatal("an aborted compaction changed the transcript")
	}
}

func TestCompactRefusedWhileRunning(t *testing.T) {
	release := make(chan struct{})
	s := openRunSession(t, fake.New(blockingReply(release, "x")))
	ev := watch(t, s)
	_ = s.Submit(context.Background(), "go", "")
	if _, err := s.Compact(context.Background(), ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("Compact during a run: %v", err)
	}
	if _, err := s.Reopen(""); !errors.Is(err, ErrBusy) {
		t.Fatalf("Reopen during a run: %v", err)
	}
	close(release)
	ev.settled()
}

func TestThresholdCompactionAtEndOfSubmittedRun(t *testing.T) {
	fp := &overflowProvider{reply: goodSummary}
	s := newTestSession(t, 1_000, fp)
	seedHistory(t, s, longTranscript(40))
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "next step", ""); err != nil {
		t.Fatal(err)
	}
	start := ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok }).(CompactionStartEvent)
	if start.Reason != CompactionThreshold {
		t.Fatalf("reason = %s", start.Reason)
	}
	ev.settled()
	msgs := s.Harness.Messages()
	if _, ok := msgs[0].(*agent.CompactionSummaryMessage); !ok {
		t.Fatalf("transcript does not start with the summary: %T", msgs[0])
	}
	if got := userTexts(msgs); got[len(got)-1] != "next step" {
		t.Fatalf("prompt not sent after compacting: %v", got)
	}
}

func TestThresholdCompactionWaitsUntilRunSettles(t *testing.T) {
	p := fake.New(fake.Text("ok"), fake.Text(goodSummary))
	s := newTestSession(t, 100_000, p)
	threshold := s.AutoCompactionThreshold()

	// Find a history just below the threshold. The pending user message will
	// push the projected request over it, while the retained tail plus that
	// message will fit comfortably after compaction.
	var history []agent.Message
	for turns := 20; turns < 2_000; turns += 10 {
		candidate := longTranscript(turns)
		current, _ := estimatePromptTokens(s.system, s.currentTools(), candidate, 0)
		if int(current) >= threshold {
			history = longTranscript(turns - 10)
			break
		}
	}
	if len(history) == 0 {
		t.Fatal("could not construct a history near the compaction threshold")
	}
	seedHistory(t, s, history)
	s.estimateContext()
	before := s.ContextStats().EstimatedPrompt
	prompt := strings.Repeat("x", 50_000)
	projectedMessages := append(slices.Clone(history), agent.NewUserText(prompt))
	projected, _ := estimatePromptTokens(s.system, s.currentTools(), projectedMessages, 0)
	if before >= int64(threshold) || projected <= int64(threshold) || projected >= int64(s.ContextWindow()) {
		t.Fatalf("fixture must cross threshold, but fit the window, with pending prompt: before=%d projected=%d threshold=%d window=%d",
			before, projected, threshold, s.ContextWindow())
	}
	if _, _, needed := s.NeedsCompaction(); needed {
		t.Fatal("history alone should not need compaction")
	}

	ev := watch(t, s)
	if err := s.Prompt(context.Background(), prompt); err != nil {
		t.Fatal(err)
	}
	start := ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok }).(CompactionStartEvent)
	if start.Reason != CompactionThreshold {
		t.Fatalf("reason = %s, want threshold", start.Reason)
	}
	if end := ev.compactionEnd(); end.ErrorMessage != "" || end.Result == nil {
		t.Fatalf("end-of-turn compaction failed: %+v", end)
	}
	ev.settled()
	if len(p.Requests) != 2 {
		t.Fatalf("want prompt then summary requests, got %d", len(p.Requests))
	}
	for _, m := range p.Requests[0].Messages {
		if _, ok := m.(*agent.CompactionSummaryMessage); ok {
			t.Fatal("the prompt was sent only after a pre-prompt compaction")
		}
	}
	if got := userTexts(p.Requests[0].Messages); got[len(got)-1] != prompt {
		t.Fatalf("first request did not contain the submitted prompt: %q", got[len(got)-1])
	}
}

func TestThresholdCompactionAfterRunSettles(t *testing.T) {
	largeReply := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		b.Text(strings.Repeat("answer ", 50_000))
		b.Done(agent.StopStop)
	}
	p := fake.New(largeReply, fake.Text(goodSummary))
	s := newTestSession(t, 100_000, p)
	seedHistory(t, s, longTranscript(20))
	ev := watch(t, s)

	if err := s.Prompt(context.Background(), "continue"); err != nil {
		t.Fatal(err)
	}
	start := ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok }).(CompactionStartEvent)
	if start.Reason != CompactionThreshold {
		t.Fatalf("reason = %s, want threshold", start.Reason)
	}
	if end := ev.compactionEnd(); end.ErrorMessage != "" || end.Result == nil {
		t.Fatalf("post-run compaction failed: %+v", end)
	}
	ev.settled()
	if len(p.Requests) != 2 {
		t.Fatalf("want prompt then summary requests, got %d", len(p.Requests))
	}
}

func TestAutoCompactionCanBeTurnedOff(t *testing.T) {
	fp := &overflowProvider{reply: "ok"}
	s := newTestSession(t, 1_000, fp)
	seedHistory(t, s, longTranscript(40))
	s.SetAutoCompaction(false)
	if err := s.Prompt(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Harness.Messages()[0].(*agent.CompactionSummaryMessage); ok {
		t.Fatal("compacted although auto-compaction was off")
	}
}

func TestFailedSetModelChangesNothing(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	s := openRunSession(t, fake.New())
	provider, model := s.Provider().Name, s.Model()
	if err := s.SetModel("openai/gpt-5.1"); err == nil {
		t.Fatal("expected a missing-key error")
	}
	if s.Provider().Name != provider || s.Model() != model {
		t.Fatalf("failed SetModel changed the selection to %s/%s", s.Provider().Name, s.Model())
	}
}

// Refusing to compact a short conversation is not a compaction: no start or
// end event, so a frontend shows no progress line for it.
func TestCompactWithNothingToFoldReportsNoEvents(t *testing.T) {
	s := openRunSession(t, fake.New())
	ev := watch(t, s)
	if _, err := s.Compact(context.Background(), ""); !errors.Is(err, ErrNothingToSummarize) {
		t.Fatalf("err = %v", err)
	}
	s.emit(AgentSettledEvent{}) // a marker: everything before it has been delivered
	if v := ev.next("anything", func(any) bool { return true }); v != (AgentSettledEvent{}) {
		t.Fatalf("a refused compaction reported %T", v)
	}
}

// A follow-up queued after the run's last look at its queue, as it was about
// to settle, is still sent: the run does not settle over it.
func TestFollowUpQueuedAsTheRunSettlesIsSent(t *testing.T) {
	s := openRunSession(t, fake.New(fake.Text("first"), fake.Text("answer to late")))
	var once sync.Once
	submitErr := make(chan error, 1)
	s.hooks = &runHooks{beforeSettle: func() {
		once.Do(func() { submitErr <- s.Submit(context.Background(), "late", BehaviorFollowUp) })
	}}
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "start", ""); err != nil {
		t.Fatal(err)
	}
	ev.settled()
	if err := <-submitErr; err != nil {
		t.Fatalf("follow-up refused: %v", err)
	}
	if got := userTexts(s.Harness.Messages()); strings.Join(got, "|") != "start|late" {
		t.Fatalf("user turns: %v", got)
	}
	if st := s.State(); st.Running || st.FollowUp != 0 {
		t.Fatalf("state after settling: %+v", st)
	}
}

// The prompt held through a manual compaction owns the session the moment the
// compaction gives it back: a prompt sent in that instant is refused, not
// allowed to start a run that would turn the held one away.
func TestHeldPromptTakesTheSessionWhenCompactionEnds(t *testing.T) {
	release := make(chan struct{})
	p := fake.New(blockingReply(release, goodSummary), fake.Text("answer to held"))
	s := openRunSession(t, p)
	s.Harness.ReplaceMessages(longConversation(15))
	intruder := make(chan error, 1)
	s.hooks = &runHooks{afterCompactionState: func() {
		intruder <- s.Submit(context.Background(), "intruder", "")
	}}
	ev := watch(t, s)

	done := make(chan error, 1)
	go func() { _, err := s.Compact(context.Background(), ""); done <- err }()
	ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok })
	if err := s.Submit(context.Background(), "held", ""); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-intruder; !errors.Is(err, ErrStreaming) {
		t.Fatalf("a prompt sent as the compaction ended: want ErrStreaming, got %v", err)
	}
	ev.settled()
	got := userTexts(s.Harness.Messages())
	if got[len(got)-1] != "held" || slices.Contains(got, "intruder") {
		t.Fatalf("user turns: %v", got)
	}
}

// A frontend that sees the session idle and then flushes its events must
// receive the run's settle: shutdown in RPC does exactly that. The settle
// is queued in the step that ends the run, so there is no moment between.
func TestIdleSessionHasQueuedItsSettle(t *testing.T) {
	for i := 0; i < 50; i++ {
		s := openRunSession(t, fake.New(fake.Text("done")))
		var mu sync.Mutex
		settled := false
		s.Subscribe(func(e any) {
			if _, ok := e.(AgentSettledEvent); ok {
				mu.Lock()
				settled = true
				mu.Unlock()
			}
		})
		if err := s.Submit(context.Background(), "go", ""); err != nil {
			t.Fatal(err)
		}
		for s.State().Running {
			runtime.Gosched()
		}
		s.Flush()
		mu.Lock()
		ok := settled
		mu.Unlock()
		if !ok {
			t.Fatalf("iteration %d: idle, flushed, and no agent_settled", i)
		}
	}
}
