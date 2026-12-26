package coding

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/ai/openai"
	"github.com/ddombrow/malachi/codemode"
)

// llmAnswer is a reply that gives args through the answer tool.
func llmAnswer(args map[string]any) fake.Script {
	return fake.ToolCalls("", fake.Call{ID: "a1", Name: llmAnswerTool, Args: args})
}

// llmScript runs a script calling llm with args, whose calls get replies,
// and returns what it got.
func llmScript(t *testing.T, opts Options, args string, replies ...fake.Script) (string, *fake.Provider) {
	t.Helper()
	code := `const r = await tools.llm(` + args + `); return JSON.stringify({text: r.text, value: r.details?.value, isError: r.isError})`
	s, p := openAsking(t, opts, slices.Concat([]fake.Script{scriptCall(code)}, replies, []fake.Script{fake.Text("done")})...)
	s.hooks = &runHooks{retryDelay: func(int) time.Duration { return 0 }}
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	return scriptResult(t, s), p
}

func TestLLMInAScript(t *testing.T) {
	const kind = `schema: {type: "object", properties: {kind: {enum: ["bug", "feature"]}}, required: ["kind"], additionalProperties: false}`
	const names = `schema: {type: "array", items: {type: "string"}}`
	good := map[string]any{"kind": "bug"}
	for name, tc := range map[string]struct {
		args    string
		replies []fake.Script
		want    string
		calls   int // the model calls llm made
	}{
		"text":              {`{prompt: "hi"}`, []fake.Script{fake.Text(" hello\n")}, `{"text":"hello","isError":false}`, 1},
		"text, stream died": {`{prompt: "hi"}`, []fake.Script{fake.Break("hel"), fake.Text("hello")}, `{"text":"hello","isError":false}`, 2},
		"nothing":           {`{prompt: "hi"}`, []fake.Script{fake.Text("")}, `replied with nothing`, 1},
		"refused":           {`{prompt: "hi"}`, []fake.Script{fake.Fail("bad request")}, `{"text":"bad request","isError":true}`, 1},
		"data":              {`{prompt: "hi", ` + kind + `}`, []fake.Script{llmAnswer(good)}, `"value":{"kind":"bug"},"isError":false`, 1},
		"data, mended": {`{prompt: "hi", ` + kind + `}`, []fake.Script{llmAnswer(map[string]any{"kind": "wish"}), fake.Text("It is a bug."), llmAnswer(good)},
			`"value":{"kind":"bug"},"isError":false`, 3},
		"data, never right": {`{prompt: "hi", ` + kind + `}`, []fake.Script{fake.Text("bug"), fake.Text("bug"), llmAnswer(map[string]any{})},
			`no answer fit the schema in 3 tries; the last one's problems:\n- answer`, 3},
		"data as text":   {`{prompt: "hi", ` + kind + `}`, []fake.Script{fake.Text("```json\n{\"kind\":\"bug\"}\n```")}, `"value":{"kind":"bug"}`, 1},
		"a list":         {`{prompt: "hi", ` + names + `}`, []fake.Script{llmAnswer(map[string]any{"value": []any{"a", "b"}})}, `"value":["a","b"]`, 1},
		"a list as text": {`{prompt: "hi", ` + names + `}`, []fake.Script{fake.Text(`["a"]`)}, `"value":["a"]`, 1},
		"false":          {`{prompt: "hi", schema: {type: "boolean"}}`, []fake.Script{llmAnswer(map[string]any{"value": false})}, `"value":false`, 1},
		"zero":           {`{prompt: "hi", schema: {type: "integer"}}`, []fake.Script{llmAnswer(map[string]any{"value": 0})}, `"value":0`, 1},
		"empty string":   {`{prompt: "hi", schema: {type: "string"}}`, []fake.Script{llmAnswer(map[string]any{"value": ""})}, `"value":""`, 1},
		"empty list":     {`{prompt: "hi", ` + names + `}`, []fake.Script{llmAnswer(map[string]any{"value": []any{}})}, `"value":[]`, 1},
		"empty object":   {`{prompt: "hi", schema: {type: "object"}}`, []fake.Script{llmAnswer(map[string]any{})}, `"value":{}`, 1},
		"null":           {`{prompt: "hi", schema: {type: ["string", "null"]}}`, []fake.Script{llmAnswer(map[string]any{"value": nil})}, `"value":null`, 1},
		"null as text":   {`{prompt: "hi", schema: {type: ["string", "null"]}}`, []fake.Script{fake.Text("null")}, `"value":null`, 1},
		"cut off": {`{prompt: "hi"}`, []fake.Script{func(_ context.Context, _ agent.Request, b *ai.Builder) {
			b.Text("hel")
			b.Done(agent.StopLength)
		}}, `cut off at the model's output limit`, 1},
		"no prompt":     {`{prompt: " "}`, nil, `\"prompt\" is required`, 0},
		"bad schema":    {`{prompt: "hi", schema: "object"}`, nil, `must be a JSON Schema object`, 0},
		"another model": {`{prompt: "hi", model: "x/y"}`, nil, `cannot choose the model`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got, p := llmScript(t, Options{}, tc.args, tc.replies...)
			if !strings.Contains(got, tc.want) {
				t.Errorf("got %s, want %s", got, tc.want)
			}
			if n := p.Calls() - 2; n != tc.calls {
				t.Errorf("%d model calls, want %d", n, tc.calls)
			}
		})
	}
}

