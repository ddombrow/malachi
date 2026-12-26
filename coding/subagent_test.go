package coding

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/sandbox"
)

// subagentScript runs a script calling agent with args, whose model calls get
// replies, and returns what it got.
func subagentScript(t *testing.T, args string, replies ...fake.Script) (string, *Session, *fake.Provider) {
	t.Helper()
	code := `const r = await tools.agent(` + args + `); return JSON.stringify({text: r.text, details: r.details, isError: r.isError})`
	s, p := openAsking(t, Options{}, slices.Concat([]fake.Script{scriptCall(code)}, replies, []fake.Script{fake.Text("done")})...)
	s.hooks = &runHooks{retryDelay: func(int) time.Duration { return 0 }}
	write(t, s.cwd, "a.txt", "the secret word is heron\n"+strings.Repeat("nothing to see on this line\n", 1000))
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	return scriptResult(t, s), s, p
}

func toolCall(name string, args map[string]any) fake.Script {
	return fake.ToolCalls("", fake.Call{ID: "t1", Name: name, Args: args})
}

func TestAgentInAScript(t *testing.T) {
	const word = `schema: {type: "object", properties: {word: {type: "string"}}, required: ["word"], additionalProperties: false}`
	read := toolCall("read", map[string]any{"path": "a.txt"})
	good := toolCall("answer", map[string]any{"word": "heron"})
	for name, tc := range map[string]struct {
		args    string
		replies []fake.Script
		want    string
		calls   int
	}{
		"text":            {`{prompt: "word?"}`, []fake.Script{read, fake.Text("heron")}, `{"text":"heron","details":{"model":"MODEL","turns":2,"toolCalls":1},"isError":false}`, 2},
		"stream died":     {`{prompt: "word?"}`, []fake.Script{fake.Break("her"), fake.Text("heron")}, `{"text":"heron"`, 2},
		"failed":          {`{prompt: "word?"}`, []fake.Script{fake.Fail("bad request")}, `{"text":"bad request","isError":true}`, 1},
		"nothing":         {`{prompt: "word?"}`, []fake.Script{fake.Text(" ")}, `replied with nothing`, 1},
		"data":            {`{prompt: "word?", ` + word + `}`, []fake.Script{read, good}, `"value":{"word":"heron"}`, 2},
		"data, mended":    {`{prompt: "word?", ` + word + `}`, []fake.Script{toolCall("answer", map[string]any{"word": 1}), good}, `"value":{"word":"heron"}`, 2},
		"data, reminded":  {`{prompt: "word?", ` + word + `}`, []fake.Script{fake.Text("heron"), good}, `"value":{"word":"heron"}`, 2},
		"data, not given": {`{prompt: "word?", ` + word + `}`, []fake.Script{fake.Text("a"), fake.Text("b"), fake.Text("c")}, `without giving an answer that fits the schema, after 2 reminders`, 3},
		"a list":          {`{prompt: "word?", schema: {type: "array", items: {type: "string"}}}`, []fake.Script{toolCall("answer", map[string]any{"value": []any{"heron"}})}, `"value":["heron"]`, 1},
		"no prompt":       {`{prompt: ""}`, nil, `\"prompt\" is required`, 0},
		"system":          {`{prompt: "x", system: "y"}`, nil, `takes no system: put it in the prompt`, 0},
		"another model":   {`{prompt: "x", model: "x/y"}`, nil, `cannot choose the model`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got, s, p := subagentScript(t, tc.args, tc.replies...)
			if want := strings.ReplaceAll(tc.want, "MODEL", s.Model()); !strings.Contains(got, want) {
				t.Errorf("got %s, want %s", got, want)
			}
			if n := p.Calls() - 2; n != tc.calls {
				t.Errorf("%d model calls, want %d", n, tc.calls)
			}
		})
	}
}

// A subagent sees its task and nothing of the session's conversation, and the
// session keeps nothing of the subagent's.
func TestAgentIsApart(t *testing.T) {
	_, s, p := subagentScript(t, `{prompt: "find the word"}`, toolCall("read", map[string]any{"path": "a.txt"}), fake.Text("heron"))
	req := p.Requests[1]
	if len(req.Messages) != 1 || req.Messages[0].(*agent.UserMessage).Content.Text != "find the word" {
		t.Errorf("messages %v", req.Messages)
	}
	if !strings.HasPrefix(req.System, subagentRole) || !strings.Contains(req.System, readOnlyNotice) {
		t.Errorf("system %q", req.System)
	}
	if n := len(s.Harness.Messages()); n != 4 {
		t.Errorf("the session has %d messages, want 4", n)
	}
}

