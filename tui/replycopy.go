package tui

import (
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// drawnReply is a finished reply as the transcript shows it: its rows as
// plain text, trailing blanks trimmed, and the text it was drawn from.
type drawnReply struct {
	rows []string
	text string
}

// rememberReply records a reply drawn as body, so a click on its icon can
// copy text. A renderer draws each transcript block once, and a new one
// starts empty on a resize or theme change, as codes does.
func (r *renderer) rememberReply(body, text string) {
	rows := strings.Split(ansi.Strip(body), "\n")
	for i := range rows {
		rows[i] = strings.TrimRight(rows[i], " ")
	}
	key := rows[0]
	for _, d := range r.replies[key] {
		if d.text == text && slices.Equal(d.rows, rows) {
			return
		}
	}
	r.replies[key] = append(r.replies[key], drawnReply{rows: rows, text: text})
}

// replyAt returns the text of the reply whose icon is at (line, col) of the
// content that line(i) reads, n lines long. Every row is compared, not just
// the first, so replies that begin alike are told apart; a reply still
// streaming was never remembered and has nothing to copy.
func (r *renderer) replyAt(line func(int) string, n, i, col int) (string, bool) {
	glyph := r.icons[iconReply]
	if i < 0 || i >= n || col < 0 || col >= lipgloss.Width(glyph) {
		return "", false
	}
	first := strings.TrimRight(ansi.Strip(line(i)), " ")
	if !strings.HasPrefix(first, glyph) {
		return "", false
	}
	for _, d := range r.replies[first] {
		if i+len(d.rows) > n {
			continue
		}
		match := true
		for j := 1; j < len(d.rows) && match; j++ {
			match = strings.TrimRight(ansi.Strip(line(i+j)), " ") == d.rows[j]
		}
		if match {
			return d.text, true
		}
	}
	return "", false
}
