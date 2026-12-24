package coding

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/ai/openai"
)

func noRetryDelay(s *Session) {
	s.hooks = &runHooks{retryDelay: func(int) time.Duration { return 0 }}
}

// retriesOf collects the session's retry events; read them after Flush.
func retriesOf(s *Session) *[]StreamRetryEvent {
	var got []StreamRetryEvent
	s.Subscribe(func(e any) {
		if ev, ok := e.(StreamRetryEvent); ok {
			got = append(got, ev)
		}
	})
	return &got
}

// unreachable fails as a provider does that got no response at all.
func unreachable(_ context.Context, _ agent.Request, b *ai.Builder) {
	b.Message().Diagnostics = []agent.Diagnostic{{Type: agent.DiagnosticNetworkError, Error: &agent.DiagnosticError{Message: "no route to host"}}}
	b.Error(agent.StopError, "no route to host")
}

// refused fails as a provider does whose request got an error status.
func refused(status int) fake.Script {
	return func(_ context.Context, _ agent.Request, b *ai.Builder) {
		b.Message().Diagnostics = []agent.Diagnostic{{Type: agent.DiagnosticHTTPError, Error: &agent.DiagnosticError{Message: "refused", Code: status}}}
		b.Error(agent.StopError, "refused")
	}
}

func TestDeadStreamIsRetried(t *testing.T) {
	// The first stream dies in the middle of a tool call, and the machine is
	// still offline for the next attempt.
	p := fake.New(
		func(_ context.Context, _ agent.Request, b *ai.Builder) {
			b.Text("half an ans")
			b.ToolCallDelta(b.ToolCallStart("dead", "glob"), `{"pat`)
			b.Broken(io.ErrUnexpectedEOF)
		},
		unreachable,
		fake.ToolCalls("whole", globCall("c1")),
		fake.Text("done"),
		fake.Text("second prompt"),
	)
	s := openLimitedSession(t, p, RunLimits{MaxTurns: 3}, false)
	noRetryDelay(s)
	retries := retriesOf(s)
	for _, prompt := range []string{"go", "again"} {
		if err := s.Prompt(context.Background(), prompt); err != nil {
			t.Fatal(err)
		}
	}
	s.Flush()

	if len(*retries) != 2 || (*retries)[0].Attempt != 1 || (*retries)[1].Attempt != 2 {
		t.Fatalf("retries: %+v", *retries)
	}
	if got := lastAssistant(s).Text(); got != "second prompt" {
		t.Fatalf("last reply %q", got)
	}
	if a, b := len(p.Requests[0].Messages), len(p.Requests[2].Messages); a != b {
		t.Errorf("the retried request has %d messages, the first had %d", b, a)
	}
	// Later requests leave the dead reply out; the transcript keeps it, with
	// no result made up for the call it never finished.
	for _, m := range p.Requests[4].Messages {
		if strings.Contains(agent.MessageText(m), "half an ans") {
			t.Error("the dead reply was sent to the model")
		}
	}
	kept := false
	for _, m := range s.Harness.Messages() {
		kept = kept || strings.Contains(agent.MessageText(m), "half an ans")
		if r, ok := m.(*agent.ToolResultMessage); ok && r.ToolCallID == "dead" {
			t.Error("the dead reply's tool call got a result")
		}
	}
	if !kept {
		t.Error("the transcript lost the dead reply")
	}
}

func TestStreamRetriesGiveUp(t *testing.T) {
	scripts := make([]fake.Script, 10)
	for i := range scripts {
		scripts[i] = fake.Break("x")
	}
	p := fake.New(scripts...)
	s := openLimitedSession(t, p, RunLimits{}, false)
	noRetryDelay(s)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if p.Calls() != 1+maxStreamRetries {
		t.Errorf("%d calls, want %d", p.Calls(), 1+maxStreamRetries)
	}
	if m := lastAssistant(s); agent.Classify(m) != agent.ErrorNetwork {
		t.Errorf("run ended with %q %q", m.StopReason, m.ErrorMessage)
	}
}

