package bedrock

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

// encode frames one event stream message, as AWS does.
func encode(headers [][2]string, payload string) []byte {
	var h bytes.Buffer
	for _, kv := range headers {
		h.WriteByte(byte(len(kv[0])))
		h.WriteString(kv[0])
		h.WriteByte(typeString)
		_ = binary.Write(&h, binary.BigEndian, uint16(len(kv[1])))
		h.WriteString(kv[1])
	}
	total := 12 + h.Len() + len(payload) + 4
	var m bytes.Buffer
	_ = binary.Write(&m, binary.BigEndian, uint32(total))
	_ = binary.Write(&m, binary.BigEndian, uint32(h.Len()))
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))
	m.Write(h.Bytes())
	m.WriteString(payload)
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))
	return m.Bytes()
}

func ev(kind, payload string) []byte {
	return encode([][2]string{{":event-type", kind}, {":content-type", "application/json"}, {":message-type", "event"}}, payload)
}

func exception(kind, message string) []byte {
	return encode([][2]string{{":exception-type", kind}, {":content-type", "application/json"}, {":message-type", "exception"}}, `{"message":"`+message+`"}`)
}

// Frames decode back to their headers and payload; a header of another
// type is skipped; corruption and truncation are errors, not garbage.
func TestFrames(t *testing.T) {
	a := ev("messageStart", `{"role":"assistant"}`)
	// A header with an int32 value (type 4) between two strings.
	var h bytes.Buffer
	h.WriteByte(2)
	h.WriteString("n1")
	h.WriteByte(4)
	_ = binary.Write(&h, binary.BigEndian, int32(7))
	h.WriteByte(byte(len(":event-type")))
	h.WriteString(":event-type")
	h.WriteByte(typeString)
	_ = binary.Write(&h, binary.BigEndian, uint16(1))
	h.WriteString("x")
	raw := h.Bytes()
	var m bytes.Buffer
	_ = binary.Write(&m, binary.BigEndian, uint32(12+len(raw)+2+4))
	_ = binary.Write(&m, binary.BigEndian, uint32(len(raw)))
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))
	m.Write(raw)
	m.WriteString("{}")
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))

	fr := newFrameReader(bytes.NewReader(append(a, m.Bytes()...)))
	f, err := fr.next()
	if err != nil || f.headers[":event-type"] != "messageStart" || string(f.payload) != `{"role":"assistant"}` {
		t.Fatalf("first = %+v, %v", f, err)
	}
	f, err = fr.next()
	if err != nil || f.headers[":event-type"] != "x" || string(f.payload) != "{}" {
		t.Fatalf("second = %+v, %v", f, err)
	}
	if _, err := fr.next(); err != io.EOF {
		t.Fatalf("end = %v", err)
	}

	for name, data := range map[string][]byte{
		"payload flipped": func() []byte { b := bytes.Clone(a); b[len(b)-6] ^= 1; return b }(),
		"length flipped":  func() []byte { b := bytes.Clone(a); b[3] ^= 1; return b }(),
		"truncated":       a[:len(a)-3],
		"short prelude":   a[:5],
	} {
		if _, err := newFrameReader(bytes.NewReader(data)).next(); err == nil || err == io.EOF {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

type served struct {
	path    string
	header  http.Header
	payload map[string]any
}

func server(t *testing.T, status int, body []byte, got *served) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			b, _ := io.ReadAll(r.Body)
			got.path, got.header = r.URL.EscapedPath(), r.Header.Clone()
			_ = json.Unmarshal(b, &got.payload)
		}
		w.Header().Set("x-amzn-RequestId", "req-1")
		if status == 200 {
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func run(p *Provider, req agent.Request) *agent.AssistantMessage {
	var last *agent.AssistantMessage
	for e := range p.Stream(context.Background(), req) {
		switch e := e.(type) {
		case *agent.AssistantDone:
			last = e.Message
		case *agent.AssistantError:
			last = e.Error
		}
	}
	return last
}

func join(frames ...[]byte) []byte { return bytes.Join(frames, nil) }

var weather = &agent.Tool{Name: "get_weather", Description: "Weather for a city", Parameters: map[string]any{
	"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"},
}}

const claude = "us.anthropic.claude-haiku-5-5-v1:0"

// A streamed Claude turn: reasoning with its signature, text, and a tool
// call whose input arrives in pieces; the request goes to converse-stream
// with the bearer key, tools as JSON Schema and a thinking budget.
func TestStreamTurn(t *testing.T) {
	body := join(
		ev("messageStart", `{"role":"assistant"}`),
		ev("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"Need the "}}}`),
		ev("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"weather."}}}`),
		ev("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"sig-1"}}}`),
		ev("contentBlockStop", `{"contentBlockIndex":0}`),
		ev("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"Checking."}}`),
		ev("contentBlockStop", `{"contentBlockIndex":1}`),
		ev("contentBlockStart", `{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"tooluse_1","name":"get_weather"}}}`),
		ev("contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"city\":"}}}`),
		ev("contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"\"Oslo\"}"}}}`),
		ev("contentBlockStop", `{"contentBlockIndex":2}`),
		ev("messageStop", `{"stopReason":"tool_use"}`),
		ev("metadata", `{"usage":{"inputTokens":50,"outputTokens":20,"totalTokens":100,"cacheReadInputTokens":30},"metrics":{"latencyMs":900}}`),
	)
	var got served
	srv := server(t, 200, body, &got)
	p := New(Config{BaseURL: srv.URL, APIKey: "k"})
	msg := run(p, agent.Request{Model: claude, System: "Be terse.", Messages: []agent.Message{agent.NewUserText("Weather in Oslo?")},
		Tools: []*agent.Tool{weather}, ThinkingLevel: "medium"})

	if got.path != "/model/us.anthropic.claude-haiku-5-5-v1:0/converse-stream" {
		t.Errorf("path = %s", got.path)
	}
	if got.header.Get("Authorization") != "Bearer k" {
		t.Errorf("Authorization = %q", got.header.Get("Authorization"))
	}
	spec := got.payload["toolConfig"].(map[string]any)["tools"].([]any)[0].(map[string]any)["toolSpec"].(map[string]any)
	if spec["name"] != "get_weather" || spec["inputSchema"].(map[string]any)["json"] == nil {
		t.Errorf("toolSpec = %v", spec)
	}
	thinking := got.payload["additionalModelRequestFields"].(map[string]any)["thinking"].(map[string]any)
	if thinking["budget_tokens"] != float64(8192) || got.payload["inferenceConfig"].(map[string]any)["maxTokens"] != float64(8192+8192) {
		t.Errorf("thinking = %v, inference = %v", thinking, got.payload["inferenceConfig"])
	}
	if sys := got.payload["system"].([]any)[0].(map[string]any)["text"]; sys != "Be terse." {
		t.Errorf("system = %v", sys)
	}

	if msg.StopReason != agent.StopToolUse || msg.API != API || msg.ResponseID != "req-1" || len(msg.Content) != 3 {
		t.Fatalf("message = %+v", msg)
	}
	if th := msg.Content[0].(*agent.ThinkingContent); th.Thinking != "Need the weather." || th.ThinkingSignature != "sig-1" {
		t.Errorf("thinking = %+v", th)
	}
	if msg.Content[1].(*agent.TextContent).Text != "Checking." {
		t.Errorf("text = %+v", msg.Content[1])
	}
	call := msg.Content[2].(*agent.ToolCall)
	if call.ID != "tooluse_1" || call.Arguments["city"] != "Oslo" {
		t.Errorf("call = %+v", call)
	}
	if u := msg.Usage; u.Input != 50 || u.Output != 20 || u.CacheRead != 30 || u.TotalTokens != 100 {
		t.Errorf("usage = %+v", u)
	}

	// Sent back, the reasoning keeps its signature; the result is a
	// toolResult in the user turn that follows.
	msgs := toMessages([]agent.Message{agent.NewUserText("Weather in Oslo?"), msg,
		&agent.ToolResultMessage{ToolCallID: "tooluse_1", ToolName: "get_weather", Content: []agent.Content{&agent.TextContent{Text: "rain"}}}}, false)
	if len(msgs) != 3 || msgs[1].Role != "assistant" || msgs[2].Role != "user" {
		t.Fatalf("messages = %+v", msgs)
	}
	rt := msgs[1].Content[0].(map[string]any)["reasoningContent"].(map[string]any)["reasoningText"].(map[string]any)
	if rt["signature"] != "sig-1" {
		t.Errorf("reasoning = %v", rt)
	}
	tr := msgs[2].Content[0].(map[string]any)["toolResult"].(map[string]any)
	if tr["toolUseId"] != "tooluse_1" || tr["status"] != "success" {
		t.Errorf("toolResult = %v", tr)
	}
}

// Another provider's turn goes without its reasoning; its call ids are
// made ones Converse accepts, the same on the call and its result; error
// results say so; empty text is left out, as Converse refuses it.
func TestReplayFromOtherProviders(t *testing.T) {
	other := agent.NewAssistantMessage("m")
	other.API = "openai-completions"
	other.Content = []agent.Content{&agent.ThinkingContent{Thinking: "hm"}, &agent.TextContent{Text: " "},
		&agent.ToolCall{ID: "call:a/1", Name: "get_weather", Arguments: map[string]any{"city": "Rome"}}}
	msgs := toMessages([]agent.Message{
		agent.NewUserText("hi"), other,
		&agent.ToolResultMessage{ToolCallID: "call:a/1", ToolName: "get_weather", IsError: true, Content: []agent.Content{&agent.TextContent{Text: "no"}}},
		&agent.ToolResultMessage{ToolCallID: "x", ToolName: "get_weather"},
	}, false)
	if len(msgs) != 3 || len(msgs[1].Content) != 1 || len(msgs[2].Content) != 2 {
		t.Fatalf("messages = %+v", msgs)
	}
	use := msgs[1].Content[0].(map[string]any)["toolUse"].(map[string]any)
	res := msgs[2].Content[0].(map[string]any)["toolResult"].(map[string]any)
	if use["toolUseId"] != "call_a_1" || res["toolUseId"] != "call_a_1" || res["status"] != "error" {
		t.Errorf("use = %v, result = %v", use, res)
	}
	empty := msgs[2].Content[1].(map[string]any)["toolResult"].(map[string]any)["content"].([]any)
	if empty[0].(map[string]any)["text"] != "(no tool output)" {
		t.Errorf("empty result = %v", empty)
	}
}

// Thinking is asked only of Claude models; others keep their defaults.
func TestThinkingOnlyForClaude(t *testing.T) {
	if thinkingBudget("amazon.nova-pro-v1:0", "high") != 0 || thinkingBudget(claude, "off") != 0 || thinkingBudget(claude, "") != 0 {
		t.Error("budget where none belongs")
	}
	p := New(Config{})
	if pl := p.buildPayload(agent.Request{Model: "amazon.nova-pro-v1:0", ThinkingLevel: "high", Messages: []agent.Message{agent.NewUserText("x")}}); pl["additionalModelRequestFields"] != nil || pl["inferenceConfig"] != nil {
		t.Errorf("payload = %v", pl)
	}
}

// Failures before and inside the stream are classified like any other
// provider's; stop reasons map onto malachi's.
func TestFailuresAndStops(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   []byte
		kind   agent.ErrorKind
		stop   agent.StopReason
	}{
		{403, []byte(`{"message":"The security token included in the request is invalid."}`), agent.ErrorAuth, agent.StopError},
		{429, []byte(`{"message":"Too many requests, please wait before trying again."}`), agent.ErrorRateLimit, agent.StopError},
		{400, []byte(`{"message":"Input is too long for requested model."}`), agent.ErrorContextLimit, agent.StopError},
		{200, join(ev("messageStart", `{}`), exception("throttlingException", "slow down")), agent.ErrorRateLimit, agent.StopError},
		{200, join(ev("messageStart", `{}`), exception("internalServerException", "oops")), agent.ErrorServer, agent.StopError},
		{200, join(ev("contentBlockDelta", `{"delta":{"text":"x"}}`), ev("messageStop", `{"stopReason":"model_context_window_exceeded"}`)), agent.ErrorContextLimit, agent.StopError},
		{200, join(ev("contentBlockDelta", `{"delta":{"text":"x"}}`), ev("messageStop", `{"stopReason":"max_tokens"}`)), agent.ErrorNone, agent.StopLength},
		{200, join(ev("contentBlockDelta", `{"delta":{"text":"x"}}`), ev("messageStop", `{"stopReason":"end_turn"}`)), agent.ErrorNone, agent.StopStop},
		{200, ev("contentBlockDelta", `{"delta":{"text":"x"}}`), agent.ErrorNetwork, agent.StopError},
	} {
		srv := server(t, tc.status, tc.body, nil)
		msg := run(New(Config{BaseURL: srv.URL, MaxRetries: -1}), agent.Request{Model: claude, Messages: []agent.Message{agent.NewUserText("hi")}})
		if got := agent.Classify(msg); got != tc.kind || msg.StopReason != tc.stop {
			t.Errorf("%d %s: %s/%s, want %s/%s (%s)", tc.status, strings.TrimSpace(string(tc.body[min(len(tc.body), 40):min(len(tc.body), 80)])), got, msg.StopReason, tc.kind, tc.stop, msg.ErrorMessage)
		}
		// Only a stream that was accepted can die.
		if died := agent.StreamDied(msg); died != (tc.status == 200 && tc.kind.Retryable()) {
			t.Errorf("%d %s: died %v", tc.status, tc.kind, died)
		}
	}
}
