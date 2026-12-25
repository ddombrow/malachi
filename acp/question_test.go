package acp

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

var formQuestions = []coding.Question{
	{Question: "Which database?", Options: []string{"SQLite", "Postgres"}},
	{Question: "Which extras?", Options: []string{"queue", "cache"}, Multiple: true},
	{Question: "What name?"},
}

func TestQuestionForm(t *testing.T) {
	for _, tc := range []struct {
		questions []coding.Question
		want      string
	}{
		{formQuestions, `{"sessionId":"s","mode":"form","message":"3 questions","requestedSchema":{"type":"object","properties":{` +
			`"q001":{"type":"string","title":"Which database?","enum":["SQLite","Postgres"]},"q001_custom":{"type":"string","title":"Or type your own answer"},` +
			`"q002":{"type":"array","title":"Which extras?","items":{"type":"string","enum":["queue","cache"]}},"q002_custom":{"type":"string","title":"Or type your own answer"},` +
			`"q003_custom":{"type":"string","title":"What name?"}}}}`},
		{formQuestions[:1], `{"sessionId":"s","mode":"form","message":"Which database?","requestedSchema":{"type":"object","properties":{` +
			`"q001":{"type":"string","title":"Choose one","enum":["SQLite","Postgres"]},"q001_custom":{"type":"string","title":"Or type your own answer"}}}}`},
		{formQuestions[2:], `{"sessionId":"s","mode":"form","message":"What name?","requestedSchema":{"type":"object","properties":{` +
			`"q001_custom":{"type":"string","title":"Your answer"}},"required":["q001_custom"]}}`},
	} {
		if got := mustJSON(questionForm("s", tc.questions)); got != tc.want {
			t.Errorf("form\n%s\nwant\n%s", got, tc.want)
		}
	}
}

func TestFormAnswers(t *testing.T) {
	for content, want := range map[string][][]string{
		`{}`: {nil, nil, nil},
		`{"q001":"Postgres","q002":["cache","queue"],"q003_custom":" bob "}`:               {{"Postgres"}, {"queue", "cache"}, {"bob"}},
		`{"q001":"Postgres","q001_custom":"DuckDB","q002":["cache"],"q002_custom":"cron"}`: {{"DuckDB"}, {"cache", "cron"}, nil},
		`{"q001":null,"q001_custom":" ","q002":null}`:                                      {nil, nil, nil},
		`{"q001":"Oracle"}`:   nil,
		`{"q001":["SQLite"]}`: nil,
		`{"q002":["mail"]}`:   nil,
		`{"q003_custom":3}`:   nil,
	} {
		var c map[string]json.RawMessage
		if err := json.Unmarshal([]byte(content), &c); err != nil {
			t.Fatal(err)
		}
		got, err := formAnswers(formQuestions, c)
		if (err != nil) != (want == nil) || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, %v; want %q", content, got, err, want)
		}
	}
}

func askingProvider() *fake.Provider {
	return fake.New(fake.ToolCalls("", fake.Call{ID: "c", Name: "script", Args: map[string]any{
		"code": `const r = await tools.question({questions: [{question: "Which database?", options: ["Postgres", "SQLite"]}]}); return "got: " + r.text`,
	}}), fake.Text("done"))
}

func (c *client) initializeWithForms() {
	c.t.Helper()
	resp, _ := c.await(c.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{
		"elicitation": map[string]any{"form": map[string]any{}},
	}}))
	result(c.t, resp)
}

func TestQuestionsAreAskedWithAForm(t *testing.T) {
	for name, tc := range map[string]struct {
		reply any // nil answers with an error
		want  []string
	}{
		"answered":  {map[string]any{"action": "accept", "content": map[string]any{"q001": "SQLite"}}, []string{"got: Which database? → SQLite", "**Which database? → SQLite**"}},
		"declined":  {map[string]any{"action": "decline"}, []string{"got: ", "the user dismissed"}},
		"cancelled": {map[string]any{"action": "cancel"}, []string{"the user dismissed"}},
		"malformed": {map[string]any{"action": "accept", "content": map[string]any{"q001": 7}}, []string{"could not ask", "the user dismissed"}},
		"refused":   {nil, []string{"could not ask", "the user dismissed"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := start(t, t.TempDir(), testSettings(), askingProvider())
			asked := 0
			if tc.reply != nil {
				c.onRequest = func(method string, params map[string]any) any {
					if method != "elicitation/create" || params["message"] != "Which database?" {
						t.Errorf("asked %s %v", method, params)
					}
					asked++
					return tc.reply
				}
			}
			c.initializeWithForms()
			id, _ := c.newSession(t.TempDir())
			stop, us := c.prompt(id, "go")
			if stop != stopEndTurn || (tc.reply != nil && asked != 1) {
				t.Errorf("stop %q, asked %d times", stop, asked)
			}
			for _, want := range tc.want {
				if all := mustJSON(us); !strings.Contains(all, want) {
					t.Errorf("no %q in %s", want, all)
				}
			}
		})
	}
}

// Without a client that shows forms, scripts have no question tool.
func TestQuestionsNeedAFormCapability(t *testing.T) {
	for caps, want := range map[string]bool{
		`{}`: false, `{"elicitation":null}`: false, `{"elicitation":{}}`: false, `{"elicitation":{"form":null,"url":{}}}`: false,
		`{"elicitation":{"form":{}}}`: true,
	} {
		c := start(t, t.TempDir(), testSettings())
		resp, _ := c.await(c.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": json.RawMessage(caps)}))
		result(t, resp)
		id, _ := c.newSession(t.TempDir())
		as, err := c.sv.session(id)
		if err != nil {
			t.Fatal(err)
		}
		if as.s.Questions() != want {
			t.Errorf("%s: questions %v", caps, as.s.Questions())
		}
	}
}

// Stopping the turn while the form is open takes it down.
func TestCancelTakesTheFormDown(t *testing.T) {
	c := start(t, t.TempDir(), testSettings(), askingProvider())
	c.initializeWithForms()
	id, _ := c.newSession(t.TempDir())
	pid := c.call("session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "go"}}})
	var form any
	cancelled, answered := false, false
	for !cancelled || !answered {
		m, ok := <-c.msgs
		if !ok {
			t.Fatal("connection closed")
		}
		switch {
		case m["method"] == "elicitation/create": // left open
			form = m["id"]
			c.notify("session/cancel", map[string]any{"sessionId": id})
		case m["method"] == "$/cancel_request":
			if got := m["params"].(map[string]any)["requestId"]; got != form {
				t.Errorf("cancelled request %v, want %v", got, form)
			}
			cancelled = true
			// The reply that cancelling asks for is not an answer.
			c.write(map[string]any{"jsonrpc": "2.0", "id": form, "error": map[string]any{"code": -32800, "message": "cancelled"}})
		case m["method"] == nil && m["id"] == pid:
			if r := result(t, m); r["stopReason"] != stopCancelled {
				t.Errorf("stopped with %v", r)
			}
			answered = true
		case strings.Contains(mustJSON(m), "could not ask"):
			t.Errorf("a cancelled question was reported as failed: %v", m)
		}
	}
}
