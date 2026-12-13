package rpc

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// A session opened with a role and a few tools (-role, -tools) offers only
// those, opens its system prompt with the role, and says both in get_state.
func TestRoleAndToolsInState(t *testing.T) {
	p := fake.New(fake.ToolCalls("", fake.Call{ID: "e", Name: "edit", Args: map[string]any{"path": "x", "old": "a", "new": "b"}}), fake.Text("done"))
	s, err := coding.Open(coding.Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{}, Provider: p, NoSession: true,
		CodeMode: coding.CodeModeOff, Tools: []string{"read", "grep", "glob"}, Role: "You are a scout. You report; you do not change things.",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := serve(t, s)
	c.send(`{"id":"s","type":"get_state"}`)
	data := c.response("s")["data"].(map[string]any)
	var tools []string
	for _, v := range data["tools"].([]any) {
		tools = append(tools, v.(string))
	}
	if !slices.Equal(tools, []string{"read", "grep", "glob"}) {
		t.Fatalf("tools in get_state: %v", tools)
	}
	if data["role"] != "You are a scout. You report; you do not change things." {
		t.Fatalf("role in get_state: %v", data["role"])
	}

	c.send(`{"id":"p","type":"prompt","message":"look"}`)
	c.event("agent_settled")
	if !strings.HasPrefix(p.Requests[0].System, "You are a scout.") {
		t.Fatalf("system prompt opens %q", p.Requests[0].System[:80])
	}
	end := findType(c.seen, "tool_execution_end")
	raw, _ := json.Marshal(end)
	if end == nil || end["isError"] != true || !strings.Contains(string(raw), "Tool edit not found") {
		t.Fatalf("a call to a tool not offered: %s", raw)
	}
}
