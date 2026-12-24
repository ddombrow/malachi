package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

type served struct {
	path    string
	header  http.Header
	payload map[string]any
}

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

func sseEvents(pairs ...[2]string) string {
	var b strings.Builder
	for _, p := range pairs {
		b.WriteString("event: " + p[0] + "\ndata: " + p[1] + "\n\n")
	}
	return b.String()
}

var weather = &agent.Tool{Name: "get_weather", Description: "Weather for a city", Parameters: map[string]any{
	"type": "object", "additionalProperties": false,
	"properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"},
}}

// Streaming thinking, text, and a tool call over /messages: headers, adaptive
// thinking + effort, cache breakpoints, signature preservation, and usage
// merging across message_start and message_delta.
func TestStreamThinkingAndToolCall(t *testing.T) {
	body := sseEvents(
		[2]string{"message_start", `{"type":"message_start","message":{"id":"msg_1","model":"claude-haiku-5-5-20261007","usage":{"input_tokens":50,"cache_creation_input_tokens":100,"cache_read_input_tokens":200,"output_tokens":1}}}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Check Paris."}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-abc"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"ping", `{"type":"ping"}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Checking"}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" now."}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":2}`},
		[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":45,"output_tokens_details":{"thinking_tokens":12},"opencode":{"list_cost":0.0012}}}`},
		[2]string{"message_stop", `{"type":"message_stop"}`},
	)
	var got served
	srv := server(t, 200, body, &got)
	p := New(Config{Name: "opencode-go", BaseURL: srv.URL + "/v1", APIKey: "k", SessionHeader: "x-opencode-session"})
	msg, _ := run(p, agent.Request{
		Model: "claude-haiku-5-5", System: "Be terse.", SessionID: "sess-1",
		Messages:      []agent.Message{agent.NewUserText("Weather in Paris?")},
		Tools:         []*agent.Tool{weather},
		ThinkingLevel: "medium",
	})

	if got.path != "/v1/messages" {
		t.Errorf("path = %s", got.path)
	}
	if got.header.Get("x-api-key") != "k" || got.header.Get("anthropic-version") != defaultVersion ||
		got.header.Get("x-opencode-session") != "sess-1" || got.header.Get("Accept") != "text/event-stream" ||
		got.header.Get("Authorization") != "" {
		t.Errorf("headers = %v", got.header)
	}
	th, _ := got.payload["thinking"].(map[string]any)
	oc, _ := got.payload["output_config"].(map[string]any)
	if th["type"] != "adaptive" || th["display"] != "summarized" || oc["effort"] != "medium" {
		t.Errorf("thinking = %v, output_config = %v", th, oc)
	}
	sys := got.payload["system"].([]any)[0].(map[string]any)
	if sys["text"] != "Be terse." || sys["cache_control"] == nil {
		t.Errorf("system = %v", sys)
	}
	userBlk := got.payload["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if userBlk["cache_control"] == nil {
		t.Errorf("last user block missing cache_control: %v", userBlk)
	}

	if msg.StopReason != agent.StopToolUse || msg.API != API || msg.Provider != "opencode-go" ||
		msg.ResponseID != "msg_1" || msg.ResponseModel != "claude-haiku-5-5-20261007" {
		t.Fatalf("message = %+v", msg)
	}
	if len(msg.Content) != 3 {
		t.Fatalf("content = %+v", msg.Content)
	}
	if blk, ok := msg.Content[0].(*agent.ThinkingContent); !ok || blk.Thinking != "Check Paris." || blk.ThinkingSignature != "sig-abc" {
		t.Errorf("thinking = %+v", msg.Content[0])
	}
	if msg.Text() != "Checking now." {
		t.Errorf("text = %q", msg.Text())
	}
	calls := msg.ToolCalls()
	if len(calls) != 1 || calls[0].ID != "toolu_1" || calls[0].Name != "get_weather" || calls[0].Arguments["city"] != "Paris" {
		t.Errorf("calls = %+v", calls)
	}
	u := msg.Usage
	if u.Input != 50 || u.CacheWrite != 100 || u.CacheRead != 200 || u.Output != 45 || u.TotalTokens != 395 ||
		u.Reasoning == nil || *u.Reasoning != 12 || u.Cost.Total != 0.0012 {
		t.Errorf("usage = %+v", u)
	}
}