// Subagents look and do not touch, whatever the session may do.
func TestAgentCannotChangeTheProject(t *testing.T) {
	for _, on := range []string{"on", "off"} {
		s, p := openAsking(t, Options{Sandbox: on}, scriptCall(`return (await tools.agent({prompt: "x"})).text`),
			fake.ToolCalls("",
				fake.Call{ID: "1", Name: "write", Args: map[string]any{"path": "w.txt", "content": "x"}},
				fake.Call{ID: "2", Name: "script", Args: map[string]any{"code": "return 1"}},
				fake.Call{ID: "3", Name: "bash", Args: map[string]any{"description": "Writing", "command": "echo x > b.txt; echo y > $TMPDIR/ok && cat $TMPDIR/ok"}},
				fake.Call{ID: "4", Name: "bash", Args: map[string]any{"description": "Serving", "command": "sleep 60", "background": true}}),
			fake.Text("tried"), fake.Text("done"))
		if err := s.Prompt(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		names := offeredNames(p.Requests[1].Tools)
		for _, no := range []string{"write", "edit", "script", "agent", "llm", "jobs", "question"} {
			if slices.Contains(names, no) {
				t.Errorf("sandbox %s: a subagent is offered %s", on, no)
			}
		}
		results := map[string]string{}
		for _, m := range p.Requests[2].Messages {
			if r, ok := m.(*agent.ToolResultMessage); ok {
				results[r.ToolCallID] = r.Text()
			}
		}
		for _, id := range []string{"1", "2"} {
			if !strings.Contains(results[id], "not found") {
				t.Errorf("sandbox %s: call %s got %q", on, id, results[id])
			}
		}
		if confined := sandbox.Available() == nil; confined != slices.Contains(names, "bash") {
			t.Errorf("sandbox %s: available %v, tools %v", on, confined, names)
		} else if confined && !strings.Contains(results["3"], "y") {
			t.Errorf("sandbox %s: the temp directory is not writable: %q", on, results["3"])
		}
		if len(s.Jobs()) != 0 {
			t.Error("a subagent started a job")
		}
		for _, f := range []string{"w.txt", "b.txt"} {
			if _, err := os.Stat(filepath.Join(s.cwd, f)); err == nil {
				t.Errorf("sandbox %s: a subagent wrote %s", on, f)
			}
		}
	}
}

// In a VM session a command would swap the session's VM for a read-only one,
// so neither tool that runs them is offered.
func TestAgentRunsNoCommandsInVMMode(t *testing.T) {
	cwd := t.TempDir()
	gitIn(t, cwd, "init", "-q")
	s, _ := openAsking(t, Options{Cwd: cwd})
	if names := offeredNames(s.subagentTools()); sandbox.Available() == nil && !(slices.Contains(names, "bash") && slices.Contains(names, "git")) {
		t.Errorf("without a VM, tools %v", names)
	}
	s.sandbox.VM = true
	names := offeredNames(s.subagentTools())
	if slices.Contains(names, "bash") || slices.Contains(names, "git") || !slices.Contains(names, "read") {
		t.Errorf("tools %v", names)
	}
}

func TestToolListDecidesAgent(t *testing.T) {
	for _, tc := range []struct {
		tools []string
		want  bool
		has   []string
	}{{nil, true, nil}, {[]string{"read"}, false, nil}, {[]string{"agent", "read", "write"}, true, []string{"read"}}} {
		s, _ := openAsking(t, Options{Tools: tc.tools})
		if got := strings.Contains(scriptDescription(s), "### tools.agent("); got != tc.want {
			t.Errorf("tools %v: offered %v", tc.tools, got)
		}
		if strings.Contains(s.system, subagentGuideline) != tc.want {
			t.Errorf("tools %v: advice does not follow", tc.tools)
		}
		if names := offeredNames(s.subagentTools()); tc.has != nil && !slices.Equal(names, tc.has) {
			t.Errorf("tools %v: a subagent gets %v", tc.tools, names)
		}
		if slices.Contains(s.ToolNames(), agentToolName) {
			t.Error("offered directly")
		}
	}
}

// Four run at once and a script starts at most twenty.
func TestAgentLimits(t *testing.T) {
	var running, most, ran atomic.Int32
	reply := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		n := running.Add(1)
		ran.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		b.Text("ok")
		b.Done(agent.StopStop)
	}
	scripts := []fake.Script{scriptCall(`const rs = await Promise.all(Array.from({length: 22}, (_, n) => tools.agent({prompt: "n" + n}))); return rs.filter(r => r.isError).map(r => r.text).join()`)}
	scripts = append(scripts, slices.Repeat([]fake.Script{reply}, subagentsPerScript)...)
	s, _ := openAsking(t, Options{}, append(scripts, fake.Text("done"))...)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	refused := "not started: a script may start 20 agents"
	if got := scriptResult(t, s); got != refused+","+refused {
		t.Errorf("got %q", got)
	}
	if ran.Load() != subagentsPerScript || most.Load() != subagentsAtOnce {
		t.Errorf("%d ran, %d at once", ran.Load(), most.Load())
	}
}

