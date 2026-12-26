package coding

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/codemode"
)

const askScript = `
const r = await tools.question({questions: [
	{question: "Which database?", options: ["Postgres", "SQLite"]},
	{question: "Which extras?", options: ["cache", "queue"], multiple: true},
]});
return r.isError ? "none: " + r.text : JSON.stringify(r.details);`

func scriptCall(code string) fake.Script {
	return fake.ToolCalls("", fake.Call{ID: "c1", Name: codemode.ToolName, Args: map[string]any{"code": code}})
}

func openAsking(t *testing.T, opts Options, scripts ...fake.Script) (*Session, *fake.Provider) {
	t.Helper()
	p := fake.New(scripts...)
	if opts.Cwd == "" {
		opts.Cwd = t.TempDir()
	}
	opts.Home, opts.Settings, opts.Provider, opts.NoSession = t.TempDir(), &Settings{}, p, true
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, p
}

func scriptResult(t *testing.T, s *Session) string {
	t.Helper()
	for _, m := range slices.Backward(s.Harness.Messages()) {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			return r.Text()
		}
	}
	t.Fatal("the script has no result")
	return ""
}

func scriptDescription(s *Session) string {
	for _, tool := range s.toolsFor(s.CodeMode().Mode) {
		if tool.Name == codemode.ToolName {
			return tool.Description
		}
	}
	return ""
}