func TestRefusedRequestsAreNotRetried(t *testing.T) {
	for name, script := range map[string]fake.Script{
		"unreachable": unreachable, "overloaded": refused(529), "rate limit": refused(429), "bad key": refused(401),
		"unexplained": fake.Fail("something broke"),
	} {
		p := fake.New(script, fake.Text("no"))
		s := openLimitedSession(t, p, RunLimits{}, false)
		noRetryDelay(s)
		_ = s.Prompt(context.Background(), "go")
		if p.Calls() != 1 {
			t.Errorf("%s: %d calls, want 1", name, p.Calls())
		}
	}
	// Nor is a refusal met while recovering, if waiting will not fix it.
	p := fake.New(fake.Break("x"), refused(429), fake.Text("no"))
	s := openLimitedSession(t, p, RunLimits{}, false)
	noRetryDelay(s)
	_ = s.Prompt(context.Background(), "go")
	if p.Calls() != 2 {
		t.Errorf("rate limited while recovering: %d calls, want 2", p.Calls())
	}
}

func TestStreamRetryKeepsToRunLimits(t *testing.T) {
	t.Run("cost", func(t *testing.T) {
		p := fake.New(costing(2, fake.Break("x")), fake.Text("no"))
		s := openLimitedSession(t, p, RunLimits{MaxCostUSD: 1}, true)
		noRetryDelay(s)
		if ev := limitThenSettle(t, s, "go"); ev.Limit != LimitCost || p.Calls() != 1 {
			t.Errorf("limit %q after %d calls", ev.Limit, p.Calls())
		}
	})
	t.Run("time", func(t *testing.T) {
		p := fake.New(fake.Break("x"), fake.Text("no"))
		s := openLimitedSession(t, p, RunLimits{Timeout: 50 * time.Millisecond}, false)
		if ev := limitThenSettle(t, s, "go"); ev.Limit != LimitTime || p.Calls() != 1 {
			t.Errorf("limit %q after %d calls", ev.Limit, p.Calls())
		}
	})
	t.Run("the last turn is still retried", func(t *testing.T) {
		p := fake.New(fake.Break("x"), fake.Text("answer"))
		s := openLimitedSession(t, p, RunLimits{MaxTurns: 1}, false)
		noRetryDelay(s)
		if ev := limitThenSettle(t, s, "go"); ev.Spent.Turns != 1 || lastAssistant(s).Text() != "answer" {
			t.Errorf("%d turns, last reply %q", ev.Spent.Turns, lastAssistant(s).Text())
		}
	})
}

func TestAbortEndsTheRetryWait(t *testing.T) {
	p := fake.New(fake.Break("x"), fake.Text("no"))
	s := openLimitedSession(t, p, RunLimits{}, false)
	s.Subscribe(func(e any) {
		if _, ok := e.(StreamRetryEvent); ok {
			s.Abort()
		}
	})
	start := time.Now()
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if p.Calls() != 1 || time.Since(start) >= streamRetryFirstWait {
		t.Errorf("%d calls in %s", p.Calls(), time.Since(start))
	}
}

func TestSessionsOwnCallsAreRetried(t *testing.T) {
	p := fake.New(fake.Break(`{"verdict":`), fake.Text(`{"verdict":"complete"}`), refused(401))
	s := openLimitedSession(t, p, RunLimits{}, false)
	noRetryDelay(s)
	got, err := s.callGoalReviewer(context.Background(), p, "m", "review")
	if err != nil || got != `{"verdict":"complete"}` {
		t.Errorf("reviewer said %q, %v", got, err)
	}
	if _, err := s.callGoalReviewer(context.Background(), p, "m", "review"); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("a refused review returned %v", err)
	}
}

