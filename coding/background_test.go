package coding

import (
	"context"
	"errors"
	"iter"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
)

// splitProvider answers the conversation from one list of scripts and
// summaries from another, so a test does not depend on which is asked first.
type splitProvider struct{ main, summary *fake.Provider }

func (p splitProvider) Stream(ctx context.Context, req agent.Request) iter.Seq[agent.AssistantEvent] {
	if req.System == summarizationSystem {
		return p.summary.Stream(ctx, req)
	}
	return p.main.Stream(ctx, req)
}

// backgroundSession is a session whose conversation is past the compaction
// threshold with room left in the window.
func backgroundSession(t *testing.T, limits RunLimits, main, summary []fake.Script) (*Session, splitProvider) {
	t.Helper()
	p := splitProvider{fake.New(main...), fake.New(summary...)}
	s, err := Open(Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: testSettings(1_000_000), Model: "test/m", Provider: p, Limits: limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	seedHistory(t, s, longTranscript(100))
	s.estimateContext()
	window := int(s.ContextStats().EstimatedPrompt) + 8_000
	s.mu.Lock()
	s.provider.ContextWindow = window
	s.mu.Unlock()
	if _, _, needed := s.NeedsCompaction(); !needed {
		t.Fatal("the fixture must be past the threshold")
	}
	return s, p
}

// gate is a summary written once release is closed; started is closed when
// it is asked for.
func gate(text string) (script fake.Script, started, release chan struct{}) {
	started, release = make(chan struct{}), make(chan struct{})
	return func(ctx context.Context, req agent.Request, b *ai.Builder) {
		close(started)
		blockingReply(release, text)(ctx, req, b)
	}, started, release
}

func await(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func submit(t *testing.T, s *Session, text string) {
	t.Helper()
	if err := s.Submit(context.Background(), text, ""); err != nil {
		t.Fatal(err)
	}
}

func startsWithSummary(msgs []agent.Message) bool {
	_, ok := msgs[0].(*agent.CompactionSummaryMessage)
	return ok
}

func callGlob(id string) fake.Script { return fake.ToolCalls("", globCall(id)) }

// checkResumes opens the session file afresh and compares the transcript.
func checkResumes(t *testing.T, s *Session) {
	t.Helper()
	resumed, err := Open(Options{Cwd: s.cwd, Home: s.home, Settings: testSettings(1_000_000), Model: "test/m", Provider: fake.New(), Resume: s.Path()})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	want, got := s.Harness.Messages(), resumed.Harness.Messages()
	if len(want) != len(got) {
		t.Fatalf("resumed with %d messages, want %d", len(got), len(want))
	}
	for i := range want {
		if agent.MessageText(want[i]) != agent.MessageText(got[i]) {
			t.Fatalf("message %d resumed as %q, want %q", i, agent.MessageText(got[i]), agent.MessageText(want[i]))
		}
	}
}

func TestBackgroundSummaryLetsThePromptThrough(t *testing.T) {
	summary, started, release := gate(goodSummary)
	s, p := backgroundSession(t, RunLimits{}, []fake.Script{fake.Text("one"), fake.Text("two")}, []fake.Script{summary})
	ev := watch(t, s)
	submit(t, s, "first")
	ev.settled()
	await(t, "the summary to start", started)
	if st := s.State(); st.Running || st.Compacting || !st.Summarizing {
		t.Fatalf("state while a summary is written: %+v", st)
	}
	submit(t, s, "second")
	ev.settled()
	if startsWithSummary(p.main.Requests[1].Messages) {
		t.Fatal("the second prompt waited for the summary")
	}
	close(release)
	end := ev.compactionEnd()
	if end.Result == nil || !end.Background || end.Reason != CompactionThreshold {
		t.Fatalf("end: %+v", end)
	}
	msgs := s.Harness.Messages()
	if !startsWithSummary(msgs) || end.Result.Kept != len(msgs)-1 {
		t.Fatalf("kept %d, transcript has %d messages starting with %T", end.Result.Kept, len(msgs), msgs[0])
	}
	texts := userTexts(msgs)
	if n := len(texts); texts[n-2] != "first" || texts[n-1] != "second" {
		t.Fatalf("messages added while the summary was written were lost: %q", texts)
	}
	if s.State().Summarizing {
		t.Fatal("still summarizing after the end")
	}
	checkResumes(t, s)
}

func TestBackgroundSummaryIsPlacedBetweenTurns(t *testing.T) {
	summary, _, release := gate(goodSummary)
	var s *Session
	main := []fake.Script{
		callGlob("c1"),
		func(ctx context.Context, req agent.Request, b *ai.Builder) {
			// Written during this call, it must not touch the transcript yet.
			close(release)
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				s.runMu.Lock()
				written := s.summary != nil && s.summary.written != nil
				s.runMu.Unlock()
				if written || time.Now().After(deadline) {
					break
				}
			}
			if startsWithSummary(s.Harness.Messages()) {
				t.Error("the transcript was replaced under a model call")
			}
			callGlob("c2")(ctx, req, b)
		},
		fake.Text("done"),
	}
	s, p := backgroundSession(t, RunLimits{}, main, []fake.Script{summary})
	ev := watch(t, s)
	submit(t, s, "work")
	if end := ev.compactionEnd(); end.Result == nil {
		t.Fatalf("end: %+v", end)
	}
	ev.settled()
	if len(p.main.Requests) != 3 {
		t.Fatalf("%d requests", len(p.main.Requests))
	}
	if startsWithSummary(p.main.Requests[1].Messages) || !startsWithSummary(p.main.Requests[2].Messages) {
		t.Fatal("the summary should be in the third request and not before")
	}
	last := p.main.Requests[2].Messages
	if r, ok := last[len(last)-1].(*agent.ToolResultMessage); !ok || r.ToolCallID != "c2" || r.Text() == agent.InterruptedToolResult {
		t.Fatalf("the third request does not end with the second call's result: %+v", last[len(last)-1])
	}
	if len(p.summary.Requests) != 1 {
		t.Fatalf("%d summaries, want 1", len(p.summary.Requests))
	}
	checkResumes(t, s)
}

func TestBackgroundSummaryIsPlacedAsTheRunSettles(t *testing.T) {
	var s *Session
	main := []fake.Script{callGlob("c1"), func(_ context.Context, _ agent.Request, b *ai.Builder) {
		s.runMu.Lock()
		bg := s.summary
		s.runMu.Unlock()
		<-bg.done
		b.Text("done")
		b.Done(agent.StopStop)
	}}
	s, _ = backgroundSession(t, RunLimits{}, main, []fake.Script{fake.Text(goodSummary)})
	ev := watch(t, s)
	submit(t, s, "work")
	ended := false
	ev.next("agent_settled", func(v any) bool {
		if e, ok := v.(CompactionEndEvent); ok {
			ended = e.Result != nil
		}
		_, ok := v.(AgentSettledEvent)
		return ok
	})
	if !ended || !startsWithSummary(s.Harness.Messages()) {
		t.Fatal("a finished summary should be in place when the run settles")
	}
}

// A summary finished after the run's last look at its queue has no later turn
// to be placed at, and no idle session to be placed in yet.
func TestSummaryWrittenJustBeforeSettlingIsPlaced(t *testing.T) {
	summary, _, release := gate(goodSummary)
	s, _ := backgroundSession(t, RunLimits{}, []fake.Script{fake.Text("one")}, []fake.Script{summary})
	s.hooks = &runHooks{beforeSettle: func() {
		s.runMu.Lock()
		bg := s.summary
		s.runMu.Unlock()
		close(release)
		<-bg.done
	}}
	ev := watch(t, s)
	submit(t, s, "work")
	ev.settled()
	if s.State().Summarizing || !startsWithSummary(s.Harness.Messages()) {
		t.Fatal("the summary was left waiting for the next run")
	}
}

func TestAbortAndTheBackgroundSummary(t *testing.T) {
	summary, started, release := gate(goodSummary)
	defer close(release)
	endless, running, _ := gate("never")
	main := []fake.Script{fake.Text("one"), endless, callGlob("c1"), fake.Text("two")}
	s, p := backgroundSession(t, RunLimits{}, main, []fake.Script{summary, fake.Text(goodSummary)})
	ev := watch(t, s)
	submit(t, s, "first")
	ev.settled()
	await(t, "the summary to start", started)

	// With a run to stop, the summary goes on.
	submit(t, s, "second")
	await(t, "the second run's call", running)
	s.Abort()
	ev.settled()
	if !s.State().Summarizing {
		t.Fatal("aborting a run dropped the summary")
	}
	// With nothing else to stop, it is what is stopped.
	s.Abort()
	if end := ev.compactionEnd(); !end.Aborted || !end.Background {
		t.Fatalf("end: %+v", end)
	}
	if startsWithSummary(s.Harness.Messages()) {
		t.Fatal("a cancelled summary was put in place")
	}
	// The next run does not start another between its turns, only at its end.
	settledFirst := false
	submit(t, s, "third")
	ev.next("compaction_start", func(v any) bool {
		if te, ok := v.(*agent.TurnEndEvent); ok && len(te.ToolResults) == 0 {
			settledFirst = true
		}
		_, ok := v.(CompactionStartEvent)
		return ok
	})
	if !settledFirst {
		t.Fatal("a cancelled summary was started again in the middle of the next run")
	}
	if end := ev.compactionEnd(); end.Result == nil {
		t.Fatalf("end: %+v", end)
	}
	if len(p.summary.Requests) != 2 {
		t.Fatalf("%d summaries, want 2", len(p.summary.Requests))
	}
}

func TestFailedBackgroundSummaryIsNotRepeatedEveryTurn(t *testing.T) {
	var s *Session
	// Each turn waits for whatever summary is under way to end.
	turn := func(next fake.Script) fake.Script {
		return func(ctx context.Context, req agent.Request, b *ai.Builder) {
			s.runMu.Lock()
			bg := s.summary
			s.runMu.Unlock()
			if bg != nil {
				<-bg.done
			}
			next(ctx, req, b)
		}
	}
	main := []fake.Script{turn(callGlob("c1")), turn(callGlob("c2")), turn(callGlob("c3")), turn(fake.Text("done"))}
	s, _ = backgroundSession(t, RunLimits{}, main, []fake.Script{fake.Text(""), fake.Text("")})
	ev := watch(t, s)
	submit(t, s, "work")
	if end := ev.compactionEnd(); end.ErrorMessage == "" {
		t.Fatalf("end: %+v", end)
	}
	ev.next("agent_settled", func(v any) bool {
		if _, again := v.(CompactionStartEvent); again {
			t.Fatal("a second summary was started in the run where one failed")
		}
		_, ok := v.(AgentSettledEvent)
		return ok
	})
}

func TestCompactReplacesTheBackgroundSummary(t *testing.T) {
	summary, started, release := gate("## Goal\nThe background one.")
	defer close(release)
	s, p := backgroundSession(t, RunLimits{}, []fake.Script{fake.Text("one")}, []fake.Script{summary, fake.Text(goodSummary)})
	ev := watch(t, s)
	submit(t, s, "first")
	ev.settled()
	await(t, "the summary to start", started)
	res, err := s.Compact(context.Background(), "mind the scanner")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Summary, "trailing commas") || len(p.summary.Requests) != 2 {
		t.Fatalf("not the summary asked for: %q", res.Summary)
	}
	if end := ev.compactionEnd(); !end.Aborted || !end.Background {
		t.Fatalf("the background summary should end first: %+v", end)
	}
	if end := ev.compactionEnd(); end.Reason != CompactionManual || end.Result == nil {
		t.Fatalf("end: %+v", end)
	}
}

