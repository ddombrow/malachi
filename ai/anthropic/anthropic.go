// Package anthropic implements Anthropic's Messages API (/messages, streamed
// as server-sent events) over raw net/http: Anthropic itself, and gateways
// that serve it, such as OpenCode Go and Console for their Claude, Qwen and
// MiniMax models.
// https://platform.claude.com/docs/en/api/messages/create
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/sse"
)

// API is the value recorded in AssistantMessage.API, as Pi names it.
const API = "anthropic-messages"

const (
	// defaultVersion is the anthropic-version header sent when Config.Headers
	// does not set one. Every Messages endpoint accepts it.
	defaultVersion = "2023-06-01"
	// defaultMaxTokens is sent when neither the request nor the provider sets
	// a cap: Anthropic requires max_tokens on every request.
	defaultMaxTokens = 16_384
)

// Config configures one Anthropic Messages endpoint.
type Config struct {
	Name    string // provider name recorded on messages
	BaseURL string // e.g. https://api.anthropic.com/v1
	APIKey  string // sent as x-api-key
	Headers map[string]string
	// SessionHeader, if set, carries agent.Request.SessionID on every
	// request (e.g. "x-opencode-session").
	SessionHeader  string
	UserAgent      string // default "malachi"
	MaxTokens      int    // default 16384
	SupportsImages bool
	// TakesImages, when set, is asked at each request in place of
	// SupportsImages, for an answer that can change: the model list that
	// says so may arrive after the provider is made.
	TakesImages   func() bool
	MaxRetries    int           // default 3; negative disables retries
	MaxRetryDelay time.Duration // default 30s
	HTTPClient    *http.Client  // default: no overall timeout (streams are long)
}

// Provider streams Anthropic Messages responses.
type Provider struct{ cfg Config }

// New returns a provider for cfg.
func New(cfg Config) *Provider {
	if cfg.Name == "" {
		cfg.Name = "anthropic"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	return &Provider{cfg: cfg}
}

var _ agent.Provider = (*Provider)(nil)

// Stream sends req and streams the reply.
func (p *Provider) Stream(ctx context.Context, req agent.Request) iter.Seq[agent.AssistantEvent] {
	return func(yield func(agent.AssistantEvent) bool) {
		msg := agent.NewAssistantMessage(req.Model)
		msg.API, msg.Provider = API, p.cfg.Name
		b := ai.NewBuilder(msg, yield)

		headers := map[string]string{"anthropic-version": defaultVersion}
		if p.cfg.APIKey != "" {
			headers["x-api-key"] = p.cfg.APIKey
		}
		for k, v := range p.cfg.Headers {
			headers[k] = v
		}
		extra := http.Header{"Accept": {"text/event-stream"}}
		if p.cfg.SessionHeader != "" && req.SessionID != "" {
			extra.Set(p.cfg.SessionHeader, req.SessionID)
		}
		client := ai.JSONClient{
			BaseURL: p.cfg.BaseURL, Headers: headers, UserAgent: p.cfg.UserAgent,
			MaxRetries: p.cfg.MaxRetries, MaxRetryDelay: p.cfg.MaxRetryDelay, HTTPClient: p.cfg.HTTPClient,
		}
		resp, err := client.Open(ctx, "/messages", p.buildPayload(req), extra)
		if err != nil {
			failRequest(ctx, b, err)
			return
		}
		defer resp.Body.Close()
		parseStream(ctx, resp.Body, b)
	}
}

// ---- request ----

func ephemeralCache() map[string]any { return map[string]any{"type": "ephemeral"} }

func (p *Provider) buildPayload(req agent.Request) map[string]any {
	maxTokens := agent.OutputLimit(req.MaxTokens, p.cfg.MaxTokens)
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	msgs := toMessages(req.Messages, p.images())
	markLastUserCache(msgs)
	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"stream":     true,
		"messages":   msgs,
	}
	if req.System != "" {
		payload["system"] = []any{map[string]any{
			"type":          "text",
			"text":          req.System,
			"cache_control": ephemeralCache(),
		}}
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": params,
			})
		}
		payload["tools"] = tools
		if req.ToolChoice == agent.ToolChoiceNone {
			payload["tool_choice"] = map[string]any{"type": "none"}
		}
	}
	if level := req.ThinkingLevel; level != "" && level != "off" && level != "none" {
		if isAdaptiveClaude(req.Model) {
			payload["thinking"] = map[string]any{"type": "adaptive", "display": "summarized"}
			if effort := adaptiveEffort(req.Model, level); effort != "" {
				payload["output_config"] = map[string]any{"effort": effort}
			}
		} else if budget := thinkingBudget(level); budget > 0 {
			payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
			// Thinking counts toward max_tokens; leave room for the reply.
			if maxTokens < budget+8192 {
				payload["max_tokens"] = budget + 8192
			}
		}
	}
	return payload
}

