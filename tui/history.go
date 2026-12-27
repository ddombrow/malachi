package tui

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Up and down in the input box go through the prompts sent before, in this
// session and in earlier ones of the same directory. They are kept in a file
// of their own: a session's transcript also holds what malachi sent for the
// user (skills, goals, reminders) and leaves out commands.

const (
	historyFile = "prompt-history.jsonl"
	// maxHistory is how many prompts can be gone back to.
	maxHistory = 500
	// maxHistoryEntry bounds a prompt kept on disk, pastes included. A
	// longer one can be recalled only until malachi exits.
	maxHistoryEntry = 64 << 10
	// maxHistoryFile is the size past which the file is cut to its newer half
	// when malachi starts.
	maxHistoryFile = 4 << 20
)

// prompt is a prompt as it was typed: long pastes are markers in its text.
type prompt struct {
	text   string
	pastes []pastedText
}

// promptHistory is the prompts sent, oldest first, and which one is shown.
type promptHistory struct {
	path    string // "" keeps it in memory only
	cwd     string
	entries []prompt
	// at is the entry shown; len(entries) is the draft, what was being typed
	// before going back.
	at int
	// edits holds the draft, and the entries changed since, by where they
	// are, until a prompt is sent.
	edits map[int]prompt
	// shown is what the input was given for the entry shown, to tell whether
	// it was changed.
	shown prompt
}

type historyLine struct {
	Cwd    string         `json:"cwd"`
	Text   string         `json:"text"`
	Pastes []historyPaste `json:"pastes,omitempty"`
}

type historyPaste struct {
	Marker  string `json:"marker"`
	Content string `json:"content"`
}

// loadHistory reads the prompts sent in cwd. History is a convenience: a file
// that cannot be read or written is no reason to bother the user.
func loadHistory(path, cwd string) *promptHistory {
	h := &promptHistory{path: path, cwd: cwd}
	if path == "" {
		return h
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return h
	}
	if len(data) > maxHistoryFile {
		data = data[len(data)-maxHistoryFile/2:]
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil // damaged: none of it is a whole line
		}
		replaceFile(path, data)
	}
	lines := bufio.NewScanner(bytes.NewReader(data))
	lines.Buffer(nil, len(data)+1)
	for lines.Scan() {
		var l historyLine
		if json.Unmarshal(lines.Bytes(), &l) != nil || l.Cwd != cwd || l.Text == "" {
			continue
		}
		p := prompt{text: l.Text}
		for _, paste := range l.Pastes {
			p.pastes = append(p.pastes, pastedText{marker: paste.Marker, content: paste.Content})
		}
		h.push(p)
	}
	return h
}

// replaceFile writes path whole or not at all.
func replaceFile(path string, data []byte) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+"-*") // 0600
	if err != nil {
		return
	}
	_, err = tmp.Write(data)
	if closed := tmp.Close(); err != nil || closed != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// push adds p unless it repeats the last entry, and goes back to the draft.
func (h *promptHistory) push(p prompt) (added bool) {
	if n := len(h.entries); n == 0 || !samePrompt(h.entries[n-1], p) {
		h.entries = append(h.entries, p)
		if len(h.entries) > maxHistory {
			h.entries = slices.Delete(h.entries, 0, len(h.entries)-maxHistory)
		}
		added = true
	}
	h.at, h.edits, h.shown = len(h.entries), nil, prompt{}
	return added
}

func samePrompt(a, b prompt) bool {
	return a.text == b.text && slices.Equal(a.pastes, b.pastes)
}

// tidy drops the pastes no longer in p's text, and puts a prompt that a
// marker stands for back in its place.
func tidy(p prompt) prompt {
	out := prompt{text: p.text}
	for _, paste := range p.pastes {
		switch {
		case !strings.Contains(p.text, paste.marker):
		case paste.whole != nil:
			out.text = strings.Replace(out.text, paste.marker, paste.whole.text, 1)
			out.pastes = append(out.pastes, paste.whole.pastes...)
		default:
			out.pastes = append(out.pastes, paste)
		}
	}
	return out
}

