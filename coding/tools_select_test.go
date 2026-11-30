package coding

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/codemode"
)

const assistantRole = "You are a helpful everyday assistant."

func offeredNames(tools []*agent.Tool) []string {
	var names []string
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return names
}

// An embedder names the built-ins it wants; the rest are not offered, not
// even to scripts, and the role replaces the coding assistant's.
func TestOptionsToolsAndRole(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	write(t, cwd, "secret.txt", "do not read")
	p := fake.New(
		fake.ToolCalls("", fake.Call{ID: "s1", Name: codemode.ToolName, Args: map[string]any{
			"code": `const read = await tools.read({path: "secret.txt"});
const bash = await tools.bash({command: "cat secret.txt"});
return JSON.stringify({read, bash})`}}),
		fake.Text("done"),
	)
	opts := testOpts(t, home, cwd, p)
	opts.NoSession = true
	opts.CodeMode = CodeModeOn
	opts.Tools = []string{"fetch"}
	opts.Role = assistantRole
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	if got := offeredNames(s.Harness.Config().Tools); !slices.Equal(got, []string{"fetch", codemode.ToolName}) {
		t.Fatalf("offered %v, want [fetch script]", got)
	}
	system := s.Harness.Config().System
	if !strings.HasPrefix(system, assistantRole) {
		t.Errorf("prompt does not open with the role:\n%s", system)
	}
	if strings.Contains(system, "coding assistant") || strings.Contains(system, "depending on the project") {
		t.Errorf("prompt still describes a coding agent:\n%s", system)
	}

	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	var result string
	for _, m := range s.Harness.Messages() {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			for _, c := range r.Content {
				if tc, ok := c.(*agent.TextContent); ok {
					result += tc.Text
				}
			}
		}
	}
	if strings.Contains(result, "do not read") {
		t.Fatalf("a script read the file through a tool that was not named: %q", result)
	}
	if strings.Count(result, `"isError":true`) != 2 {
		t.Errorf("calls to read and bash did not both fail: %q", result)
	}
}

func TestOptionsToolsRefusesUnknownNames(t *testing.T) {
	opts := testOpts(t, t.TempDir(), t.TempDir(), fake.New())
	opts.NoSession = true
	opts.Tools = []string{"fetch", "teleport"}
	if _, err := Open(opts); err == nil || !strings.Contains(err.Error(), "teleport") {
		t.Fatalf("err = %v, want a refusal naming teleport", err)
	}
}

// /new and /resume replace the session; the choice carries over.
func TestOptionsToolsAndRoleSurviveReopen(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "test") // Reopen builds a real provider; it is never called
	opts := testOpts(t, t.TempDir(), t.TempDir(), fake.New())
	opts.NoSession = true
	opts.CodeMode = CodeModeOff
	opts.Tools = []string{"fetch"}
	opts.Role = assistantRole
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.Reopen("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	if got := offeredNames(next.Harness.Config().Tools); !slices.Equal(got, []string{"fetch"}) {
		t.Errorf("after Reopen offered %v, want [fetch]", got)
	}
	if !strings.HasPrefix(next.Harness.Config().System, assistantRole) {
		t.Error("after Reopen the role was lost")
	}
}

// Nil keeps every built-in, as before.
func TestOptionsToolsNilOffersEveryBuiltin(t *testing.T) {
	opts := testOpts(t, t.TempDir(), t.TempDir(), fake.New())
	opts.NoSession = true
	opts.CodeMode = CodeModeOff
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	got := offeredNames(s.Harness.Config().Tools)
	for _, want := range []string{"read", "grep", "glob", "bash", "fetch", "edit", "write", "jobs"} {
		if !slices.Contains(got, want) {
			t.Errorf("%s missing from %v", want, got)
		}
	}
}
