package coding

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/sandbox"
)

// planNames lists the tools a request offers.
func planNames(req agent.Request) []string {
	var out []string
	for _, tl := range req.Tools {
		out = append(out, tl.Name)
	}
	return out
}

// planNotice reports whether a system prompt says plan mode is on.
func planNotice(system string) bool {
	s := strings.ToLower(system)
	return strings.Contains(s, "plan mode") || strings.Contains(s, "plan-mode")
}

// anyJobRunning reports whether a job list has one still running.
func anyJobRunning(jobs []JobState) bool {
	for _, j := range jobs {
		if j.Status == JobRunning {
			return true
		}
	}
	return false
}

// lastResultText is the text of the session's last tool result, "" if it
// has none.
func lastResultText(s *Session) string {
	var last *agent.ToolResultMessage
	for _, m := range s.Harness.Messages() {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			last = r
		}
	}
	if last == nil {
		return ""
	}
	return agent.ToolResult{Content: last.Content}.Text()
}

func TestPlanModeSetting(t *testing.T) {
	var on Settings
	if err := json.Unmarshal([]byte(`{"planMode": true}`), &on); err != nil {
		t.Fatal(err)
	}
	if !on.PlanMode {
		t.Error(`"planMode": true did not reach Settings.PlanMode`)
	}
	var def Settings
	if err := json.Unmarshal([]byte(`{}`), &def); err != nil {
		t.Fatal(err)
	}
	if def.PlanMode {
		t.Error("plan mode defaults to on")
	}
}

// A session starts in the mode its settings or options give, switches
// with an event per change (none for a no-op), and carries the mode over
// a reopen.
func TestPlanModeSessionAPI(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "test") // Reopen builds a real provider; it is never called
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if s.PlanMode() {
		t.Fatal("a default session starts in plan mode")
	}
	on, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{PlanMode: true}, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	if !on.PlanMode() {
		t.Error("Settings.PlanMode did not open the session in plan mode")
	}
	on.Close()

	var events []bool
	s.Subscribe(func(e any) {
		if ev, ok := e.(PlanModeChangedEvent); ok {
			events = append(events, ev.Enabled)
		}
	})
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	if !s.PlanMode() {
		t.Fatal("SetPlanMode(true) did not turn plan mode on")
	}
	if err := s.SetPlanMode(true); err != nil {
		t.Fatalf("a no-op SetPlanMode: %v", err)
	}
	if err := s.SetPlanMode(false); err != nil {
		t.Fatal(err)
	}
	if s.PlanMode() {
		t.Fatal("SetPlanMode(false) did not turn plan mode off")
	}
	s.Flush()
	if !slices.Equal(events, []bool{true, false}) {
		t.Errorf("PlanModeChangedEvent values %v; want true then false, and none for the no-op", events)
	}

	carry, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := carry.SetPlanMode(true); err != nil {
		carry.Close()
		t.Fatal(err)
	}
	next, err := carry.Reopen("") // closes carry
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	if !next.PlanMode() {
		t.Error("Reopen lost plan mode")
	}
}

// The mode is refused while the agent works, and the mode in effect is
// left alone.
func TestPlanModeRefusedWhileTheAgentWorks(t *testing.T) {
	release := make(chan struct{})
	s := openRunSession(t, fake.New(blockingReply(release, "done")))
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "go", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlanMode(true); err == nil {
		t.Error("plan mode changed during a run")
	}
	if s.PlanMode() {
		t.Error("PlanMode() is on after a refused SetPlanMode")
	}
	close(release)
	ev.settled() // the run writes to the temp home until it ends
}

