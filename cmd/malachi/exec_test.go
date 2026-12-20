package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/coding"
	"github.com/ddombrow/malachi/sandbox"
)

func TestMain(m *testing.M) {
	sandbox.MaybeRunHelper() // this binary is the helper for sandboxed commands on Linux
	home, err := os.MkdirTemp("", "malachi-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MALACHI_HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// -exec passes the command's output and status through, and has statuses
// of its own for what the command could not say.
func TestExecRun(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	cwd := t.TempDir()
	o := execOptions{cwd: cwd}
	var code int
	out := stdoutOf(t, func() { code = execRun(o, []string{"sh", "-c", "echo out; echo err >&2; exit 7"}) })
	if code != 7 || out != "out\n" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if code := execRun(o, []string{"sh", "-c", "echo x > made.txt"}); code != 0 {
		t.Fatalf("writing in -cwd: exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(cwd, "made.txt")); err != nil {
		t.Fatal(err)
	}
	quick := o
	quick.timeout = 200 * time.Millisecond
	if code := execRun(quick, []string{"sleep", "5"}); code != exitExecTimedOut {
		t.Fatalf("timed out: exit %d", code)
	}
	if code := execRun(o, []string{"sh", "-c", "kill -KILL $$"}); code != exitExecSignal+9 {
		t.Fatalf("killed: exit %d", code)
	}
	off := o
	off.sandbox = "off"
	if code := execRun(off, []string{"true"}); code != exitExecCannotRun {
		t.Fatalf("-sandbox off: exit %d", code)
	}
	if code := execRun(o, nil); code != exitExecCannotRun {
		t.Fatalf("no command: exit %d", code)
	}
}

// -exec -json holds the command's output and malachi's word in one object
// on stdout, apart.
func TestExecRunJSON(t *testing.T) {
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	o := execOptions{cwd: t.TempDir(), json: true}
	report := func(o execOptions, argv ...string) (int, execReport) {
		var code int
		out := stdoutOf(t, func() { code = execRun(o, argv) })
		var r execReport
		if err := json.Unmarshal([]byte(out), &r); err != nil || strings.Count(out, "\n") != 1 {
			t.Fatalf("stdout %q: %v", out, err)
		}
		return code, r
	}
	code, r := report(o, "sh", "-c", "echo out; echo err >&2; exit 7")
	if code != 7 || r.Status != 7 || r.ExitCode != 7 || r.Stdout != "out\n" || r.Stderr != "err\n" {
		t.Fatalf("exit %d: %+v", code, r)
	}
	code, r = report(o, "sh", "-c", "head -c 1100000 /dev/zero")
	if code != 0 || !r.StdoutTruncated || len(r.Stdout) != coding.MaxExecOutput {
		t.Fatalf("a lot of output: exit %d, %d bytes, truncated %t", code, len(r.Stdout), r.StdoutTruncated)
	}
	quick := o
	quick.timeout = 200 * time.Millisecond
	if code, r = report(quick, "sleep", "5"); code != exitExecTimedOut || !r.TimedOut || r.Status != exitExecTimedOut || len(r.Notices) == 0 {
		t.Fatalf("timed out: exit %d: %+v", code, r)
	}
	off := o
	off.sandbox = "off"
	if code, r = report(off, "true"); code != exitExecCannotRun || r.Error == "" || r.ExitCode != -1 {
		t.Fatalf("-sandbox off: exit %d: %+v", code, r)
	}
}
