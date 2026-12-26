package coding

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/codemode"
)

const uiAnswer = `{"model":"judge-1","answers":{"ui":{"type":"noul","noul":0.75}},"usage":{"input_tokens":5,"output_tokens":0,"cost":0.4}}`

// decideSession runs one script against a decision endpoint, and returns the
// session, what the script gave back and the requests the endpoint got.
func decideSession(t *testing.T, code string, opts Options, answer http.HandlerFunc) (*Session, string, []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var reqs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	yes := true
	opts.Cwd, opts.Home, opts.NoSession = t.TempDir(), t.TempDir(), true
	if opts.Provider == nil {
		opts.Provider = fake.New(scriptCall(code), fake.Text("done"))
	}
	reports := &yes
	if opts.Role == "silent" { // a provider that says nothing of costs
		reports, opts.Role = nil, ""
	}
	opts.Settings = &Settings{DefaultProvider: "p", DefaultModel: "chat", DecisionModel: "d/judge", Providers: map[string]ProviderConfig{
		"p": {BaseURL: srv.URL, APIKey: "k", ReportsCost: &yes, Models: []string{"chat"}},
		"d": {BaseURL: srv.URL, DecisionsBaseURL: srv.URL, APIKey: "k", ReportsCost: reports, DecisionModels: []string{"judge"}, Models: []string{"chat"}},
	}}
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	_ = s.Prompt(context.Background(), "go")
	return s, scriptResult(t, s), reqs
}

func replying(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

const askUI = `tools.decide({state: {title: "Add a flag"}, questions: {ui: {type: "yesNo", instructions: "Does it touch the UI?"}}})`

func TestDecideInAScript(t *testing.T) {
	s, got, reqs := decideSession(t, `const r = await `+askUI+`; return JSON.stringify([r.text, r.details])`, Options{}, replying(uiAnswer))
	if want := `["{\"ui\":{\"type\":\"yesNo\",\"yes\":0.75}}",{"answers":{"ui":{"type":"yesNo","yes":0.75}},"model":"judge-1","costUSD":0.4}]`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	state, _ := reqs[0]["state"].(map[string]any)
	if reqs[0]["model"] != "judge" || state["title"] != "Add a flag" {
		t.Errorf("requests %v", reqs)
	}
	if d := scriptRecord(t, s); d.CostUSD != 0.4 || d.Calls[0].CostUSD != 0.4 {
		t.Errorf("the script's record %+v", d)
	}
	if c := s.Cost(); c.Scripts != 0.4 || s.TypedCost() != 0 {
		t.Errorf("cost %+v, typed %v", c, s.TypedCost())
	}
}

func scriptRecord(t *testing.T, s *Session) codemode.Details {
	t.Helper()
	for _, m := range s.Harness.Messages() {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			return r.Details.(codemode.Details)
		}
	}
	t.Fatal("no script result")
	return codemode.Details{}
}

// Choices and scores reach the script in the shapes its description gives,
// from calls made together.
func TestDecideChoicesAndScores(t *testing.T) {
	code := `const ask = (state) => tools.decide({state, questions: {
  area: {type: "choice", instructions: "Which part?", options: {api: "the API", cli: "the CLI"}},
  risk: {type: "score", instructions: "How risky?", levels: ["low", "medium", "high"]}}});
const rs = await Promise.all([ask("a"), ask(["b"]), ask(0), ask(false)]);
const {area, risk} = rs[3].details.answers;
return [area.choice, area.probabilities.cli, area.confidence, risk.score, risk.levelProbabilities.join("/")].join()`
	_, got, reqs := decideSession(t, code, Options{}, replying(`{"answers":{
"area":{"type":"choice","choice":"api","probabilities":{"api":0.75,"cli":0.25},"confidence":0.5},
"risk":{"type":"score","score":1.5,"probabilities":{"0":0.25,"2":0.75}}}}`))
	if got != "api,0.25,0.5,1.5,0.25/0/0.75" || len(reqs) != 4 {
		t.Errorf("%d requests, got %q", len(reqs), got)
	}
}