// Legacy Claude 4.5 and non-Claude models (Qwen, MiniMax) use manual
// budget_tokens thinking and raise max_tokens to leave room for the reply;
// thinking "off" omits both thinking and output_config.
func TestThinkingModes(t *testing.T) {
	body := sseEvents(
		[2]string{"message_start", `{"type":"message_start","message":{"id":"m","usage":{"input_tokens":5}}}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`},
		[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`},
		[2]string{"message_stop", `{"type":"message_stop"}`},
	)
	for _, tc := range []struct {
		model, level string
		wantType     string
		wantEffort   string
		wantMinMax   float64
	}{
		{"claude-opus-5-5", "xhigh", "adaptive", "xhigh", defaultMaxTokens},
		{"claude-sonnet-4-6", "xhigh", "adaptive", "max", defaultMaxTokens},
		{"claude-haiku-4-5", "high", "enabled", "", 16384 + 8192},
		{"qwen4-max", "medium", "enabled", "", defaultMaxTokens},
		{"claude-opus-5-5", "off", "", "", defaultMaxTokens},
	} {
		t.Run(tc.model+"/"+tc.level, func(t *testing.T) {
			var got served
			srv := server(t, 200, body, &got)
			p := New(Config{BaseURL: srv.URL})
			msg, _ := run(p, agent.Request{Model: tc.model, Messages: []agent.Message{agent.NewUserText("hi")}, ThinkingLevel: tc.level})
			if msg.StopReason != agent.StopStop {
				t.Fatalf("stop = %s (%s)", msg.StopReason, msg.ErrorMessage)
			}
			th, _ := got.payload["thinking"].(map[string]any)
			oc, _ := got.payload["output_config"].(map[string]any)
			if tc.wantType == "" {
				if th != nil || oc != nil {
					t.Errorf("expected no thinking/output_config, got %v / %v", th, oc)
				}
				return
			}
			if th["type"] != tc.wantType {
				t.Errorf("thinking.type = %v, want %s", th["type"], tc.wantType)
			}
			if tc.wantEffort != "" && oc["effort"] != tc.wantEffort {
				t.Errorf("effort = %v, want %s", oc["effort"], tc.wantEffort)
			}
			if got.payload["max_tokens"].(float64) < tc.wantMinMax {
				t.Errorf("max_tokens = %v, want >= %v", got.payload["max_tokens"], tc.wantMinMax)
			}
		})
	}
}

// Multi-turn translation preserves native thinking and redacted_thinking,
// drops foreign thinking, merges consecutive tool results into one user turn,
// and filters images by TakesImages.
func TestMessageTranslationAndRedactedThinking(t *testing.T) {
	body := sseEvents(
		[2]string{"message_start", `{"type":"message_start","message":{"id":"m2"}}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"enc-blob"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"done"}}`},
		[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`},
		[2]string{"message_stop", `{"type":"message_stop"}`},
	)
	var got served
	srv := server(t, 200, body, &got)
	p := New(Config{BaseURL: srv.URL, TakesImages: func() bool { return true }})

	nativeAsst := &agent.AssistantMessage{
		API: API,
		Content: []agent.Content{
			&agent.ThinkingContent{Thinking: "plan", ThinkingSignature: "sig1"},
			&agent.ThinkingContent{Thinking: "[redacted]", ThinkingSignature: "enc0", Redacted: true},
			&agent.ToolCall{ID: "call:1", Name: "get_weather", Arguments: map[string]any{"city": "Rome"}},
			&agent.ToolCall{ID: "call:2", Name: "get_weather", Arguments: map[string]any{"city": "Oslo"}},
		},
	}
	foreignAsst := &agent.AssistantMessage{
		API:     "openai-completions",
		Content: []agent.Content{&agent.ThinkingContent{Thinking: "foreign", ThinkingSignature: "sig-other"}, &agent.TextContent{Text: "hi"}},
	}
	msgs := []agent.Message{
		&agent.UserMessage{Content: agent.UserContent{Blocks: []agent.Content{
			&agent.TextContent{Text: "look"},
			&agent.ImageContent{Data: "AAAA", MimeType: "image/jpg"},
		}}},
		nativeAsst,
		&agent.ToolResultMessage{ToolCallID: "call:1", ToolName: "get_weather", Content: []agent.Content{&agent.TextContent{Text: "Sunny"}}},
		&agent.ToolResultMessage{ToolCallID: "call:2", ToolName: "get_weather", Content: []agent.Content{&agent.TextContent{Text: "boom"}}, IsError: true},
		foreignAsst,
		agent.NewUserText("next"),
	}
	msg, _ := run(p, agent.Request{Model: "claude-sonnet-5-5", Messages: msgs, Tools: []*agent.Tool{weather}, ToolChoice: agent.ToolChoiceNone})

	if tc, _ := got.payload["tool_choice"].(map[string]any); tc["type"] != "none" {
		t.Errorf("tool_choice = %v", got.payload["tool_choice"])
	}
	wireMsgs := got.payload["messages"].([]any)
	if len(wireMsgs) != 5 {
		t.Fatalf("messages count = %d: %v", len(wireMsgs), wireMsgs)
	}
	// Image mime type image/jpg normalized to image/jpeg.
	imgBlk := wireMsgs[0].(map[string]any)["content"].([]any)[1].(map[string]any)
	if imgBlk["source"].(map[string]any)["media_type"] != "image/jpeg" {
		t.Errorf("image block = %v", imgBlk)
	}
	// Native assistant kept thinking + redacted_thinking + sanitized tool_use ids.
	asstBlks := wireMsgs[1].(map[string]any)["content"].([]any)
	if len(asstBlks) != 4 || asstBlks[0].(map[string]any)["type"] != "thinking" ||
		asstBlks[1].(map[string]any)["type"] != "redacted_thinking" ||
		asstBlks[2].(map[string]any)["id"] != "call_1" {
		t.Errorf("assistant blocks = %v", asstBlks)
	}
	// Two tool results merged into one user turn with matching sanitized ids.
	resBlks := wireMsgs[2].(map[string]any)["content"].([]any)
	if len(resBlks) != 2 || resBlks[0].(map[string]any)["tool_use_id"] != "call_1" || resBlks[1].(map[string]any)["is_error"] != true {
		t.Errorf("tool results = %v", resBlks)
	}
	// Foreign assistant dropped thinking, kept text.
	fBlks := wireMsgs[3].(map[string]any)["content"].([]any)
	if len(fBlks) != 1 || fBlks[0].(map[string]any)["type"] != "text" {
		t.Errorf("foreign assistant = %v", fBlks)
	}
	// Response decoded redacted_thinking.
	if th, ok := msg.Content[0].(*agent.ThinkingContent); !ok || !th.Redacted || th.ThinkingSignature != "enc-blob" {
		t.Errorf("redacted_thinking = %+v", msg.Content[0])
	}
}

