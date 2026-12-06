// Package bedrock implements Amazon Bedrock's Converse API, streamed
// (ConverseStream), over raw net/http. It authenticates with a Bedrock API
// key sent as a bearer token, so requests need no SigV4 signing.
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html
package bedrock

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
)

// API is the value recorded in AssistantMessage.API, as Pi names it.
const API = "bedrock-converse-stream"

// Config configures one Bedrock runtime endpoint.
type Config struct {
	Name           string // provider name recorded on messages
	BaseURL        string // e.g. https://bedrock-runtime.us-east-2.amazonaws.com
	APIKey         string // a Bedrock API key, sent as a bearer token
	Headers        map[string]string
	UserAgent      string // default "malachi"
	MaxTokens      int    // inferenceConfig.maxTokens; 0 leaves the model's default
	SupportsImages bool
	MaxRetries     int           // default 3; negative disables retries
	MaxRetryDelay  time.Duration // default 30s
	HTTPClient     *http.Client  // default: no overall timeout (streams are long)
}

// BaseURL is the Bedrock runtime endpoint for region.
func BaseURL(region string) string {
	return "https://bedrock-runtime." + region + ".amazonaws.com"
}

// Provider streams Converse responses.
type Provider struct{ cfg Config }

// New returns a provider for cfg.
func New(cfg Config) *Provider {
	if cfg.Name == "" {
		cfg.Name = "amazon-bedrock"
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

		client := ai.JSONClient{
			BaseURL: p.cfg.BaseURL, APIKey: p.cfg.APIKey, Headers: p.cfg.Headers, UserAgent: p.cfg.UserAgent,
			MaxRetries: p.cfg.MaxRetries, MaxRetryDelay: p.cfg.MaxRetryDelay, HTTPClient: p.cfg.HTTPClient,
		}
		// Model ids may be ARNs, with ':' and '/' in them.
		path := "/model/" + url.PathEscape(req.Model) + "/converse-stream"
		resp, err := client.Open(ctx, path, p.buildPayload(req), http.Header{"Accept": {"application/vnd.amazon.eventstream"}})
		if err != nil {
			failRequest(ctx, b, err)
			return
		}
		defer resp.Body.Close()
		if id := resp.Header.Get("x-amzn-requestid"); id != "" {
			msg.ResponseID = id
		}
		parseStream(ctx, resp.Body, b)
	}
}

// ---- request ----

func (p *Provider) buildPayload(req agent.Request) map[string]any {
	payload := map[string]any{"messages": toMessages(req.Messages, p.cfg.SupportsImages)}
	if req.System != "" {
		payload["system"] = []any{map[string]any{"text": req.System}}
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, map[string]any{"toolSpec": map[string]any{
				"name": t.Name, "description": t.Description, "inputSchema": map[string]any{"json": params},
			}})
		}
		// Converse has no "none": ToolChoiceNone still lets the model call
		// tools. The tools must stay, since the history may hold calls.
		payload["toolConfig"] = map[string]any{"tools": tools}
	}
	maxTokens := p.cfg.MaxTokens
	if budget := thinkingBudget(req.Model, req.ThinkingLevel); budget > 0 {
		payload["additionalModelRequestFields"] = map[string]any{
			"thinking": map[string]any{"type": "enabled", "budget_tokens": budget},
		}
		// The reply's limit counts the thinking, so it must leave room.
		maxTokens = max(maxTokens, budget+8192)
	}
	if maxTokens > 0 {
		payload["inferenceConfig"] = map[string]any{"maxTokens": maxTokens}
	}
	return payload
}

// thinkingBudget is the extended-thinking budget for a level, for Claude
// models, which take it in additionalModelRequestFields. Other models get
// none: each family spells reasoning its own way, if at all.
func thinkingBudget(model, level string) int {
	if !strings.Contains(model, "anthropic.claude") {
		return 0
	}
	switch level {
	case "minimal":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh":
		return 32768
	}
	return 0
}

type message struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