// A provider's limit an agent hits stops the script's later agents and llm
// calls alike.
func TestAgentStopsAtAProvidersLimit(t *testing.T) {
	s, p := openAsking(t, Options{}, scriptCall(`const a = await tools.agent({prompt: "a"}); const b = await tools.agent({prompt: "b"}); const c = await tools.llm({prompt: "c"}); return [a, b, c].map(r => r.text).join("\n")`),
		fake.Fail("rate limit reached"), fake.Text("done"))
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := scriptResult(t, s); strings.Count(got, "hit a limit (rate limit reached)") != 2 || p.Calls() != 3 {
		t.Errorf("%d calls, got %q", p.Calls(), got)
	}
}

func TestAgentCostsCountTowardTheRun(t *testing.T) {
	yes := true
	settings := &Settings{DefaultProvider: "p", DefaultModel: "m", Providers: map[string]ProviderConfig{
		"p": {BaseURL: "http://127.0.0.1:1", Models: []string{"m"}, ReportsCost: &yes},
	}}
	look := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		b.Text("looking")
		i := b.ToolCallStart("g", "glob")
		b.ToolCallDelta(i, `{"pattern":"*"}`)
		b.ToolCallEnd(i)
		b.Message().Usage.Cost.Total, b.Message().Usage.TotalTokens = 0.6, 10
		b.Done(agent.StopToolUse)
	}
	p := fake.New(scriptCall(`return (await tools.agent({prompt: "x"})).text`), look, look, look)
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
	if got := scriptResult(t, s); !strings.Contains(got, "cost limit") || p.Calls() != 3 {
		t.Errorf("%d calls, the script got %q", p.Calls(), got)
	}
	if reached == nil || reached.Spent.CostUSD != 1.2 {
		t.Errorf("limit event %+v", reached)
	}
}

// Out of turns, a subagent answers with what it has.
func TestAgentRunsOutOfTurns(t *testing.T) {
	look := toolCall("glob", map[string]any{"pattern": "*"})
	got, _, p := subagentScript(t, `{prompt: "x"}`, append(slices.Repeat([]fake.Script{look}, subagentTurns-1), fake.Text("so far"))...)
	if !strings.Contains(got, `{"text":"so far"`) || !strings.Contains(got, `"incomplete":true`) {
		t.Errorf("got %s", got)
	}
	if last := p.Requests[subagentTurns]; last.ToolChoice != agent.ToolChoiceNone {
		t.Error("the last turn could still call tools")
	}
}

// Its time is its own: the script's clock stands still, and a subagent that
// takes too long is an error the script can go on from.
func TestAgentTime(t *testing.T) {
	wait := func(ctx context.Context, _ agent.Request, _ *ai.Builder) { <-ctx.Done() }
	code := `const r = await tools.agent({prompt: "x"}); return r.text`
	s, _ := openAsking(t, Options{}, fake.ToolCalls("", fake.Call{ID: "c1", Name: "script", Args: map[string]any{"code": code, "timeout": 0.5}}), wait, fake.Text("done"))
	s.hooks = &runHooks{subagentTimeout: time.Second}
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := scriptResult(t, s); got != "the agent was stopped after 1s without an answer: give it a smaller task" {
		t.Errorf("got %q", got)
	}

	s, _ = openAsking(t, Options{}, scriptCall(code+` + "went on"`), wait)
	time.AfterFunc(100*time.Millisecond, s.Abort)
	_ = s.Prompt(context.Background(), "go")
	if got := scriptResult(t, s); strings.Contains(got, "went on") {
		t.Errorf("aborted, the script got %q", got)
	}
}