func TestScriptAsksTheUser(t *testing.T) {
	for name, tc := range map[string]struct {
		settle func(s *Session, id string)
		want   string
		closed string
	}{
		"answered": {func(s *Session, id string) {
			for _, bad := range [][][]string{{{"SQLite"}}, {{"Postgres", "SQLite"}, {}}} {
				if s.AnswerQuestion(id, bad) == nil {
					t.Errorf("%v was taken as an answer", bad)
				}
			}
			if s.AnswerQuestion("q9", [][]string{{}, {}}) == nil {
				t.Error("an unknown question was answered")
			}
			if err := s.AnswerQuestion(id, [][]string{{"DuckDB, please"}, {"cache", "queue"}}); err != nil {
				t.Error(err)
			}
			if s.DismissQuestion(id) == nil {
				t.Error("an answered question was dismissed")
			}
		}, `{"answers":[["DuckDB, please"],["cache","queue"]]}`,
			`{"type":"question_closed","questionId":"q1","answers":[["DuckDB, please"],["cache","queue"]]}`},
		"left blank": {func(s *Session, id string) { _ = s.AnswerQuestion(id, [][]string{{}, nil}) },
			`{"answers":[[],[]]}`, `{"type":"question_closed","questionId":"q1","answers":[[],[]]}`},
		"dismissed": {func(s *Session, id string) { _ = s.DismissQuestion(id) },
			"none: the user dismissed", `{"type":"question_closed","questionId":"q1","dismissed":true}`},
		"aborted": {func(s *Session, _ string) { s.Abort() }, "aborted", `{"type":"question_closed","questionId":"q1"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := openAsking(t, Options{Questions: true}, scriptCall(askScript), fake.Text("ok"))
			var closed []string
			s.Subscribe(func(e any) {
				switch e := e.(type) {
				case QuestionEvent:
					if len(e.Questions) != 2 || !e.Questions[1].Multiple {
						t.Errorf("asked %+v", e.Questions)
					}
					tc.settle(s, e.ID)
				case QuestionClosedEvent:
					raw, _ := json.Marshal(e)
					closed = append(closed, string(raw))
				}
			})
			if err := s.Prompt(context.Background(), "go"); err != nil {
				t.Fatal(err)
			}
			s.Flush()
			if got := scriptResult(t, s); !strings.Contains(got, tc.want) {
				t.Errorf("the script got %q, want %q", got, tc.want)
			}
			if !slices.Equal(closed, []string{tc.closed}) {
				t.Errorf("closed %v, want %s", closed, tc.closed)
			}
		})
	}
}

func TestQuestionsAreNotAskedDuringAGoal(t *testing.T) {
	s, _ := openAsking(t, Options{Questions: true, Goal: "ship it", GoalMaxCycles: 1}, scriptCall(askScript), fake.Text("ok"), fake.Text(`{"verdict":"complete","reason":"done"}`))
	if !strings.Contains(s.Harness.Config().System, "Nobody answers questions meanwhile") {
		t.Error("the prompt does not say that nobody answers")
	}
	s.Subscribe(func(e any) {
		if q, ok := e.(QuestionEvent); ok {
			t.Error("the user was asked")
			_ = s.DismissQuestion(q.ID)
		}
	})
	_ = s.Prompt(context.Background(), "go")
	s.Flush()
	if got := scriptResult(t, s); !strings.Contains(got, "works toward a goal") {
		t.Errorf("the script got %q", got)
	}
}

// The tool is there only for a frontend that answers, only in scripts, and
// stays through /new.
func TestQuestionToolIsOffered(t *testing.T) {
	const section = "### tools.question("
	t.Setenv("OPENCODE_API_KEY", "k") // Reopen makes a real provider
	s, _ := openAsking(t, Options{})
	if strings.Contains(scriptDescription(s), section) {
		t.Error("offered with nobody to answer")
	}
	if err := s.SetQuestions(true); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{CodeModeOn, CodeModeExplore, CodeModeStrict} {
		if err := s.SetCodeMode(mode); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(scriptDescription(s), section) {
			t.Errorf("%s: not offered to scripts", mode)
		}
		if slices.Contains(s.ToolNames(), questionToolName) {
			t.Errorf("%s: offered directly", mode)
		}
	}
	next, err := s.Reopen("")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if !next.Questions() || !strings.Contains(scriptDescription(next), section) {
		t.Error("a new session dropped it")
	}
	if err := next.SetQuestions(false); err != nil || strings.Contains(scriptDescription(next), section) {
		t.Errorf("still offered once turned off (%v)", err)
	}
}

func TestMalformedQuestions(t *testing.T) {
	for _, bad := range []string{
		`{}`, `{"questions":[]}`, `{"questions":"which?"}`, `{"questions":[{"question":" "}]}`,
		`{"questions":[{"question":"a","options":[{"label":"x"}]}]}`, `{"questions":[{"question":"a","options":[""]}]}`,
	} {
		var args map[string]any
		_ = json.Unmarshal([]byte(bad), &args)
		if q, err := parseUserQuestions(args); err == nil {
			t.Errorf("%s: taken as %+v", bad, q)
		}
	}
}

func TestUnattendedPrompt(t *testing.T) {
	for _, unattended := range []bool{false, true} {
		s, _ := openAsking(t, Options{Unattended: unattended})
		sys := s.Harness.Config().System
		if strings.Contains(sys, "Nobody can answer") != unattended || strings.Contains(sys, "Ask before destructive") == unattended {
			t.Errorf("unattended %v: the prompt says otherwise", unattended)
		}
	}
}

func TestQuestionDetailsFitTheSchema(t *testing.T) {
	var v any
	raw, _ := json.Marshal(questionDetails{Answers: [][]string{{"a"}, {}}})
	_ = json.Unmarshal(raw, &v)
	if errs := schemaErrors("question", questionOutputSchema, v); len(errs) > 0 {
		t.Error(errs)
	}
}

// A call whose run has ended already does not flash a question at the user.
func TestEndedRunAsksNothing(t *testing.T) {
	s, _ := openAsking(t, Options{Questions: true})
	s.Subscribe(func(e any) {
		switch e.(type) {
		case QuestionEvent, QuestionClosedEvent:
			t.Errorf("sent %T", e)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.ask(ctx, []Question{{Question: "a?"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	s.Flush()
}

// A list of tools that leaves question out leaves it out of scripts too.
func TestToolListDecidesQuestion(t *testing.T) {
	for _, tc := range []struct {
		tools   []string
		enabled bool
		want    bool
	}{{nil, true, true}, {[]string{"read"}, true, false}, {[]string{"read", "question"}, true, true}, {[]string{"read", "question"}, false, false}} {
		s, _ := openAsking(t, Options{Questions: tc.enabled, Tools: tc.tools})
		if got := strings.Contains(scriptDescription(s), "### tools.question("); got != tc.want {
			t.Errorf("tools %v, questions %v: offered %v", tc.tools, tc.enabled, got)
		}
	}
}

func TestQuestionSummary(t *testing.T) {
	for args, want := range map[string]string{
		`{}`: "ask", `{"questions":[{}]}`: "ask", `{"questions":[{"question":" "},{"question":"b?"}]}`: "ask (+1 more)",
		`{"questions":[{"question":"a\nb?"},{"question":"c?"}]}`: "ask a b? (+1 more)",
	} {
		var v map[string]any
		_ = json.Unmarshal([]byte(args), &v)
		if got := SummarizeToolCall(questionToolName, v); got != want {
			t.Errorf("%s: %q, want %q", args, got, want)
		}
	}
}
