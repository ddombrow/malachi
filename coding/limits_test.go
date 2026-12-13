package coding

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
)

func openLimitedSession(t *testing.T, p agent.Provider, l RunLimits, reportsCost bool) *Session {
	t.Helper()
	settings := &Settings{Providers: map[string]ProviderConfig{
		"test": {Name: "test", DefaultModel: "m", ReportsCost: &reportsCost},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Model: "test/m", Provider: p, NoSession: true, Limits: l})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func globCall(id string) fake.Call {
	return fake.Call{ID: id, Name: "glob", Args: map[string]any{"pattern": "*"}}
}

// costing has a script's reply report cost, as a gateway's does.
func costing(cost float64, script fake.Script) fake.Script {
	return func(ctx context.Context, req agent.Request, b *ai.Builder) {
		u := &b.Message().Usage
		u.Cost.Total, u.TotalTokens = cost, 100
		script(ctx, req, b)
	}
}

// limitThenSettle runs prompt and returns the limit event, checking it
// comes before the settle.
func limitThenSettle(t *testing.T, s *Session, prompt string) RunLimitReachedEvent {
	t.Helper()
	var order []string
	var got RunLimitReachedEvent
	s.Subscribe(func(e any) {
		switch v := e.(type) {
		case RunLimitReachedEvent:
			order, got = append(order, "limit"), v
		case AgentSettledEvent:
			order = append(order, "settled")
		}
	})
	if err := s.Prompt(context.Background(), prompt); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	if strings.Join(order, ",") != "limit,settled" {
		t.Fatalf("events %v, want the limit then the settle", order)
	}
	return got
}

func lastAssistant(s *Session) *agent.AssistantMessage {
	msgs := s.Harness.Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if a, ok := msgs[i].(*agent.AssistantMessage); ok {
			return a
		}
	}
	return nil
}

func TestTurnLimitAnswersOnTheLastTurn(t *testing.T) {
	p := fake.New(fake.ToolCalls("", globCall("c1")), fake.Text("what I found"))
	s := openLimitedSession(t, p, RunLimits{MaxTurns: 2}, false)
	ev := limitThenSettle(t, s, "look around")
	if p.Requests[1].ToolChoice != agent.ToolChoiceNone {
		t.Fatalf("last turn sent with tool choice %q", p.Requests[1].ToolChoice)
	}
	if ev.Limit != LimitTurns || ev.Spent.Turns != 2 || ev.Spent.ToolCalls != 1 {
		t.Fatalf("event %+v", ev)
	}
	if a := lastAssistant(s); a.Text() != "what I found" {
		t.Fatalf("last reply %+v", a)
	}
}

func TestTurnLimitCoversFollowUps(t *testing.T) {
	release := make(chan struct{})
	p := fake.New(blockingReply(release, "one"), fake.Text("two"))
	s := openLimitedSession(t, p, RunLimits{MaxTurns: 2}, false)
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "first", ""); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"second", "third"} {
		if err := s.Submit(context.Background(), text, BehaviorFollowUp); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	got := ev.next("run limit", func(v any) bool { _, ok := v.(RunLimitReachedEvent); return ok }).(RunLimitReachedEvent)
	ev.settled()
	if got.Limit != LimitTurns || got.Spent.Turns != 2 {
		t.Fatalf("event %+v", got)
	}
	if p.Calls() != 2 {
		t.Fatalf("provider called %d times; the follow-ups share the run's two turns", p.Calls())
	}
	// The last turn's note says why it is the last. The third went into the
	// transcript as the loop took it, and stays there unanswered for the
	// next prompt to pick up.
	texts := userTexts(s.Harness.Messages())
	if len(texts) != 4 || strings.Join([]string{texts[0], texts[1], texts[3]}, ",") != "first,second,third" ||
		!strings.HasPrefix(texts[2], "This run has reached the turn limit (2)") {
		t.Fatalf("user messages %q", texts)
	}
}

func TestToolCallLimitRefusesThenAnswers(t *testing.T) {
	p := fake.New(fake.ToolCalls("", globCall("c1"), globCall("c2")), fake.Text("done"))
	s := openLimitedSession(t, p, RunLimits{MaxToolCalls: 1}, false)
	ev := limitThenSettle(t, s, "look around")
	var refused string
	for _, m := range s.Harness.Messages() {
		if r, ok := m.(*agent.ToolResultMessage); ok && r.ToolCallID == "c2" {
			refused = r.Text()
		}
	}
	if !strings.Contains(refused, "tool call limit (1)") {
		t.Fatalf("second call's result %q", refused)
	}
	if p.Requests[1].ToolChoice != agent.ToolChoiceNone {
		t.Fatalf("answer turn sent with tool choice %q", p.Requests[1].ToolChoice)
	}
	if ev.Limit != LimitToolCalls || ev.Spent.ToolCalls != 1 || ev.Spent.Turns != 2 {
		t.Fatalf("event %+v", ev)
	}
}