// The whole path, from a server that closes the connection partway.
func TestDroppedConnectionIsRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"par"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"whole"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	s := openLimitedSession(t, openai.New(openai.Config{BaseURL: srv.URL}), RunLimits{}, false)
	noRetryDelay(s)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(s); got.Text() != "whole" || calls.Load() != 2 {
		t.Errorf("reply %q (%s) after %d calls", got.Text(), got.ErrorMessage, calls.Load())
	}
}

func TestStreamRetryEventWireShape(t *testing.T) {
	got, err := json.Marshal(StreamRetryEvent{Attempt: 2, MaxAttempts: 5, Delay: 4 * time.Second, Error: "reset"})
	want := `{"type":"stream_retry","attempt":2,"maxAttempts":5,"delayMs":4000,"errorMessage":"reset"}`
	if err != nil || string(got) != want {
		t.Errorf("got %s, %v; want %s", got, err, want)
	}
}

func TestRetriedSummaryStartsOverAndCountsEveryAttempt(t *testing.T) {
	using := func(tokens int64, script fake.Script) fake.Script {
		return func(ctx context.Context, req agent.Request, b *ai.Builder) {
			b.Message().Usage = agent.Usage{Input: tokens, TotalTokens: tokens}
			script(ctx, req, b)
		}
	}
	s := summarizeFixture(t, using(10, fake.Break("## Goal\nhalf")), using(20, fake.Break("more")), using(30, fake.Text(goodSummary)))
	noRetryDelay(s)
	res, err := s.Summarize(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Summary != goodSummary {
		t.Errorf("summary = %q", res.Summary)
	}
	if want := (agent.Usage{Input: 60, TotalTokens: 60}); res.Usage != want {
		t.Errorf("usage = %+v, want %+v", res.Usage, want)
	}
}

// eventsProvider streams the events it is given, however malformed.
type eventsProvider []agent.AssistantEvent

func (p eventsProvider) Stream(context.Context, agent.Request) iter.Seq[agent.AssistantEvent] {
	return slices.Values(p)
}

func TestProviderWithoutAFinalMessageIsAnError(t *testing.T) {
	s := openLimitedSession(t, fake.New(), RunLimits{}, false)
	noRetryDelay(s)
	for name, p := range map[string]eventsProvider{
		"nil error": {&agent.AssistantError{}}, "nil message": {&agent.AssistantDone{}}, "nothing": nil,
	} {
		if got, err := s.callGoalReviewer(context.Background(), p, "m", "review"); err == nil {
			t.Errorf("%s: reviewer said %q without an error", name, got)
		}
	}
}

func deadReply(text string) agent.Message {
	m := assistantText(text).(*agent.AssistantMessage)
	m.StopReason = agent.StopError
	return m
}

func TestGoalReviewerIsNotShownRetriedReplies(t *testing.T) {
	got := goalTranscriptJSON([]agent.Message{agent.NewUserText("go"), deadReply("half an ans"), assistantText("the answer")}, goalReviewMaxTranscriptBytes)
	if strings.Contains(got, "half an ans") || !strings.Contains(got, "the answer") {
		t.Errorf("transcript: %s", got)
	}
}

// The tail takes the failed replies with the one that replaced them, or the
// summariser, shown only the prefix, would take them for real ones.
func TestCompactBoundaryKeepsRetriesTogether(t *testing.T) {
	messages := []agent.Message{agent.NewUserText("start")}
	for range 10 {
		messages = append(messages, assistantText("working"))
	}
	at := len(messages)
	messages = append(messages, deadReply("dead 1"), deadReply("dead 2"))
	for range compactKeepMessages {
		messages = append(messages, assistantText("working"))
	}
	keepFrom, err := compactBoundary(messages)
	if err != nil || keepFrom != at {
		t.Fatalf("boundary = %d, %v; want %d", keepFrom, err, at)
	}
	if view := transcriptJSON(messages[:keepFrom]); strings.Contains(view, "dead") {
		t.Errorf("the summariser is shown %s", view)
	}
}
