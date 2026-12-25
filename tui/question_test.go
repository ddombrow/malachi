package tui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

func TestQuestionForm(t *testing.T) {
	ask := func(qs ...coding.Question) *questionForm {
		return newQuestionForm(coding.QuestionEvent{ID: "q1", Questions: qs})
	}
	db := coding.Question{Question: "Which database?", Options: []string{"Postgres", "SQLite"}}
	extras := coding.Question{Question: "Which extras?", Options: []string{"cache", "queue", "mail"}, Multiple: true}
	name := coding.Question{Question: "What name?"}
	for label, tc := range map[string]struct {
		form *questionForm
		keys []string
		want [][]string
	}{
		"first option":                  {ask(db), []string{"enter"}, [][]string{{"Postgres"}}},
		"second option":                 {ask(db), []string{"down", "enter"}, [][]string{{"SQLite"}}},
		"own words":                     {ask(db), []string{"Duck DB", "enter"}, [][]string{{"Duck DB"}}},
		"typed, then an option":         {ask(db), []string{"x", "up", "enter"}, [][]string{{"SQLite"}}},
		"several":                       {ask(extras), []string{"space", "down", "down", "space", "mine", "enter"}, [][]string{{"cache", "mail", "mine"}}},
		"several, one under the cursor": {ask(extras), []string{"down", "enter"}, [][]string{{"queue"}}},
		"no options, empty stays":       {ask(name), []string{"enter", "a b", "enter"}, [][]string{{"a b"}}},
		"space on an only choice":       {ask(db), []string{"down", "space", "enter"}, [][]string{{"SQLite"}}},
		"one after another":             {ask(db, name), []string{"enter", "bob", "enter"}, [][]string{{"Postgres"}, {"bob"}}},
	} {
		done := false
		for _, k := range tc.keys {
			var msgs []tea.KeyPressMsg
			switch k {
			case "enter":
				msgs = []tea.KeyPressMsg{{Code: tea.KeyEnter}}
			case "up":
				msgs = []tea.KeyPressMsg{{Code: tea.KeyUp}}
			case "down":
				msgs = []tea.KeyPressMsg{{Code: tea.KeyDown}}
			case "space":
				msgs = []tea.KeyPressMsg{{Code: tea.KeySpace, Text: " "}}
			default:
				for _, r := range k {
					msgs = append(msgs, tea.KeyPressMsg{Code: r, Text: string(r)})
				}
			}
			for _, msg := range msgs {
				done, _ = tc.form.key(msg)
			}
		}
		if !done || !slices.EqualFunc(tc.form.answers, tc.want, slices.Equal[[]string]) {
			t.Errorf("%s: done %v, answers %q, want %q", label, done, tc.form.answers, tc.want)
		}
	}
}

// The form fits any terminal: it draws the rows it said it would, none too
// wide, and always the one under the cursor.
func TestQuestionFormFits(t *testing.T) {
	m := newTestModel(t)
	q := coding.Question{Question: strings.Repeat("a long question ", 60), Multiple: true}
	for range 20 {
		q.Options = append(q.Options, strings.Repeat("option ", 20))
	}
	f := newQuestionForm(coding.QuestionEvent{ID: "q1", Questions: []coding.Question{q}})
	f.typeText(strings.Repeat("words\r\nand\tmore\rof\athem ", 30) + "end")
	for _, width := range []int{1, 5, 20, 120} {
		for avail := 1; avail < 30; avail++ {
			view := ansi.Strip(f.view(m.r.st, width, avail))
			rows := strings.Split(view, "\n")
			if len(rows) > avail || len(rows) != f.height(width, avail) {
				t.Fatalf("%dx%d: %d rows, height says %d", width, avail, len(rows), f.height(width, avail))
			}
			if !strings.Contains(view, "›") {
				t.Fatalf("%dx%d: the cursor is off screen", width, avail)
			}
			if strings.ContainsAny(view, "\r\t\a") {
				t.Fatalf("%dx%d: control characters in %q", width, avail, view)
			}
			for _, r := range rows {
				if width >= 5 && ansi.StringWidth(r) > width {
					t.Fatalf("%dx%d: %q is too wide", width, avail, r)
				}
			}
		}
	}
}