// Stream errors and model_context_window_exceeded classify cleanly.
func TestErrorsAndContextLimit(t *testing.T) {
	t.Run("stream error", func(t *testing.T) {
		body := sseEvents([2]string{"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`})
		srv := server(t, 200, body, nil)
		msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "claude-haiku-5-5", Messages: []agent.Message{agent.NewUserText("hi")}})
		if msg.StopReason != agent.StopError || agent.Classify(msg) != agent.ErrorServer || !agent.StreamDied(msg) {
			t.Errorf("stop=%s kind=%s err=%s", msg.StopReason, agent.Classify(msg), msg.ErrorMessage)
		}
	})
	t.Run("context window exceeded", func(t *testing.T) {
		body := sseEvents(
			[2]string{"message_start", `{"type":"message_start","message":{"id":"m"}}`},
			[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"model_context_window_exceeded"},"usage":{"output_tokens":0}}`},
			[2]string{"message_stop", `{"type":"message_stop"}`},
		)
		srv := server(t, 200, body, nil)
		msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "claude-haiku-5-5", Messages: []agent.Message{agent.NewUserText("hi")}})
		if msg.StopReason != agent.StopError || agent.Classify(msg) != agent.ErrorContextLimit {
			t.Errorf("stop=%s kind=%s err=%s", msg.StopReason, agent.Classify(msg), msg.ErrorMessage)
		}
	})
	t.Run("http 401", func(t *testing.T) {
		srv := server(t, 401, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`, nil)
		msg, _ := run(New(Config{BaseURL: srv.URL, MaxRetries: -1}), agent.Request{Model: "claude-haiku-5-5", Messages: []agent.Message{agent.NewUserText("hi")}})
		if msg.StopReason != agent.StopError || agent.Classify(msg) != agent.ErrorAuth {
			t.Errorf("stop=%s kind=%s err=%s", msg.StopReason, agent.Classify(msg), msg.ErrorMessage)
		}
	})
}

// With display "omitted" a thinking block streams no text, only a signature;
// the signature must still reach the message so the turn can be replayed.
func TestOmittedThinkingKeepsSignature(t *testing.T) {
	body := sseEvents(
		[2]string{"message_start", `{"type":"message_start","message":{"id":"m","usage":{"input_tokens":5}}}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-omitted"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		[2]string{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
		[2]string{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`},
		[2]string{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		[2]string{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`},
		[2]string{"message_stop", `{"type":"message_stop"}`},
	)
	srv := server(t, 200, body, nil)
	msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "claude-opus-5-5", Messages: []agent.Message{agent.NewUserText("hi")}})
	th, ok := msg.Content[0].(*agent.ThinkingContent)
	if !ok || th.ThinkingSignature != "sig-omitted" || th.Thinking != "" {
		t.Fatalf("content = %+v", msg.Content)
	}
	if msg.Text() != "ok" {
		t.Errorf("text = %q", msg.Text())
	}
}

// A connection closed cleanly in the middle of an event is a dead stream,
// not a provider that writes bad JSON.
func TestStreamCutMidEventDied(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		died bool
	}{
		"cut":      {"data: {\"type\":\"message_st", true},
		"bad JSON": {"data: {\"type\":\"message_st\n\n", false},
	} {
		srv := server(t, 200, tc.body, nil)
		msg, _ := run(New(Config{BaseURL: srv.URL}), agent.Request{Model: "m", Messages: []agent.Message{agent.NewUserText("hi")}})
		if msg.StopReason != agent.StopError || agent.StreamDied(msg) != tc.died {
			t.Errorf("%s: stop %s, died %v (%s)", name, msg.StopReason, agent.StreamDied(msg), msg.ErrorMessage)
		}
	}
}