// toMessages turns the transcript into Converse's messages. Tool results
// are toolResult blocks in a user message, and adjacent messages of one role
// are merged, since Converse wants them to alternate.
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
			// Reasoning goes back only to the API that signed it.
			native := v.API == API
			var blocks []any
			for _, c := range v.Content {
				switch c := c.(type) {
				case *agent.TextContent:
					if strings.TrimSpace(c.Text) != "" {
						blocks = append(blocks, textBlock(c.Text))
					}
				case *agent.ThinkingContent:
					if !native {
						continue
					}
					if c.Redacted {
						blocks = append(blocks, map[string]any{"reasoningContent": map[string]any{"redactedContent": c.ThinkingSignature}})
					} else if c.Thinking != "" {
						rt := map[string]any{"text": c.Thinking}
						if c.ThinkingSignature != "" {
							rt["signature"] = c.ThinkingSignature
						}
						blocks = append(blocks, map[string]any{"reasoningContent": map[string]any{"reasoningText": rt}})
					}
				case *agent.ToolCall:
					input := c.Arguments
					if input == nil {
						input = map[string]any{}
					}
					blocks = append(blocks, map[string]any{"toolUse": map[string]any{
						"toolUseId": toolUseID(c.ID), "name": c.Name, "input": input,
					}})
				}
			}
			add("assistant", blocks...)

		case *agent.ToolResultMessage:
			var content []any
			for _, c := range v.Content {
				switch c := c.(type) {
				case *agent.TextContent:
					if strings.TrimSpace(c.Text) != "" {
						content = append(content, textBlock(c.Text))
					}
				case *agent.ImageContent:
					if b := imageBlock(c); vision && b != nil {
						content = append(content, b)
					}
				}
			}
			if len(content) == 0 {
				content = []any{textBlock("(no tool output)")}
			}
			status := "success"
			if v.IsError {
				status = "error"
			}
			add("user", map[string]any{"toolResult": map[string]any{
				"toolUseId": toolUseID(v.ToolCallID), "content": content, "status": status,
			}})

		default:
			if text := agent.MessageText(m); strings.TrimSpace(text) != "" {
				add("user", textBlock(text))
			}
		}
	}
	return out
}

// toolUseID makes an id Converse accepts ([a-zA-Z0-9_-]+, at most 64), the
// same for a call and its result.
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
		s = "call"
	}
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

func textBlock(text string) any { return map[string]any{"text": text} }

// imageBlock is an image in a format Converse takes, else nil.
func imageBlock(img *agent.ImageContent) any {
	format := strings.TrimPrefix(img.MimeType, "image/")
	switch format {
	case "jpg":
		format = "jpeg"
	case "png", "jpeg", "gif", "webp":
	default:
		return nil
	}
	return map[string]any{"image": map[string]any{"format": format, "source": map[string]any{"bytes": img.Data}}}
}

func contentBlocks(blocks []agent.Content, vision bool) []any {
	var out []any
	omitted := false
	for _, c := range blocks {
		switch c := c.(type) {
		case *agent.TextContent:
			if strings.TrimSpace(c.Text) != "" {
				out = append(out, textBlock(c.Text))
			}
		case *agent.ImageContent:
			if b := imageBlock(c); vision && b != nil {
				out = append(out, b)
			} else {
				omitted = true
			}
		}
	}
	if omitted {
		out = append(out, textBlock("(image omitted: model does not accept it)"))
	}
	return out
}

// ---- response ----

type event struct {
	ContentBlockIndex int `json:"contentBlockIndex"`
	Start             *struct {
		ToolUse *struct {
			ToolUseID string `json:"toolUseId"`
			Name      string `json:"name"`
		} `json:"toolUse"`
	} `json:"start"`
	Delta *struct {
		Text    *string `json:"text"`
		ToolUse *struct {
			Input string `json:"input"`
		} `json:"toolUse"`
		ReasoningContent *struct {
			Text            *string `json:"text"`
			Signature       string  `json:"signature"`
			RedactedContent string  `json:"redactedContent"`
		} `json:"reasoningContent"`
	} `json:"delta"`
	StopReason string `json:"stopReason"`
	Usage      *struct {
		Input      int64 `json:"inputTokens"`
		Output     int64 `json:"outputTokens"`
		CacheRead  int64 `json:"cacheReadInputTokens"`
		CacheWrite int64 `json:"cacheWriteInputTokens"`
	} `json:"usage"`
	Message string `json:"message"`
}

