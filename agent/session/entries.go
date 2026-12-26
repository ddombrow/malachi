// Package session implements append-only JSONL session trees, compatible
// with tau's on-disk format. Entries are never rewritten; state is rebuilt by
// replaying the path from the root to the active tip.
//
// Port of tau_agent/session.
package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/ddombrow/malachi/agent"
)

// Entry types written or understood by malachi. Other types (written by tau
// or future versions) are preserved verbatim.
const (
	TypeMessage             = "message"
	TypeCustomMessage       = "custom_message"
	TypeModelChange         = "model_change"
	TypeThinkingLevelChange = "thinking_level_change"
	TypeTrustChange         = "trust_change" // malachi extension: session-scoped project trust
	TypeGoalChange          = "goal_change"  // malachi extension: persistent session goal
	TypeCompaction          = "compaction"
	TypeBranchSummary       = "branch_summary"
	TypeLabel               = "label"
	TypeLeaf                = "leaf" // legacy; read but never written
	TypeSessionInfo         = "session_info"
	TypeCustom              = "custom"
)

// Entry is one line of a session file. Message holds the decoded message for
// message entries; every other type-specific field lives in Fields as raw
// JSON so unknown entry types round-trip unchanged.
type Entry struct {
	ID        string
	ParentID  string
	Timestamp float64 // Unix seconds, as tau writes it
	Type      string
	Message   agent.Message
	Fields    map[string]json.RawMessage
}

// NewID returns a random 32-hex-character entry id, like tau's uuid4().hex.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func now() float64 { return float64(time.Now().UnixMicro()) / 1e6 }

func newEntry(typ string) *Entry {
	return &Entry{ID: NewID(), Timestamp: now(), Type: typ, Fields: map[string]json.RawMessage{}}
}

// Set stores a type-specific field. Nil values are omitted like tau's
// exclude_none.
func (e *Entry) Set(key string, value any) {
	if value == nil {
		delete(e.Fields, key)
		return
	}
	raw, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("session: marshal %s: %v", key, err))
	}
	if e.Fields == nil {
		e.Fields = map[string]json.RawMessage{}
	}
	e.Fields[key] = raw
}