// Each time its context is full, a subagent goes on with less than half of
// what it could still see, until nothing is left to drop.
func TestAgentMakesRoom(t *testing.T) {
	read := func(n int) fake.Script {
		return fake.ToolCalls("", fake.Call{ID: fmt.Sprint("r", n), Name: "read", Args: map[string]any{"path": "a.txt"}})
	}
	glob := toolCall("glob", map[string]any{"pattern": "*"})
	full := fake.Fail("prompt is too long: context length exceeded")
	got, _, p := subagentScript(t, `{prompt: "x"}`,
		read(1), read(2), read(3), read(4), read(5), read(6), read(7), read(8),
		full, glob, full, glob, full, glob, full)
	if !strings.Contains(got, "context length exceeded") {
		t.Fatalf("got %s", got)
	}
	whole := func(r agent.Request) (n int) {
		for _, m := range r.Messages {
			if r, ok := m.(*agent.ToolResultMessage); ok && strings.Contains(r.Text(), "heron") {
				n++
			}
		}
		return n
	}
	var seen []int
	for _, i := range []int{9, 10, 12, 14} { // the first full request, and each sent in place of one
		seen = append(seen, whole(p.Requests[i]))
	}
	if !slices.Equal(seen, []int{8, 3, 1, 0}) {
		t.Errorf("results still whole: %v", seen)
	}
}

// Out of turns without its answer, a subagent is not reminded: it has no turn
// left to answer in.
func TestAgentOutOfTurnsWithoutAnAnswer(t *testing.T) {
	look := toolCall("glob", map[string]any{"pattern": "*"})
	for name, last := range map[string]fake.Script{"prose": fake.Text("so far"), "another call": look} {
		got, s, p := subagentScript(t, `{prompt: "x", schema: {type: "object", properties: {}}}`, append(slices.Repeat([]fake.Script{look}, subagentTurns-1), last)...)
		if !strings.Contains(got, "used up its 50 turns without giving an answer") || p.Calls() != subagentTurns+2 {
			t.Errorf("%s: %d calls, got %s", name, p.Calls(), got)
		}
		if name == "prose" {
			if raw, _ := os.ReadFile(s.diag.path); strings.Contains(string(raw), "assistant_error") {
				t.Errorf("logged as an error: %s", raw)
			}
		}
	}
}

// Calls refused for a provider's limit are not agents started, however many.
func TestAgentsRefusedAtALimitAreNotCounted(t *testing.T) {
	s, _ := openAsking(t, Options{}, scriptCall(`await tools.llm({prompt: "a"}); let r; for (let i = 0; i < 25; i++) r = await tools.agent({prompt: "b"}); return r.text`),
		fake.Fail("rate limit reached"), fake.Text("done"))
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := scriptResult(t, s); !strings.Contains(got, "hit a limit (rate limit reached)") {
		t.Errorf("got %q", got)
	}
}

// The user may change the project's trust while agents start.
func TestAgentStartsWhileTrustChanges(t *testing.T) {
	cwd := t.TempDir()
	write(t, cwd, "AGENTS.md", "be kind")
	s, _ := openAsking(t, Options{Cwd: cwd}, append([]fake.Script{scriptCall(`for (let i = 0; i < 20; i++) await tools.agent({prompt: "x"})`)},
		slices.Repeat([]fake.Script{fake.Text("ok")}, 21)...)...)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = s.Trust(TrustTrusted, false)
				_ = s.Trust(TrustUntrusted, false)
			}
		}
	}()
	err := s.Prompt(context.Background(), "go")
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
}

// A subagent's calls are the model's, not a script's: they carry none of the
// data tools add for scripts, which it would never see.
func TestAgentCallsAreNotInScript(t *testing.T) {
	grep := toolCall("grep", map[string]any{"pattern": "heron"})
	_, _, p := subagentScript(t, `{prompt: "x"}`, grep, fake.Text("ok"))
	for _, m := range p.Requests[2].Messages {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			if d, _ := r.Details.(map[string]any); d["results"] != nil {
				t.Errorf("details %v", d)
			}
			return
		}
	}
	t.Error("no result")
}

func TestAgentDetailsFitTheSchema(t *testing.T) {
	var null any
	for _, d := range []subagentDetails{{Model: "m"}, {Model: "m", Value: &null, CostUSD: 1, Turns: 2, ToolCalls: 3, Incomplete: true}} {
		var v any
		raw, _ := json.Marshal(d)
		_ = json.Unmarshal(raw, &v)
		if errs := schemaErrors("agent", subagentOutputSchema, v); len(errs) > 0 {
			t.Error(errs)
		}
	}
}
