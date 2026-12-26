package agent

import (
	"encoding/json"
	"fmt"
	"strconv"
	"unicode/utf8"
)

// appendJSONString appends s as a JSON string literal matching encoding/json's
// escaping (including HTML-safe <, >, & and U+2028/U+2029).
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, `\u00`...)
				dst = append(dst, hexDigits[b>>4], hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\ufffd`...)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\u202`...)
			dst = append(dst, hexDigits[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

const hexDigits = "0123456789abcdef"

// tagged prepends a discriminator key to an already-marshaled JSON object.
func tagged(key, value string, body []byte, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0, len(key)+len(value)+len(body)+8)
	b = append(b, '{')
	b = appendJSONString(b, key)
	b = append(b, ':')
	b = appendJSONString(b, value)
	if len(body) == 2 && body[0] == '{' && body[1] == '}' {
		return append(b, '}'), nil
	}
	b = append(b, ',')
	return append(b, body[1:]...), nil
}

// skipJSONValue advances i past one JSON value in data, returning the next
// index or -1 if malformed.
func skipJSONValue(data []byte, i int) int {
	n := len(data)
	for i < n && isJSONSpace(data[i]) {
		i++
	}
	if i >= n {
		return -1
	}
	switch data[i] {
	case '"':
		i++
		for i < n {
			c := data[i]
			if c == '"' {
				return i + 1
			}
			if c == '\\' {
				i += 2
				continue
			}
			i++
		}
		return -1
	case '{', '[':
		depth := 0
		for i < n {
			c := data[i]
			switch c {
			case '"':
				i++
				for i < n {
					if data[i] == '"' {
						i++
						break
					}
					if data[i] == '\\' {
						i += 2
						continue
					}
					i++
				}
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
		return -1
	default:
		for i < n {
			c := data[i]
			if isJSONSpace(c) || c == ',' || c == '}' || c == ']' {
				return i
			}
			i++
		}
		return i
	}
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// peekField extracts a top-level string field from a JSON object without
// allocating a map[string]json.RawMessage. Falls back to json.Unmarshal on
// escaped strings or errors so error messages stay faithful.
func peekField(data []byte, key string) (string, error) {
	i, n := 0, len(data)
	for i < n && isJSONSpace(data[i]) {
		i++
	}
	if i >= n || data[i] != '{' {
		return peekFieldFallback(data, key)
	}
	i++
	for {
		for i < n && isJSONSpace(data[i]) {
			i++
		}
		if i >= n {
			return peekFieldFallback(data, key)
		}
		if data[i] == '}' {
			return "", fmt.Errorf("missing %q discriminator", key)
		}
		if data[i] != '"' {
			return peekFieldFallback(data, key)
		}
		ks := i + 1
		i++
		hasEsc := false
		for i < n && data[i] != '"' {
			if data[i] == '\\' {
				hasEsc = true
				i += 2
				continue
			}
			i++
		}
		if i >= n {
			return peekFieldFallback(data, key)
		}
		ke := i
		i++
		for i < n && isJSONSpace(data[i]) {
			i++
		}
		if i >= n || data[i] != ':' {
			return peekFieldFallback(data, key)
		}
		i++
		for i < n && isJSONSpace(data[i]) {
			i++
		}
		if !hasEsc && ke-ks == len(key) && string(data[ks:ke]) == key {
			if i >= n || data[i] != '"' {
				return peekFieldFallback(data, key)
			}
			vs := i + 1
			i++
			valEsc := false
			for i < n && data[i] != '"' {
				if data[i] == '\\' {
					valEsc = true
					i += 2
					continue
				}
				i++
			}
			if i >= n {
				return peekFieldFallback(data, key)
			}
			if !valEsc {
				return string(data[vs:i]), nil
			}
			var s string
			if err := json.Unmarshal(data[vs-1:i+1], &s); err != nil {
				return "", fmt.Errorf("%q discriminator: %w", key, err)
			}
			return s, nil
		}
		next := skipJSONValue(data, i)
		if next < 0 {
			return peekFieldFallback(data, key)
		}
		i = next
		for i < n && isJSONSpace(data[i]) {
			i++
		}
		if i < n && data[i] == ',' {
			i++
		}
	}
}

func peekFieldFallback(data []byte, key string) (string, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return "", err
	}
	raw, ok := probe[key]
	if !ok {
		return "", fmt.Errorf("missing %q discriminator", key)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%q discriminator: %w", key, err)
	}
	return s, nil
}

func nonNil(blocks []Content) []Content {
	if blocks == nil {
		return []Content{}
	}
	return blocks
}

// ---- content blocks ----

func (c TextContent) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, len(c.Text)+len(c.TextSignature)+32)
	b = append(b, `{"type":"text","text":`...)
	b = appendJSONString(b, c.Text)
	if c.TextSignature != "" {
		b = append(b, `,"textSignature":`...)
		b = appendJSONString(b, c.TextSignature)
	}
	return append(b, '}'), nil
}

func (c ThinkingContent) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, len(c.Thinking)+len(c.ThinkingSignature)+48)
	b = append(b, `{"type":"thinking","thinking":`...)
	b = appendJSONString(b, c.Thinking)
	if c.ThinkingSignature != "" {
		b = append(b, `,"thinkingSignature":`...)
		b = appendJSONString(b, c.ThinkingSignature)
	}
	b = append(b, `,"redacted":`...)
	b = strconv.AppendBool(b, c.Redacted)
	return append(b, '}'), nil
}

