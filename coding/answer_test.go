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
)

var verdictSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"verdict": map[string]any{"type": "string", "enum": []any{"pass", "fail"}},
		"summary": map[string]any{"type": "string"},
		"findings": map[string]any{"type": "array", "items": map[string]any{
			"type":       "object",
			"properties": map[string]any{"severity": map[string]any{"type": "string", "enum": []any{"major", "minor"}}, "detail": map[string]any{"type": "string"}},
			"required":   []any{"severity", "detail"},
		}},
	},
	"required":             []any{"verdict", "summary"},
	"additionalProperties": false,
}

func answerSession(t *testing.T, p agent.Provider, spec *AnswerSpec) *Session {
	t.Helper()
	s, err := Open(Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: testSettings(100000), Model: "test/m", Provider: p,
		Answer: spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func answerCall(id string, args map[string]any) fake.Script {
	return fake.ToolCalls("", fake.Call{ID: id, Name: "answer", Args: args})
}

// A bad answer comes back as an error listing what is wrong; a good one is
// kept and ends the run without another call to the model.
func TestAnswerValidatesAndEndsRun(t *testing.T) {
	p := fake.New(
		answerCall("1", map[string]any{"verdict": "maybe", "extra": 1, "findings": []any{map[string]any{"severity": "huge"}}}),
		answerCall("2", map[string]any{"verdict": "fail", "summary": "broken", "findings": []any{map[string]any{"severity": "major", "detail": "x"}}}),
		fake.Text("never sent"),
	)
	s := answerSession(t, p, &AnswerSpec{Schema: verdictSchema})
	if _, ok := s.Answer(); ok {
		t.Fatal("an answer before any run")
	}
	if err := s.Prompt(context.Background(), "judge"); err != nil {
		t.Fatal(err)
	}
	if p.Calls() != 2 {
		t.Fatalf("calls = %d, want 2", p.Calls())
	}
	var bad *agent.ToolResultMessage
	for _, m := range s.Harness.Messages() {
		if r, ok := m.(*agent.ToolResultMessage); ok && r.ToolCallID == "1" {
			bad = r
		}
	}
	if bad == nil || !bad.IsError {
		t.Fatalf("first answer should be an error result: %+v", bad)
	}
	for _, want := range []string{
		`answer.verdict: "maybe" is not one of ["pass","fail"]`,
		"answer.summary: required but missing",
		"answer.extra: not in the schema",
		`answer.findings[0].severity: "huge" is not one of`,
		"answer.findings[0].detail: required but missing",
		"call answer again",
	} {
		if !strings.Contains(bad.Text(), want) {
			t.Errorf("error lacks %q:\n%s", want, bad.Text())
		}
	}
	raw, ok := s.Answer()
	var got struct{ Verdict, Summary string }
	if !ok || json.Unmarshal(raw, &got) != nil || got.Verdict != "fail" || got.Summary != "broken" {
		t.Fatalf("Answer = %s, %v", raw, ok)
	}
}

// An agent that stops without answering is reminded, at most
// AnswerReminders times.
func TestAnswerReminders(t *testing.T) {
	good := map[string]any{"verdict": "pass", "summary": "fine"}
	p := fake.New(fake.Text("It passes."), answerCall("1", good))
	s := answerSession(t, p, &AnswerSpec{Schema: verdictSchema})
	if err := s.Prompt(context.Background(), "judge"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Answer(); !ok || p.Calls() != 2 {
		t.Fatalf("after a reminder: answered %v, %d calls", ok, p.Calls())
	}
	if u, ok := p.Requests[1].Messages[len(p.Requests[1].Messages)-1].(*agent.UserMessage); !ok || !strings.Contains(u.Content.String(), "You stopped without calling answer") {
		t.Fatalf("second request should end with the reminder: %#v", p.Requests[1].Messages)
	}

	p = fake.New(fake.Text("a"), fake.Text("b"), fake.Text("c"), fake.Text("d"))
	s = answerSession(t, p, &AnswerSpec{Schema: verdictSchema})
	if err := s.Prompt(context.Background(), "judge"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Answer(); ok || p.Calls() != 1+AnswerReminders {
		t.Fatalf("never answering: answered %v, %d calls", ok, p.Calls())
	}

	// Each prompt asks for its own answer.
	p = fake.New(answerCall("1", good), fake.Text("no answer"), fake.Text("still none"), fake.Text("none"))
	s = answerSession(t, p, &AnswerSpec{Schema: verdictSchema})
	_ = s.Prompt(context.Background(), "first")
	_ = s.Prompt(context.Background(), "second")
	if _, ok := s.Answer(); ok {
		t.Fatal("the first prompt's answer outlived the second prompt")
	}
}

// The tool is offered directly in every code mode, named as asked, and a
// reopened session keeps it.
func TestAnswerToolOffered(t *testing.T) {
	s := answerSession(t, fake.New(), &AnswerSpec{Schema: verdictSchema, Tool: "submit_verdict", Description: "The verdict."})
	for _, mode := range codeModes {
		if err := s.SetCodeMode(mode); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(s.Harness.Config().Tools, func(t *agent.Tool) bool { return t.Name == "submit_verdict" })
		if i < 0 {
			t.Fatalf("%s: answer tool not offered", mode)
		}
		if tool := s.Harness.Config().Tools[i]; tool.Description != "The verdict." || tool.Parameters["required"] == nil {
			t.Fatalf("%s: tool = %+v", mode, tool)
		}
		if !strings.Contains(s.Harness.Config().System, "call submit_verdict with your result") {
			t.Fatalf("%s: the prompt does not say to answer", mode)
		}
	}
	next, err := s.Reopen("")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if !slices.ContainsFunc(next.Harness.Config().Tools, func(t *agent.Tool) bool { return t.Name == "submit_verdict" }) {
		t.Fatal("reopened session lost the answer tool")
	}
}

func TestAnswerSpecChecked(t *testing.T) {
	for name, spec := range map[string]*AnswerSpec{
		"no schema":  {},
		"not object": {Schema: map[string]any{"type": "string"}},
		"bad name":   {Schema: verdictSchema, Tool: "has space"},
		"built-in":   {Schema: verdictSchema, Tool: "bash"},
	} {
		if _, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: testSettings(100000), Model: "test/m", Provider: fake.New(), Answer: spec}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSchemaErrorsKeywords(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{
		"n":    map[string]any{"type": "integer", "minimum": 1, "maximum": 5},
		"s":    map[string]any{"type": []any{"string", "null"}, "minLength": 2},
		"l":    map[string]any{"type": "array", "minItems": 1, "maxItems": 2},
		"c":    map[string]any{"const": "x"},
		"any":  map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "number"}}},
		"one":  map[string]any{"oneOf": []any{map[string]any{"type": "number"}, map[string]any{"type": "integer"}}},
		"more": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "boolean"}},
	}}
	ok := map[string]any{"n": 3.0, "s": nil, "l": []any{1.0}, "c": "x", "any": "a", "one": 1.5, "more": map[string]any{"a": true}}
	if errs := schemaErrors("v", schema, ok); len(errs) > 0 {
		t.Fatalf("valid value: %v", errs)
	}
	bad := map[string]any{"n": 2.5, "s": "a", "l": []any{}, "c": "y", "any": true, "one": 2.0, "more": map[string]any{"a": "no"}}
	errs := schemaErrors("v", schema, bad)
	for _, want := range []string{"v.n: a number is not integer", "v.s: 1 characters", "v.l: 0 items", `v.c: "y" is not "x"`, "v.any: true matches 0", "v.one: 2 matches 2", "v.more.a: a string is not boolean"} {
		if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, want) }) {
			t.Errorf("missing %q in %v", want, errs)
		}
	}
	if errs := schemaErrors("v", schema, map[string]any{"n": 9.0}); len(errs) != 1 || !strings.Contains(errs[0], "9 is more than 5") {
		t.Errorf("maximum: %v", errs)
	}
}

