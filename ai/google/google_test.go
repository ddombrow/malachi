package google

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
)

type served struct {
	path    string
	header  http.Header
	payload map[string]any
}

// server answers every request with status and body, and records it.
func server(t *testing.T, status int, body string, got *served) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			b, _ := io.ReadAll(r.Body)
			got.path, got.header = r.URL.RequestURI(), r.Header.Clone()
			_ = json.Unmarshal(b, &got.payload)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func run(p *Provider, req agent.Request) (*agent.AssistantMessage, []agent.AssistantEvent) {
	var evs []agent.AssistantEvent
	for e := range p.Stream(context.Background(), req) {
		evs = append(evs, e)
	}
	switch e := evs[len(evs)-1].(type) {
	case *agent.AssistantDone:
		return e.Message, evs
	case *agent.AssistantError:
		return e.Error, evs
	}
	return nil, evs
}

var weather = &agent.Tool{Name: "get_weather", Description: "Weather for a city", Parameters: map[string]any{
	"type": "object", "additionalProperties": false,
	"properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"},
}}

// A tool call recorded from gemini-4-argon on OpenCode Go: the request goes
// to streamGenerateContent with the key and session headers, tools as JSON
// Schema, and thinking; the reply becomes one tool call, with thoughts
// counted as output and the list price as cost.
func TestRecordedToolCall(t *testing.T) {
	var got served
	srv := server(t, 200, fixture(t, "tool-call.sse"), &got)
	p := New(Config{Name: "opencode-go", BaseURL: srv.URL + "/v1beta", APIKey: "k", SessionHeader: "x-opencode-session"})
	msg, _ := run(p, agent.Request{Model: "gemini-4-argon", System: "You are terse.", SessionID: "sess",
		Messages: []agent.Message{agent.NewUserText("What is the weather in Paris? Use the tool.")},
		Tools:    []*agent.Tool{weather}, ThinkingLevel: "high"})

	if got.path != "/v1beta/models/gemini-4-argon:streamGenerateContent?alt=sse" {
		t.Errorf("path = %s", got.path)
	}
	if got.header.Get("x-goog-api-key") != "k" || got.header.Get("x-opencode-session") != "sess" || got.header.Get("Accept") != "text/event-stream" || got.header.Get("Authorization") != "" {
		t.Errorf("headers = %v", got.header)
	}
	decl := got.payload["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	if decl["name"] != "get_weather" || decl["parametersJsonSchema"].(map[string]any)["additionalProperties"] != false {
		t.Errorf("declaration = %v", decl)
	}
	if got.payload["systemInstruction"] == nil || got.payload["toolConfig"] != nil {
		t.Errorf("payload = %v", got.payload)
	}
	tc := got.payload["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
	if tc["thinkingLevel"] != "high" || tc["includeThoughts"] != true {
		t.Errorf("thinkingConfig = %v", tc)
	}

	if msg.StopReason != agent.StopToolUse || msg.API != API || msg.Provider != "opencode-go" {
		t.Fatalf("message = %+v", msg)
	}
	calls := msg.ToolCalls()
	if len(calls) != 1 || calls[0].ID != "call_16923421593557407467" || calls[0].Name != "get_weather" || calls[0].Arguments["city"] != "Paris" {
		t.Errorf("calls = %+v", calls)
	}
	u := msg.Usage
	if u.Input != 96 || u.Output != 111 || u.Reasoning == nil || *u.Reasoning != 89 || u.TotalTokens != 207 || u.Cost.Total != 0.002604 {
		t.Errorf("usage = %+v", u)
	}
}

// A text reply recorded in pieces is one text block.
func TestRecordedText(t *testing.T) {
	srv := server(t, 200, fixture(t, "text.sse"), nil)
	msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "gemini-4-argon", Messages: []agent.Message{agent.NewUserText("hi")}})
	if msg.StopReason != agent.StopStop || !strings.HasPrefix(msg.Text(), "It is 14°C in Paris with an 80% chance") || len(msg.Content) != 1 {
		t.Fatalf("message = %+v", msg)
	}
	if msg.Usage.Input != 161 || msg.Usage.Output != 41 || msg.Usage.Reasoning != nil {
		t.Errorf("usage = %+v", msg.Usage)
	}
}

func events(chunks ...string) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString("data: " + c + "\n\n")
	}
	return b.String()
}

