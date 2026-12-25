package rpc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
)

func TestQuestionsOverRPC(t *testing.T) {
	ask := fake.ToolCalls("", fake.Call{ID: "c", Name: "script", Args: map[string]any{
		"code": `const r = await tools.question({questions: [{question: "Which database?", options: ["Postgres", "SQLite"]}]}); return r.text`,
	}})
	s := openSession(t, fake.New(ask, fake.Text("one"), ask, fake.Text("two")))
	c := serve(t, s)

	c.send(`{"id":"s","type":"get_state"}`)
	if q := planData(c.response("s"))["questions"]; q != false {
		t.Fatalf("questions before opting in: %v", q)
	}
	c.send(`{"id":"on","type":"set_questions","enabled":true}`)
	if r := c.response("on"); r["success"] != true || planData(r)["questions"] != true {
		t.Fatalf("set_questions: %v", r)
	}
	c.send(`{"id":"p","type":"prompt","message":"go"}`)
	ev := c.event("question")
	raw, _ := json.Marshal(ev)
	if want := `{"questionId":"q1","questions":[{"options":["Postgres","SQLite"],"question":"Which database?"}],"type":"question"}`; string(raw) != want {
		t.Fatalf("event %s, want %s", raw, want)
	}
	c.send(`{"id":"busy","type":"set_questions","enabled":false}`)
	if r := c.response("busy"); r["success"] != false || !s.Questions() {
		t.Errorf("set_questions during a run: %v", r)
	}
	for _, bad := range []string{
		`"questionId":"q1"`, `"answers":[["SQLite"]]`, `"questionId":"q1","answers":["SQLite"]`, `"questionId":"q1","answers":[[1]]`,
		`"questionId":"q1","answers":[]`, `"questionId":"q7","answers":[["SQLite"]]`,
		`"questionId":"q1","dismiss":false`, `"questionId":"q1","dismiss":true,"answers":[["SQLite"]]`,
	} {
		c.send(`{"id":"bad","type":"answer_question",` + bad + `}`)
		if r := c.response("bad"); r["success"] != false {
			t.Errorf("%s was accepted", bad)
		}
	}
	c.send(`{"id":"a","type":"answer_question","questionId":"q1","answers":[["SQLite"]]}`)
	if r := c.response("a"); r["success"] != true || !hasType(c.seen, "question_closed") {
		t.Fatalf("answer_question: %v after %v", r, types(c.seen))
	}
	c.event("agent_settled")

	// Closing the stream with a question open ends the run.
	c.send(`{"id":"p2","type":"prompt","message":"again"}`)
	c.event("question")
	c.close()
	all, _ := json.Marshal(c.seen)
	if !strings.Contains(string(all), "Which database? → SQLite") {
		t.Error("the script did not get the answer")
	}
	if n := countType(c.seen, "question_closed"); n != 2 {
		t.Errorf("%d question_closed events, want 2", n)
	}
}