// The call carries the prompt and nothing of the session but its id.
func TestLLMRequest(t *testing.T) {
	_, p := llmScript(t, Options{}, `{prompt: "classify this", system: "Be strict.", schema: {type: "object"}}`,
		fake.Text("hm"), llmAnswer(map[string]any{}))
	req := p.Requests[1]
	if raw, _ := json.Marshal(req.Messages); len(req.Messages) != 1 || !strings.Contains(string(raw), `"classify this"`) {
		t.Errorf("messages %v", req.Messages)
	}
	if !strings.HasPrefix(req.System, "Be strict.") || strings.Contains(req.System, "coding assistant") {
		t.Errorf("system %q", req.System)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != llmAnswerTool {
		t.Errorf("tools %v", offeredNames(req.Tools))
	}
	if n := len(p.Requests[2].Messages); n != 3 {
		t.Errorf("the correction has %d messages, want 3", n)
	}
}

func TestLLMThinksLittle(t *testing.T) {
	for _, tc := range []struct {
		levels        []string
		session, want string
	}{
		{standardThinking, "high", "low"}, {standardThinking, "off", "off"},
		{[]string{"off", "high"}, "high", "off"}, {[]string{"high", "max"}, "max", "high"},
	} {
		s, _ := openAsking(t, Options{})
		s.provider.ThinkingLevels, s.provider.DefaultThinking, s.thinking = tc.levels, "high", tc.session
		if _, _, got, err := s.scriptModel(""); err != nil || got != tc.want {
			t.Errorf("levels %v, session at %s: %q (%v), want %q", tc.levels, tc.session, got, err, tc.want)
		}
	}
}

// Only the models the user lists can be named, and under a cost limit only
// those whose provider says what a call costs.
func TestScriptModels(t *testing.T) {
	no := false
	settings := &Settings{ScriptModels: []string{"cheap/small"}, Providers: map[string]ProviderConfig{
		"cheap": {BaseURL: "http://127.0.0.1:1", Models: []string{"small"}, ReportsCost: &no, ThinkingLevels: []string{"off"}},
	}}
	for _, limit := range []float64{0, 1} {
		s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true, Limits: RunLimits{MaxCostUSD: limit}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		if !strings.Contains(scriptDescription(s), "cheap/small") {
			t.Error("the script tool does not name the model")
		}
		_, model, _, err := s.scriptModel("cheap/small")
		if limit == 0 && (err != nil || model != "small") {
			t.Errorf("model %q, %v", model, err)
		}
		if limit > 0 && (err == nil || !strings.Contains(err.Error(), ErrCostNotReported.Error())) {
			t.Errorf("under a cost limit: %v", err)
		}
		if _, err := parseLLMRequest(map[string]any{"prompt": "x", "model": "cheap/large"}, settings.ScriptModels); err == nil {
			t.Error("a model not listed was taken")
		}
	}
}

// Calls made together run together.
func TestLLMCallsRunTogether(t *testing.T) {
	var running, most atomic.Int32
	reply := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		n := running.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(50 * time.Millisecond)
		running.Add(-1)
		b.Text("ok")
		b.Done(agent.StopStop)
	}
	s, _ := openAsking(t, Options{}, scriptCall(`const rs = await Promise.all([1, 2, 3].map(n => tools.llm({prompt: "n" + n}))); return rs.map(r => r.text).join()`),
		reply, reply, reply, fake.Text("done"))
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := scriptResult(t, s); got != "ok,ok,ok" || most.Load() < 2 {
		t.Errorf("got %q, %d at once", got, most.Load())
	}
}

