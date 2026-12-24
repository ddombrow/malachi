package coding

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