func TestDecideRefusals(t *testing.T) {
	for args, want := range map[string]string{
		`{questions: {q: {type: "yesNo", instructions: "?"}}}`:                    `"state" is required`,
		`{state: "", questions: {q: {type: "yesNo", instructions: "?"}}}`:         `"state" is required`,
		`{state: " \n", questions: {q: {type: "yesNo", instructions: "?"}}}`:      `"state" is required`,
		`{state: "x", model: "a/b", questions: {}}`:                               `cannot choose the decision model`,
		`{state: "x", system: "be strict", questions: {}}`:                        `takes no system`,
		`{state: "x", prompt: "?", questions: {}}`:                                `unknown argument "prompt"`,
		`{state: "x", label: 1, questions: {}}`:                                   `"label" must be a string`,
		`{state: "x"}`:                                                            `questions must be an object`,
		`{state: "x", questions: {}}`:                                             `ask at least one`,
		`{state: "x", questions: {q: {type: "maybe", instructions: "?"}}}`:        `type must be`,
		`{state: "x", questions: {q: {type: "yesNo", instructions: "?", hm: 1}}}`: `unknown field`,
	} {
		_, got, reqs := decideSession(t, `const r = await tools.decide(`+args+`); return r.isError + " " + r.text`, Options{}, replying(uiAnswer))
		if !strings.HasPrefix(got, "true ") || !strings.Contains(got, want) || len(reqs) != 0 {
			t.Errorf("%s: %d requests, got %q, want %q", args, len(reqs), got, want)
		}
	}
}

// A provider's limit stops the script's later model calls of every kind; any
// other failure is that call's alone.
func TestDecideStopsAtAProvidersLimit(t *testing.T) {
	code := `const a = await ` + askUI + `; const b = await ` + askUI + `; const c = await tools.llm({prompt: "x"}); return [a, b, c].map(r => r.text).join("\n")`
	_, got, reqs := decideSession(t, code, Options{}, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"quota exceeded"}`, http.StatusPaymentRequired)
	})
	if strings.Count(got, "hit a limit") != 2 || len(reqs) != 1 {
		t.Errorf("%d requests, got %q", len(reqs), got)
	}
	_, got, reqs = decideSession(t, code, Options{}, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"no such thing"}`, http.StatusBadRequest)
	})
	if strings.Contains(got, "hit a limit") || len(reqs) != 2 {
		t.Errorf("%d requests, got %q", len(reqs), got)
	}
}

// A rate limit does as well, and llm's limits stop decide.
func TestDecideSharesProviderLimits(t *testing.T) {
	_, got, reqs := decideSession(t, `const a = await `+askUI+`; const b = await `+askUI+`; return b.text`, Options{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600") // too long to wait for
		http.Error(w, `{"error":"slow down"}`, http.StatusTooManyRequests)
	})
	if !strings.Contains(got, "hit a limit") || len(reqs) != 1 {
		t.Errorf("rate limited: %d requests, got %q", len(reqs), got)
	}
	p := fake.New(scriptCall(`await tools.llm({prompt: "x"}); return (await `+askUI+`).text`), fake.Fail("rate limit reached"), fake.Text("done"))
	_, got, reqs = decideSession(t, "", Options{Provider: p}, replying(uiAnswer))
	if !strings.Contains(got, "hit a limit") || len(reqs) != 0 {
		t.Errorf("after llm: %d requests, got %q", len(reqs), got)
	}
}

// endedContext is cancelled once ended is set, too late for the call under
// way to notice.
type endedContext struct {
	context.Context
	ended *atomic.Bool
}

func (c endedContext) Err() error {
	if c.ended.Load() {
		return context.Canceled
	}
	return nil
}

// An answer that comes as the script is stopped was still paid for.
func TestDecideCostsWhenCancelledTooLate(t *testing.T) {
	var ended atomic.Bool
	s, _, _ := decideSession(t, `return 1`, Options{}, func(w http.ResponseWriter, _ *http.Request) {
		ended.Store(true)
		_, _ = io.WriteString(w, uiAnswer)
	})
	_, err := s.callDecider(endedContext{context.Background(), &ended}, "x", map[string]agent.Question{"ui": {Type: agent.QuestionYesNo, Instructions: "?"}})
	if c := s.Cost(); !errors.Is(err, context.Canceled) || c.Total() != 0.4 {
		t.Errorf("%v, cost %+v", err, c)
	}
}

