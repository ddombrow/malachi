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
	// at is the entry shown; len(entries) is the draft, what was typed
	// before going back.
	at    int
	draft prompt
	// shown is what the input was given for the entry shown.
	shown string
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
		data = data[bytes.IndexByte(data, '\n')+1:]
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
	h.at, h.draft = len(h.entries), prompt{}
	return added
}

func samePrompt(a, b prompt) bool {
	return a.text == b.text && slices.Equal(a.pastes, b.pastes)
}

// add records a prompt that was sent. pastes may hold ones deleted from the
// text since.
func (h *promptHistory) add(text string, pastes []pastedText) {
	p := prompt{text: text}
	line := historyLine{Cwd: h.cwd, Text: text}
	for _, paste := range pastes {
		if strings.Contains(text, paste.marker) {
			p.pastes = append(p.pastes, paste)
			line.Pastes = append(line.Pastes, historyPaste{Marker: paste.marker, Content: paste.content})
		}
	}
	if !h.push(p) || h.path == "" {
		return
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

// move goes by entries back (-1) or forward (1) from the one shown, given
// what the input holds now. An entry that was edited becomes the draft, so
// that going past it does not lose the edit.
func (h *promptHistory) move(by int, now prompt) (p prompt, ok bool) {
	to := h.at + by
	if to < 0 || to > len(h.entries) {
		return prompt{}, false
	}
	if h.at == len(h.entries) || now.text != h.shown {
		h.draft = now
	}
	h.at = to
	if to == len(h.entries) {
		return h.draft, true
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
	m.pastes = slices.Clone(p.pastes)
	m.input.SetValue(p.text)
	if m.input.Value() != p.text {
		// It no longer fits the input box, which would cut it: show it as a
		// paste.
		marker := fmt.Sprintf("[Earlier prompt, %d Lines]", pastedLineCount(p.text))
		m.pastes = []pastedText{{marker: marker, content: m.expandPastes(p.text)}}
		m.input.SetValue(marker)
	}
	m.history.shown = m.input.Value()
	// Where the same key goes on to the next one.
	m.input.MoveToEnd()
	if by < 0 && !m.inputAtTop() {
		m.input.MoveToBegin()
	}
	return true
}

func (m *model) inputAtTop() bool {
	return m.input.Line() == 0 && m.input.LineInfo().RowOffset == 0
}

func (m *model) inputAtBottom() bool {
	info := m.input.LineInfo()
	return m.input.Line() == m.input.LineCount()-1 && info.RowOffset >= info.Height-1
}