func parseStream(ctx context.Context, body io.Reader, b *ai.Builder) {
	msg := b.Message()
	fr := newFrameReader(body)
	tools := map[int]int{} // Converse block index -> content index
	stop := ""
	for !b.Stopped() {
		f, err := fr.next()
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
		var ev event
		if err := json.Unmarshal(f.payload, &ev); err != nil {
			b.Error(agent.StopError, "Provider returned an invalid event: "+clip(string(f.payload), 200))
			return
		}
		if f.headers[":message-type"] == "exception" || f.headers[":message-type"] == "error" {
			kind := f.headers[":exception-type"]
			if kind == "" {
				kind = f.headers[":error-code"]
			}
			text := ev.Message
			if text == "" {
				text = f.headers[":error-message"]
			}
			// Recorded as the HTTP status the exception stands for, so the
			// classification matches a refusal before the stream.
			diagnose(b, agent.DiagnosticHTTPError, kind, kind+": "+text, exceptionStatus(kind))
			b.Error(agent.StopError, "Provider stream error: "+kind+": "+text)
			return
		}
		switch f.headers[":event-type"] {
		case "contentBlockStart":
			if ev.Start != nil && ev.Start.ToolUse != nil {
				tools[ev.ContentBlockIndex] = b.ToolCallStart(ev.Start.ToolUse.ToolUseID, ev.Start.ToolUse.Name)
			}
		case "contentBlockDelta":
			d := ev.Delta
			switch {
			case d == nil:
			case d.Text != nil:
				b.Text(*d.Text)
			case d.ToolUse != nil:
				if idx, ok := tools[ev.ContentBlockIndex]; ok {
					b.ToolCallDelta(idx, d.ToolUse.Input)
				}
			case d.ReasoningContent != nil:
				rc := d.ReasoningContent
				switch {
				case rc.Text != nil:
					b.Thinking(*rc.Text)
				case rc.Signature != "":
					b.SetThinkingSignature(rc.Signature)
				case rc.RedactedContent != "":
					b.Thinking("[redacted]")
					if th, ok := msg.Content[len(msg.Content)-1].(*agent.ThinkingContent); ok {
						th.Redacted, th.ThinkingSignature = true, rc.RedactedContent
					}
				}
			}
		case "contentBlockStop":
			if idx, ok := tools[ev.ContentBlockIndex]; ok {
				b.ToolCallEnd(idx)
			}
		case "messageStop":
			stop = ev.StopReason
		case "metadata":
			if u := ev.Usage; u != nil {
				msg.Usage = agent.Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
					TotalTokens: u.Input + u.Output + u.CacheRead + u.CacheWrite}
			}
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
	case "end_turn", "stop_sequence":
		b.Done(agent.StopStop)
	case "tool_use":
		b.Done(agent.StopToolUse)
	case "max_tokens":
		b.Done(agent.StopLength)
	case "model_context_window_exceeded":
		diagnose(b, agent.DiagnosticHTTPError, stop, "model context window exceeded", 400)
		b.Error(agent.StopError, "Provider stopped: the context window is full")
	case "guardrail_intervened", "content_filtered":
		b.Error(agent.StopError, "Response blocked by provider: "+stop)
	default:
		b.Error(agent.StopError, "Provider stopped: "+stop)
	}
}

// exceptionStatus is the HTTP status Bedrock gives an exception.
func exceptionStatus(kind string) int {
	switch strings.TrimSuffix(strings.ToLower(kind), "exception") {
	case "throttling":
		return 429
	case "validation":
		return 400
	case "accessdenied":
		return 403
	case "resourcenotfound":
		return 404
	case "modeltimeout":
		return 408
	case "servicequotaexceeded":
		return 402
	case "serviceunavailable", "modelnotready":
		return 503
	}
	return 500 // internalServer, modelStreamError, and the unknown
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