// Under a cost limit, a model that names no provider is refused for that, not
// for the default provider's silence about cost.
func TestCostLimitNamesTheRealFault(t *testing.T) {
	settings := &Settings{DefaultProvider: "p", DefaultModel: "chat", DecisionModel: "nosuch/judge", Providers: map[string]ProviderConfig{
		"p": {BaseURL: "http://127.0.0.1:1", APIKeyEnv: "MALACHI_TEST_UNSET_KEY", Models: []string{"chat"}, DecisionModels: []string{"judge"}},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true, Limits: RunLimits{MaxCostUSD: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	qs := map[string]agent.Question{"q": {Type: agent.QuestionYesNo, Instructions: "?"}}
	_, inScript := s.callDecider(context.Background(), "x", qs)
	_, direct := s.Decide(context.Background(), "nosuch/judge", "x", qs)
	for name, err := range map[string]error{"script": inScript, "session": direct} {
		if err == nil || !strings.Contains(err.Error(), `no provider is named "nosuch"`) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for ref, want := range map[string]string{"": "no decision model given", "p/chat": "a decision model is wanted"} {
		if _, err := s.Decide(context.Background(), ref, "x", qs); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("model %q: %v, want %q", ref, err, want)
		}
	}
	if _, err := s.Decide(context.Background(), "p/judge", "x", qs); !errors.Is(err, ErrCostNotReported) {
		t.Errorf("a silent provider: %v", err)
	}
}

// Advice names only the tools there are.
func TestDecideAdviceWithoutLLM(t *testing.T) {
	for _, tc := range []struct {
		tools     []string
		want, not []string
	}{
		{[]string{"read", "decide", "agent"}, []string{readSeveralWithDecide, ordinaryCallWithModel}, []string{"llm", codemode.OrdinaryCallGuideline}},
		{[]string{"read", "decide", "llm"}, []string{readSeveralWithBoth, ordinaryCallWithModel, "Use llm instead"}, nil},
	} {
		s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{DecisionModel: "d/judge"}, Provider: fake.New(), NoSession: true, Tools: tc.tools})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		all := s.system + scriptDescription(s)
		for _, w := range tc.want {
			if !strings.Contains(all, w) {
				t.Errorf("%v: lacks %q", tc.tools, w)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(all, n) {
				t.Errorf("%v: has %q", tc.tools, n)
			}
		}
	}
}

// What decide costs counts toward the run, and a provider that does not say
// is refused under a limit.
func TestDecideUnderACostLimit(t *testing.T) {
	code := `let out = []; for (let i = 0; i < 4; i++) out.push((await ` + askUI + `).text); return out.join("\n")`
	_, got, reqs := decideSession(t, code, Options{Limits: RunLimits{MaxCostUSD: 1}}, replying(uiAnswer))
	if len(reqs) != 3 || !strings.Contains(got, "reached its cost limit") {
		t.Errorf("%d requests, got %q", len(reqs), got)
	}
	_, got, reqs = decideSession(t, code, Options{Role: "silent", Limits: RunLimits{MaxCostUSD: 1}}, replying(uiAnswer))
	if len(reqs) != 0 || !strings.Contains(got, `model "d/judge"`) {
		t.Errorf("silent about cost: %d requests, got %q", len(reqs), got)
	}
}

// decide is there only where the user named a decision model and left the
// tool in.
func TestDecideIsOptIn(t *testing.T) {
	for _, tc := range []struct {
		model string
		tools []string
		want  bool
	}{{"", nil, false}, {"d/judge", nil, true}, {"d/judge", []string{"read"}, false}, {"", []string{"decide", "read"}, false}, {"d/judge", []string{"decide", "read"}, true}} {
		s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{DecisionModel: tc.model}, Provider: fake.New(), NoSession: true, Tools: tc.tools})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		if got := strings.Contains(scriptDescription(s), "### tools.decide("); got != tc.want {
			t.Errorf("%+v: offered %v", tc, got)
		}
		if got := strings.Contains(s.system, decideGuideline); got != tc.want {
			t.Errorf("%+v: advised %v", tc, got)
		}
		if tc.tools == nil && (strings.Contains(s.system, llmGuidelineWithDecide) != tc.want || strings.Contains(s.system, llmGuideline) == tc.want) {
			t.Errorf("%+v: llm's advice does not follow", tc)
		}
	}
}