// answerEvents runs prompt with opts and returns the session events it
// reported, in order.
func answerEvents(t *testing.T, s *Session, prompt string, opts RunOptions) (order []string, answers []AnswerEvent) {
	t.Helper()
	unsub := s.Subscribe(func(e any) {
		switch v := e.(type) {
		case AnswerEvent:
			order, answers = append(order, "answer"), append(answers, v)
		case RunLimitReachedEvent:
			order = append(order, "limit")
		case AgentSettledEvent:
			order = append(order, "settled")
		}
	})
	defer unsub()
	if err := s.PromptRun(context.Background(), prompt, opts); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	return order, answers
}

func offers(req agent.Request, name string) bool {
	return slices.ContainsFunc(req.Tools, func(t *agent.Tool) bool { return t.Name == name })
}

// A run can ask for an answer of its own: the tool is offered for that run
// only, and the answer, or its absence, is reported before the settle.
func TestRunAsksForItsOwnAnswer(t *testing.T) {
	good := map[string]any{"verdict": "pass", "summary": "fine"}
	p := fake.New(
		fake.ToolCalls("", fake.Call{ID: "1", Name: "verdict", Args: good}),
		fake.Text("plain"),
		fake.Text("a"), fake.Text("b"), fake.Text("c"),
	)
	s := answerSession(t, p, nil)
	spec := &AnswerSpec{Schema: verdictSchema, Tool: "verdict"}

	order, answers := answerEvents(t, s, "judge", RunOptions{Answer: spec})
	if strings.Join(order, ",") != "answer,settled" || answers[0].Tool != "verdict" || !strings.Contains(string(answers[0].Answer), `"pass"`) || answers[0].Error != "" {
		t.Fatalf("events %v %+v", order, answers)
	}
	if !offers(p.Requests[0], "verdict") || !strings.Contains(p.Requests[0].System, "call verdict") {
		t.Fatal("the run's answer tool is not offered, or not described in the system prompt")
	}

	// The next run asks for nothing: no tool, no event, no answer.
	order, _ = answerEvents(t, s, "chat", RunOptions{})
	if strings.Join(order, ",") != "settled" || offers(p.Requests[1], "verdict") || strings.Contains(p.Requests[1].System, "call verdict") {
		t.Fatalf("a plain run after an answering one: events %v", order)
	}
	if _, ok := s.Answer(); ok {
		t.Fatal("the answer outlived the run that gave it")
	}

	// A run that never answers says so.
	order, answers = answerEvents(t, s, "judge", RunOptions{Answer: spec})
	if strings.Join(order, ",") != "answer,settled" || answers[0].Answer != nil ||
		answers[0].Error != "no answer: the agent stopped without calling verdict, after 2 reminders" {
		t.Fatalf("events %v %+v", order, answers)
	}
}

