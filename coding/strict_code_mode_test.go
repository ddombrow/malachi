package coding

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/codemode"
	"github.com/ddombrow/malachi/sandbox"
)

func TestStrictCodeModeStateAndCycle(t *testing.T) {
	if CodeModeStrict != "strict" || !slices.Equal(CodeModes(), []string{"off", "on", "explore", "strict"}) {
		t.Fatalf("mode list: %v, strict=%q", CodeModes(), CodeModeStrict)
	}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	var events []string
	s.Subscribe(func(e any) {
		if c, ok := e.(CodeModeChangedEvent); ok {
			events = append(events, c.State.Mode)
		}
	})
	if err := s.SetCodeMode(CodeModeStrict); err != nil {
		t.Fatal(err)
	}
	if got := s.CodeMode(); got.Mode != CodeModeStrict || !got.Enabled {
		t.Fatalf("state: %+v", got)
	}
	s.Flush()
	if !slices.Contains(events, CodeModeStrict) {
		t.Fatalf("mode change event: %v", events)
	}
	if err := s.SetCodeMode("sideways"); err == nil || !strings.Contains(err.Error(), "off, on, explore, strict") {
		t.Fatalf("invalid-mode error: %v", err)
	}
	if err := s.SetCodeMode(CodeModeOn); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{CodeModeExplore, CodeModeStrict, CodeModeOff, CodeModeOn} {
		got, err := s.CycleCodeMode()
		if err != nil || got != want {
			t.Fatalf("cycle got %q, %v; want %q", got, err, want)
		}
	}
}

func TestStrictCodeModeOptionSurvivesReopen(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("OPENCODE_API_KEY", "test")
	s, err := Open(Options{Cwd: cwd, Home: home, Settings: &Settings{}, Provider: fake.New(), NoSession: true, CodeMode: CodeModeStrict})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.CodeMode().Mode; got != CodeModeStrict {
		t.Fatalf("opened in %q", got)
	}
	next, err := s.Reopen("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	if got := next.CodeMode().Mode; got != CodeModeStrict {
		t.Fatalf("reopened in %q", got)
	}
}

func TestStrictCodeModeOnlyOffersScriptAndAnswer(t *testing.T) {
	for _, tc := range []struct {
		answer bool
		want   []string
	}{
		{false, []string{"script"}},
		{true, []string{"script", "submit_verdict"}},
	} {
		p := fake.New(fake.Text("ok"))
		opts := Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: p, NoSession: true, CodeMode: CodeModeStrict}
		if tc.answer {
			opts.Answer = &AnswerSpec{Schema: map[string]any{"type": "object"}, Tool: "submit_verdict"}
		}
		s, err := Open(opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Prompt(context.Background(), "hi"); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range p.Requests[0].Tools {
			names = append(names, tool.Name)
		}
		if !slices.Equal(names, tc.want) {
			t.Errorf("answer=%v offered %v, want %v", tc.answer, names, tc.want)
		}
		s.Close()
	}
}

