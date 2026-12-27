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
		"rate limit": refused(429), "bad key": refused(401), "bad request": refused(400),
		"unexplained": fake.Fail("something broke"),
		"no such address": func(_ context.Context, _ agent.Request, b *ai.Builder) {
			b.Message().Diagnostics = []agent.Diagnostic{{Type: agent.DiagnosticNetworkError, Error: &agent.DiagnosticError{Name: agent.DiagnosticNameUnusable}}}
			b.Error(agent.StopError, "unsupported protocol scheme")
		},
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

func TestOutageIsWaitedOut(t *testing.T) {
	p := fake.New(refused(503), unreachable, refused(529), refused(504), fake.Text("back"))
	s := openLimitedSession(t, p, RunLimits{MaxTurns: 1}, false)
	noRetryDelay(s)
	retries := retriesOf(s)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	if got := lastAssistant(s).Text(); got != "back" || p.Calls() != 5 {
		t.Errorf("reply %q after %d calls", got, p.Calls())
	}
	for i, r := range *retries {
		if r.Attempt != i+1 || r.MaxAttempts != maxOutageRetries {
			t.Errorf("retry %d is %d of %d", i+1, r.Attempt, r.MaxAttempts)
		}
	}
}

func TestOutageEndsWithTheRunsTime(t *testing.T) {
	p := fake.New(unreachable, fake.Text("no"))
	s := openLimitedSession(t, p, RunLimits{Timeout: 50 * time.Millisecond}, false)
	if ev := limitThenSettle(t, s, "go"); ev.Limit != LimitTime || p.Calls() != 1 {
		t.Errorf("limit %q after %d calls", ev.Limit, p.Calls())
	}
}

func TestRetryPlan(t *testing.T) {
	now := time.Now()
	failure := func(typ, name string) *agent.AssistantMessage {
		return &agent.AssistantMessage{StopReason: agent.StopError, Timestamp: now.UnixMilli(),
			Diagnostics: []agent.Diagnostic{{Type: typ, Error: &agent.DiagnosticError{Name: name}}}}
	}
	died := failure(agent.DiagnosticStreamBroken, "NetworkError")
	stalled := failure(agent.DiagnosticStreamBroken, agent.DiagnosticNameStalled)
	noReply := failure(agent.DiagnosticNetworkError, agent.DiagnosticNameStalled)
	down := failure(agent.DiagnosticNetworkError, "NetworkError")
	undated := failure(agent.DiagnosticNetworkError, "NetworkError")
	undated.Timestamp = 0
	times := func(m *agent.AssistantMessage, n int) []*agent.AssistantMessage {
		return slices.Repeat([]*agent.AssistantMessage{m}, n)
	}
	for _, c := range []struct {
		name   string
		failed []*agent.AssistantMessage
		after  time.Duration
		wait   time.Duration
		left   int
		ok     bool
	}{
		{"first death", times(died, 1), 0, 2 * time.Second, 4, true},
		{"fifth death", times(died, 5), 0, 30 * time.Second, 0, true},
		{"sixth death", times(died, 6), 0, 0, 0, false},
		{"first stall", times(stalled, 1), 0, 2 * time.Second, 1, true},
		{"stalls with and without a reply count together", []*agent.AssistantMessage{noReply, stalled, noReply}, 0, 0, 0, false},
		{"an outage", times(down, 1), 0, 2 * time.Second, 14, true},
		{"a long outage", times(down, 15), 14 * time.Minute, time.Minute, 0, true},
		{"too many refusals", times(down, 16), 0, 0, 0, false},
		{"too long an outage", times(down, 3), 15 * time.Minute, 0, 0, false},
		{"a death after an outage has its own count", append(times(down, 9), died), 0, 2 * time.Second, 4, true},
		{"a stall before any reply does not end an outage", []*agent.AssistantMessage{down, noReply, down}, 0, 4 * time.Second, 13, true},
		{"a stall partway through one does", []*agent.AssistantMessage{down, stalled, down}, 0, 2 * time.Second, 14, true},
		{"no timestamp", []*agent.AssistantMessage{undated}, 0, 2 * time.Second, 14, true},
		{"an outage after a death too", append(times(died, 5), down), 0, 2 * time.Second, 14, true},
	} {
		wait, left, ok := retryPlan(c.failed, now.Add(c.after))
		if wait != c.wait || left != c.left || ok != c.ok {
			t.Errorf("%s: %s, %d left, %v; want %s, %d, %v", c.name, wait, left, ok, c.wait, c.left, c.ok)
		}
	}
}

// The whole path, from a server that goes silent partway, then before
// answering at all.
func TestSilentProviderIsRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // or the server does not see the client leave
		w.Header().Set("Content-Type", "text/event-stream")
		switch calls.Add(1) {
		case 1:
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"par"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case 2:
			<-r.Context().Done()
		default:
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"whole"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		}
	}))
	defer srv.Close()
	s := openLimitedSession(t, openai.New(openai.Config{BaseURL: srv.URL, HTTPClient: ai.NewHTTPClient(200 * time.Millisecond)}), RunLimits{}, false)
	noRetryDelay(s)
	retries := retriesOf(s)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	if got := lastAssistant(s); got.Text() != "whole" || calls.Load() != 3 {
		t.Errorf("reply %q (%s) after %d calls", got.Text(), got.ErrorMessage, calls.Load())
	}
	if len(*retries) != 2 || !strings.Contains((*retries)[1].Error, "sent nothing for 200ms") {
		t.Errorf("retries: %+v", *retries)
	}
}

func TestStallTimeoutSetting(t *testing.T) {
	seconds := func(n int) *int { return &n }
	for _, c := range []struct {
		set  *int
		url  string
		want time.Duration
	}{
		{nil, "https://api.example.com/v1", ai.DefaultStallTimeout},
		{nil, "http://localhost:11434/v1", 0},
		{nil, "http://LOCALHOST:1/v1", 0},
		{nil, "http://127.0.0.1:1/v1", 0},
		{nil, "http://[::1]:1/v1", 0},
		{seconds(60), "http://localhost:11434/v1", time.Minute},
		{seconds(0), "https://api.example.com/v1", 0},
	} {
		if got := ai.StallTimeout((ProviderConfig{StallTimeout: c.set}).httpClient(c.url)); got != c.want {
			t.Errorf("%v at %s: %s, want %s", c.set, c.url, got, c.want)
		}
	}
	dst := ProviderConfig{StallTimeout: seconds(5)}
	mergeProvider(&dst, ProviderConfig{})
	mergeProvider(&dst, ProviderConfig{StallTimeout: seconds(0)})
	if *dst.StallTimeout != 0 {
		t.Error("a setting of 0 did not override the preset")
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
	if res.Summary != goodSummary+newerMessagesNote {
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