// A run stopped at a limit without answering says which, after the limit.
func TestAnswerEventAfterLimit(t *testing.T) {
	reportsCost := false
	settings := &Settings{Providers: map[string]ProviderConfig{"test": {Name: "test", DefaultModel: "m", ReportsCost: &reportsCost}}}
	p := fake.New(fake.Text("thinking it over"))
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Model: "test/m", Provider: p, NoSession: true,
		Limits: RunLimits{MaxTurns: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	order, answers := answerEvents(t, s, "judge", RunOptions{Answer: &AnswerSpec{Schema: verdictSchema}})
	if strings.Join(order, ",") != "limit,answer,settled" || answers[0].Error != "no answer: the run stopped at the turn limit (1)" {
		t.Fatalf("events %v %+v", order, answers)
	}
}

// An answer is asked for by a prompt that starts a run, and a bad spec is
// refused before anything starts.
func TestRunAnswerRefusals(t *testing.T) {
	release := make(chan struct{})
	s := answerSession(t, fake.New(blockingReply(release, "x")), nil)
	spec := &AnswerSpec{Schema: verdictSchema}
	if err := s.SubmitRun(context.Background(), "x", "", RunOptions{Answer: &AnswerSpec{Schema: map[string]any{"type": "string"}}}); err == nil {
		t.Fatal("a non-object schema was taken")
	}
	if err := s.SubmitRun(context.Background(), "x", "", RunOptions{Answer: &AnswerSpec{Schema: verdictSchema, Tool: "bash"}}); err == nil {
		t.Fatal("an answer tool named after a built-in was taken")
	}
	if s.State().Running {
		t.Fatal("a refused prompt started a run")
	}
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "go", ""); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{BehaviorSteer, BehaviorFollowUp} {
		if err := s.SubmitRun(context.Background(), "and answer", b, RunOptions{Answer: spec}); !errors.Is(err, ErrAnswerNeedsRun) {
			t.Fatalf("%s with an answer: %v", b, err)
		}
	}
	close(release)
	ev.settled()
}