// Once a call hits a provider's limit the script's later ones are not made,
// but the next script's are.
func TestLLMStopsAtAProvidersLimit(t *testing.T) {
	// Providers' call ids may have a / of their own.
	const two = `const a = await tools.llm({prompt: "a"}); const b = await tools.llm({prompt: "b"}); return a.text + " / " + b.text`
	second := fake.ToolCalls("", fake.Call{ID: "call/2", Name: "script", Args: map[string]any{"code": two}})
	first := fake.ToolCalls("", fake.Call{ID: "call/1", Name: "script", Args: map[string]any{"code": two}})
	s, p := openAsking(t, Options{}, first, fake.Fail("rate limit reached"), second, fake.Text("A"), fake.Text("B"), fake.Text("done"))
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range s.Harness.Messages() {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			got = append(got, r.Text())
		}
	}
	if len(got) != 2 || !strings.Contains(got[0], "not called: an earlier model call in this script hit a limit (rate limit reached)") || got[1] != "A / B" {
		t.Errorf("scripts got %q", got)
	}
	if p.Calls() != 6 {
		t.Errorf("%d model calls, want 6", p.Calls())
	}
}

// What the calls cost counts toward the run, and at its limit they stop.
func TestLLMCostsCountTowardTheRun(t *testing.T) {
	yes := true
	settings := &Settings{DefaultProvider: "p", DefaultModel: "m", Providers: map[string]ProviderConfig{
		"p": {BaseURL: "http://127.0.0.1:1", Models: []string{"m"}, ReportsCost: &yes},
	}}
	priced := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		b.Text("ok")
		b.Message().Usage.Cost.Total, b.Message().Usage.TotalTokens = 0.6, 10
		b.Done(agent.StopStop)
	}
	p := fake.New(scriptCall(`const out = []; for (let i = 0; i < 3; i++) out.push(await tools.llm({prompt: "x"})); return JSON.stringify(out.map(r => r.isError ? r.text : r.details.costUSD))`), priced, priced, priced)
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: p, NoSession: true, Limits: RunLimits{MaxCostUSD: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	var reached *RunLimitReachedEvent
	s.Subscribe(func(e any) {
		if l, ok := e.(RunLimitReachedEvent); ok {
			reached = &l
		}
	})
	_ = s.Prompt(context.Background(), "go")
	s.Flush()
	if got := scriptResult(t, s); got != `[0.6,0.6,"not called: the run has reached its cost limit"]` {
		t.Errorf("the script got %s", got)
	}
	if reached == nil || reached.Limit != LimitCost || reached.Spent.CostUSD != 1.2 {
		t.Errorf("limit event %+v", reached)
	}
}

func TestLLMAborts(t *testing.T) {
	s, _ := openAsking(t, Options{}, scriptCall(`await tools.llm({prompt: "x"}); return "went on"`), func(ctx context.Context, _ agent.Request, _ *ai.Builder) { <-ctx.Done() })
	time.AfterFunc(100*time.Millisecond, s.Abort)
	_ = s.Prompt(context.Background(), "go")
	if got := scriptResult(t, s); strings.Contains(got, "went on") {
		t.Errorf("the script got %q", got)
	}
}

func TestToolListDecidesLLM(t *testing.T) {
	for _, tc := range []struct {
		tools []string
		want  bool
	}{{nil, true}, {[]string{"read"}, false}, {[]string{"llm"}, true}} {
		s, _ := openAsking(t, Options{Tools: tc.tools})
		if got := strings.Contains(scriptDescription(s), "### tools.llm("); got != tc.want {
			t.Errorf("tools %v: offered %v", tc.tools, got)
		}
		if slices.Contains(s.ToolNames(), llmToolName) {
			t.Error("offered directly")
		}
	}
}