// String returns a string field, or "".
func (e *Entry) String(key string) string {
	var s string
	if raw, ok := e.Fields[key]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// Int returns an integer field, or 0.
func (e *Entry) Int(key string) int64 {
	var n float64
	if raw, ok := e.Fields[key]; ok {
		_ = json.Unmarshal(raw, &n)
	}
	return int64(n)
}

// NewMessageEntry wraps a transcript message.
func NewMessageEntry(m agent.Message) *Entry {
	e := newEntry(TypeMessage)
	e.Message = m
	return e
}

// NewCompactionEntry records an agent-written summary standing in for the
// conversation before firstKeptID, in the shape tau writes. The messages it
// replaces stay in the file: replay skips them, not the disk.
//
// first_kept_entry_id is the id of the entry where the retained tail begins,
// which is what lets replay find the tail among entries that were written
// before this one. Without it, replay would keep only what follows this entry
// and lose a tail that was already on disk. Pass "" only when nothing
// retained has been persisted yet.
func NewCompactionEntry(summary, firstKeptID string, tokensBefore int, u agent.Usage, provider, model string) *Entry {
	e := newEntry(TypeCompaction)
	e.Set("summary", summary)
	if firstKeptID != "" {
		e.Set("first_kept_entry_id", firstKeptID)
	}
	if tokensBefore > 0 {
		e.Set("tokens_before", int64(tokensBefore))
	}
	if provider != "" {
		e.Set("provider", provider)
	}
	if model != "" {
		e.Set("model", model)
	}
	if u.TotalTokens > 0 || u.Input > 0 || u.CacheRead > 0 {
		e.Set("usage", map[string]any{
			"input":      u.Input,
			"output":     u.Output,
			"cacheRead":  u.CacheRead,
			"cacheWrite": u.CacheWrite,
			"total":      u.TotalTokens,
		})
	}
	return e
}

// NewSessionInfo records session metadata; it is normally the root entry.
func NewSessionInfo(cwd, title string) *Entry {
	e := newEntry(TypeSessionInfo)
	e.Set("created_at", e.Timestamp)
	if cwd != "" {
		e.Set("cwd", cwd)
	}
	if title != "" {
		e.Set("title", title)
	}
	return e
}

// NewModelChange records a provider/model switch.
func NewModelChange(provider, model string) *Entry {
	e := newEntry(TypeModelChange)
	e.Set("model", model)
	if provider != "" {
		e.Set("provider", provider)
	}
	return e
}

// NewThinkingLevelChange records a reasoning level switch.
func NewThinkingLevelChange(level string) *Entry {
	e := newEntry(TypeThinkingLevelChange)
	if level != "" {
		e.Set("thinking_level", level)
	}
	return e
}

// NewTrustChange records a session-scoped project-instruction decision.
// files, when not nil, are the digests of the instruction files it was
// made for, by path: a resumed session's decision holds only while they
// are unchanged.
func NewTrustChange(decision string, files map[string]string) *Entry {
	e := newEntry(TypeTrustChange)
	e.Set("decision", decision)
	if files != nil {
		e.Set("files", files)
	}
	return e
}

// GoalRecord is the goal state stored in a goal_change entry and recovered by
// replay. A cleared goal has empty Objective and Status.
type GoalRecord struct {
	Objective   string
	Status      string
	Cycles      int
	MaxCycles   int
	Reason      string
	LastVerdict string
}

// NewGoalChange records a session goal update (or clearing it when status and
// objective are both empty).
func NewGoalChange(g GoalRecord) *Entry {
	e := newEntry(TypeGoalChange)
	if g.Objective != "" {
		e.Set("objective", g.Objective)
	}
	if g.Status != "" {
		e.Set("status", g.Status)
	}
	if g.Cycles > 0 {
		e.Set("cycles", int64(g.Cycles))
	}
	if g.MaxCycles > 0 {
		e.Set("max_cycles", int64(g.MaxCycles))
	}
	if g.Reason != "" {
		e.Set("reason", g.Reason)
	}
	if g.LastVerdict != "" {
		e.Set("last_verdict", g.LastVerdict)
	}
	return e
}

// NewLabel bookmarks target with label ("" clears it).
func NewLabel(targetID, label string) *Entry {
	e := newEntry(TypeLabel)
	e.Set("target_id", targetID)
	if label != "" {
		e.Set("label", label)
	}
	return e
}

func (e *Entry) MarshalJSON() ([]byte, error) {
	var msgRaw []byte
	if e.Message != nil {
		var err error
		msgRaw, err = json.Marshal(e.Message)
		if err != nil {
			return nil, err
		}
	}
	b := make([]byte, 0, len(msgRaw)+160)
	b = append(b, `{"id":`...)
	b = appendJSONStr(b, e.ID)
	if e.ParentID != "" {
		b = append(b, `,"parent_id":`...)
		b = appendJSONStr(b, e.ParentID)
	}
	b = append(b, `,"timestamp":`...)
	var err error
	b, err = appendJSONFloat(b, e.Timestamp)
	if err != nil {
		return nil, err
	}
	b = append(b, `,"type":`...)
	b = appendJSONStr(b, e.Type)
	if msgRaw != nil {
		b = append(b, `,"message":`...)
		b = append(b, msgRaw...)
	}
	if len(e.Fields) > 0 {
		keys := make([]string, 0, len(e.Fields))
		for k := range e.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b = append(b, ',')
			b = appendJSONStr(b, k)
			b = append(b, ':')
			b = append(b, e.Fields[k]...)
		}
	}
	return append(b, '}'), nil
}

// appendJSONFloat formats f identically to encoding/json (fixed-point for
// 1e-6 <= |f| < 1e21, scientific notation outside that range).
func appendJSONFloat(dst []byte, f float64) ([]byte, error) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, fmt.Errorf("json: unsupported value: %v", f)
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}