// The script tool's listing leaves out nested arguments, so the question types
// have to be in what it does show.
func TestDecideListingShowsTheQuestionTypes(t *testing.T) {
	s, _ := openAsking(t, Options{})
	s.decisionModelSet = "d/judge"
	for _, tool := range s.toolsFor(CodeModeOn) {
		if tool.Name != "script" {
			continue
		}
		for _, want := range []string{`type: "yesNo"`, `type: "score", instructions, levels:`, `type: "choice", instructions, options:`, "details.answers.NAME.yes", "state (any): "} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("the listing lacks %s", want)
			}
		}
		return
	}
	t.Error("no script tool")
}

func TestDecideDetailsFitTheSchema(t *testing.T) {
	half := 0.5
	d := decideDetails{Model: "m", CostUSD: 1, Answers: map[string]DecisionAnswer{
		"a": {Type: wireYesNo, Yes: &half},
		"b": {Type: wireChoice, Choice: "x", Probabilities: map[string]float64{"x": 1}, Confidence: &half},
		"c": {Type: wireScore, Score: &half, LevelProbabilities: []float64{0.5, 0.5}},
	}}
	var v any
	raw, _ := json.Marshal(d)
	_ = json.Unmarshal(raw, &v)
	if errs := schemaErrors("decide", decideOutputSchema, v); len(errs) > 0 {
		t.Error(errs)
	}
}

func TestDecideSummary(t *testing.T) {
	qs := map[string]any{"ui": nil, "area": nil}
	for want, args := range map[string]map[string]any{
		"decide area, ui":   {"questions": qs, "state": "x"},
		"decide sort issue": {"questions": qs, "label": "sort  issue"},
	} {
		if got := SummarizeToolCall(decideToolName, args); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// SetDecisionModel finds a model as SetScriptModel does, adds and removes the
// tool with it, and lasts into the sessions this one opens.
func TestSetDecisionModel(t *testing.T) {
	settings := &Settings{DefaultProvider: "p", DefaultModel: "big", DecisionModel: "d/judge-1", Providers: map[string]ProviderConfig{
		"p": {BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"big"}, DecisionModels: []string{"umpire"}, DecisionsBaseURL: "http://127.0.0.1:1"},
		"d": {BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"chat"}, DecisionModels: []string{"judge-1", "judge-2"}, DecisionsBaseURL: "http://127.0.0.1:1"},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	for _, tc := range []struct{ ref, want, err string }{
		{"JUDGE-2", "d/judge-2", ""},
		{"judge", "d/judge-2", "matches several models: d/judge-2, d/judge-1"},
		{"ump", "p/umpire", ""},
		{"d/chat", "p/umpire", "a decision model is wanted"},
		{"nosuch/judge-1", "p/umpire", "no model matches"},
		{"d/", "p/umpire", "names no model"},
		{"", "", ""},
		{"2", "d/judge-2", ""}, // the provider in settings is searched even now
	} {
		err := s.SetDecisionModel(tc.ref)
		if s.DecisionModel() != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: %q, %v; want %q, %q", tc.ref, s.DecisionModel(), err, tc.want, tc.err)
		}
		on := tc.want != ""
		if strings.Contains(scriptDescription(s), "### tools.decide(") != on || strings.Contains(s.Harness.Config().System, decideGuideline) != on {
			t.Errorf("%q: the tool does not follow", tc.ref)
		}
	}
	next, err := s.Reopen("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	if next.DecisionModel() != "d/judge-2" {
		t.Errorf("the next session has %q", next.DecisionModel())
	}
}

// While the agent works the model may be switched, but its tools may not
// change under it.
func TestSetDecisionModelDuringARun(t *testing.T) {
	var during []error
	var s *Session
	settings := &Settings{DefaultProvider: "d", DefaultModel: "chat", DecisionModel: "d/judge-1", Providers: map[string]ProviderConfig{
		"d": {BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"chat"}, DecisionModels: []string{"judge-1", "judge-2"}, DecisionsBaseURL: "http://127.0.0.1:1"},
	}}
	p := fake.New(func(_ context.Context, _ agent.Request, b *ai.Builder) {
		during = append(during, s.SetDecisionModel("judge-2"), s.SetDecisionModel(""))
		b.Text("ok")
		b.Done(agent.StopStop)
	})
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: p, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if during[0] != nil || during[1] == nil || s.DecisionModel() != "d/judge-2" {
		t.Errorf("switching: %v; off: %v; now %q", during[0], during[1], s.DecisionModel())
	}
}

