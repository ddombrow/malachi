package tui

import (
	"fmt"
	"slices"
	"strings"
)

// pastedLineCount counts non-terminal lines in pasted text. A final newline
// ends the last line; it does not create another pasted line.
func pastedLineCount(text string) int {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	if text == "" {
		return 0
	}
	lines := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		lines++
	}
	return lines
}

// expandPastes swaps visible markers for their original contents when the
// prompt is sent. Pasted bodies stay out of the editor, where the textarea's
// visual-height limit would otherwise truncate them.
func (m *model) expandPastes(text string) string {
	for _, paste := range m.pastes {
		text = strings.Replace(text, paste.marker, paste.content, 1)
	}
	return text
}

// addPaste puts a marker in the input at the cursor, standing for content;
// label is what it says, without brackets. Pastes whose marker was deleted
// are forgotten: content the user took out must not be sent, or saved, in the
// place of another that reads the same.
func (m *model) addPaste(label, content, after string) {
	m.input.DeleteSelection()
	text := m.input.Value()
	m.pastes = slices.DeleteFunc(m.pastes, func(p pastedText) bool { return !strings.Contains(text, p.marker) })
	taken := text
	for _, p := range m.pastes {
		if p.whole != nil { // its markers come back when it is unfolded
			taken += p.whole.text
		}
	}
	marker := "[" + label + "]"
	for n := 2; strings.Contains(taken, marker); n++ {
		marker = fmt.Sprintf("[%s #%d]", label, n)
	}
	m.input.InsertString(marker + after)
	m.mention.close()
	m.pastes = append(m.pastes, pastedText{marker: marker, content: content})
}
