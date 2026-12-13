package coding

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/sandbox"
)

// commandHome is a user home with a project and a private directory, as
// homeSession has, and malachi's home beside it.
func commandHome(t *testing.T) (project, private, home string) {
	t.Helper()
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	root := t.TempDir()
	userHome := filepath.Join(root, "user")
	project, private = filepath.Join(userHome, "src", "proj"), filepath.Join(userHome, "private")
	for _, d := range []string{project, private} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, private, "notes.txt", "private-words\n")
	t.Setenv("HOME", userHome)
	return project, private, filepath.Join(root, "malachi")
}

func TestRunCommand(t *testing.T) {
	project, private, home := commandHome(t)
	ctx := context.Background()
	opts := CommandOptions{Cwd: project, Home: home, Settings: &Settings{}}
	sh := func(o CommandOptions, script string) CommandResult {
		t.Helper()
		res, err := RunCommand(ctx, o, "sh", "-c", script)
		if err != nil {
			t.Fatalf("%s: %v", script, err)
		}
		return res
	}

	// Output and exit code; a failing command is a result, not an error.
	if res := sh(opts, "echo out; echo err >&2; exit 3"); res.ExitCode != 3 || string(res.Output) != "out\nerr\n" {
		t.Fatalf("exit %d, output %q", res.ExitCode, res.Output)
	}
	// Writes stay in the project.
	if res := sh(opts, "echo x > in.txt && echo y > "+filepath.Join(private, "out.txt")); res.ExitCode == 0 {
		t.Fatal("wrote outside the project")
	}
	if _, err := os.Stat(filepath.Join(project, "in.txt")); err != nil {
		t.Fatal("could not write in the project:", err)
	}
	// The private directory opens to Readable, and to settings alike: the
	// user's readableRoots hold for these commands as for the agent's.
	read := "cat " + filepath.Join(private, "notes.txt")
	if res := sh(opts, read); res.ExitCode == 0 {
		t.Fatal("read a private directory")
	}
	withReadable := opts
	withReadable.Readable = []string{private}
	if res := sh(withReadable, read); res.ExitCode != 0 {
		t.Fatalf("Readable: %s", res.Output)
	}
	withSettings := opts
	withSettings.Settings = &Settings{Sandbox: SandboxSettings{ReadableRoots: []string{private}}}
	if res := sh(withSettings, read); res.ExitCode != 0 {
		t.Fatalf("settings' readableRoots: %s", res.Output)
	}

	// API keys stay out of the environment, even when named; other named
	// variables come through.
	t.Setenv("OPENCODE_API_KEY", "secret")
	t.Setenv("MALACHI_TEST_VAR", "passed")
	withEnv := opts
	withEnv.Env = []string{"MALACHI_TEST_VAR", "OPENCODE_API_KEY"}
	if res := sh(withEnv, `echo "[$MALACHI_TEST_VAR][$OPENCODE_API_KEY]"`); string(res.Output) != "[passed][]\n" {
		t.Fatalf("env: %q", res.Output)
	}

	// A timeout kills the command and says so.
	quick := opts
	quick.Timeout = 200 * time.Millisecond
	if res := sh(quick, "sleep 5"); !res.TimedOut || res.ExitCode != -1 {
		t.Fatalf("timeout: %+v", res)
	}

	// Output can stream to a writer instead.
	var b strings.Builder
	streamed := opts
	streamed.Output = &b
	if res := sh(streamed, "echo hi"); res.Output != nil || b.String() != "hi\n" {
		t.Fatalf("streamed: %q, collected %q", b.String(), res.Output)
	}

	// Stderr can go apart; a signal that kills the command is reported.
	var out, errOut strings.Builder
	split := opts
	split.Output, split.Stderr = &out, &errOut
	if res := sh(split, "echo out; echo err >&2"); out.String() != "out\n" || errOut.String() != "err\n" || res.ExitCode != 0 {
		t.Fatalf("split: stdout %q, stderr %q, %+v", out.String(), errOut.String(), res)
	}
	if res := sh(opts, "kill -TERM $$"); res.ExitCode != -1 || res.Signal != 15 {
		t.Fatalf("killed: %+v", res)
	}

	bad := opts
	bad.Network = "maybe"
	if _, err := RunCommand(ctx, bad, "true"); err == nil {
		t.Fatal("accepted network \"maybe\"")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := RunCommand(cancelled, opts, "true"); err == nil {
		t.Fatal("a cancelled context ran the command")
	}
}

// A command given a private temp directory writes there, not to the shared
// ones, and the directory goes when it ends.
func TestRunCommandPrivateTmp(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	// The shared temp directory is writable only when neither the user's
	// home (the tests' is a temp directory) nor malachi's, which is hidden,
	// lies under it, as for most users.
	t.Setenv("HOME", "/nonexistent/malachi-test-user")
	project, home := t.TempDir(), "/nonexistent/malachi-test-home"
	shared := filepath.Join(os.TempDir(), fmt.Sprintf("malachi-shared-probe-%d", os.Getpid()))
	t.Cleanup(func() { os.Remove(shared) })
	res, err := RunCommand(context.Background(), CommandOptions{Cwd: project, Home: home, Settings: &Settings{}, PrivateTmp: true},
		"sh", "-c", `echo "$TMPDIR"; touch "$TMPDIR/x" && echo private-ok; touch `+shared+` && echo shared-ok`)
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Output)
	tmp, _, _ := strings.Cut(out, "\n")
	if tmp == "" || sandbox.Canonical(tmp) == sandbox.Canonical(os.TempDir()) || !strings.Contains(out, "private-ok") {
		t.Fatalf("no private temp directory: %q", out)
	}
	if strings.Contains(out, "shared-ok") {
		t.Fatalf("wrote to the shared temp directory: %q", out)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("private temp directory %s left behind: %v", tmp, err)
	}
	// Without it, the shared one stays writable, as for the agent's commands.
	res, err = RunCommand(context.Background(), CommandOptions{Cwd: project, Home: home, Settings: &Settings{}},
		"sh", "-c", `touch `+shared+` && echo shared-ok`)
	if err != nil || !strings.Contains(string(res.Output), "shared-ok") {
		t.Fatalf("shared temp directory not writable: %q, %v", res.Output, err)
	}
}
