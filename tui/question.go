package tui

import (
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/ddombrow/malachi/coding"
)

// questionForm takes the input box's place while the agent waits for the
// user to answer: one question at a time, its options and a row to type an
// answer in. What was in the input box is there again afterwards.
type questionForm struct {
	id      string
	asked   []coding.Question
	answers [][]string // of the questions before the current one

	cursor int // a row: an option, or after them the typed answer
	top    int // first row on screen
	chosen map[int]bool
	typed  string
}

func newQuestionForm(e coding.QuestionEvent) *questionForm {
	return &questionForm{id: e.ID, asked: e.Questions, chosen: map[int]bool{}}
}

func (f *questionForm) current() coding.Question { return f.asked[len(f.answers)] }

// questionPassKeys still scroll the transcript and open panes, so the user
// can look at what a question is about.
var questionPassKeys = map[string]bool{
	"pgup": true, "pgdown": true, "shift+up": true, "shift+down": true, "ctrl+home": true, "ctrl+end": true,
	keySidebar: true, keyDiff: true,
}

// key handles a key press. done reports that every question is answered, or
// with dismissed that the user will not answer.
func (f *questionForm) key(msg tea.KeyPressMsg) (done, dismissed bool) {
	q := f.current()
	rows := len(q.Options) + 1
	typing := f.cursor == rows-1
	switch k := msg.String(); k {
	case "esc", "ctrl+c":
		return true, true
	case "up", "shift+tab":
		f.cursor = (f.cursor - 1 + rows) % rows
	case "down", "tab":
		f.cursor = (f.cursor + 1) % rows
	case "enter":
		return f.enter(), false
	case "backspace":
		if r := []rune(f.typed); len(r) > 0 {
			f.typed = string(r[:len(r)-1])
			f.cursor = rows - 1
		}
	case "ctrl+u":
		f.typed = ""
	default:
		if k == "space" && !typing {
			// Where only one can be chosen, enter does that.
			if q.Multiple {
				f.chosen[f.cursor] = !f.chosen[f.cursor]
			}
			return false, false
		}
		f.typeText(msg.Text)
	}
	return false, false
}

// typeText adds to the typed answer and moves to its row.
func (f *questionForm) typeText(text string) {
	if text != "" {
		f.typed += text
		f.cursor = len(f.current().Options)
	}
}

// enter takes the answer to the current question and moves to the next. It
// reports whether that was the last. With nothing chosen or typed it stays.
func (f *questionForm) enter() bool {
	q := f.current()
	typed := strings.TrimSpace(f.typed)
	typing := f.cursor == len(q.Options)
	var answer []string
	if q.Multiple {
		for i, o := range q.Options {
			if f.chosen[i] {
				answer = append(answer, o)
			}
		}
		if typed != "" {
			answer = append(answer, typed)
		}
	}
	if len(answer) == 0 {
		switch {
		case !typing:
			answer = []string{q.Options[f.cursor]}
		case typed != "":
			answer = []string{typed}
		default:
			return false
		}
	}
	f.answers = append(f.answers, answer)
	f.cursor, f.top, f.typed, f.chosen = 0, 0, "", map[int]bool{}
	return len(f.answers) == len(f.asked)
}

// drawable is text from the model or a paste made safe to draw: no escape
// sequences, and a space for each control character but the newline, since a
// terminal would move the cursor for them.
func drawable(s string) string {
	s = strings.ReplaceAll(ansi.Strip(s), "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// oneLine is drawable for a single row.
func oneLine(s string) string { return strings.Join(strings.Fields(drawable(s)), " ") }

// questionMaxLines is how much of a long question is shown.
const questionMaxLines = 6

func (f *questionForm) head(width int) []string {
	title := oneLine(f.current().Question)
	if n := len(f.asked); n > 1 {
		title = "(" + strconv.Itoa(len(f.answers)+1) + "/" + strconv.Itoa(n) + ") " + title
	}
	lines := strings.Split(ansi.Wrap(title, max(1, width), ""), "\n")
	if len(lines) > questionMaxLines {
		lines = lines[:questionMaxLines]
		lines[questionMaxLines-1] = truncateWidth(lines[questionMaxLines-1], max(1, width-1)) + "…"
	}
	return lines
}

// layout splits avail rows between the question, the hint and the answers.
// On a short terminal the answers keep at least a row.
func (f *questionForm) layout(width, avail int) (head, hint, list int) {
	head, hint = len(f.head(width)), 1
	list = min(pickerMaxRows, len(f.current().Options)+1)
	if over := head + hint + list - avail; over > 0 {
		cut := min(over, list-1)
		list, over = list-cut, over-cut
		cut = min(over, hint)
		hint, over = hint-cut, over-cut
		head = max(0, head-over)
	}
	return head, hint, list
}

func (f *questionForm) height(width, avail int) int {
	head, hint, list := f.layout(width, avail)
	return head + hint + list
}

func (f *questionForm) view(st styles, width, avail int) string {
	q := f.current()
	head, hint, list := f.layout(width, avail)
	var lines []string
	for _, l := range f.head(width)[:head] {
		lines = append(lines, st.accent.Render(l))
	}
	if hint > 0 {
		text := "↑↓ move · enter answer · esc dismiss"
		if q.Multiple {
			text = "↑↓ move · space select · enter answer · esc dismiss"
		}
		lines = append(lines, st.dim.Render(truncateWidth(text, width)))
	}
	if f.cursor < f.top {
		f.top = f.cursor
	}
	if f.cursor >= f.top+list {
		f.top = f.cursor - list + 1
	}
	f.top = max(0, min(f.top, len(q.Options)+1-list))
	for i := f.top; i < f.top+list; i++ {
		var line string
		switch {
		case i < len(q.Options):
			line = oneLine(q.Options[i])
			if q.Multiple && f.chosen[i] {
				line = "[x] " + line
			} else if q.Multiple {
				line = "[ ] " + line
			}
			line = truncateWidth(line, max(1, width-2))
		case f.typed != "":
			// The end of a long answer is what is being typed.
			text := strings.ReplaceAll(drawable(f.typed), "\n", " ") + "▏"
			if over := ansi.StringWidth(text) - max(1, width-2); over > 0 {
				text = ansi.TruncateLeft(text, over, "")
			}
			line = text
		default:
			line = truncateWidth("type your own answer…", max(1, width-2))
		}
		if i == f.cursor {
			line = st.accent.Render("› " + line)
		} else {
			line = "  " + st.dim.Render(line)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// questionKey gives the open form a key press and settles the question once
// the form is done.
func (m *model) questionKey(msg tea.KeyPressMsg) tea.Cmd {
	f := m.question
	done, dismissed := f.key(msg)
	if !done {
		return nil
	}
	m.question = nil
	var err error
	if dismissed {
		err = m.s.DismissQuestion(f.id)
	} else {
		err = m.s.AnswerQuestion(f.id, f.answers)
	}
	if err != nil {
		return m.printErr(err)
	}
	return nil
}

// questionClosed leaves the answers in the transcript: the script that asked
// may not show them.
func (m *model) questionClosed(e coding.QuestionClosedEvent) tea.Cmd {
	if m.question != nil && m.question.id == e.ID {
		m.question = nil
	}
	notice := e.Notice(m.asked)
	m.asked = nil
	if notice == "" {
		return nil
	}
	notice = drawable(notice)
	return m.print(func(r *renderer) string {
		return item(perLine(r.st.dim, ansi.Wrap(notice, max(1, r.width), "")))
	})
}
