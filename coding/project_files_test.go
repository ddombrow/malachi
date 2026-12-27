package coding

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/sandbox"
)

func projectSession(t *testing.T, files ...string) *Session {
	t.Helper()
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: testSettings(100_000), Model: "test/m", Provider: fake.New(), Sandbox: "off", NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	for _, f := range files {
		path := filepath.Join(s.cwd, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func wantFiles(t *testing.T, s *Session, want ...string) {
	t.Helper()
	got, err := s.ProjectFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("files = %q\nwant %q", got, want)
	}
}

func TestProjectFilesOutsideARepository(t *testing.T) {
	s := projectSession(t, "b.go", "a/c d.go", "node_modules/x.js", "evil\x1b[31m.go")
	wantFiles(t, s, "a/c d.go", "b.go")
}

func TestProjectFilesOfARepository(t *testing.T) {
	s := projectSession(t, "kept.go", "gone.go", "sub/new é.go", "sub/x.log", "sub/.gitignore", "new\nline.go")
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", s.cwd}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// A nested .gitignore, which only git reads.
	if err := os.WriteFile(filepath.Join(s.cwd, "sub/.gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	git("add", "kept.go", "gone.go")
	if err := os.Remove(filepath.Join(s.cwd, "gone.go")); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, s, "kept.go", "sub/.gitignore", "sub/new é.go")
}

func TestProjectFilesLeaveOutWhatTheSandboxHides(t *testing.T) {
	for _, repo := range []bool{true, false} {
		s := projectSession(t, "a.go", "secret/key", "keys")
		cwd := sandbox.Canonical(s.cwd)
		if err := os.Symlink(filepath.Join(cwd, "secret/key"), filepath.Join(cwd, "link")); err != nil {
			t.Fatal(err)
		}
		if repo {
			if out, err := exec.Command("git", "-C", cwd, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		}
		opts := s.toolOpts
		opts.Sandbox = func() sandbox.Policy {
			return sandbox.Policy{Enabled: true, Hidden: []string{filepath.Join(cwd, "secret")}}
		}
		var got []string
		if repo {
			// git itself runs unconfined here: the filter is what is tested.
			g := &gitTool{cwd: cwd, opts: s.toolOpts}
			list, err := g.list(context.Background(), "", "ls-files", "--others", "-z")
			if err != nil {
				t.Fatal(err)
			}
			got = (&gitTool{cwd: cwd, opts: opts}).readableFiles(context.Background(), list)
			slices.Sort(got)
		} else {
			s.toolOpts = opts
			var err error
			if got, err = s.ProjectFiles(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if repo { // a directory git listed that is a link by now
			if err := os.Symlink(filepath.Join(cwd, "secret"), filepath.Join(cwd, "dir")); err != nil {
				t.Fatal(err)
			}
			if got := (&gitTool{cwd: cwd, opts: opts}).readableFiles(context.Background(), "dir/key\x00"); len(got) != 0 {
				t.Errorf("listed %q through a link", got)
			}
		}
		if want := []string{"a.go", "keys"}; !slices.Equal(got, want) {
			t.Errorf("repository %v: %q, want %q", repo, got, want)
		}
	}
}

func TestProjectFilesOfAnIgnoredDirectory(t *testing.T) {
	s := projectSession(t, "build/out.js", ".gitignore")
	if err := os.WriteFile(filepath.Join(s.cwd, ".gitignore"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", s.cwd, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	s.cwd = filepath.Join(s.cwd, "build")
	wantFiles(t, s)
}

func TestMentionGuidelineIsGivenWheneverReadIs(t *testing.T) {
	read := &agent.Tool{Name: "read"}
	for _, mode := range []string{CodeModeOff, CodeModeOn, CodeModeExplore, CodeModeStrict} {
		tools := []*agent.Tool{read}
		if mode != CodeModeOff {
			tools = withScripts(tools, nil, ToolOptions{}, nil, nil, nil, mode)
		}
		if got := strings.Count(BuildSystemPrompt(PromptOptions{Tools: tools}), mentionGuideline); got != 1 {
			t.Errorf("%s: given %d times", mode, got)
		}
	}
}

func TestUnprintableNamesAreNotListed(t *testing.T) {
	for name, want := range map[string]bool{"a é.go": true, "bad\xff.go": false, "a\tb": false, "\u202egnp.sh": false} {
		if printable(name) != want {
			t.Errorf("%q: printable = %v", name, !want)
		}
	}
}

func TestProjectFilesStopWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := projectSession(t, "a.go").ProjectFiles(ctx); err == nil {
		t.Fatal("no error")
	}
}