// Where scripts can call a model, judging a lot of text is work for a
// script. Where they cannot, it is still the model's own.
func TestLLMChangesTheAdviceOnScripts(t *testing.T) {
	with := []string{readSeveralWithLLM, ordinaryCallWithModel, llmGuideline}
	without := []string{readSeveralWithScripts, codemode.OrdinaryCallGuideline}
	for _, tc := range []struct {
		tools      []string
		has, lacks []string
	}{
		{nil, with, without},
		{[]string{"read", "glob", "llm"}, with, without},
		{[]string{"read", "glob"}, without, with},
	} {
		s, _ := openAsking(t, Options{Tools: tc.tools})
		for _, g := range tc.has {
			if !strings.Contains(s.system, g) {
				t.Errorf("tools %v: the prompt lacks %q", tc.tools, g)
			}
		}
		for _, g := range tc.lacks {
			if strings.Contains(s.system, g) {
				t.Errorf("tools %v: the prompt has %q", tc.tools, g)
			}
		}
	}
}

func TestLLMDetailsFitTheSchema(t *testing.T) {
	var list, null any = []any{"a"}, nil
	for _, d := range []llmDetails{{Model: "m"}, {Model: "m", Value: &list, CostUSD: 0.1}, {Model: "m", Value: &null}} {
		var v any
		raw, _ := json.Marshal(d)
		_ = json.Unmarshal(raw, &v)
		if errs := schemaErrors("llm", llmOutputSchema, v); len(errs) > 0 {
			t.Error(errs)
		}
	}
}

