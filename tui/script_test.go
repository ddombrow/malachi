package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/codemode"
	"github.com/ddombrow/malachi/coding"
)

func scriptRun() codemode.Details {
	return codemode.Details{Batches: 2, Calls: []codemode.CallRecord{
		{ID: 1, Name: "read", Args: map[string]any{"path": "go.mod"}, Status: codemode.StatusDone},
		{ID: 2, Name: "grep", Args: map[string]any{"pattern": "TODO"}, Status: codemode.StatusError},
		{ID: 3, Name: "read", Args: map[string]any{"path": "main.go"}, Status: codemode.StatusRunning},
	}}
}

func TestScriptTally(t *testing.T) {
	if got := scriptTally(scriptRun()); got != "3 calls: read ×2, grep · 1 failed" {
		t.Errorf("got %q", got)
	}
}

// Details read back from a session file are a map; they render the same.
func TestScriptDetailsFromDisk(t *testing.T) {
	b, _ := json.Marshal(scriptRun())
	var m map[string]any
	json.Unmarshal(b, &m)
	d, ok := scriptDetails(m)
	if !ok || len(d.Calls) != 3 || d.Calls[1].Status != codemode.StatusError {
		t.Fatalf("%v %+v", ok, d)
	}
	if _, ok := scriptDetails(map[string]any{"exit_code": 1}); ok {
		t.Error("bash details read as a script's")
	}
}

// A running script lists its calls as they go; a finished one shows a
// tally and its output.
func TestScriptProgressAndResult(t *testing.T) {
	m := newTestModel(t)
	args := map[string]any{"code": "// look around\nconst r = await tools.read({path: \"go.mod\"});\nreturn r.text"}
	m.Update(sessionEventsMsg{&agent.ToolExecutionStartEvent{ToolCallID: "s", ToolName: "script", Args: args}})
	m.Update(sessionEventsMsg{&agent.ToolExecutionUpdateEvent{ToolCallID: "s", ToolName: "script", Args: args,
		PartialResult: agent.ToolResult{Content: []agent.Content{&agent.TextContent{Text: "3 calls, 1 running"}}, Details: scriptRun()}}})
	live := ansi.Strip(m.live())
	for _, want := range []string{"script const r = await tools.read({path: \"go.mod\"}); …", "✓ read go.mod", "✗ grep TODO", "read main.go"} {
		if !strings.Contains(live, want) {
			t.Errorf("live view lacks %q:\n%s", want, live)
		}
	}

	done := scriptRun()
	done.Calls[2].Status = codemode.StatusDone
	res := agent.ToolResult{Content: []agent.Content{&agent.TextContent{Text: "module x"}}, Details: done}
	out := shown(m, func() tea.Cmd {
		return m.handleEvent(&agent.ToolExecutionEndEvent{ToolCallID: "s", ToolName: "script", Result: res})
	})
	if !strings.Contains(out, "3 calls: read ×2, grep · 1 failed") || !strings.Contains(out, "module x") {
		t.Errorf("result:\n%s", out)
	}
	last := shown(m, func() tea.Cmd { return m.command("/last") })
	for _, want := range []string{"// look around", "✓ read main.go", "✗ grep TODO", "module x"} {
		if !strings.Contains(last, want) {
			t.Errorf("/last lacks %q:\n%s", want, last)
		}
	}
}

func TestSidebarShowsCodeMode(t *testing.T) {
	m := newTestModel(t)
	if text := sidebarText(m); !strings.Contains(text, "code mode") || !strings.Contains(text, "no scripts yet") {
		t.Fatalf("sidebar:\n%s", text)
	}
}

// What a script's calls cost shows beside them, and nothing where nothing
// was reported.
func TestScriptCosts(t *testing.T) {
	d := codemode.Details{CostUSD: 0.0523, Calls: []codemode.CallRecord{
		{ID: 1, Name: "agent", Args: map[string]any{"label": strings.Repeat("long ", 40)}, Status: codemode.StatusDone, CostUSD: 0.012},
		{ID: 2, Name: "llm", Args: map[string]any{"label": "tiny"}, Status: codemode.StatusError, CostUSD: 0.0403},
		{ID: 3, Name: "read", Args: map[string]any{"path": "go.mod"}, Status: codemode.StatusDone},
	}}
	if got := scriptTally(d); got != "3 calls: agent, llm, read · 1 failed · $0.052" {
		t.Errorf("tally %q", got)
	}
	m := newTestModel(t)
	lines := strings.Split(ansi.Strip(m.r.scriptCalls(d, "…", 8)), "\n")
	if !strings.HasSuffix(lines[0], " · $0.012") || ansi.StringWidth(lines[0]) > m.r.width {
		t.Errorf("line %q", lines[0])
	}
	if lines[1] != "✗ llm tiny · $0.040" || lines[2] != "✓ read go.mod" {
		t.Errorf("lines %q", lines[1:])
	}
	for usd, want := range map[float64]string{0.0000004: "<$0.001", 0.001: "$0.001", 0.0994: "$0.099", 0.0999: "$0.10", 12.345: "$12.35"} {
		if got := cost(usd); got != want {
			t.Errorf("cost(%v) = %s, want %s", usd, got, want)
		}
	}
}

// The status bar shows what the session has cost, once it has cost anything.
func TestStatusBarShowsTheCost(t *testing.T) {
	m := newTestModelWith(t, &coding.Settings{})
	requireSandboxInForce(t, m)
	if strings.Contains(m.statusLine(), "$") {
		t.Errorf("before any call: %s", m.statusLine())
	}
	s, err := coding.Open(coding.Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{}, NoSession: true,
		Provider: fake.New(func(_ context.Context, _ agent.Request, b *ai.Builder) {
			b.Text("hi")
			b.Message().Usage.Cost.Total = 0.034
			b.Done(agent.StopStop)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	m = newModel(s, "")
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 30})
	if !strings.Contains(ansi.Strip(m.statusLine()), "$0.034") {
		t.Errorf("status: %s", m.statusLine())
	}
}
