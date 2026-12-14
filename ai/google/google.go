// Package google implements Google's Gemini API (generateContent, streamed
// as server-sent events) over raw net/http: Google AI Studio itself, and
// gateways that serve it, such as OpenCode Go for its Gemini models.
// https://ai.google.dev/api/generate-content
package google

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/sse"
)

// API is the value recorded in AssistantMessage.API, as Pi names it.
const API = "google-generative-ai"

// skipSignature stands in for a thought signature Gemini never issued, on a
// function call another provider made: Gemini 3 refuses a function call in
// the turn in progress without one, and documents this value to accept it.
const skipSignature = "skip_thought_signature_validator"

// Config configures one Gemini endpoint.
type Config struct {
	Name    string // provider name recorded on messages
	BaseURL string // e.g. https://generativelanguage.googleapis.com/v1beta
	APIKey  string // sent as x-goog-api-key
	Headers map[string]string
	// SessionHeader, if set, carries agent.Request.SessionID on every
	// request (e.g. "x-opencode-session").
	SessionHeader  string
	UserAgent      string // default "malachi"
	MaxTokens      int    // maxOutputTokens; 0 omits it
	SupportsImages bool
	// TakesImages, when set, is asked at each request in place of
	// SupportsImages, for an answer that can change: the model list that
	// says so may arrive after the provider is made.
	TakesImages   func() bool
	MaxRetries    int           // default 3; negative disables retries
	MaxRetryDelay time.Duration // default 30s
	HTTPClient    *http.Client  // default: no overall timeout (streams are long)
}

// Provider streams Gemini responses.
type Provider struct{ cfg Config }

// New returns a provider for cfg.
func New(cfg Config) *Provider {
	if cfg.Name == "" {
		cfg.Name = "google"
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

		headers := map[string]string{}
		for k, v := range p.cfg.Headers {
			headers[k] = v
		}
		if p.cfg.APIKey != "" {
			headers["x-goog-api-key"] = p.cfg.APIKey
		}
		extra := http.Header{"Accept": {"text/event-stream"}}
		if p.cfg.SessionHeader != "" && req.SessionID != "" {
			extra.Set(p.cfg.SessionHeader, req.SessionID)
		}
		client := ai.JSONClient{
			BaseURL: p.cfg.BaseURL, Headers: headers, UserAgent: p.cfg.UserAgent,
			MaxRetries: p.cfg.MaxRetries, MaxRetryDelay: p.cfg.MaxRetryDelay, HTTPClient: p.cfg.HTTPClient,
		}
		path := "/models/" + url.PathEscape(req.Model) + ":streamGenerateContent?alt=sse"
		resp, err := client.Open(ctx, path, p.buildPayload(req), extra)
		if err != nil {
			failRequest(ctx, b, err)
			return
		}
		defer resp.Body.Close()
		parseStream(ctx, resp.Body, b)
	}
}

// ---- request ----

func (p *Provider) buildPayload(req agent.Request) map[string]any {
	payload := map[string]any{"contents": toContents(req.Messages, p.images())}
	if req.System != "" {
		payload["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": req.System}}}
	}
	if len(req.Tools) > 0 {
		decls := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			// parametersJsonSchema takes JSON Schema as it is; "parameters"
			// takes only Google's OpenAPI subset of it.
			decls = append(decls, map[string]any{"name": t.Name, "description": t.Description, "parametersJsonSchema": params})
		}
		payload["tools"] = []any{map[string]any{"functionDeclarations": decls}}
		if req.ToolChoice == agent.ToolChoiceNone {
			payload["toolConfig"] = map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
		}
	}
	gen := map[string]any{}
	if limit := agent.OutputLimit(req.MaxTokens, p.cfg.MaxTokens); limit > 0 {
		gen["maxOutputTokens"] = limit
	}
	if level := thinkingLevel(req.ThinkingLevel); level != "" {
		gen["thinkingConfig"] = map[string]any{"thinkingLevel": level, "includeThoughts": true}
	}
	if len(gen) > 0 {
		payload["generationConfig"] = gen
	}
	return payload
}

// thinkingLevel maps malachi's levels onto Gemini's low, medium and high.
// Gemini 3 cannot turn thinking off, so "off" asks for the least. An empty
// level leaves the model's default.
func thinkingLevel(level string) string {
	switch level {
	case "":
		return ""
	case "off", "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	default:
		return "high"
	}
}

type content struct {
	Role  string `json:"role"`
	Parts []any  `json:"parts"`
}