// isAdaptiveClaude reports whether model uses Anthropic's adaptive thinking
// (Claude 4.6 and later, including Claude 5, 5.5, Fable and Mythos). Claude
// 4.5 and earlier reject type:"adaptive", while Claude 4.7 and later reject
// type:"enabled" with budget_tokens.
func isAdaptiveClaude(model string) bool {
	m := strings.ToLower(model)
	if !strings.Contains(m, "claude") {
		return false
	}
	// Legacy models that only accept manual budget_tokens thinking.
	for _, legacy := range []string{"-3-", "-3.", "-4-0", "-4-1", "-4-5", "-4.0", "-4.1", "-4.5", "claude-4-"} {
		if strings.Contains(m, legacy) {
			return false
		}
	}
	return true
}

// adaptiveEffort maps malachi's thinking levels onto Anthropic's
// output_config.effort values. Claude 4.6 has no xhigh, so xhigh maps to max
// there.
func adaptiveEffort(model, level string) string {
	switch level {
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		m := strings.ToLower(model)
		if strings.Contains(m, "4-6") || strings.Contains(m, "4.6") {
			return "max"
		}
		return "xhigh"
	case "max":
		return "max"
	}
	return ""
}

// thinkingBudget is the manual extended-thinking budget for models that take
// thinking:{type:"enabled", budget_tokens:N}.
func thinkingBudget(level string) int {
	switch level {
	case "minimal":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh", "max":
		return 32768
	}
	return 0
}

type message struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

// toMessages turns the transcript into Anthropic's alternating user/assistant
// messages. Tool results are tool_result blocks in a user message, and
// adjacent messages of the same role are merged.
func toMessages(messages []agent.Message, vision bool) []message {
	var out []message
	add := func(role string, blocks ...any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, message{Role: role, Content: blocks})
	}
	for _, m := range messages {
		switch v := m.(type) {
		case *agent.UserMessage:
			if v.Content.Blocks == nil {
				if v.Content.Text != "" {
					add("user", textBlock(v.Content.Text))
				}
				continue
			}
			add("user", contentBlocks(v.Content.Blocks, vision)...)

		case *agent.AssistantMessage:
			// Thinking signatures belong to the API that issued them.
			native := v.API == API
			var blocks []any
			for _, c := range v.Content {
				switch c := c.(type) {
				case *agent.TextContent:
					if c.Text != "" {
						blocks = append(blocks, textBlock(c.Text))
					}
				case *agent.ThinkingContent:
					if !native || c.ThinkingSignature == "" {
						continue
					}
					if c.Redacted {
						blocks = append(blocks, map[string]any{"type": "redacted_thinking", "data": c.ThinkingSignature})
					} else {
						blocks = append(blocks, map[string]any{"type": "thinking", "thinking": c.Thinking, "signature": c.ThinkingSignature})
					}
				case *agent.ToolCall:
					input := c.Arguments
					if input == nil {
						input = map[string]any{}
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    toolUseID(c.ID),
						"name":  c.Name,
						"input": input,
					})
				}
			}
			add("assistant", blocks...)

		case *agent.ToolResultMessage:
			var content []any
			for _, c := range v.Content {
				switch c := c.(type) {
				case *agent.TextContent:
					if c.Text != "" {
						content = append(content, textBlock(c.Text))
					}
				case *agent.ImageContent:
					if blk := imageBlock(c); vision && blk != nil {
						content = append(content, blk)
					}
				}
			}
			if len(content) == 0 {
				content = []any{textBlock("(no tool output)")}
			}
			blk := map[string]any{
				"type":        "tool_result",
				"tool_use_id": toolUseID(v.ToolCallID),
				"content":     content,
			}
			if v.IsError {
				blk["is_error"] = true
			}
			add("user", blk)

		default:
			if text := agent.MessageText(m); text != "" {
				add("user", textBlock(text))
			}
		}
	}
	return out
}

// markLastUserCache places an ephemeral cache breakpoint on the last
// cacheable content block of the last user message so multi-turn histories
// reuse the cached prefix.
func markLastUserCache(msgs []message) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		for j := len(msgs[i].Content) - 1; j >= 0; j-- {
			if blk, ok := msgs[i].Content[j].(map[string]any); ok {
				switch blk["type"] {
				case "text", "tool_result", "image":
					blk["cache_control"] = ephemeralCache()
					return
				}
			}
		}
	}
}