func appendJSONStr(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '\\' && c != '"' && c != '<' && c != '>' && c != '&' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch c {
			case '\\', '"':
				dst = append(dst, '\\', c)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				const hexChars = "0123456789abcdef"
				dst = append(dst, `\u00`...)
				dst = append(dst, hexChars[c>>4], hexChars[c&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\ufffd`...)
			i += size
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			const hexChars = "0123456789abcdef"
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\u202`...)
			dst = append(dst, hexChars[r&0xF])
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

func (e *Entry) UnmarshalJSON(data []byte) error {
	if ok, err := e.unmarshalFast(data); ok {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	str := func(key string) string {
		var s string
		_ = json.Unmarshal(raw[key], &s)
		delete(raw, key)
		return s
	}
	e.ID, e.ParentID, e.Type = str("id"), str("parent_id"), str("type")
	if ts, ok := raw["timestamp"]; ok {
		if err := json.Unmarshal(ts, &e.Timestamp); err != nil {
			return fmt.Errorf("timestamp: %w", err)
		}
		delete(raw, "timestamp")
	}
	if e.ID == "" || e.Type == "" {
		return fmt.Errorf("entry missing id or type")
	}
	if e.Type == TypeMessage {
		m, err := agent.DecodeMessage(raw["message"])
		if err != nil {
			return err
		}
		e.Message = m
		delete(raw, "message")
	}
	e.Fields = raw
	return nil
}

// unmarshalFast parses a top-level session JSON object in one pass without
// allocating map[string]json.RawMessage for the common case (message entries
// with no extra unknown fields). Returns (false, nil) to fall back to the
// general decoder on anything unusual or malformed.
func (e *Entry) unmarshalFast(data []byte) (bool, error) {
	i, n := 0, len(data)
	skipWS := func() {
		for i < n && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r') {
			i++
		}
	}
	skipWS()
	if i >= n || data[i] != '{' {
		return false, nil
	}
	i++
	var msgRaw []byte
	var fields map[string]json.RawMessage
	var id, parentID, typ string
	var ts float64
	var seenID, seenParent, seenType, seenTS, seenMsg bool
	first := true
	for {
		skipWS()
		if i >= n {
			return false, nil
		}
		if data[i] == '}' {
			i++
			skipWS()
			if i != n {
				return false, nil
			}
			break
		}
		if !first {
			if data[i] != ',' {
				return false, nil
			}
			i++
			skipWS()
		}
		first = false
		if i >= n || data[i] != '"' {
			return false, nil
		}
		ks := i + 1
		i++
		for i < n && data[i] != '"' {
			if data[i] == '\\' {
				return false, nil
			}
			i++
		}
		if i >= n {
			return false, nil
		}
		ke := i
		i++
		skipWS()
		if i >= n || data[i] != ':' {
			return false, nil
		}
		i++
		skipWS()
		if i >= n {
			return false, nil
		}
		vs := i
		ve := skipJSONVal(data, i)
		if ve < 0 {
			return false, nil
		}
		i = ve
		key := string(data[ks:ke])
		val := data[vs:ve]
		switch key {
		case "id":
			if seenID {
				return false, nil
			}
			seenID = true
			if s, ok := unquoteSimple(val); ok {
				id = s
			} else if string(val) != "null" {
				return false, nil
			}
		case "parent_id":
			if seenParent {
				return false, nil
			}
			seenParent = true
			if s, ok := unquoteSimple(val); ok {
				parentID = s
			} else if string(val) != "null" {
				return false, nil
			}
		case "type":
			if seenType {
				return false, nil
			}
			seenType = true
			if s, ok := unquoteSimple(val); ok {
				typ = s
			} else if string(val) != "null" {
				return false, nil
			}
		case "timestamp":
			if seenTS || !isValidJSONNumber(val) {
				return false, nil
			}
			seenTS = true
			f, err := strconv.ParseFloat(string(val), 64)
			if err != nil {
				return false, nil
			}
			ts = f
		case "message":
			if seenMsg {
				return false, nil
			}
			seenMsg = true
			msgRaw = val
		default:
			if !json.Valid(val) {
				return false, nil
			}
			if fields == nil {
				fields = map[string]json.RawMessage{}
			}
			fields[key] = append(json.RawMessage(nil), val...)
		}
	}
	if id == "" || typ == "" {
		return false, nil
	}
	e.ID, e.ParentID, e.Type, e.Timestamp = id, parentID, typ, ts
	if typ == TypeMessage {
		if msgRaw == nil {
			return false, nil
		}
		m, err := agent.DecodeMessage(msgRaw)
		if err != nil {
			return true, err
		}
		e.Message = m
	} else if msgRaw != nil {
		if !json.Valid(msgRaw) {
			return false, nil
		}
		if fields == nil {
			fields = map[string]json.RawMessage{}
		}
		fields["message"] = append(json.RawMessage(nil), msgRaw...)
	}
	e.Fields = fields
	return true, nil
}

func unquoteSimple(b []byte) (string, bool) {
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		return "", false
	}
	for i := 1; i < len(b)-1; i++ {
		if b[i] == '\\' || b[i] < 0x20 || b[i] >= utf8.RuneSelf {
			return "", false
		}
	}
	return string(b[1 : len(b)-1]), true
}

// isValidJSONNumber checks RFC 8259 number syntax so strconv.ParseFloat cannot
// accept non-JSON tokens like NaN, Inf, +1, .5, 1_, or leading zeros.
func isValidJSONNumber(b []byte) bool {
	n := len(b)
	if n == 0 {
		return false
	}
	i := 0
	if b[i] == '-' {
		i++
		if i >= n {
			return false
		}
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && b[i] == '.' {
		i++
		if i >= n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= n || b[i] < '0' || b[i] > '9' {
			return false
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	return i == n
}

func skipJSONVal(data []byte, i int) int {
	n := len(data)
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
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == '}' || c == ']' {
				return i
			}
			i++
		}
		return i
	}
}