// toContents turns the transcript into Gemini's contents: user and model
// turns, with tool results as functionResponse parts of a user turn.
// Adjacent turns of the same role are merged, as Gemini wants a model turn's
// function calls answered by one user turn.
func toContents(messages []agent.Message, vision bool) []content {
	var out []content
	add := func(role string, parts ...any) {
		if len(parts) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Parts = append(out[n-1].Parts, parts...)
			return
		}
		out = append(out, content{Role: role, Parts: parts})
	}

	// The function calls of the turn in progress, the assistant messages
	// after the last user message, need thought signatures.
	currentTurn := 0
	for i, m := range messages {
		if _, ok := m.(*agent.UserMessage); ok {
			currentTurn = i + 1
		}
	}

	for i, m := range messages {
		switch v := m.(type) {
		case *agent.UserMessage:
			if v.Content.Blocks == nil {
				add("user", textPart(v.Content.Text))
				continue
			}
			add("user", blockParts(v.Content.Blocks, vision)...)

		case *agent.AssistantMessage:
			// Signatures are Gemini's own; another provider's mean nothing
			// to it, and neither does its reasoning.
			native := v.API == API
			var parts []any
			for _, c := range v.Content {
				switch c := c.(type) {
				case *agent.TextContent:
					if c.Text == "" {
						continue
					}
					part := map[string]any{"text": c.Text}
					if native && c.TextSignature != "" {
						part["thoughtSignature"] = c.TextSignature
					}
					parts = append(parts, part)
				case *agent.ThinkingContent:
					if native && c.Thinking != "" {
						part := map[string]any{"text": c.Thinking, "thought": true}
						if c.ThinkingSignature != "" {
							part["thoughtSignature"] = c.ThinkingSignature
						}
						parts = append(parts, part)
					}
				case *agent.ToolCall:
					call := map[string]any{"name": c.Name, "args": c.Arguments}
					if c.ID != "" {
						call["id"] = c.ID
					}
					part := map[string]any{"functionCall": call}
					switch {
					case native && c.ThoughtSignature != "":
						part["thoughtSignature"] = c.ThoughtSignature
					case !native && i >= currentTurn:
						part["thoughtSignature"] = skipSignature
					}
					parts = append(parts, part)
				}
			}
			add("model", parts...)

		case *agent.ToolResultMessage:
			var texts []string
			var imgs []any
			for _, c := range v.Content {
				switch c := c.(type) {
				case *agent.TextContent:
					texts = append(texts, c.Text)
				case *agent.ImageContent:
					if vision {
						imgs = append(imgs, imagePart(c))
					}
				}
			}
			text := strings.Join(texts, "\n")
			if text == "" {
				text = "(no tool output)"
				if len(imgs) > 0 {
					text = "(see the attached image)"
				}
			}
			key := "output"
			if v.IsError {
				key = "error"
			}
			resp := map[string]any{"name": v.ToolName, "response": map[string]any{key: text}}
			if v.ToolCallID != "" {
				resp["id"] = v.ToolCallID
			}
			add("user", append([]any{map[string]any{"functionResponse": resp}}, imgs...)...)

		default:
			if text := agent.MessageText(m); text != "" {
				add("user", textPart(text))
			}
		}
	}
	return out
}

func textPart(text string) any { return map[string]any{"text": text} }

func imagePart(img *agent.ImageContent) any {
	return map[string]any{"inlineData": map[string]any{"mimeType": img.MimeType, "data": img.Data}}
}

func blockParts(blocks []agent.Content, vision bool) []any {
	var parts []any
	omitted := false
	for _, c := range blocks {
		switch c := c.(type) {
		case *agent.TextContent:
			if c.Text != "" {
				parts = append(parts, textPart(c.Text))
			}
		case *agent.ImageContent:
			if vision {
				parts = append(parts, imagePart(c))
			} else {
				omitted = true
			}
		}
	}
	if omitted {
		parts = append(parts, textPart("(image omitted: model does not accept images)"))
	}
	return parts
}

// ---- response ----