func TestCostLimitStopsBeforeTheNextCall(t *testing.T) {
	p := fake.New(
		costing(0.6, fake.ToolCalls("", globCall("c1"))),
		costing(0.6, fake.ToolCalls("", globCall("c2"))),
		costing(0.6, fake.Text("never")),
	)
	s := openLimitedSession(t, p, RunLimits{MaxCostUSD: 1}, true)
	ev := limitThenSettle(t, s, "spend")
	if p.Calls() != 2 {
		t.Fatalf("provider called %d times past the cost limit", p.Calls())
	}
	if ev.Limit != LimitCost || ev.Spent.CostUSD < 1.19 || ev.Spent.Unpriced != 0 {
		t.Fatalf("event %+v", ev)
	}
	if a := lastAssistant(s); agent.Classify(a) != agent.ErrorRunLimit {
		t.Fatalf("last message %+v", a)
	}
	if !strings.Contains(ev.Notice(), "the cost limit ($1.00); used 2 turns, 2 tool calls, $1.20") {
		t.Fatalf("notice %q", ev.Notice())
	}
}

func TestCostLimitNeedsReportedCost(t *testing.T) {
	p := fake.New(fake.Text("hi"))
	s := openLimitedSession(t, p, RunLimits{MaxCostUSD: 1}, false)
	if err := s.Prompt(context.Background(), "hi"); !errors.Is(err, ErrCostNotReported) {
		t.Fatalf("Prompt: %v", err)
	}
	if err := s.Submit(context.Background(), "hi", ""); !errors.Is(err, ErrCostNotReported) {
		t.Fatalf("Submit: %v", err)
	}
	if p.Calls() != 0 {
		t.Fatal("the provider was called")
	}
}

func TestUnpricedRepliesAreCounted(t *testing.T) {
	b := newRunBudget(RunLimits{})
	b.addUsage(agent.Usage{TotalTokens: 10})
	b.addUsage(agent.Usage{TotalTokens: 10, Cost: agent.UsageCost{Total: 0.5}})
	if b.spent.Unpriced != 1 || b.spent.CostUSD != 0.5 {
		t.Fatalf("spent %+v", b.spent)
	}
	if got := b.spent.String(); !strings.Contains(got, "$0.50 (and 1 reply with no reported cost)") {
		t.Fatalf("spend %q", got)
	}
}

func TestTimeLimitStopsTheRun(t *testing.T) {
	never := make(chan struct{})
	p := fake.New(blockingReply(never, "late"))
	s := openLimitedSession(t, p, RunLimits{Timeout: 50 * time.Millisecond}, false)
	ev := limitThenSettle(t, s, "wait")
	if ev.Limit != LimitTime || ev.Spent.Elapsed < 50*time.Millisecond {
		t.Fatalf("event %+v", ev)
	}
}

func TestAbortIsNotATimeLimit(t *testing.T) {
	release := make(chan struct{})
	p := fake.New(blockingReply(release, "late"))
	s := openLimitedSession(t, p, RunLimits{Timeout: time.Hour}, false)
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "wait", ""); err != nil {
		t.Fatal(err)
	}
	s.Abort()
	var limited bool
	for {
		v := ev.next("settle", func(any) bool { return true })
		if _, ok := v.(RunLimitReachedEvent); ok {
			limited = true
		}
		if _, ok := v.(AgentSettledEvent); ok {
			break
		}
	}
	if limited {
		t.Fatal("an aborted run reported a limit")
	}
}

func TestRunsWithoutLimitsHaveNoBudget(t *testing.T) {
	p := fake.New(fake.ToolCalls("", globCall("c1")), fake.Text("ok"))
	s := openRunSession(t, p)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if p.Requests[1].ToolChoice == agent.ToolChoiceNone {
		t.Fatal("an unlimited run was cut short")
	}
}

func TestLimitEventWireForm(t *testing.T) {
	ev := RunLimitReachedEvent{
		Limit:  LimitTurns,
		Limits: RunLimits{MaxTurns: 5, Timeout: time.Minute},
		Spent:  RunSpend{Turns: 5, ToolCalls: 7, Elapsed: 1500 * time.Millisecond},
	}
	raw, err := ev.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"run_limit_reached","limit":"turns","message":"stopped at the turn limit (5); used 5 turns, 7 tool calls, 2s","limits":{"maxTurns":5,"timeoutSeconds":60},"spent":{"turns":5,"toolCalls":7,"costUSD":0,"unpricedReplies":0,"elapsedMs":1500}}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}

func TestNegativeLimitsAreRefused(t *testing.T) {
	_, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true, Limits: RunLimits{MaxTurns: -1}})
	if err == nil {
		t.Fatal("Open accepted a negative limit")
	}
}

func TestSummaryCostCountsAgainstTheRun(t *testing.T) {
	p := fake.New(costing(0.25, fake.Text("SESSION SUMMARY")))
	s := openLimitedSession(t, p, RunLimits{MaxCostUSD: 1}, true)
	b := newRunBudget(s.Limits())
	s.budget.Store(b) // as during a run
	if _, _, _, err := s.summarizeOnce(context.Background(), p, "m", "body", "", false, 1000, nil); err != nil {
		t.Fatal(err)
	}
	if b.spent.CostUSD != 0.25 || b.spent.Turns != 0 {
		t.Fatalf("spent %+v: a summary costs the run but is not a turn", b.spent)
	}
}

