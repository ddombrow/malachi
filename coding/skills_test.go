package coding

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/sandbox"
)

// skillTree is a user home holding a repository, with the project (a
// subdirectory of it) and malachi's home; it sets HOME.
type skillTree struct {
	home, malachi, repo, cwd string
}

func newSkillTree(t *testing.T) skillTree {
	t.Helper()
	root := t.TempDir()
	tr := skillTree{home: filepath.Join(root, "user")}
	tr.malachi = filepath.Join(tr.home, ".malachi")
	tr.repo = filepath.Join(tr.home, "src", "repo")
	tr.cwd = filepath.Join(tr.repo, "pkg")
	for _, d := range []string{tr.malachi, filepath.Join(tr.repo, ".git"), tr.cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", tr.home)
	return tr
}

// skill writes dir/name/SKILL.md with the given frontmatter lines and body.
func skill(t *testing.T, dir, name, front, body string) string {
	t.Helper()
	d := filepath.Join(dir, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return write(t, d, "SKILL.md", "---\n"+front+"\n---\n"+body)
}

func names(skills []Skill) []string {
	var out []string
	for _, s := range skills {
		out = append(out, s.Source+":"+s.Name)
	}
	return out
}

func hasWarning(st SkillsState, part string) bool {
	return slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.Contains(w, part) })
}

func TestLoadSkills(t *testing.T) {
	tr := newSkillTree(t)
	cwdSkills := filepath.Join(tr.cwd, ".agents", "skills")
	repoSkills := filepath.Join(tr.repo, ".agents", "skills")
	userSkills := filepath.Join(tr.home, ".agents", "skills")
	skill(t, cwdSkills, "testing", "name: testing\ndescription: Use when writing tests.", "Run go test.")
	skill(t, repoSkills, "release", "name: release\ndescription: >\n  Use when cutting\n  a release.", "Tag it.")
	skill(t, userSkills, "testing", "name: testing\ndescription: The user's testing.", "")
	skill(t, userSkills, "pdf", "name: pdf\ndescription: Read PDFs.\ndisable-model-invocation: true", "")
	skill(t, filepath.Join(userSkills, "group"), "nested", "description: Found deeper; named by its directory.", "")
	skill(t, userSkills, "nodesc", "name: nodesc", "")
	skill(t, userSkills, "Bad_Name", "description: Loads with a warning.", "")
	// A skill's own files are never more skills.
	skill(t, filepath.Join(userSkills, "pdf"), "inner", "description: Part of pdf.", "")
	write(t, userSkills, "loose.md", "---\ndescription: x\n---\n")
	extra := filepath.Join(tr.home, "more")
	skill(t, extra, "extra", "description: From settings.", "")
	skill(t, filepath.Join(tr.malachi, "skills"), "hidden", "description: Unreadable.", "")

	st := LoadSkills(tr.malachi, tr.cwd, true, []string{extra, filepath.Join(tr.malachi, "skills")})
	want := []string{"project:testing", "project:release", "user:Bad_Name", "user:nested", "user:pdf", "settings:extra"}
	if got := names(st.Skills); !slices.Equal(got, want) {
		t.Fatalf("skills = %v\nwant %v\nwarnings %v", got, want, st.Warnings)
	}
	if st.Skills[1].Description != "Use when cutting a release." || st.Skills[1].Dir != filepath.Join(repoSkills, "release") {
		t.Errorf("release = %+v", st.Skills[1])
	}
	if !st.Skills[4].ModelHidden {
		t.Error("pdf should be hidden from the model")
	}
	for _, w := range []string{
		`skill "testing" at ` + filepath.Join(userSkills, "testing", "SKILL.md") + " is not loaded",
		"nodesc/SKILL.md has no description",
		`name "Bad_Name" should be lowercase`,
		"loose.md is not a skill",
		"inside malachi's home",
		filepath.Join(tr.malachi, "skills") + " is not searched",
	} {
		if !hasWarning(st, w) {
			t.Errorf("no warning %q in %v", w, st.Warnings)
		}
	}

	// Untrusted, the project's skills stay out, and the user's take their
	// names.
	st = LoadSkills(tr.malachi, tr.cwd, false, nil)
	if got := names(st.Skills); slices.Contains(got, "project:testing") || !slices.Contains(got, "user:testing") {
		t.Fatalf("untrusted: %v", got)
	}

	// The trust decision counts the project's skills, without reading them.
	res := DetectProjectResources(tr.home, tr.cwd)
	if res.Total != 2 || !slices.Contains(res.Files, filepath.Join(cwdSkills, "testing", "SKILL.md")) {
		t.Fatalf("resources = %+v", res)
	}
}