// A caller that waits for the run, or limits what it may cost, gets a run
// that ends with its summary in place, even one started between turns.
func TestRunsThatWaitForTheirSummary(t *testing.T) {
	for name, tc := range map[string]struct {
		limits RunLimits
		send   func(*Session) error
	}{
		"prompt": {RunLimits{}, func(s *Session) error { return s.Prompt(context.Background(), "work") }},
		"limits": {RunLimits{MaxTurns: 50}, func(s *Session) error { return s.Submit(context.Background(), "work", "") }},
	} {
		t.Run(name, func(t *testing.T) {
			slow := func(ctx context.Context, req agent.Request, b *ai.Builder) {
				time.Sleep(50 * time.Millisecond) // past the run's last reply
				fake.Text(goodSummary)(ctx, req, b)
			}
			s, p := backgroundSession(t, tc.limits, []fake.Script{callGlob("c1"), fake.Text("done")}, []fake.Script{slow})
			ev := watch(t, s)
			if err := tc.send(s); err != nil {
				t.Fatal(err)
			}
			ev.settled()
			if s.State().Summarizing || !startsWithSummary(s.Harness.Messages()) || len(p.summary.Requests) != 1 {
				t.Fatalf("settled with %d summaries asked for, state %+v", len(p.summary.Requests), s.State())
			}
		})
	}
}