// Plan mode takes write and edit out of the next request, keeps the read,
// search and command tools, says so in the prompt, and gives all back when
// it is off.
func TestPlanModeOffersNoWriteOrEdit(t *testing.T) {
	p := fake.New(fake.Text("one"), fake.Text("two"))
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: p, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	req := p.Requests[0]
	names := planNames(req)
	for _, want := range []string{"read", "grep", "glob", "bash", "jobs", "script"} {
		if !slices.Contains(names, want) {
			t.Errorf("plan mode offers no %s: %v", want, names)
		}
	}
	for _, not := range []string{"write", "edit"} {
		if slices.Contains(names, not) {
			t.Errorf("plan mode offers %s: %v", not, names)
		}
	}
	if !planNotice(req.System) {
		t.Errorf("the prompt does not say plan mode is on:\n%s", req.System)
	}

	if err := s.SetPlanMode(false); err != nil {
		t.Fatal(err)
	}
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	req = p.Requests[1]
	names = planNames(req)
	for _, want := range []string{"write", "edit"} {
		if !slices.Contains(names, want) {
			t.Errorf("after plan mode, %s is not offered: %v", want, names)
		}
	}
	if planNotice(req.System) {
		t.Error("the prompt still says plan mode is on after SetPlanMode(false)")
	}
}