// Definitions, under either name, stay at the root, where references look
// for them.
func TestLLMSchemaKeepsItsDefinitions(t *testing.T) {
	for _, defs := range []string{"$defs", "definitions"} {
		var args map[string]any
		_ = json.Unmarshal([]byte(strings.ReplaceAll(`{"prompt":"x","schema":{"$schema":"s","type":"array","items":{"$ref":"#/DEFS/a"},"DEFS":{"a":{"type":"string"}}}}`, "DEFS", defs)), &args)
		r, err := parseLLMRequest(args, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		raw, _ := json.Marshal(r.schema)
		_ = json.Unmarshal(raw, &got)
		_ = json.Unmarshal([]byte(strings.ReplaceAll(`{"$schema":"s","type":"object","properties":{"value":{"type":"array","items":{"$ref":"#/DEFS/a"}}},"required":["value"],"additionalProperties":false,"DEFS":{"a":{"type":"string"}}}`, "DEFS", defs)), &want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("schema %s", raw)
		}
		if schema := args["schema"].(map[string]any); schema[defs] == nil {
			t.Error("the caller's schema was changed")
		}
	}
}

// A listed model does not think where the session does not, if it can help
// it, and its provider is kept from call to call.
func TestScriptModelThinkingAndProvider(t *testing.T) {
	settings := &Settings{ScriptModels: []string{"cheap/small"}, Providers: map[string]ProviderConfig{
		"cheap":  {BaseURL: "http://127.0.0.1:1", Models: []string{"small"}, ThinkingLevels: standardThinking},
		"always": {BaseURL: "http://127.0.0.1:1", Models: []string{"small"}, ThinkingLevels: []string{"low", "high"}},
	}}
	s, _ := openAsking(t, Options{})
	s.settings = settings
	for _, tc := range []struct{ ref, session, want string }{
		{"cheap/small", "high", "low"}, {"cheap/small", "off", "off"}, {"cheap/small", "", "low"}, {"always/small", "off", "low"},
	} {
		s.thinking = tc.session
		p, _, got, err := s.scriptModel(tc.ref)
		if err != nil || got != tc.want {
			t.Errorf("%s, session at %q: %q (%v), want %q", tc.ref, tc.session, got, err, tc.want)
		}
		if again, _, _, _ := s.scriptModel(tc.ref); again != p {
			t.Errorf("%s: a new provider for each call", tc.ref)
		}
	}
}

// The user's choice of model for scripts, by setting or during a session, is
// what a call that names none uses.
func TestSetScriptModel(t *testing.T) {
	settings := &Settings{DefaultProvider: "p", DefaultModel: "big", ScriptModel: "q/tiny-1", ScriptModels: []string{"q/tiny-2"}, Providers: map[string]ProviderConfig{
		"p": {BaseURL: "http://127.0.0.1:1", Models: []string{"big", "small-a", "small-b"}},
		"q": {BaseURL: "http://127.0.0.1:1", Models: []string{"tiny-1", "tiny-2"}},
		"k": {BaseURL: "http://127.0.0.1:1", Models: []string{"m"}, APIKeyEnv: "MALACHI_TEST_UNSET_KEY"},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	uses := func(want string) {
		t.Helper()
		if _, model, _, err := s.scriptModel(""); err != nil || model != want {
			t.Errorf("calls use %q (%v), want %q", model, err, want)
		}
	}
	uses("tiny-1")
	for _, tc := range []struct{ ref, want, model, err string }{
		{"small-a", "p/small-a", "small-a", ""},
		{"SMALL", "p/small-a", "small-a", "matches several models: p/small-a, p/small-b"},
		{"tiny", "q/tiny-2", "tiny-2", ""}, // the listed one; q is not the current provider
		{"q/tiny-1", "q/tiny-1", "tiny-1", ""},
		{"nope", "q/tiny-1", "tiny-1", "no model matches"},
		{"k/m", "q/tiny-1", "tiny-1", "MALACHI_TEST_UNSET_KEY"},
		{"", "", "big", ""},
		{"small-b", "p/small-b", "small-b", ""},
	} {
		err := s.SetScriptModel(tc.ref)
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: error %v, want %q", tc.ref, err, tc.err)
		}
		if got := s.ScriptModel(); got != tc.want {
			t.Errorf("%q: set to %q, want %q", tc.ref, got, tc.want)
		}
		uses(tc.model)
	}
	if _, model, _, err := s.scriptModel("q/tiny-2"); err != nil || model != "tiny-2" {
		t.Errorf("a call that names a model uses %q (%v)", model, err)
	}
	if s.Model() != "big" {
		t.Errorf("the session's model became %q", s.Model())
	}
	next, err := s.Reopen("")
	if err != nil {
		t.Fatal(err)
	}
	s = next
	uses("small-b")
}

// Part of a name is looked for among all the models known here, each with
// its own provider's idea of what it is.
func TestSetScriptModelMatches(t *testing.T) {
	settings := &Settings{DefaultProvider: "p", DefaultModel: "big", ScriptModels: []string{"bare-1", "q/tiny", "q/tiny-2", "q/vectors", "q/shared"}, Providers: map[string]ProviderConfig{
		"p": {BaseURL: "http://127.0.0.1:1/match-test", DefaultModel: "usual", EmbeddingModels: []string{"shared"}},
		"q": {BaseURL: "http://127.0.0.1:1", Models: []string{"tiny", "tiny-2", "shared"}, EmbeddingModels: []string{"vectors"}},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	storeModelInfo(s.Provider(), []openai.ModelInfo{{ID: "maker/live-model"}, {ID: "live-vectors", Type: openai.ModelEmbedding}})
	for _, tc := range []struct{ ref, want, err string }{
		{"bare", "p/bare-1", ""}, // listed without a provider
		{"hare", "q/shared", ""}, // an embedding model of p's, but not of q's
		{"tiny", "q/tiny", ""},   // the whole name of one, part of another
		{"iny", "", "q/tiny, q/tiny-2"},
		{"usu", "p/usual", ""}, // the provider's default
		{"live", "p/maker/live-model", ""},
		{"maker/live-model", "p/maker/live-model", ""},
		{"maker/live", "p/maker/live-model", ""},
		{"vectors", "", "no model matches"},
		{"nosuch/tiny", "", "no model matches"}, // not the default provider's "nosuch/tiny"
	} {
		_ = s.SetScriptModel("")
		err := s.SetScriptModel(tc.ref)
		if s.ScriptModel() != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: %q, %v; want %q, %q", tc.ref, s.ScriptModel(), err, tc.want, tc.err)
		}
	}
}

func TestLLMSummary(t *testing.T) {
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "llm"},
		{map[string]any{"prompt": "is this\n a bug?"}, "llm is this a bug?"},
		{map[string]any{"prompt": "is this a bug?", "label": " "}, "llm is this a bug?"},
		{map[string]any{"prompt": "is this a bug?", "label": "triage #1"}, "llm triage #1"},
	} {
		if got := SummarizeToolCall(llmToolName, tc.args); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.args, got, tc.want)
		}
	}
}