// toolUseID makes an id Anthropic accepts (^[a-zA-Z0-9_-]+$), the same for a
// call and its result.
func toolUseID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if s == "" {
		return "call"
	}
	return s
}

func textBlock(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

// imageBlock is an image in a format Anthropic accepts, else nil.
func imageBlock(img *agent.ImageContent) map[string]any {
	mt := img.MimeType
	if mt == "image/jpg" {
		mt = "image/jpeg"
	}
	switch mt {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		return nil
	}
	return map[string]any{
		"type":   "image",
		"source": map[string]any{"type": "base64", "media_type": mt, "data": img.Data},
	}
}

func contentBlocks(blocks []agent.Content, vision bool) []any {
	var out []any
	omitted := false
	for _, c := range blocks {
		switch c := c.(type) {
		case *agent.TextContent:
			if c.Text != "" {
				out = append(out, textBlock(c.Text))
			}
		case *agent.ImageContent:
			if blk := imageBlock(c); vision && blk != nil {
				out = append(out, blk)
			} else {
				omitted = true
			}
		}
	}
	if omitted {
		out = append(out, textBlock("(image omitted: model does not accept images)"))
	}
	return out
}

// ---- response ----

type streamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		ID    string          `json:"id"`
		Model string          `json:"model"`
		Usage json.RawMessage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		Data      string          `json:"data"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage json.RawMessage `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func parseStream(ctx context.Context, body io.Reader, b *ai.Builder) {
	msg := b.Message()
	r := sse.NewReader(body)
	tools := map[int]int{} // Anthropic content index -> msg.Content index
	stop := ""
	gotStop := false
	for !b.Stopped() {
		ev, err := r.Next()
		if err != nil {
			if err == io.EOF {
				break
			}
			if ctx.Err() != nil {
				b.Error(agent.StopAborted, "Operation aborted")
			} else {
				diagnoseNetwork(b, err)
				b.Error(agent.StopError, "stream read: "+err.Error())
			}
			return
		}
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			continue
		}
		var e streamEvent
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			b.Error(agent.StopError, "Provider returned invalid JSON chunk: "+clip(data, 200))
			return
		}
		typ := e.Type
		if typ == "" {
			typ = ev.Event
		}
		switch typ {
		case "message_start":
			if m := e.Message; m != nil {
				if m.ID != "" && msg.ResponseID == "" {
					msg.ResponseID = m.ID
				}
				if m.Model != "" && msg.ResponseModel == "" && m.Model != msg.Model {
					msg.ResponseModel = m.Model
				}
				if len(m.Usage) > 0 {
					mergeUsage(&msg.Usage, m.Usage)
				}
			}
		case "content_block_start":
			blk := e.ContentBlock
			if blk == nil {
				continue
			}
			switch blk.Type {
			case "text":
				if blk.Text != "" {
					b.Text(blk.Text)
				}
			case "thinking":
				b.OpenThinking()
				b.Thinking(blk.Thinking)
				if blk.Signature != "" {
					b.SetThinkingSignature(blk.Signature)
				}
			case "redacted_thinking":
				b.Thinking("[redacted]")
				if th, ok := msg.Content[len(msg.Content)-1].(*agent.ThinkingContent); ok {
					th.Redacted, th.ThinkingSignature = true, blk.Data
				}
			case "tool_use":
				idx := b.ToolCallStart(blk.ID, blk.Name)
				tools[e.Index] = idx
				if raw := strings.TrimSpace(string(blk.Input)); raw != "" && raw != "{}" && raw != "null" {
					b.ToolCallDelta(idx, raw)
				}
			}
		case "content_block_delta":
			d := e.Delta
			if d == nil {
				continue
			}
			switch d.Type {
			case "text_delta":
				b.Text(d.Text)
			case "thinking_delta":
				b.Thinking(d.Thinking)
			case "signature_delta":
				if d.Signature != "" {
					appendThinkingSignature(msg, d.Signature)
				}
			case "input_json_delta":
				if idx, ok := tools[e.Index]; ok {
					b.ToolCallDelta(idx, d.PartialJSON)
				}
			}
		case "content_block_stop":
			if idx, ok := tools[e.Index]; ok {
				b.ToolCallEnd(idx)
			}
		case "message_delta":
			if e.Delta != nil && e.Delta.StopReason != "" {
				stop = e.Delta.StopReason
			}
			if len(e.Usage) > 0 {
				mergeUsage(&msg.Usage, e.Usage)
			}
		case "message_stop":
			gotStop = true
		case "error":
			code, text := "", "stream error"
			if e.Error != nil {
				code = e.Error.Type
				if e.Error.Message != "" {
					text = e.Error.Message
				}
				if code != "" && text != code {
					text = fmt.Sprintf("%s: %s", code, text)
				}
			}
			diagnose(b, agent.DiagnosticStreamError, "StreamError", text, code)
			b.Error(agent.StopError, "Provider stream error: "+text)
			return
		}
		if gotStop {
			break
		}
	}

	if b.Stopped() {
		return
	}
	if ctx.Err() != nil {
		b.Error(agent.StopAborted, "Operation aborted")
		return
	}
	switch stop {
	case "":
		b.Error(agent.StopError, "Provider stream ended before completion")
	case "end_turn", "stop_sequence", "pause_turn":
		b.Done(agent.StopStop)
	case "tool_use":
		b.Done(agent.StopToolUse)
	case "max_tokens":
		b.Done(agent.StopLength)
	case "model_context_window_exceeded":
		diagnose(b, agent.DiagnosticHTTPError, stop, "model context window exceeded", 400)
		b.Error(agent.StopError, "Provider stopped: the context window is full")
	case "refusal":
		b.Error(agent.StopError, "Response blocked by provider: refusal")
	default:
		b.Error(agent.StopError, "Provider stopped: "+stop)
	}
}