// A model whose provider does not say what it costs is refused as it is set
// under a cost limit, not at every call.
func TestSetDecisionModelUnderACostLimit(t *testing.T) {
	yes := true
	settings := &Settings{DefaultProvider: "p", DefaultModel: "chat", Providers: map[string]ProviderConfig{
		"p":      {BaseURL: "http://127.0.0.1:1", APIKey: "k", ReportsCost: &yes, Models: []string{"chat"}, DecisionModels: []string{"judge"}, DecisionsBaseURL: "http://127.0.0.1:1"},
		"silent": {BaseURL: "http://127.0.0.1:1", APIKey: "k", DecisionModels: []string{"umpire"}, DecisionsBaseURL: "http://127.0.0.1:1"},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, NoSession: true, Limits: RunLimits{MaxCostUSD: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.SetDecisionModel("silent/umpire"); !errors.Is(err, ErrCostNotReported) || s.DecisionModel() != "" {
		t.Errorf("silent: %v, set to %q", err, s.DecisionModel())
	}
	if err := s.SetDecisionModel("judge"); err != nil {
		t.Error(err)
	}
}

// A setting that names no provider offers nothing to match.
func TestSetDecisionModelIgnoresABadSetting(t *testing.T) {
	for _, bad := range []string{"typo/judge", "p/chat", "p/"} {
		settings := &Settings{DefaultProvider: "p", DefaultModel: "chat", DecisionModel: bad, Providers: map[string]ProviderConfig{
			"p": {BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"chat"}, DecisionModels: []string{"umpire"}, DecisionsBaseURL: "http://127.0.0.1:1"},
		}}
		s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, NoSession: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		for _, ref := range []string{"judge", "chat"} {
			if err := s.SetDecisionModel(ref); err == nil || !strings.Contains(err.Error(), "no model matches") {
				t.Errorf("%s: %q gave %v, set to %q", bad, ref, err, s.DecisionModel())
			}
		}
		if err := s.SetDecisionModel("ump"); err != nil || s.DecisionModel() != "p/umpire" {
			t.Errorf("%s: %v, set to %q", bad, err, s.DecisionModel())
		}
	}
}

// Setters that race take turns: the tool and the model agree afterwards, and a
// switch that succeeded is not undone by an "off" that came first.
func TestSetDecisionModelTakesTurns(t *testing.T) {
	settings := &Settings{DefaultProvider: "d", DefaultModel: "chat", DecisionModel: "d/judge-1", Providers: map[string]ProviderConfig{
		"d": {BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"chat"}, DecisionModels: []string{"judge-1", "judge-2"}, DecisionsBaseURL: "http://127.0.0.1:1"},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	// As while another setter is under way.
	s.decisionMu.Lock()
	switched := make(chan error, 1)
	go func() { switched <- s.SetDecisionModel("judge-2") }()
	select {
	case err := <-switched:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	s.decisionMu.Unlock()
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			if err := s.SetDecisionModel([]string{"", "judge-2"}[i%2]); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if on := s.DecisionModel() != ""; strings.Contains(scriptDescription(s), "### tools.decide(") != on {
		t.Errorf("set to %q, but the tool does not follow", s.DecisionModel())
	}
}