func TestQuestionInTheTUI(t *testing.T) {
	for _, tc := range []struct {
		name, key, want string
	}{{"answered", "enter", "Which database? → SQLite"}, {"dismissed", "esc", "question dismissed"}} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := coding.Open(coding.Options{
				Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{}, NoSession: true, Questions: true,
				Provider: fake.New(fake.ToolCalls("", fake.Call{ID: "c", Name: "script", Args: map[string]any{
					"code": `const r = await tools.question({questions: [{question: "Which database?", options: ["Postgres", "SQLite"]}]}); return r.text`,
				}}), fake.Text("done")),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			m := newModel(s, "")
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
			m.input.SetValue("a draft")
			// Drive the model by hand, as the program would.
			drain := func(until func() bool) {
				t.Helper()
				for deadline := time.Now().Add(20 * time.Second); !until(); {
					if time.Now().After(deadline) {
						t.Fatalf("timed out:\n%s", screen(m))
					}
					select {
					case e := <-m.bridge.ch:
						m.Update(sessionEventsMsg{e})
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			finished := make(chan error, 1)
			go func() { finished <- s.Prompt(context.Background(), "go") }()
			drain(func() bool { return m.question != nil })
			for _, want := range []string{"Which database?", "› Postgres", "SQLite", "type your own answer", "waiting for your answer"} {
				if !strings.Contains(screen(m), want) {
					t.Errorf("no %q on screen:\n%s", want, screen(m))
				}
			}
			press(m, "down", tc.key)
			if m.question != nil {
				t.Fatal("the form stayed open")
			}
			settled := false
			drain(func() bool {
				select {
				case err := <-finished:
					if err != nil {
						t.Fatal(err)
					}
					settled = true
				default:
				}
				return settled && len(m.bridge.ch) == 0
			})
			if !strings.Contains(screen(m), tc.want) || m.input.Value() != "a draft" {
				t.Errorf("draft %q, screen:\n%s", m.input.Value(), screen(m))
			}
		})
	}
}

// However long the question, its answer is readable in the transcript.
func TestLongQuestionKeepsItsAnswerInTheTranscript(t *testing.T) {
	m := newTestModel(t)
	q := []coding.Question{{Question: strings.Repeat("a long question ", 20) + "?"}}
	m.Update(sessionEventsMsg{coding.QuestionEvent{ID: "q1", Questions: q}})
	m.Update(sessionEventsMsg{coding.QuestionClosedEvent{ID: "q1", Answers: [][]string{{"Zanzibar"}}}})
	if m.question != nil || !strings.Contains(screen(m), "Zanzibar") {
		t.Errorf("the answer is not on screen:\n%s", screen(m))
	}
}

// A pasted answer reaches the agent as it was, and the screen as plain text.
func TestPastedAnswer(t *testing.T) {
	const pasted = "one\r\n\ttwo\x1b[31m\a "
	m := newTestModel(t)
	q := []coding.Question{{Question: "What\rname?", Options: []string{"a\ab"}}}
	m.Update(sessionEventsMsg{coding.QuestionEvent{ID: "q1", Questions: q}})
	m.Update(tea.PasteMsg{Content: pasted})
	if m.question.typed != pasted {
		t.Errorf("typed %q", m.question.typed)
	}
	for _, want := range []string{"What name?", "one  two"} {
		if !strings.Contains(screen(m), want) {
			t.Errorf("no %q on screen:\n%q", want, screen(m))
		}
	}
	check := func() {
		t.Helper()
		if s := screen(m); strings.ContainsAny(s, "\r\t\a") {
			t.Errorf("control characters on screen: %q", s)
		}
	}
	check()
	m.Update(sessionEventsMsg{coding.QuestionClosedEvent{ID: "q1", Answers: [][]string{{pasted}}}})
	if !strings.Contains(screen(m), "two") {
		t.Error("the answer is not in the transcript")
	}
	check()
}