func TestStrictCodeModeScriptToolsGuidanceAndCalls(t *testing.T) {
	cwd, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "a.txt"), []byte("alpha"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := fake.New(fake.Text("ok"))
	s, err := Open(Options{Cwd: cwd, Home: home, Settings: &Settings{}, Provider: p, NoSession: true, CodeMode: CodeModeStrict})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Prompt(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	var script *agent.Tool
	for _, tl := range p.Requests[0].Tools {
		if tl.Name == codemode.ToolName {
			script = tl
		}
	}
	if script == nil {
		t.Fatal("script tool not offered")
	}
	for _, want := range []string{"### tools.read(args)", "### tools.bash(args)", "### tools.edit(args)"} {
		if !strings.Contains(script.Description, want) {
			t.Errorf("script description lacks %q", want)
		}
	}
	if strings.Contains(script.Description, "The tools you can also call directly") {
		t.Error("script description says some tools are directly callable")
	}
	if strings.Contains(p.Requests[0].System, "view") || strings.Contains(p.Requests[0].System, "Use the read tool to load") {
		t.Errorf("strict prompt contains view/read advice:\n%s", p.Requests[0].System)
	}
	guides := strings.ToLower(strings.Join(script.PromptGuidelines, "\n"))
	for _, want := range []string{"from scripts", "not directly", "answer tool", "called directly", "read", "search", "edit", "commands", "scripts"} {
		if !strings.Contains(guides, want) {
			t.Errorf("strict guidelines lack %q: %v", want, script.PromptGuidelines)
		}
	}
	res, failed := runScriptTool(t, script, `return (await tools.read({path: "a.txt"})).text`)
	if failed || !strings.Contains(res.Text(), "alpha") {
		t.Fatalf("script read: failed=%v result=%q", failed, res.Text())
	}
	res, failed = runScriptTool(t, script, `return (await tools.bash({command: "echo hi"})).text`)
	if failed || !strings.Contains(res.Text(), "hi") {
		t.Fatalf("script bash: failed=%v result=%q", failed, res.Text())
	}
}

func TestStrictCodeModeAnswerToolIsNotCallableFromScript(t *testing.T) {
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true,
		CodeMode: CodeModeStrict, Answer: &AnswerSpec{Schema: map[string]any{"type": "object"}, Tool: "submit_verdict"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	var script *agent.Tool
	for _, tl := range s.Harness.Config().Tools {
		if tl.Name == codemode.ToolName {
			script = tl
		}
	}
	if script == nil {
		t.Fatal("script tool not offered")
	}
	res, failed := runScriptTool(t, script, `return (await tools.submit_verdict({})).isError`)
	if failed || res.Text() != "true" {
		t.Fatalf("answer call result failed=%v: %s", failed, res.Text())
	}
}

func TestStrictCodeModeCanUseGitOnlyThroughScript(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	if err := sandbox.Available(); err != nil {
		t.Skip(err)
	}
	repo := testRepo(t, map[string]string{"a.txt": "alpha\n"})
	p := fake.New(fake.Text("ok"))
	s, err := Open(Options{Cwd: repo, Home: t.TempDir(), Settings: &Settings{}, Provider: p, NoSession: true, CodeMode: CodeModeStrict})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Prompt(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	var script *agent.Tool
	for _, tl := range p.Requests[0].Tools {
		if tl.Name == codemode.ToolName {
			script = tl
		}
	}
	if script == nil || !strings.Contains(script.Description, "### tools.git(args)") {
		t.Fatalf("git not described in script: %v", script)
	}
	if !strings.Contains(strings.Join(script.PromptGuidelines, "\n"), gitGuideline) {
		t.Fatalf("git guideline absent: %v", script.PromptGuidelines)
	}
	res, failed := runScriptTool(t, script, `return (await tools.git({action: "status"})).isError`)
	if failed || res.Text() != "false" {
		t.Fatalf("git status: failed=%v result=%s", failed, res.Text())
	}

	outside := t.TempDir()
	p2 := fake.New(fake.Text("ok"))
	s2, err := Open(Options{Cwd: outside, Home: t.TempDir(), Settings: &Settings{}, Provider: p2, NoSession: true, CodeMode: CodeModeStrict})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s2.Close)
	if err := s2.Prompt(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	for _, tl := range p2.Requests[0].Tools {
		if tl.Name == codemode.ToolName && strings.Contains(strings.Join(tl.PromptGuidelines, "\n"), gitGuideline) {
			t.Error("git guideline included outside a repository")
		}
	}
}

func TestStrictCodeModeSetting(t *testing.T) {
	for _, tc := range []struct {
		settings Settings
		want     string
	}{
		{Settings{StrictCodeMode: true}, CodeModeStrict},
		{Settings{}, CodeModeOn},
		{Settings{ExploreInScripts: true}, CodeModeExplore},
		{Settings{StrictCodeMode: true, ExploreInScripts: true}, CodeModeStrict},
	} {
		if got := tc.settings.CodeModeSetting(); got != tc.want {
			t.Errorf("CodeModeSetting(%+v)=%q, want %q", tc.settings, got, tc.want)
		}
	}
	off := false
	if got := (Settings{CodeMode: &off, StrictCodeMode: true}).CodeModeSetting(); got != CodeModeOff {
		t.Errorf("disabled setting = %q", got)
	}
	var decoded Settings
	if err := json.Unmarshal([]byte(`{"strictCodeMode":true}`), &decoded); err != nil || !decoded.StrictCodeMode {
		t.Fatalf("strict setting decode: %+v, %v", decoded, err)
	}
}
