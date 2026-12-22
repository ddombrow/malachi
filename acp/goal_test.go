package acp

import (
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
)

func TestACPGoalCommandLifecycle(t *testing.T) {
	c := start(t, t.TempDir(), testSettings(), fake.New(
		// Agent turn 1 -> reviewer continue -> Agent turn 2 -> reviewer complete
		fake.ToolCalls("", fake.Call{ID: "c1", Name: "glob", Args: map[string]any{"pattern": "*"}}),
		fake.Text("checked workspace"),
		fake.Text(`{"verdict":"continue","reason":"finish verification","nextStep":"confirm done"}`),
		fake.ToolCalls("", fake.Call{ID: "c2", Name: "glob", Args: map[string]any{"pattern": "*.go"}}),
		fake.Text("all verified"),
		fake.Text(`{"verdict":"complete","reason":"verified workspace"}`),
	))
	c.initialize()
	id, _ := c.newSession(t.TempDir())
	as, _ := c.sv.session(id)

	ad := c.until("available_commands_update", func(u map[string]any) bool { return u["sessionUpdate"] == "available_commands_update" })
	if s := mustJSON(ad["availableCommands"]); !strings.Contains(s, `"goal"`) {
		t.Fatalf("/goal not advertised: %s", s)
	}

	// Bare /goal reports none set.
	if _, us := c.prompt(id, "/goal"); !strings.Contains(text(us, "agent_message_chunk"), "No goal is set") {
		t.Fatalf("bare /goal: %q", text(us, "agent_message_chunk"))
	}

	// /goal <objective> sets and runs the goal until completion.
	stop, us := c.prompt(id, "/goal verify the workspace")
	if stop != stopEndTurn {
		t.Fatalf("/goal stopReason = %q", stop)
	}
	if g := as.s.Goal(); g.Status != "completed" || g.Cycles != 1 {
		t.Fatalf("goal after run: %+v", g)
	}
	if !strings.Contains(text(us, "agent_message_chunk"), "Goal complete: verified workspace") && !slices.Contains(kinds(us), "notice") {
		t.Fatalf("completion notice missing: kinds=%v text=%q", kinds(us), text(us, "agent_message_chunk"))
	}

	// /goal clear removes it.
	if _, us = c.prompt(id, "/goal clear"); !strings.Contains(text(us, "agent_message_chunk"), "Goal cleared") || as.s.Goal().Exists() {
		t.Fatalf("/goal clear: %q goal=%+v", text(us, "agent_message_chunk"), as.s.Goal())
	}
}