// Thought summaries become thinking, and every signature Gemini attaches is
// kept on the block it came with; a call without an id gets one. Cached
// tokens are taken out of the input.
func TestThoughtsAndSignatures(t *testing.T) {
	body := events(
		`{"responseId":"r1","candidates":[{"content":{"role":"model","parts":[{"text":"Weighing it.","thought":true,"thoughtSignature":"sig-think"}]}}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"Checking."},{"text":"","thoughtSignature":"sig-text"}]}}]}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Oslo"}},"thoughtSignature":"sig-call"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":60,"candidatesTokenCount":10,"thoughtsTokenCount":5},"modelVersion":"gemini-4-argon-001"}`,
	)
	srv := server(t, 200, body, nil)
	msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "gemini-4-argon", Messages: []agent.Message{agent.NewUserText("hi")}, Tools: []*agent.Tool{weather}})
	if len(msg.Content) != 3 {
		t.Fatalf("content = %+v", msg.Content)
	}
	if th, ok := msg.Content[0].(*agent.ThinkingContent); !ok || th.Thinking != "Weighing it." || th.ThinkingSignature != "sig-think" {
		t.Errorf("thinking = %+v", msg.Content[0])
	}
	if tx, ok := msg.Content[1].(*agent.TextContent); !ok || tx.Text != "Checking." || tx.TextSignature != "sig-text" {
		t.Errorf("text = %+v", msg.Content[1])
	}
	call, ok := msg.Content[2].(*agent.ToolCall)
	if !ok || call.ID == "" || call.ThoughtSignature != "sig-call" || call.Arguments["city"] != "Oslo" {
		t.Errorf("call = %+v", msg.Content[2])
	}
	if msg.ResponseID != "r1" || msg.ResponseModel != "gemini-4-argon-001" || msg.StopReason != agent.StopToolUse {
		t.Errorf("message = %+v", msg)
	}
	if u := msg.Usage; u.Input != 40 || u.CacheRead != 60 || u.Output != 15 || u.TotalTokens != 115 {
		t.Errorf("usage = %+v", u)
	}

	// Sent back, Gemini's own message keeps its thought, text and call
	// signatures.
	contents := toContents([]agent.Message{agent.NewUserText("hi"), msg}, false)
	parts := contents[1].Parts
	if contents[1].Role != "model" || len(parts) != 3 {
		t.Fatalf("model turn = %+v", contents[1])
	}
	if p := parts[0].(map[string]any); p["thought"] != true || p["thoughtSignature"] != "sig-think" {
		t.Errorf("thought part = %v", p)
	}
	if p := parts[1].(map[string]any); p["thoughtSignature"] != "sig-text" {
		t.Errorf("text part = %v", p)
	}
	if p := parts[2].(map[string]any); p["thoughtSignature"] != "sig-call" || p["functionCall"].(map[string]any)["id"] != call.ID {
		t.Errorf("call part = %v", p)
	}
}

func assistant(api string, content ...agent.Content) *agent.AssistantMessage {
	m := agent.NewAssistantMessage("m")
	m.API, m.Content, m.StopReason = api, content, agent.StopToolUse
	return m
}

// Another provider's turn replays without its reasoning or signatures,
// except that a function call in the turn in progress carries the value
// Gemini accepts in place of one. Tool results become one user turn of
// functionResponses, errors under "error"; images go along only to a model
// that takes them.
func TestReplayFromOtherProviders(t *testing.T) {
	img := &agent.ImageContent{Data: "aGk=", MimeType: "image/png"}
	msgs := []agent.Message{
		agent.NewUserText("first"),
		assistant("openai-completions", &agent.ThinkingContent{Thinking: "hm", ThinkingSignature: "reasoning_content"},
			&agent.ToolCall{ID: "old", Name: "get_weather", Arguments: map[string]any{"city": "Rome"}}),
		&agent.ToolResultMessage{ToolCallID: "old", ToolName: "get_weather", Content: []agent.Content{&agent.TextContent{Text: "sunny"}}},
		&agent.UserMessage{Content: agent.UserContent{Blocks: []agent.Content{&agent.TextContent{Text: "second"}, img}}},
		assistant("openai-completions",
			&agent.ToolCall{ID: "a", Name: "get_weather", Arguments: map[string]any{"city": "Oslo"}},
			&agent.ToolCall{ID: "b", Name: "get_weather", Arguments: map[string]any{"city": "Bergen"}}),
		&agent.ToolResultMessage{ToolCallID: "a", ToolName: "get_weather", Content: []agent.Content{&agent.TextContent{Text: "rain"}, img}},
		&agent.ToolResultMessage{ToolCallID: "b", ToolName: "get_weather", IsError: true, Content: []agent.Content{&agent.TextContent{Text: "no such city"}}},
	}
	c := toContents(msgs, false)
	roles := []string{}
	for _, x := range c {
		roles = append(roles, x.Role)
	}
	if strings.Join(roles, ",") != "user,model,user,model,user" {
		t.Fatalf("roles = %v", roles)
	}
	// The earlier turn: no thinking, no signature.
	if parts := c[1].Parts; len(parts) != 1 || parts[0].(map[string]any)["thoughtSignature"] != nil {
		t.Errorf("earlier model turn = %v", parts)
	}
	// The user turn holds the earlier result and the new question, its image
	// omitted for a model without vision.
	if parts := c[2].Parts; len(parts) != 3 || !strings.Contains(parts[2].(map[string]any)["text"].(string), "image omitted") {
		t.Errorf("user turn = %v", parts)
	}
	for _, p := range c[3].Parts {
		if p.(map[string]any)["thoughtSignature"] != skipSignature {
			t.Errorf("current call = %v", p)
		}
	}
	res := c[4].Parts
	if len(res) != 2 {
		t.Fatalf("results = %v", res)
	}
	a := res[0].(map[string]any)["functionResponse"].(map[string]any)
	b := res[1].(map[string]any)["functionResponse"].(map[string]any)
	if a["id"] != "a" || a["response"].(map[string]any)["output"] != "rain" || b["response"].(map[string]any)["error"] != "no such city" {
		t.Errorf("results = %v", res)
	}

	// With vision the images go along.
	c = toContents(msgs, true)
	if len(c[4].Parts) != 3 || c[4].Parts[1].(map[string]any)["inlineData"] == nil {
		t.Errorf("results with vision = %v", c[4].Parts)
	}
}