func TestLimitedRunStoppedEarlyDropsItsSummary(t *testing.T) {
	summary, started, release := gate(goodSummary)
	defer close(release)
	var s *Session
	main := []fake.Script{callGlob("c1"), func(ctx context.Context, _ agent.Request, _ *ai.Builder) {
		<-started
		s.Abort()
		<-ctx.Done()
	}}
	s, _ = backgroundSession(t, RunLimits{MaxTurns: 50}, main, []fake.Script{summary})
	ev := watch(t, s)
	submit(t, s, "work")
	if end := ev.compactionEnd(); !end.Aborted {
		t.Fatalf("end: %+v", end)
	}
	ev.settled()
	if s.State().Summarizing {
		t.Fatal("the summary outlived a run with limits")
	}
}

func TestOverflowWaitsForTheBackgroundSummary(t *testing.T) {
	summary, started, release := gate(goodSummary)
	reject := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		<-started
		time.AfterFunc(30*time.Millisecond, func() { close(release) })
		b.Error(agent.StopError, contextLimitError)
	}
	s, p := backgroundSession(t, RunLimits{}, []fake.Script{callGlob("c1"), reject, fake.Text("done")}, []fake.Script{summary})
	ev := watch(t, s)
	submit(t, s, "work")
	ev.settled()
	if len(p.summary.Requests) != 1 {
		t.Fatalf("%d summaries, want the one already being written", len(p.summary.Requests))
	}
	if n := len(p.main.Requests); n != 3 || !startsWithSummary(p.main.Requests[2].Messages) {
		t.Fatalf("%d requests; the last should carry the summary", n)
	}
	checkResumes(t, s)
}