func (c ImageContent) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, len(c.Data)+len(c.MimeType)+40)
	b = append(b, `{"type":"image","data":`...)
	b = appendJSONString(b, c.Data)
	b = append(b, `,"mimeType":`...)
	b = appendJSONString(b, c.MimeType)
	return append(b, '}'), nil
}

func (c ToolCall) MarshalJSON() ([]byte, error) {
	type alias ToolCall
	if c.Arguments == nil {
		c.Arguments = map[string]any{}
	}
	return json.Marshal(struct {
		Type string `json:"type"`
		alias
	}{Type: "toolCall", alias: alias(c)})
}

// DecodeContent decodes one content block by its "type" discriminator.
func DecodeContent(data []byte) (Content, error) {
	kind, err := peekField(data, "type")
	if err != nil {
		return nil, err
	}
	switch kind {
	case "text":
		v := &TextContent{}
		type alias TextContent
		err = json.Unmarshal(data, (*alias)(v))
		return v, err
	case "thinking":
		v := &ThinkingContent{}
		type alias ThinkingContent
		err = json.Unmarshal(data, (*alias)(v))
		return v, err
	case "image":
		v := &ImageContent{}
		type alias ImageContent
		err = json.Unmarshal(data, (*alias)(v))
		return v, err
	case "toolCall":
		v := &ToolCall{}
		type alias ToolCall
		err = json.Unmarshal(data, (*alias)(v))
		if v.Arguments == nil {
			v.Arguments = map[string]any{}
		}
		return v, err
	default:
		return nil, fmt.Errorf("unknown content type %q", kind)
	}
}

func decodeContents(data json.RawMessage) ([]Content, error) {
	if len(data) == 0 || string(data) == "null" {
		return []Content{}, nil
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return nil, err
	}
	out := make([]Content, 0, len(raws))
	for _, r := range raws {
		c, err := DecodeContent(r)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func (c UserContent) MarshalJSON() ([]byte, error) {
	if c.Blocks == nil {
		b := make([]byte, 0, len(c.Text)+8)
		return appendJSONString(b, c.Text), nil
	}
	return json.Marshal(c.Blocks)
}

func (c *UserContent) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		c.Blocks = nil
		return json.Unmarshal(data, &c.Text)
	}
	blocks, err := decodeContents(data)
	c.Text, c.Blocks = "", blocks
	return err
}

// ---- messages ----

func (m UserMessage) MarshalJSON() ([]byte, error) {
	if m.Content.Blocks == nil {
		b := make([]byte, 0, len(m.Content.Text)+48)
		b = append(b, `{"role":"user","content":`...)
		b = appendJSONString(b, m.Content.Text)
		b = append(b, `,"timestamp":`...)
		b = strconv.AppendInt(b, m.Timestamp, 10)
		return append(b, '}'), nil
	}
	type alias UserMessage
	return json.Marshal(struct {
		Role string `json:"role"`
		alias
	}{Role: "user", alias: alias(m)})
}

func (m AssistantMessage) MarshalJSON() ([]byte, error) {
	type alias AssistantMessage
	m.Content = nonNil(m.Content)
	return json.Marshal(struct {
		Role string `json:"role"`
		alias
	}{Role: "assistant", alias: alias(m)})
}