// How a stream ends decides the stop reason.
func TestFinishReasons(t *testing.T) {
	text := `{"candidates":[{"content":{"parts":[{"text":"x"}]}`
	for name, tc := range map[string]struct {
		body   string
		reason agent.StopReason
		errHas string
	}{
		"length":    {events(text + `,"finishReason":"MAX_TOKENS"}]}`), agent.StopLength, ""},
		"safety":    {events(text + `,"finishReason":"SAFETY"}]}`), agent.StopError, "blocked"},
		"malformed": {events(text + `,"finishReason":"MALFORMED_FUNCTION_CALL"}]}`), agent.StopError, "MALFORMED_FUNCTION_CALL"},
		"cut off":   {events(text + `}]}`), agent.StopError, "before completion"},
		"prompt":    {events(`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`), agent.StopError, "PROHIBITED_CONTENT"},
		"in stream": {events(`{"error":{"code":500,"message":"backend died","status":"INTERNAL"}}`), agent.StopError, "backend died"},
	} {
		srv := server(t, 200, tc.body, nil)
		msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "m", Messages: []agent.Message{agent.NewUserText("hi")}})
		if msg.StopReason != tc.reason || !strings.Contains(msg.ErrorMessage, tc.errHas) {
			t.Errorf("%s: stop %s, error %q", name, msg.StopReason, msg.ErrorMessage)
		}
	}
}

// Error statuses are recorded so agent.Classify can tell a rate limit from
// a context overflow, in Google's and OpenCode's error shapes.
func TestErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   agent.ErrorKind
	}{
		{429, `{"error":{"code":429,"message":"Too many requests","status":"RESOURCE_EXHAUSTED"}}`, agent.ErrorRateLimit},
		{400, `{"error":{"code":400,"message":"The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`, agent.ErrorContextLimit},
		{403, `{"type":"error","error":{"type":"permission_error","message":"Model access is disabled."}}`, agent.ErrorAuth},
	} {
		srv := server(t, tc.status, tc.body, nil)
		msg, _ := run(New(Config{BaseURL: srv.URL, MaxRetries: -1}), agent.Request{Model: "m", Messages: []agent.Message{agent.NewUserText("hi")}})
		if got := agent.Classify(msg); got != tc.want {
			t.Errorf("%d: %s, want %s (%s)", tc.status, got, tc.want, msg.ErrorMessage)
		}
	}
}

// ToolChoiceNone forbids calls; malachi's thinking levels map onto Gemini's.
func TestRequestOptions(t *testing.T) {
	var got served
	srv := server(t, 200, events(`{"candidates":[{"content":{"parts":[{"text":"x"}]},"finishReason":"STOP"}]}`), &got)
	p := New(Config{BaseURL: srv.URL, MaxTokens: 500, MaxRetryDelay: time.Millisecond})
	run(p, agent.Request{Model: "m", Messages: []agent.Message{agent.NewUserText("hi")}, Tools: []*agent.Tool{weather}, ToolChoice: agent.ToolChoiceNone, MaxTokens: 900})
	if mode := got.payload["toolConfig"].(map[string]any)["functionCallingConfig"].(map[string]any)["mode"]; mode != "NONE" {
		t.Errorf("mode = %v", mode)
	}
	gen := got.payload["generationConfig"].(map[string]any)
	if gen["maxOutputTokens"] != float64(900) || gen["thinkingConfig"] != nil {
		t.Errorf("generationConfig = %v", gen)
	}
	fallback := p.buildPayload(agent.Request{Model: "m"})
	if got := fallback["generationConfig"].(map[string]any)["maxOutputTokens"]; got != 500 {
		t.Errorf("configured output limit fallback = %v, want 500", got)
	}
	for in, want := range map[string]string{"": "", "off": "low", "minimal": "low", "low": "low", "medium": "medium", "high": "high", "xhigh": "high"} {
		if got := thinkingLevel(in); got != want {
			t.Errorf("thinkingLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

// A connection closed cleanly in the middle of an event is a dead stream,
// not a provider that writes bad JSON.
func TestStreamCutMidEventDied(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		died bool
	}{
		"cut":      {"data: {\"candidates\":[{\"con", true},
		"bad JSON": {"data: {\"candidates\":[{\"con\n\n", false},
	} {
		srv := server(t, 200, tc.body, nil)
		msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "m", Messages: []agent.Message{agent.NewUserText("hi")}})
		if msg.StopReason != agent.StopError || agent.StreamDied(msg) != tc.died {
			t.Errorf("%s: stop %s, died %v (%s)", name, msg.StopReason, agent.StreamDied(msg), msg.ErrorMessage)
		}
	}
}