func appendThinkingSignature(msg *agent.AssistantMessage, sig string) {
	if n := len(msg.Content); n > 0 {
		if th, ok := msg.Content[n-1].(*agent.ThinkingContent); ok {
			th.ThinkingSignature += sig
		}
	}
}

// mergeUsage folds Anthropic's message_start and message_delta usage objects
// into u. Anthropic reports input_tokens excluding cache, matching agent.Usage.
func mergeUsage(u *agent.Usage, raw json.RawMessage) {
	var m struct {
		Input         *int64 `json:"input_tokens"`
		Output        *int64 `json:"output_tokens"`
		CacheRead     *int64 `json:"cache_read_input_tokens"`
		CacheWrite    *int64 `json:"cache_creation_input_tokens"`
		CacheCreation *struct {
			Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
		} `json:"cache_creation"`
		OutputDetails *struct {
			ThinkingTokens int64 `json:"thinking_tokens"`
		} `json:"output_tokens_details"`
	}
	_ = json.Unmarshal(raw, &m)
	if m.Input != nil {
		u.Input = *m.Input
	}
	if m.Output != nil {
		u.Output = *m.Output
	}
	if m.CacheRead != nil {
		u.CacheRead = *m.CacheRead
	}
	if m.CacheWrite != nil {
		u.CacheWrite = *m.CacheWrite
	}
	if m.CacheCreation != nil && m.CacheCreation.Ephemeral1h > 0 {
		v := m.CacheCreation.Ephemeral1h
		u.CacheWrite1h = &v
	}
	if m.OutputDetails != nil && m.OutputDetails.ThinkingTokens > 0 {
		v := m.OutputDetails.ThinkingTokens
		u.Reasoning = &v
	}
	u.TotalTokens = u.Input + u.CacheRead + u.CacheWrite + u.Output
	if c, ok := ai.GatewayCost(raw); ok {
		u.Cost.Total = c
	}
}

// ---- errors ----

func failRequest(ctx context.Context, b *ai.Builder, err error) {
	if ctx.Err() != nil {
		b.Error(agent.StopAborted, "Operation aborted")
		return
	}
	var he *ai.HTTPError
	if errors.As(err, &he) {
		diagnose(b, agent.DiagnosticHTTPError, "HTTPError", he.Body, he.Status)
	} else {
		diagnoseNetwork(b, err)
	}
	b.Error(agent.StopError, err.Error())
}

func diagnose(b *ai.Builder, typ, name, message string, code any) {
	if s, ok := code.(string); ok && s == "" {
		code = nil
	}
	msg := b.Message()
	msg.Diagnostics = append(msg.Diagnostics, agent.Diagnostic{
		Type:      typ,
		Timestamp: agent.NowMillis(),
		Error:     &agent.DiagnosticError{Name: name, Message: message, Code: code},
	})
}

func diagnoseNetwork(b *ai.Builder, err error) {
	name := "NetworkError"
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		name = agent.DiagnosticNameTimeout
	}
	diagnose(b, agent.DiagnosticNetworkError, name, err.Error(), nil)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (p *Provider) images() bool {
	if p.cfg.TakesImages != nil {
		return p.cfg.TakesImages()
	}
	return p.cfg.SupportsImages
}