func TestSkillsInSession(t *testing.T) {
	tr := newSkillTree(t)
	private := filepath.Join(tr.home, ".agents", "skills")
	path := skill(t, private, "deploy", "name: deploy\ndescription: Use when deploying <prod>.", "Run scripts/go.sh, then check.")
	write(t, filepath.Join(private, "deploy"), "notes.txt", "deploy-notes")
	skill(t, private, "manual", "description: Only by name.\ndisable-model-invocation: true", "Manual steps.")
	projectSkill := skill(t, filepath.Join(tr.cwd, ".agents", "skills"), "local", "description: The project's.", "")

	p := fake.New(fake.Text("ok"), fake.Text("ok"))
	s, err := Open(Options{Cwd: tr.cwd, Home: tr.malachi, Settings: &Settings{}, Provider: p, NoSession: true, Trust: "no", CodeMode: CodeModeOff})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	system := s.Harness.Config().System
	for _, want := range []string{"Use the read tool to load a skill's file", "<name>deploy</name>", "Use when deploying &lt;prod&gt;.", "<location>" + path + "</location>"} {
		if !strings.Contains(system, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(system, "manual") || strings.Contains(system, "<name>local</name>") {
		t.Error("the prompt lists a hidden or untrusted skill")
	}

	// The skill's directory is readable to the tools, though it is in the
	// private home.
	if sandbox.Available() == nil {
		r, err := run(t, tool(t, s, "read"), map[string]any{"path": filepath.Join(private, "deploy", "notes.txt")})
		if err != nil || !strings.Contains(r.Text(), "deploy-notes") {
			t.Fatalf("read the skill's file: %v %s", err, r.Text())
		}
	}

	// /skill:<name> brings the whole skill in, hidden ones too.
	if err := s.Prompt(context.Background(), "/skill:manual do it now"); err != nil {
		t.Fatal(err)
	}
	sent := p.Requests[0].Messages[len(p.Requests[0].Messages)-1].(*agent.UserMessage).Content.String()
	want := "<skill name=\"manual\" location=\"" + filepath.Join(private, "manual", "SKILL.md") + "\">\nReferences are relative to " + filepath.Join(private, "manual") + ".\n\nManual steps.\n</skill>\n\ndo it now"
	if sent != want {
		t.Fatalf("sent %q\nwant %q", sent, want)
	}

	// Trusting the project brings its skills in, readable.
	if err := s.Trust(TrustTrusted, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Harness.Config().System, "<location>"+projectSkill+"</location>") {
		t.Fatal("trusted project's skill is not in the prompt")
	}
	if got := names(s.Skills().Skills); !slices.Contains(got, "project:local") {
		t.Fatalf("skills after trust: %v", got)
	}
	if err := s.Trust(TrustUntrusted, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.Harness.Config().System, "<name>local</name>") {
		t.Fatal("untrusting kept the project's skill")
	}
}

// Code mode reaches the reader through scripts; a session with no reader
// at all lists no skills.
func TestSkillsPromptByReader(t *testing.T) {
	tr := newSkillTree(t)
	skill(t, filepath.Join(tr.home, ".agents", "skills"), "deploy", "description: Deploying.", "")
	open := func(mode string, tools []string) string {
		s, err := Open(Options{Cwd: tr.cwd, Home: tr.malachi, Settings: &Settings{}, Provider: fake.New(), NoSession: true, CodeMode: mode, Tools: tools})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		return s.Harness.Config().System
	}
	if p := open(CodeModeExplore, nil); !strings.Contains(p, "Load a skill's file when") || strings.Contains(p, "Use the read tool to load") {
		t.Errorf("explore mode: %s", p)
	}
	if p := open(CodeModeOff, []string{"bash"}); !strings.Contains(p, "Use bash to load a skill's file") {
		t.Error("bash only: no bash wording")
	}
	if p := open(CodeModeOff, []string{"fetch"}); strings.Contains(p, "available_skills") {
		t.Error("a session that cannot read lists skills")
	}
}

// An embedder decides: drop what was found, add its own, or turn skills
// off; a reopened session keeps the choice.
func TestSkillsEmbedderFilter(t *testing.T) {
	tr := newSkillTree(t)
	skill(t, filepath.Join(tr.home, ".agents", "skills"), "found", "description: Found.", "")
	own := skill(t, filepath.Join(tr.home, "legion"), "factory", "description: The factory's.", "")
	filter := func(found []Skill) []Skill {
		return []Skill{{Name: "factory", Description: "The factory's.", Path: own, Dir: filepath.Dir(own), Source: "legion"}}
	}
	s, err := Open(Options{Cwd: tr.cwd, Home: tr.malachi, Settings: testSettings(100000), Model: "test/m", Provider: fake.New(), NoSession: true, CodeMode: CodeModeOff, Skills: filter})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(s.Skills().Skills); !slices.Equal(got, []string{"legion:factory"}) {
		t.Fatalf("skills = %v", got)
	}
	if !slices.Contains(s.Sandbox().Readable, sandbox.Canonical(filepath.Dir(own))) {
		t.Errorf("the embedder's skill is not readable: %v", s.Sandbox().Readable)
	}
	next, err := s.Reopen("")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if got := names(next.Skills().Skills); !slices.Equal(got, []string{"legion:factory"}) {
		t.Fatalf("reopened: %v", got)
	}

	off, err := Open(Options{Cwd: tr.cwd, Home: tr.malachi, Settings: &Settings{}, Provider: fake.New(), NoSession: true, Skills: func([]Skill) []Skill { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer off.Close()
	if strings.Contains(off.Harness.Config().System, "available_skills") {
		t.Error("skills turned off are still listed")
	}
}