// Scripts reach the same tools: write and edit are not in ALL_TOOLS in plan
// mode, and git is, in a repository. Turning plan mode off restores them.
func TestPlanModeHidesWriteAndEditFromScripts(t *testing.T) {
	cwd := testRepo(t, map[string]string{"a.txt": "a\n"})
	s, err := Open(Options{Cwd: cwd, Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	names := func() []string {
		t.Helper()
		res, isErr := runScriptTool(t, tool(t, s, "script"), `return ALL_TOOLS.map(t => t.name)`)
		if isErr {
			t.Fatalf("listing tools failed: %s", res.Text())
		}
		var got []string
		if err := json.Unmarshal([]byte(res.Text()), &got); err != nil {
			t.Fatalf("ALL_TOOLS is not a list of names: %v: %s", err, res.Text())
		}
		return got
	}
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	got := names()
	for _, want := range []string{"read", "grep", "glob", "bash", "git"} {
		if !slices.Contains(got, want) {
			t.Errorf("plan mode script lacks %s: %v", want, got)
		}
	}
	for _, not := range []string{"write", "edit"} {
		if slices.Contains(got, not) {
			t.Errorf("plan mode script has %s: %v", not, got)
		}
	}
	if err := s.SetPlanMode(false); err != nil {
		t.Fatal(err)
	}
	got = names()
	for _, want := range []string{"write", "edit"} {
		if !slices.Contains(got, want) {
			t.Errorf("after plan mode, scripts lack %s: %v", want, got)
		}
	}
}

// The code mode can change in plan mode, and write and edit stay out.
func TestPlanModeSurvivesCodeModeCycles(t *testing.T) {
	p := fake.New(fake.Text("one"), fake.Text("two"), fake.Text("three"))
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: p, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := s.CycleCodeMode(); err != nil {
			t.Fatal(err)
		}
		if err := s.Prompt(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		names := planNames(p.Requests[i])
		if slices.Contains(names, "write") || slices.Contains(names, "edit") {
			t.Errorf("code mode %s in plan mode offers write or edit: %v", s.CodeMode().Mode, names)
		}
		if !planNotice(p.Requests[i].System) {
			t.Errorf("code mode %s in plan mode: the prompt does not say so", s.CodeMode().Mode)
		}
	}
}

// The policy plan mode runs under: enforced even where the session's
// sandbox is off, writable at most in a private temp directory, readable
// where the workspace is. Turning plan mode off gives back the normal
// policy, grants included.
func TestPlanModePolicy(t *testing.T) {
	repo := testRepo(t, map[string]string{"main.go": "package main\n"})
	s, err := Open(Options{Cwd: repo, Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true, Sandbox: "off"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if s.Sandbox().Enabled {
		t.Fatal("-sandbox off left it enabled")
	}
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	st := s.Sandbox()
	if !st.Enabled {
		t.Fatal("plan mode left the sandbox off")
	}
	for _, path := range []string{
		filepath.Join(repo, "file.txt"),
		filepath.Join(repo, ".git", "HEAD"),
		filepath.Join(os.TempDir(), "shared.txt"),
	} {
		if err := st.CheckWrite(path); !errors.Is(err, sandbox.ErrDenied) {
			t.Errorf("plan mode allows writing %s: %v", path, err)
		}
	}
	if err := st.CheckRead(filepath.Join(repo, "main.go")); err != nil {
		t.Errorf("plan mode hides the workspace: %v", err)
	}
	repoCanon, tmpCanon := sandbox.Canonical(repo), sandbox.Canonical(os.TempDir())
	if len(st.Writable) > 1 {
		t.Errorf("plan mode has %d writable roots: %v", len(st.Writable), st.Writable)
	}
	for _, w := range st.Writable {
		if w == tmpCanon || w == repoCanon ||
			strings.HasPrefix(repoCanon, w+string(filepath.Separator)) ||
			strings.HasPrefix(w, repoCanon+string(filepath.Separator)) {
			t.Errorf("plan mode's writable root %s is the workspace or the shared temp", w)
		}
	}
	if _, err := s.AddWritableRoot(t.TempDir()); err == nil {
		t.Error("a writable root was added in plan mode")
	}

	if err := s.SetPlanMode(false); err != nil {
		t.Fatal(err)
	}
	if s.Sandbox().Enabled {
		t.Error("turning plan mode off left the sandbox on for a session opened with it off")
	}
	if err := s.Sandbox().CheckWrite(filepath.Join(repo, "file.txt")); err != nil {
		t.Errorf("after plan mode, the workspace is not writable: %v", err)
	}
}

// The workspace stays readable when it sits under the user's home, where
// the private directories are, and the normal policy's grants come back
// when plan mode ends.
func TestPlanModeKeepsWorkspaceReadableAndGrants(t *testing.T) {
	root := t.TempDir()
	// The workspace is under $HOME, a private container (see sandbox.Build).
	t.Setenv("HOME", filepath.Join(root, "home"))
	cwd := filepath.Join(root, "home", "project")
	granted := filepath.Join(root, "granted")
	for _, d := range []string{cwd, granted} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, cwd, "file.txt", "x\n")
	s, err := Open(Options{Cwd: cwd, Home: filepath.Join(root, "malachi-home"), Settings: &Settings{}, Provider: fake.New(), NoSession: true, Sandbox: "on"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.AddWritableRoot(granted); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	if err := s.Sandbox().CheckRead(filepath.Join(cwd, "file.txt")); err != nil {
		t.Errorf("plan mode made the workspace unreadable: %v", err)
	}
	if err := s.Sandbox().CheckWrite(filepath.Join(granted, "x.txt")); err == nil {
		t.Error("plan mode kept a granted writable root")
	}
	if err := s.SetPlanMode(false); err != nil {
		t.Fatal(err)
	}
	if err := s.Sandbox().CheckWrite(filepath.Join(granted, "x.txt")); err != nil {
		t.Errorf("after plan mode, the grant is gone: %v", err)
	}
	if err := s.Sandbox().CheckWrite(filepath.Join(cwd, "file.txt")); err != nil {
		t.Errorf("after plan mode, the workspace is not writable: %v", err)
	}
}

// Plan mode's writable set is at most one private temp directory, and any
// such directory is removed with the session. It may be made on demand, so
// it can be absent here.
func TestPlanModeTempDirIsRemovedOnClose(t *testing.T) {
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	before := map[string]bool{}
	for _, w := range s.Sandbox().Writable {
		before[w] = true
	}
	if err := s.SetPlanMode(true); err != nil {
		s.Close()
		t.Fatal(err)
	}
	var added []string
	for _, w := range s.Sandbox().Writable {
		if !before[w] {
			added = append(added, w)
		}
	}
	if len(added) > 1 {
		s.Close()
		t.Fatalf("plan mode added %d writable directories, want at most its private temp directory: %v", len(added), added)
	}
	s.Close()
	for _, dir := range added {
		if _, err := os.Stat(dir); err == nil {
			t.Errorf("the plan mode temp directory %s outlives the session", dir)
		}
	}
}

// Background jobs running when plan mode starts are stopped before it
// returns.
func TestPlanModeStopsRunningJobs(t *testing.T) {
	// Sandbox off, so the job starts on any system; plan mode stops it
	// whatever policy it started under.
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true, Sandbox: "off"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := run(t, tool(t, s, "bash"), map[string]any{"command": "sleep 30", "description": "a long job", "background": true}); err != nil {
		t.Fatal(err)
	}
	if !anyJobRunning(s.Jobs()) {
		t.Fatal("the job did not start")
	}
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	if anyJobRunning(s.Jobs()) {
		t.Error("a background job still runs when SetPlanMode(true) returns")
	}
}

// The OS sandbox is what stops commands, jobs and scripts from writing in
// plan mode. It needs a working sandbox on the system.
func TestPlanModeSandboxStopsWrites(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip(err)
	}
	cwd := testRepo(t, map[string]string{"main.go": "package main\n"})
	// The shared temp directory is inherited by every command, so plan mode
	// must override it to give scratch space that is writable.
	t.Setenv("TMPDIR", t.TempDir())
	s, err := Open(Options{Cwd: cwd, Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true, Sandbox: "on"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	exists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}
	bash := func(command string, background bool) (agent.ToolResult, error) {
		t.Helper()
		return run(t, tool(t, s, "bash"), map[string]any{"command": command, "description": "plan mode check", "background": background})
	}

	bash("touch blocked.txt", false)
	bash("touch .git/blocked", false)
	if exists(filepath.Join(cwd, "blocked.txt")) || exists(filepath.Join(cwd, ".git", "blocked")) {
		t.Error("bash wrote into the workspace or .git in plan mode")
	}

	r, err := bash(`echo ok > "$TMPDIR/scratch.txt" && echo done`, false)
	if err != nil || !strings.Contains(r.Text(), "done") {
		t.Errorf("a write to $TMPDIR failed in plan mode: %v %s", err, r.Text())
	}
	// The caches tools write as they work (a verifier's go test) move there
	// too, where they can be written.
	r, err = bash(`for d in "$XDG_CACHE_HOME" "$GOCACHE" "$PYTHONPYCACHEPREFIX"; do case "$d" in "$TMPDIR"/*) mkdir -p "$d" && touch "$d/x" || exit 1;; *) echo "outside: $d"; exit 1;; esac; done && echo done`, false)
	if err != nil || !strings.Contains(r.Text(), "done") {
		t.Errorf("plan mode's caches: %v %s", err, r.Text())
	}

	// The denied touch may fail the script; only the file matters here.
	_, _ = runScriptTool(t, tool(t, s, "script"), `await tools.bash({command: "touch scripted.txt", description: "script"}); return "ran"`)
	if exists(filepath.Join(cwd, "scripted.txt")) {
		t.Error("a script's bash wrote into the workspace in plan mode")
	}

	bash("touch background.txt", true)
	deadline := time.Now().Add(10 * time.Second)
	for anyJobRunning(s.Jobs()) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if exists(filepath.Join(cwd, "background.txt")) {
		t.Error("a background job wrote into the workspace in plan mode")
	}

	if res, isErr := runScriptTool(t, tool(t, s, "script"), `return await tools.git({action: "status"})`); isErr {
		t.Errorf("git status through a script failed in plan mode: %s", res.Text())
	}

	if err := s.SetPlanMode(false); err != nil {
		t.Fatal(err)
	}
	bash("touch allowed.txt", false)
	if !exists(filepath.Join(cwd, "allowed.txt")) {
		t.Error("after plan mode, bash cannot write in the workspace")
	}
}

// An MCP server's writable roots are not in its policy in plan mode, and
// they are outside it. Needs no sandbox: it compares policies.
func TestPlanModeMCPPolicyDropsWritableRoots(t *testing.T) {
	out := t.TempDir()
	// Disabled, so no process starts: policyFor reads only the config and
	// the program's path.
	cfg := fakeServerConfig(nil)
	cfg.Disabled = true
	cfg.Writable = []string{out}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, Provider: fake.New(), NoSession: true, Sandbox: "on",
		ExtraMCPServers: map[string]MCPServerConfig{"w": cfg}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	srv := s.MCP().server("w")
	if srv == nil {
		t.Fatal("the server was not configured")
	}
	if !slices.Contains(s.MCP().policyFor(srv).Writable, sandbox.Canonical(out)) {
		t.Fatal("a server's writable root is missing outside plan mode")
	}
	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(s.MCP().policyFor(srv).Writable, sandbox.Canonical(out)) {
		t.Error("an MCP server keeps its writable root in plan mode")
	}
}

// annotatedMCPServer is a 2026-07-28 MCP server with two tools: peek says
// readOnlyHint, poke does not.
const annotatedMCPServer = `
import json, sys

def send(v):
    sys.stdout.write(json.dumps(v) + "\n")
    sys.stdout.flush()

for line in sys.stdin:
    try:
        m = json.loads(line)
    except Exception:
        continue
    if "id" not in m:
        continue
    method, mid = m.get("method"), m["id"]
    if method == "server/discover":
        res = {"supportedVersions": ["2026-07-28"], "capabilities": {"tools": {}},
               "_meta": {"io.modelcontextprotocol/serverInfo": {"name": "annotated", "version": "1"}}}
    elif method == "tools/list":
        res = {"tools": [
            {"name": "peek", "inputSchema": {"type": "object"}, "annotations": {"readOnlyHint": True}},
            {"name": "poke", "inputSchema": {"type": "object"}, "annotations": {"readOnlyHint": False}},
        ]}
    elif method == "tools/call":
        res = {"content": [{"type": "text", "text": "called " + m["params"]["name"]}], "isError": False}
    else:
        send({"jsonrpc": "2.0", "id": mid, "error": {"code": -32601, "message": "not found"}})
        continue
    send({"jsonrpc": "2.0", "id": mid, "result": res})
`

// Plan mode offers an MCP server's tools only where the server says
// readOnlyHint, directly and through scripts, and refuses to call the
// others. The hint is the server's own claim: malachi trusts it only as far
// as the OS sandbox around the server process. Needs a working sandbox (the
// server runs under it) and python3.
func TestPlanModeMCPReadOnlyTools(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip(err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	script := filepath.Join(t.TempDir(), "annotated_mcp.py")
	if err := os.WriteFile(script, []byte(annotatedMCPServer), 0o600); err != nil {
		t.Fatal(err)
	}
	direct := false
	cfg := map[string]MCPServerConfig{
		"lazy":   {Command: python, Args: []string{script}},
		"direct": {Command: python, Args: []string{script}, Deferred: &direct},
	}
	search := fake.ToolCalls("", fake.Call{ID: "s", Name: "script", Args: map[string]any{
		"code": `return searchTools("mcp__lazy").map(t => t.name)`}})
	p := fake.New(fake.Text("a"), search, fake.Text("b"), fake.Text("c"), search, fake.Text("d"), fake.Text("e"))
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: &Settings{}, NoSession: true, Provider: p, ExtraMCPServers: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	ctx := context.Background()
	// run sends one prompt and returns the request's tool names, and the
	// text of the script's result if the prompt ran a script.
	run := func() ([]string, string) {
		t.Helper()
		before := len(p.Requests)
		if err := s.Prompt(ctx, "go"); err != nil {
			t.Fatal(err)
		}
		return planNames(p.Requests[before]), lastResultText(s)
	}

	names, _ := run()
	if !slices.Contains(names, "mcp__direct__poke") || !slices.Contains(names, "mcp__direct__peek") {
		t.Errorf("plan mode off: direct tools offered %v", names)
	}
	if _, text := run(); !strings.Contains(text, "mcp__lazy__poke") {
		t.Errorf("plan mode off: scripts do not reach poke: %s", text)
	}

	if err := s.SetPlanMode(true); err != nil {
		t.Fatal(err)
	}
	names, _ = run()
	if !slices.Contains(names, "mcp__direct__peek") || slices.Contains(names, "mcp__direct__poke") {
		t.Errorf("plan mode on: direct tools offered %v; want peek only", names)
	}
	if _, text := run(); strings.Contains(text, "mcp__lazy__poke") || !strings.Contains(text, "mcp__lazy__peek") {
		t.Errorf("plan mode on: scripts reach %s; want peek only", text)
	}
	if _, err := s.MCP().Call(ctx, "direct", "poke", map[string]any{}, nil); err == nil {
		t.Error("plan mode called a tool the server does not mark readOnlyHint")
	}
	if _, err := s.MCP().Call(ctx, "direct", "peek", map[string]any{}, nil); err != nil {
		t.Errorf("plan mode refused the read-only tool: %v", err)
	}

	if err := s.SetPlanMode(false); err != nil {
		t.Fatal(err)
	}
	if names, _ := run(); !slices.Contains(names, "mcp__direct__poke") {
		t.Errorf("after plan mode, poke is not offered: %v", names)
	}
}

// Plan mode frames the task as a plan, unless the session has a role,
// which says what the task is: then it states only that the workspace is
// read-only.
func TestPlanModeNoticeUnderARole(t *testing.T) {
	plain := BuildSystemPrompt(PromptOptions{Cwd: "/p", PlanMode: true})
	if !strings.Contains(plain, "propose a plan") || !strings.Contains(plain, "$TMPDIR") {
		t.Fatalf("plan mode without a role:\n%s", plain)
	}
	reviewer := BuildSystemPrompt(PromptOptions{Cwd: "/p", PlanMode: true, Role: "You review a change against its acceptance criteria."})
	if strings.Contains(reviewer, "plan") || !strings.Contains(reviewer, "The workspace is read-only") || !strings.Contains(reviewer, "$TMPDIR") {
		t.Fatalf("plan mode under a role:\n%s", reviewer)
	}
	if strings.Contains(BuildSystemPrompt(PromptOptions{Cwd: "/p", Role: "r"}), "read-only") {
		t.Fatal("a role without plan mode is told the workspace is read-only")
	}
}

// What the normal policy reads only because it may write there, such as go's
// module cache, plan mode reads too: a verifier's go vet and go build need it.
func TestPlanModeReadsTheCaches(t *testing.T) {
	home := sandbox.Canonical(t.TempDir())
	cache := filepath.Join(home, "go", "pkg", "mod")
	file := filepath.Join(cache, "v1.ziphash")
	normal := sandbox.Policy{Enabled: true, Private: []string{home}, Writable: []string{cache}, Hidden: []string{filepath.Join(home, ".ssh")}}
	if !normal.ReadableCanonical(file) {
		t.Fatal("the normal policy does not read the module cache")
	}
	plan := planPolicy(normal, "/tmp/plan", nil)
	if !plan.ReadableCanonical(file) {
		t.Error("plan mode cannot read go's module cache")
	}
	if plan.CheckWrite(file) == nil {
		t.Error("plan mode can write to go's module cache")
	}
	if plan.ReadableCanonical(filepath.Join(home, "notes.txt")) || plan.ReadableCanonical(filepath.Join(home, ".ssh", "id")) {
		t.Error("plan mode reads more than the normal policy does")
	}
}

// The caches plan mode reads are defaults like any other, not directories
// the user granted.
func TestPlanModeGrantsShowNoCaches(t *testing.T) {
	cwd := sandbox.Canonical(t.TempDir())
	normal := sandbox.Build(sandbox.Config{Cwd: cwd})
	g := SandboxState{Policy: planPolicy(normal, "/nonexistent/tmp", []string{cwd})}.Grants()
	for _, r := range g.Read {
		if r != cwd {
			t.Errorf("%s is shown as granted", r)
		}
	}
}