func TestSettingsMayChangeDuringABackgroundSummary(t *testing.T) {
	summary, started, release := gate(goodSummary)
	s, _ := backgroundSession(t, RunLimits{}, []fake.Script{fake.Text("one")}, []fake.Script{summary})
	ev := watch(t, s)
	submit(t, s, "first")
	ev.settled()
	await(t, "the summary to start", started)
	if err := s.claimChange(); err != nil {
		t.Fatal(err)
	}
	s.runMu.Lock()
	bg := s.summary
	s.runMu.Unlock()
	close(release)
	await(t, "the summary to be written", bg.done)
	if startsWithSummary(s.Harness.Messages()) {
		t.Fatal("placed in the middle of a setting change")
	}
	s.releaseChange()
	if !startsWithSummary(s.Harness.Messages()) {
		t.Fatal("not placed once the change was over")
	}
}

func TestClosingDropsTheBackgroundSummary(t *testing.T) {
	summary, started, release := gate(goodSummary)
	defer close(release)
	s, _ := backgroundSession(t, RunLimits{}, []fake.Script{fake.Text("one")}, []fake.Script{summary})
	ev := watch(t, s)
	submit(t, s, "first")
	ev.settled()
	await(t, "the summary to start", started)
	s.Close()
	if end := ev.compactionEnd(); !end.Aborted {
		t.Fatalf("end: %+v", end)
	}
	raw, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"compaction"`) {
		t.Fatal("a dropped summary reached the session file")
	}
}

func TestSummaryOfAnotherConversationIsRefused(t *testing.T) {
	s, _ := backgroundSession(t, RunLimits{}, nil, nil)
	plan, err := planCompaction(s.Harness.Messages())
	if err != nil {
		t.Fatal(err)
	}
	other := longTranscript(100)
	s.Harness.ReplaceMessages(other)
	if _, err := s.applySummary(plan, &writtenSummary{text: goodSummary}); !errors.Is(err, errTranscriptChanged) {
		t.Fatalf("err = %v", err)
	}
	if len(s.Harness.Messages()) != len(other) {
		t.Fatal("the transcript was changed")
	}
}

// A goal's progress is counted from the last review, wherever that is after a
// summary has shortened the conversation.
func TestGoalProgressSurvivesAFold(t *testing.T) {
	s := openRunSession(t, fake.New())
	result := func(id string) agent.Message {
		return &agent.ToolResultMessage{ToolCallID: id, ToolName: "glob", Content: []agent.Content{&agent.TextContent{Text: id}}}
	}
	msgs := append(longTranscript(20), result("old"))
	s.Harness.ReplaceMessages(msgs)
	_, last := s.goalProgressSnapshot(nil)
	msgs = append(msgs, result("new"))
	s.Harness.ReplaceMessages(msgs)
	before, _ := s.goalProgressSnapshot(last)
	s.Harness.ReplaceMessages(append([]agent.Message{&agent.CompactionSummaryMessage{Summary: "x"}}, msgs[30:]...))
	after, _ := s.goalProgressSnapshot(last)
	if before.toolResults != 1 || after != before {
		t.Fatalf("before %+v, after %+v", before, after)
	}
}

// summaryDone waits until the background summary's goroutine is done.
func summaryDone(t *testing.T, s *Session) {
	t.Helper()
	s.runMu.Lock()
	bg := s.summary
	s.runMu.Unlock()
	if bg != nil {
		await(t, "the summary to be written", bg.done)
	}
}

// A run that waits does not try a second summary when the one it waited for
// failed, whether before the run's end or while it waited there.
func TestWaitingRunTriesOneSummary(t *testing.T) {
	for name, delay := range map[string]time.Duration{"failed before": 0, "failed while waiting": 50 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			var s *Session
			empty := func(_ context.Context, _ agent.Request, b *ai.Builder) {
				time.Sleep(delay)
				b.Done(agent.StopStop)
			}
			last := func(ctx context.Context, req agent.Request, b *ai.Builder) {
				if delay == 0 {
					summaryDone(t, s)
				}
				fake.Text("done")(ctx, req, b)
			}
			var p splitProvider
			s, p = backgroundSession(t, RunLimits{}, []fake.Script{callGlob("c1"), last}, []fake.Script{empty, fake.Text(goodSummary)})
			if err := s.Prompt(context.Background(), "work"); err != nil {
				t.Fatal(err)
			}
			if n := len(p.summary.Requests); n != 1 {
				t.Fatalf("%d summaries tried, want 1", n)
			}
		})
	}
}

// Turning automatic compaction off while a rejected request waits for a
// summary means no summary at all.
func TestTurningCompactionOffWhileARequestWaitsForIt(t *testing.T) {
	summary, started, release := gate(goodSummary)
	defer close(release)
	var s *Session
	reject := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		<-started
		time.AfterFunc(30*time.Millisecond, func() { s.SetAutoCompaction(false) })
		b.Error(agent.StopError, contextLimitError)
	}
	var p splitProvider
	s, p = backgroundSession(t, RunLimits{}, []fake.Script{callGlob("c1"), reject}, []fake.Script{summary, fake.Text(goodSummary)})
	if err := s.Prompt(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	if n := len(p.summary.Requests); n != 1 || startsWithSummary(s.Harness.Messages()) {
		t.Fatalf("%d summaries asked for after compaction was turned off", n)
	}
}

// With the window full, a run waits for the summary under way, and no longer
// once the conversation fits again, though it is still past the threshold.
func TestFullWindowWaitsOnlyUntilTheConversationFits(t *testing.T) {
	next, _, release := gate(goodSummary)
	defer close(release)
	s, _ := backgroundSession(t, RunLimits{}, nil, []fake.Script{fake.Text(goodSummary), next})
	plan, err := planCompaction(s.Harness.Messages())
	if err != nil {
		t.Fatal(err)
	}
	// What is said after the summary was started fills the window by itself,
	// nearly.
	seed := s.Harness.Messages()
	more := longTranscript(80)
	seedHistory(t, s, more)
	s.Harness.ReplaceMessages(append(seed, more...))
	s.estimateContext()
	window := int(s.ContextStats().EstimatedPrompt) - 2_000
	s.mu.Lock()
	s.provider.ContextWindow = window
	s.mu.Unlock()
	if err := s.SetAutoCompactReserve(window / 2); err != nil {
		t.Fatal(err)
	}
	ev := watch(t, s)
	// The session is not running, so a finished summary would be placed at
	// once; the claim leaves it to makeRoom, as a run does.
	if err := s.claimChange(); err != nil {
		t.Fatal(err)
	}
	defer s.releaseChange()
	s.startSummary(plan, "", true)
	compacted, aborted := s.makeRoom(context.Background(), false)
	if !compacted || aborted {
		t.Fatalf("compacted %v, aborted %v", compacted, aborted)
	}
	if est, threshold, _ := s.NeedsCompaction(); est <= threshold || est >= window {
		t.Fatalf("the fixture is off: %d tokens left, threshold %d, window %d", est, threshold, window)
	}
	// What is still over the threshold is for the background.
	ev.compactionEnd()
	start := ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok }).(CompactionStartEvent)
	if !start.Background || !s.State().Summarizing {
		t.Fatal("waited for a second summary although the conversation fits")
	}
}

// Only a failure or the user's cancelling puts the next summary off.
func TestWhatHoldsTheNextSummaryBack(t *testing.T) {
	for name, tc := range map[string]struct {
		do   func(*Session)
		held bool
	}{
		"abort": {func(s *Session) { s.Abort() }, true},
		"compact": {func(s *Session) {
			if _, err := s.Compact(context.Background(), ""); err != nil {
				panic(err)
			}
		}, false},
		"abort, then compact": {func(s *Session) {
			s.Abort()
			if _, err := s.Compact(context.Background(), ""); err != nil {
				panic(err)
			}
		}, false},
		"off and on": {func(s *Session) { s.SetAutoCompaction(false); s.SetAutoCompaction(true) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			summary, started, release := gate(goodSummary)
			defer close(release)
			s, _ := backgroundSession(t, RunLimits{}, []fake.Script{fake.Text("one")}, []fake.Script{summary, fake.Text(goodSummary)})
			ev := watch(t, s)
			submit(t, s, "first")
			ev.settled()
			await(t, "the summary to start", started)
			tc.do(s)
			s.runMu.Lock()
			held := s.summaryHeldTurns
			s.runMu.Unlock()
			if held != tc.held {
				t.Fatalf("held = %v, want %v", held, tc.held)
			}
		})
	}
}

// A dropped summary is reported ended before whatever replaces it starts,
// even if its call is slow to stop or the replacement is cancelled at once.
func TestDroppedSummaryEndsBeforeTheNextStarts(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	stubborn := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		close(started)
		<-release
		b.Text(goodSummary)
		b.Done(agent.StopStop)
	}
	s, _ := backgroundSession(t, RunLimits{}, []fake.Script{fake.Text("one")}, []fake.Script{stubborn})
	defer close(release)
	ev := watch(t, s)
	submit(t, s, "first")
	ev.settled()
	await(t, "the summary to start", started)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Compact(ctx, ""); err == nil {
		t.Fatal("compacted with a cancelled context")
	}
	if end := ev.compactionEnd(); !end.Background || !end.Aborted {
		t.Fatalf("first end: %+v", end)
	}
	if end := ev.compactionEnd(); end.Background || !end.Aborted {
		t.Fatalf("second end: %+v", end)
	}
}
