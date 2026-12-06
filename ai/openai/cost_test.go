package openai

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

// The usage objects below were recorded: OpenRouter's from amazon/ergo-1.0
// on /chat/completions, OpenCode Go's from gpt-6-luna on /responses.
const (
	openRouterUsage = `{"prompt_tokens":51,"completion_tokens":42,"total_tokens":93,"cost":0.0001593,"is_byok":false,` +
		`"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0,"audio_tokens":0,"video_tokens":0},` +
		`"cost_details":{"upstream_inference_cost":0.0001593,"upstream_inference_prompt_cost":4.59e-05,"upstream_inference_completions_cost":0.0001134},` +
		`"completion_tokens_details":{"reasoning_tokens":40,"image_tokens":0,"audio_tokens":0}}`
	openCodeUsage = `{"input_tokens":9,"output_tokens":5,"total_tokens":14,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},` +
		`"output_tokens_details":{"reasoning_tokens":0},"cost":0,"opencode":{"billing_source":"go","list_cost":3.4e-06,"allowance":1.36e-05,` +
		`"tokens":{"input":9,"output":5,"reasoning":0,"cache_read":0,"cache_write_5m":0,"cache_write_1h":0}}}`
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// A chat stream's usage carries the gateway's cost: OpenRouter's charge,
// and with the user's own key OpenRouter's fee plus the provider's charge.
func TestChatUsageCost(t *testing.T) {
	for name, tc := range map[string]struct {
		usage string
		want  float64
	}{
		"openrouter": {openRouterUsage, 0.0001593},
		"byok":       {`{"prompt_tokens":10,"completion_tokens":2,"cost":0.00001,"is_byok":true,"cost_details":{"upstream_inference_cost":0.0002}}`, 0.00021},
		"opencode":   {`{"prompt_tokens":10,"completion_tokens":2,"cost":0,"opencode":{"list_cost":0.0005}}`, 0.0005},
		"none":       {`{"prompt_tokens":10,"completion_tokens":2}`, 0},
	} {
		body := sseBody(`{"id":"c1","choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`{"id":"c1","choices":[],"usage":`+tc.usage+`}`, "[DONE]")
		srv := server(t, 200, body, nil)
		msg := final(t, collect(New(Config{BaseURL: srv.URL + "/v1"}), agent.Request{Model: "m", Messages: []agent.Message{agent.NewUserText("hi")}}))
		if !near(msg.Usage.Cost.Total, tc.want) {
			t.Errorf("%s: cost = %g, want %g", name, msg.Usage.Cost.Total, tc.want)
		}
	}
	// The recorded OpenRouter usage keeps its token counts too.
	body := sseBody(`{"id":"c1","choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `{"id":"c1","choices":[],"usage":`+openRouterUsage+`}`, "[DONE]")
	msg := final(t, collect(New(Config{BaseURL: server(t, 200, body, nil).URL + "/v1"}), agent.Request{Model: "m", Messages: []agent.Message{agent.NewUserText("hi")}}))
	if u := msg.Usage; u.Input != 51 || u.Output != 42 || u.Reasoning == nil || *u.Reasoning != 40 {
		t.Errorf("usage = %+v", u)
	}
}

// A Responses stream's usage carries OpenCode's list price.
func TestResponsesUsageCost(t *testing.T) {
	var usage map[string]any
	if err := jsonUnmarshal(openCodeUsage, &usage); err != nil {
		t.Fatal(err)
	}
	g := &gateway{chat: func(w http.ResponseWriter) { w.WriteHeader(500) }, responses: responsesSSE(
		map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1"}},
		map[string]any{"type": "response.output_text.delta", "delta": "ok"},
		map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_1", "model": "gpt-6-luna", "status": "completed", "usage": usage}},
	)}
	srv := g.serve(t)
	p := New(Config{BaseURL: srv.URL + "/v1", WireAPI: WireAPIResponses})
	msg := final(t, collect(p, agent.Request{Model: "gpt-6-luna", Messages: []agent.Message{agent.NewUserText("hi")}}))
	if !near(msg.Usage.Cost.Total, 3.4e-06) || msg.Usage.Input != 9 || msg.Usage.Output != 5 {
		t.Errorf("usage = %+v", msg.Usage)
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