// add records a prompt that was sent.
func (h *promptHistory) add(p prompt) {
	p = tidy(p)
	if !h.push(p) || h.path == "" {
		return
	}
	line := historyLine{Cwd: h.cwd, Text: p.text}
	for _, paste := range p.pastes {
		line.Pastes = append(line.Pastes, historyPaste{Marker: paste.marker, Content: paste.content})
	}
	data, err := json.Marshal(line)
	if err != nil || len(data) > maxHistoryEntry {
		return
	}
	_ = os.MkdirAll(filepath.Dir(h.path), 0o700)
	// One write, appended, so that two malachis do not mix their lines.
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(data, '\n'))
	_ = f.Close()
}

// clear is the user emptying the input: what is typed next is a draft, and a
// change to the entry shown, or the draft if that is shown, is forgotten.
func (h *promptHistory) clear() {
	delete(h.edits, h.at)
	h.at = len(h.entries)
}

// move goes one entry back (-1) or forward (1) from the one shown, given what
// the input holds now, which is kept if it is the draft or was changed.
func (h *promptHistory) move(by int, now prompt) (p prompt, ok bool) {
	draft := len(h.entries)
	if h.at != draft && now.text == "" {
		h.clear()
	}
	if kept := h.edits[draft]; h.at == draft && now.text == "" && kept.text != "" {
		// Nothing typed since an earlier prompt was cleared: the draft from
		// before is still there to go forward to.
		if by > 0 {
			return kept, true
		}
	} else if h.at == draft || !samePrompt(now, h.shown) {
		if h.edits == nil {
			h.edits = map[int]prompt{}
		}
		h.edits[h.at] = tidy(now)
	}
	to := h.at + by
	if to < 0 || to > draft {
		return prompt{}, false
	}
	h.at = to
	if p, changed := h.edits[to]; changed {
		return p, true
	}
	if to == draft {
		return prompt{}, true
	}
	return h.entries[to], true
}

// recall shows the previous (-1) or next (1) prompt if the cursor is on the
// input's first or last row; elsewhere the key moves the cursor.
func (m *model) recall(by int) bool {
	if by < 0 && !m.inputAtTop() || by > 0 && !m.inputAtBottom() {
		return false
	}
	p, ok := m.history.move(by, prompt{m.input.Value(), m.pastes})
	if !ok {
		return false
	}
	m.setPrompt(p)
	m.history.shown = prompt{m.input.Value(), slices.Clone(m.pastes)}
	// Where the same key goes on to the next one.
	if by < 0 && !m.inputAtTop() {
		m.input.MoveToBegin()
	}
	return true
}

// setPrompt puts p in the input, the cursor at its end. One that is too tall
// for the input box, which would cut it, is shown as a marker.
func (m *model) setPrompt(p prompt) {
	m.pastes = slices.Clone(p.pastes)
	m.input.SetValue(p.text)
	// Tabs and line endings may be changed, but nothing left out.
	if got := m.input.Value(); got != p.text && !slices.Equal(strings.Fields(got), strings.Fields(p.text)) {
		marker := "[Earlier prompt]"
		if n := pastedLineCount(p.text); n > 1 {
			marker = fmt.Sprintf("[Earlier prompt, %d Lines]", n)
		}
		m.pastes = []pastedText{{marker: marker, content: m.expandPastes(p.text), whole: &p}}
		m.input.SetValue(marker)
	}
	m.input.MoveToEnd()
	m.mention.close() // until it is edited, so the arrows go on through history
}

func (m *model) inputAtTop() bool {
	return m.input.Line() == 0 && m.input.LineInfo().RowOffset == 0
}

func (m *model) inputAtBottom() bool {
	info := m.input.LineInfo()
	return m.input.Line() == m.input.LineCount()-1 && info.RowOffset >= info.Height-1
}