// A last reply that crosses the cost limit ends the run there: nothing after
// it (a reminder, a compaction) may spend more, and the limit is reported.
func TestCostCrossedByTheLastReplyStopsTheRun(t *testing.T) {
	p := fake.New(costing(1.5, fake.Text("done")))
	s := openLimitedSession(t, p, RunLimits{MaxCostUSD: 1}, true)
	ev := limitThenSettle(t, s, "go")
	if ev.Limit != LimitCost || ev.Spent.CostUSD != 1.5 {
		t.Fatalf("event %+v", ev)
	}
	if p.Calls() != 1 {
		t.Fatalf("provider called %d times: the run spent past its limit", p.Calls())
	}
}

// The limit is reported before the settle even when the time runs out in the
// last moment of a run, after its final look at the budget.
func TestTimeLimitInTheSettleWindowComesBeforeTheSettle(t *testing.T) {
	p := fake.New(fake.Text("quick"))
	s := openLimitedSession(t, p, RunLimits{Timeout: 30 * time.Millisecond}, false)
	s.hooks = &runHooks{beforeSettle: func() { time.Sleep(100 * time.Millisecond) }}
	ev := limitThenSettle(t, s, "go")
	if ev.Limit != LimitTime {
		t.Fatalf("event %+v", ev)
	}
}

// reticent replies with nothing unless the request ends in a user message
// saying it is the last turn, as claude-haiku-5-5 did when a run's last
// turn, sent without tools after tool results, carried no instruction.
func reticent(text string) fake.Script {
	return func(_ context.Context, req agent.Request, b *ai.Builder) {
		if u, ok := req.Messages[len(req.Messages)-1].(*agent.UserMessage); ok && strings.Contains(u.Content.String(), "last turn") {
			b.Text(text)
		}
		b.Done(agent.StopStop)
	}
}

// The last turn of a limited run tells the model why, so a model with
// nothing to add after a tool result still answers.
func TestLimitedRunsLastTurnAsksForAnAnswer(t *testing.T) {
	for name, l := range map[string]RunLimits{
		"turns":      {MaxTurns: 2},
		"tool calls": {MaxToolCalls: 1, MaxTurns: 3},
	} {
		t.Run(name, func(t *testing.T) {
			p := fake.New(fake.ToolCalls("", globCall("c1")), reticent("what I found"))
			s := openLimitedSession(t, p, l, false)
			limitThenSettle(t, s, "look around")
			if a := lastAssistant(s); a.Text() != "what I found" {
				t.Fatalf("last reply %q, want the answer", a.Text())
			}
			if p.Requests[1].ToolChoice != agent.ToolChoiceNone {
				t.Fatalf("last turn sent with tool choice %q", p.Requests[1].ToolChoice)
			}
		})
	}
}

// A run expecting an answer keeps its answer tool on the last turn, and
// refuses every other tool there; the answer is not a tool call.
func TestLimitedRunCanStillAnswer(t *testing.T) {
	answer := fake.ToolCalls("", fake.Call{ID: "a", Name: "answer", Args: map[string]any{"verdict": "pass", "summary": "ok"}})
	p := fake.New(
		fake.ToolCalls("", globCall("c1")),
		fake.ToolCalls("", globCall("c2")), // the last turn: refused
		fake.ToolCalls("", globCall("c3")), // the second run
		answer,
	)
	reportsCost := false
	settings := &Settings{Providers: map[string]ProviderConfig{"test": {Name: "test", DefaultModel: "m", ReportsCost: &reportsCost}}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Model: "test/m", Provider: p, NoSession: true,
		Limits: RunLimits{MaxTurns: 3, MaxToolCalls: 1}, Answer: &AnswerSpec{Schema: verdictSchema}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ev := limitThenSettle(t, s, "judge")
	if ev.Limit != LimitToolCalls || ev.Spent.ToolCalls != 1 {
		t.Fatalf("event %+v", ev)
	}
	if p.Requests[1].ToolChoice != agent.ToolChoiceAuto {
		t.Fatalf("last turn sent with tool choice %q; the answer tool must stay callable", p.Requests[1].ToolChoice)
	}
	if got := userTexts(p.Requests[1].Messages); len(got) != 2 || !strings.Contains(got[1], "Call answer now") {
		t.Fatalf("last turn's user messages %q", got)
	}
	if p.Calls() != 2 {
		t.Fatalf("provider called %d times, want the last turn to be the last", p.Calls())
	}
	if _, ok := s.Answer(); ok {
		t.Fatal("an answer, though the last turn called another tool")
	}

	// Answering on the last turn ends the run with the answer.
	limitThenSettle(t, s, "judge again")
	if got, ok := s.Answer(); !ok || !strings.Contains(string(got), `"pass"`) {
		t.Fatalf("answer %s %v", got, ok)
	}
}