type chunk struct {
	Candidates []struct {
		Content struct {
			Parts []part `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata json.RawMessage `json:"usageMetadata"`
	ModelVersion  string          `json:"modelVersion"`
	ResponseID    string          `json:"responseId"`
	Error         json.RawMessage `json:"error"`
}

type part struct {
	Text             *string `json:"text"`
	Thought          bool    `json:"thought"`
	ThoughtSignature string  `json:"thoughtSignature"`
	FunctionCall     *struct {
		ID   string         `json:"id"`
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"functionCall"`
}

func parseStream(ctx context.Context, body io.Reader, b *ai.Builder) {
	msg := b.Message()
	r := sse.NewReader(body)
	finish := ""
	calls := 0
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
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			b.Error(agent.StopError, "Provider returned invalid JSON chunk: "+clip(data, 200))
			return
		}
		if len(c.Error) > 0 && string(c.Error) != "null" {
			text := ai.ErrorText(`{"error":` + string(c.Error) + `}`)
			diagnose(b, agent.DiagnosticStreamError, "StreamError", text, errorStatus(c.Error))
			b.Error(agent.StopError, "Provider stream error: "+text)
			return
		}
		if c.ResponseID != "" && msg.ResponseID == "" {
			msg.ResponseID = c.ResponseID
		}
		if c.ModelVersion != "" && msg.ResponseModel == "" && c.ModelVersion != msg.Model {
			msg.ResponseModel = c.ModelVersion
		}
		if len(c.UsageMetadata) > 0 {
			msg.Usage = usage(c.UsageMetadata)
		}
		if c.PromptFeedback != nil && c.PromptFeedback.BlockReason != "" && len(c.Candidates) == 0 {
			b.Error(agent.StopError, "Prompt blocked by provider: "+c.PromptFeedback.BlockReason)
			return
		}
		if len(c.Candidates) == 0 {
			continue
		}
		cand := c.Candidates[0]
		for _, pt := range cand.Content.Parts {
			switch {
			case pt.FunctionCall != nil:
				calls++
				id := pt.FunctionCall.ID
				if id == "" {
					id = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), calls)
				}
				idx := b.ToolCallStart(id, pt.FunctionCall.Name)
				b.ToolCall(idx).ThoughtSignature = pt.ThoughtSignature
				args := pt.FunctionCall.Args
				if args == nil {
					args = map[string]any{}
				}
				raw, _ := json.Marshal(args)
				b.ToolCallDelta(idx, string(raw))
				b.ToolCallEnd(idx)
			case pt.Text != nil && pt.Thought:
				b.Thinking(*pt.Text)
				if pt.ThoughtSignature != "" {
					b.SetThinkingSignature(pt.ThoughtSignature)
				}
			case pt.Text != nil:
				b.Text(*pt.Text)
				if pt.ThoughtSignature != "" {
					if t, ok := msg.Content[len(msg.Content)-1].(*agent.TextContent); ok {
						t.TextSignature = pt.ThoughtSignature
					}
				}
			case pt.ThoughtSignature != "":
				// A signature on an empty part belongs to the text before it.
				if n := len(msg.Content); n > 0 {
					if t, ok := msg.Content[n-1].(*agent.TextContent); ok && t.TextSignature == "" {
						t.TextSignature = pt.ThoughtSignature
					}
				}
			}
		}
		if cand.FinishReason != "" {
			finish = cand.FinishReason
		}
	}

	if b.Stopped() {
		return
	}
	if ctx.Err() != nil {
		b.Error(agent.StopAborted, "Operation aborted")
		return
	}
	switch finish {
	case "":
		b.Error(agent.StopError, "Provider stream ended before completion")
	case "STOP":
		b.Done(agent.StopStop)
	case "MAX_TOKENS":
		b.Done(agent.StopLength)
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY":
		b.Error(agent.StopError, "Response blocked by provider: "+finish)
	default:
		// MALFORMED_FUNCTION_CALL, UNEXPECTED_TOOL_CALL, OTHER, ...
		b.Error(agent.StopError, "Provider stopped: "+finish)
	}
}

// usage reads usageMetadata. Gemini counts cached tokens inside the prompt
// and thoughts apart from the reply; malachi's Input excludes cache, and its
// Output includes reasoning.
func usage(raw json.RawMessage) agent.Usage {
	var m struct {
		Prompt     int64 `json:"promptTokenCount"`
		Cached     int64 `json:"cachedContentTokenCount"`
		Candidates int64 `json:"candidatesTokenCount"`
		Thoughts   int64 `json:"thoughtsTokenCount"`
		ToolPrompt int64 `json:"toolUsePromptTokenCount"`
	}
	_ = json.Unmarshal(raw, &m)
	u := agent.Usage{
		Input:     m.Prompt + m.ToolPrompt - m.Cached,
		CacheRead: m.Cached,
		Output:    m.Candidates + m.Thoughts,
	}
	if m.Thoughts > 0 {
		t := m.Thoughts
		u.Reasoning = &t
	}
	u.TotalTokens = u.Input + u.CacheRead + u.Output
	if c, ok := ai.GatewayCost(raw); ok {
		u.Cost.Total = c
	}
	return u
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

// diagnose records why a request failed, in the shape agent.Classify reads.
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

// errorStatus is Google's status name for an error (RESOURCE_EXHAUSTED,
// ...), else OpenCode's error type.
func errorStatus(raw json.RawMessage) string {
	var e struct {
		Status string `json:"status"`
		Type   string `json:"type"`
	}
	_ = json.Unmarshal(raw, &e)
	if e.Status != "" {
		return e.Status
	}
	return e.Type
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// images reports whether the model takes images: TakesImages when set,
// else SupportsImages.
func (p *Provider) images() bool {
	if p.cfg.TakesImages != nil {
		return p.cfg.TakesImages()
	}
	return p.cfg.SupportsImages
}
