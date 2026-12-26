package coding

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
)

const uiAnswer = `{"model":"judge-1","answers":{"ui":{"type":"noul","noul":0.75}},"usage":{"input_tokens":5,"output_tokens":0,"cost":0.4}}`

// decideSession runs one script against a decision endpoint, and returns the
// session, what the script gave back and the requests the endpoint got.
func decideSession(t *testing.T, code string, opts Options, answer http.HandlerFunc) (*Session, string, []map[string]any) {
	t.Helper()
	var reqs []map[string]any
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		reqs = append(reqs, req) // scripts here call one at a time
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	yes := true
	opts.Cwd, opts.Home, opts.NoSession = t.TempDir(), t.TempDir(), true
	opts.Provider = fake.New(scriptCall(code), fake.Text("done"))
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
	state, _ := reqs[0]["state"].(map[string]any)
	if len(reqs) != 1 || reqs[0]["model"] != "judge" || state["title"] != "Add a flag" {
		t.Errorf("requests %v", reqs)
	}
	if c := s.Cost(); c.Scripts != 0.4 || s.TypedCost() != 0 {
		t.Errorf("cost %+v, typed %v", c, s.TypedCost())
	}
}

func TestDecideRefusals(t *testing.T) {
	for args, want := range map[string]string{
		`{questions: {q: {type: "yesNo", instructions: "?"}}}`:            `"state" is required`,
		`{state: "", questions: {q: {type: "yesNo", instructions: "?"}}}`: `"state" is required`,
		`{state: "x"}`:                `questions must be an object`,
		`{state: "x", questions: {}}`: `ask at least one`,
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
	s.settings.DecisionModel = "d/judge"
	for _, tool := range s.toolsFor(CodeModeOn) {
		if tool.Name != "script" {
			continue
		}
		for _, want := range []string{`type: "yesNo"`, `type: "score", instructions, levels:`, `type: "choice", instructions, options:`} {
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