func (m *AssistantMessage) UnmarshalJSON(data []byte) error {
	type alias AssistantMessage
	aux := struct {
		*alias
		Content json.RawMessage `json:"content"`
	}{alias: (*alias)(m)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	var err error
	m.Content, err = decodeContents(aux.Content)
	return err
}

func (m ToolResultMessage) MarshalJSON() ([]byte, error) {
	if m.Details == nil && len(m.AddedToolNames) == 0 && len(m.Content) == 1 {
		if tc, ok := m.Content[0].(*TextContent); ok {
			b := make([]byte, 0, len(tc.Text)+len(m.ToolCallID)+len(m.ToolName)+128)
			b = append(b, `{"role":"toolResult","toolCallId":`...)
			b = appendJSONString(b, m.ToolCallID)
			b = append(b, `,"toolName":`...)
			b = appendJSONString(b, m.ToolName)
			b = append(b, `,"content":[{"type":"text","text":`...)
			b = appendJSONString(b, tc.Text)
			if tc.TextSignature != "" {
				b = append(b, `,"textSignature":`...)
				b = appendJSONString(b, tc.TextSignature)
			}
			b = append(b, `}],"isError":`...)
			b = strconv.AppendBool(b, m.IsError)
			b = append(b, `,"timestamp":`...)
			b = strconv.AppendInt(b, m.Timestamp, 10)
			return append(b, '}'), nil
		}
	}
	type alias ToolResultMessage
	m.Content = nonNil(m.Content)
	return json.Marshal(struct {
		Role string `json:"role"`
		alias
	}{Role: "toolResult", alias: alias(m)})
}

func (m *ToolResultMessage) UnmarshalJSON(data []byte) error {
	type alias ToolResultMessage
	aux := struct {
		*alias
		Content json.RawMessage `json:"content"`
	}{alias: (*alias)(m)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	var err error
	m.Content, err = decodeContents(aux.Content)
	return err
}

func (m BashExecutionMessage) MarshalJSON() ([]byte, error) {
	type alias BashExecutionMessage
	return json.Marshal(struct {
		Role string `json:"role"`
		alias
	}{Role: "bashExecution", alias: alias(m)})
}

func (m CustomMessage) MarshalJSON() ([]byte, error) {
	type alias CustomMessage
	return json.Marshal(struct {
		Role string `json:"role"`
		alias
	}{Role: "custom", alias: alias(m)})
}

func (m BranchSummaryMessage) MarshalJSON() ([]byte, error) {
	type alias BranchSummaryMessage
	return json.Marshal(struct {
		Role string `json:"role"`
		alias
	}{Role: "branchSummary", alias: alias(m)})
}

func (m CompactionSummaryMessage) MarshalJSON() ([]byte, error) {
	type alias CompactionSummaryMessage
	return json.Marshal(struct {
		Role string `json:"role"`
		alias
	}{Role: "compactionSummary", alias: alias(m)})
}

// DecodeMessage decodes one message by its "role" discriminator.
func DecodeMessage(data []byte) (Message, error) {
	role, err := peekField(data, "role")
	if err != nil {
		return nil, err
	}
	var m Message
	switch role {
	case "user":
		v := &UserMessage{}
		type alias UserMessage
		err, m = json.Unmarshal(data, (*alias)(v)), v
	case "assistant":
		v := &AssistantMessage{}
		err, m = json.Unmarshal(data, v), v
	case "toolResult":
		v := &ToolResultMessage{}
		err, m = json.Unmarshal(data, v), v
	case "bashExecution":
		v := &BashExecutionMessage{}
		type alias BashExecutionMessage
		err, m = json.Unmarshal(data, (*alias)(v)), v
	case "custom":
		v := &CustomMessage{Display: true}
		type alias CustomMessage
		err, m = json.Unmarshal(data, (*alias)(v)), v
	case "branchSummary":
		v := &BranchSummaryMessage{}
		type alias BranchSummaryMessage
		err, m = json.Unmarshal(data, (*alias)(v)), v
	case "compactionSummary":
		v := &CompactionSummaryMessage{}
		type alias CompactionSummaryMessage
		err, m = json.Unmarshal(data, (*alias)(v)), v
	default:
		return nil, fmt.Errorf("unknown message role %q", role)
	}
	if err != nil {
		return nil, fmt.Errorf("decode %s message: %w", role, err)
	}
	return m, nil
}

// DecodeMessages decodes a JSON array of messages.
func DecodeMessages(data []byte) ([]Message, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(raws))
	for _, r := range raws {
		m, err := DecodeMessage(r)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}
