package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ddombrow/malachi/coding"
)

// listSessBuild holds the malachi binary the list-sessions tests run, built
// once per test run.
var listSessBuild struct {
	once sync.Once
	path string
	err  error
}

func listSessBinary(t *testing.T) string {
	t.Helper()
	listSessBuild.once.Do(func() {
		// In the tests' own MALACHI_HOME, which TestMain removes.
		dir, err := os.MkdirTemp(os.Getenv("MALACHI_HOME"), "bin-")
		if err != nil {
			listSessBuild.err = err
			return
		}
		bin := filepath.Join(dir, "malachi")
		if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
			listSessBuild.err = fmt.Errorf("build: %v\n%s", err, out)
			return
		}
		listSessBuild.path = bin
	})
	if listSessBuild.err != nil {
		t.Fatal(listSessBuild.err)
	}
	return listSessBuild.path
}

// listSessEnv is the environment for a run: no provider keys, MALACHI_HOME
// set to home.
func listSessEnv(home string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.Contains(name, "MALACHI_") || strings.Contains(name, "KEY") || strings.Contains(name, "TOKEN") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "MALACHI_HOME="+home)
}

type listSessResult struct {
	stdout, stderr string
	code           int
}

// listSessRun runs malachi with args in dir ("" for the test's own directory).
func listSessRun(t *testing.T, home, dir string, args ...string) listSessResult {
	t.Helper()
	cmd := exec.Command(listSessBinary(t), args...)
	cmd.Dir = dir
	cmd.Env = listSessEnv(home)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run malachi %v: %v", args, err)
	}
	return listSessResult{stdout: out.String(), stderr: errb.String(), code: code}
}

// listSessProject returns a fresh project directory, with symlinks resolved so
// that the working directory and -cwd name it the same way.
func listSessProject(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// listSessEntry is one line of a session file.
func listSessEntry(typ string, fields map[string]any) string {
	m := map[string]any{"id": "e", "parent_id": nil, "timestamp": 1, "type": typ}
	for k, v := range fields {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func listSessUser(text string) string {
	return listSessEntry("message", map[string]any{"message": map[string]any{"role": "user", "content": text, "timestamp": 1}})
}

func listSessToolResult() string {
	return listSessEntry("message", map[string]any{"message": map[string]any{
		"role": "toolResult", "toolCallId": "c1", "toolName": "read",
		"content": []any{map[string]any{"type": "text", "text": "ok"}}, "isError": false, "timestamp": 1,
	}})
}

// listSessWrite writes session id.jsonl into dir, last modified age ago.
func listSessWrite(t *testing.T, dir, id string, age time.Duration, lines ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mt := time.Now().Add(-age)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
	return p
}

// listSessLines returns the non-blank lines of out.
func listSessLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// listSessLineFor returns the output line whose first field is id.
func listSessLineFor(t *testing.T, out, id string) string {
	t.Helper()
	for _, l := range listSessLines(out) {
		if f := strings.Fields(l); len(f) > 0 && f[0] == id {
			return l
		}
	}
	t.Fatalf("no line for %s in output:\n%s", id, out)
	return ""
}

// -list-sessions prints the project's sessions, newest first, one per line,
// each starting with its file name without .jsonl, and exits 0.
func TestListSessionsPrintsNewestFirst(t *testing.T) {
	home, p := t.TempDir(), listSessProject(t)
	dir := coding.SessionsDir(home, p)
	oldest := "2026-12-23T10-00-00_aaaaaaaa"
	middle := "2026-12-23T12-00-00_cccccccc"
	newest := "2026-12-23T13-00-00_bbbbbbbb"
	listSessWrite(t, dir, oldest, 3*time.Hour, listSessUser("first"))
	listSessWrite(t, dir, newest, time.Hour, listSessUser("second"))
	listSessWrite(t, dir, middle, 2*time.Hour, listSessUser("third"))

	r := listSessRun(t, home, "", "-list-sessions", "-cwd", p)
	if r.code != 0 {
		t.Fatalf("exit %d, want 0; stderr %q", r.code, r.stderr)
	}
	lines := listSessLines(r.stdout)
	want := []string{newest, middle, oldest}
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want %d:\n%s", len(lines), len(want), r.stdout)
	}
	for i, id := range want {
		if f := strings.Fields(lines[i]); len(f) == 0 || f[0] != id {
			t.Errorf("line %d = %q, want it to start with %s", i+1, lines[i], id)
		}
	}
}

// With no -cwd the listing is that of the working directory, and it never
// shows another project's sessions.
func TestListSessionsDefaultsToWorkingDirectory(t *testing.T) {
	home, p, q := t.TempDir(), listSessProject(t), listSessProject(t)
	listSessWrite(t, coding.SessionsDir(home, p), "2026-12-23T10-00-00_aaaaaaaa", time.Hour, listSessUser("mine"))
	listSessWrite(t, coding.SessionsDir(home, p), "2026-12-23T11-00-00_bbbbbbbb", 2*time.Hour, listSessUser("also mine"))
	listSessWrite(t, coding.SessionsDir(home, q), "2026-12-23T09-00-00_eeeeeeee", time.Minute, listSessUser("theirs"))

	byFlag := listSessRun(t, home, "", "-list-sessions", "-cwd", p)
	byDir := listSessRun(t, home, p, "-list-sessions")
	if byDir.code != 0 || byFlag.code != 0 {
		t.Fatalf("exit codes %d and %d, want 0; stderr %q", byFlag.code, byDir.code, byDir.stderr)
	}
	if byDir.stdout != byFlag.stdout {
		t.Fatalf("working directory listing differs from -cwd:\n%q\nvs\n%q", byDir.stdout, byFlag.stdout)
	}
	if n := len(listSessLines(byDir.stdout)); n != 2 {
		t.Fatalf("%d lines, want 2:\n%s", n, byDir.stdout)
	}
	if strings.Contains(byDir.stdout, "eeeeeeee") {
		t.Fatalf("another project's session is listed:\n%s", byDir.stdout)
	}
}

// Each line shows the message count (every message entry, tool results
// included), then the title, or else the first user message collapsed to one
// line and cut to 60 runes.
func TestListSessionsCountsAndTitles(t *testing.T) {
	home, p := t.TempDir(), listSessProject(t)
	dir := coding.SessionsDir(home, p)
	const (
		titled    = "2026-12-23T10-00-00_11111111"
		single    = "2026-12-23T10-10-00_22222222"
		longASCII = "2026-12-23T10-20-00_33333333"
		longRune  = "2026-12-23T10-30-00_44444444"
		exact     = "2026-12-23T10-40-00_55555555"
	)
	ascii61 := strings.Repeat("abcdefghij", 6) + "k"
	runes61 := strings.Repeat("é", 61)
	exact60 := strings.Repeat("0123456789", 6)
	listSessWrite(t, dir, titled, time.Hour,
		listSessEntry("session_info", map[string]any{"created_at": 1, "cwd": "/x", "title": "  Fix the  flaky ACP\tbusy test\n"}),
		listSessUser("a preview that the title overrides"),
		listSessToolResult())
	listSessWrite(t, dir, single, 2*time.Hour, listSessUser("  why does\nthe VM   close  its socket\t"))
	listSessWrite(t, dir, longASCII, 3*time.Hour, listSessUser(ascii61))
	listSessWrite(t, dir, longRune, 4*time.Hour, listSessUser(runes61))
	listSessWrite(t, dir, exact, 5*time.Hour, listSessUser(exact60))

	r := listSessRun(t, home, "", "-list-sessions", "-cwd", p)
	if r.code != 0 {
		t.Fatalf("exit %d, want 0; stderr %q", r.code, r.stderr)
	}
	cases := []struct {
		id, count, title string
	}{
		{titled, "2 messages", "Fix the flaky ACP busy test"},
		{single, "1 message", "why does the VM close its socket"},
		{longASCII, "1 message", string([]rune(ascii61)[:57]) + "..."},
		{longRune, "1 message", strings.Repeat("é", 57) + "..."},
		{exact, "1 message", exact60},
	}
	for _, c := range cases {
		line := listSessLineFor(t, r.stdout, c.id)
		if c.count == "1 message" {
			if !regexp.MustCompile(`1 message\s`).MatchString(line) || strings.Contains(line, "1 messages") {
				t.Errorf("%s: line %q, want it to show %q", c.id, line, c.count)
			}
		} else if !strings.Contains(line, c.count) {
			t.Errorf("%s: line %q, want it to show %q", c.id, line, c.count)
		}
		if !strings.HasSuffix(line, "   "+c.title) {
			t.Errorf("%s: line %q, want it to end with the title %q", c.id, line, c.title)
		}
	}
}

// A session with no messages has nothing to resume, and what a prompt holds
// besides text does not reach the terminal.
func TestListSessionsEmptyAndControlCharacters(t *testing.T) {
	home, p := t.TempDir(), listSessProject(t)
	dir := coding.SessionsDir(home, p)
	coloured := "2026-12-23T10-00-00_aaaaaaaa"
	listSessWrite(t, dir, coloured, time.Hour, listSessUser("a \x1b[31mred\x1b[0m word\u009b2J\x07"))
	listSessWrite(t, dir, "2026-12-23T11-00-00_bbbbbbbb", time.Minute, listSessEntry("session_info", map[string]any{"cwd": "/x"}))

	r := listSessRun(t, home, "", "-list-sessions", "-cwd", p)
	if want := coloured + "   1 hour ago   1 message   a [31mred [0m word 2J\n"; r.code != 0 || r.stdout != want {
		t.Fatalf("exit %d, stdout %q, want %q", r.code, r.stdout, want)
	}
}

// Under 24 hours it is hours, also across midnight; "yesterday" starts there.
func TestRelativeTime(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.Local)
	at := func(day, hour, min, sec int) time.Time {
		return time.Date(2026, 12, day, hour, min, sec, 0, time.Local)
	}
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		{at(23, 14, 59, 30), "just now"},
		{at(23, 14, 20, 0), "40 minutes ago"},
		{at(23, 14, 0, 0), "1 hour ago"},
		{at(23, 12, 0, 0), "3 hours ago"},
		{at(22, 23, 0, 0), "16 hours ago"},
		{at(22, 15, 0, 1), "23 hours ago"},
		{at(22, 15, 0, 0), "yesterday"},
		{at(22, 0, 0, 0), "yesterday"},
		{at(21, 23, 0, 0), "2 days ago"},
		{at(21, 10, 0, 0), "2 days ago"},
		{at(17, 23, 0, 0), "6 days ago"},
		{at(16, 23, 0, 0), "2026-12-16"},
		{at(10, 10, 0, 0), "2026-12-10"},
		{now.Add(5 * time.Minute), "just now"},
	} {
		if got := relativeTime(c.t, now); got != c.want {
			t.Errorf("relativeTime(%v) = %q, want %q", c.t, got, c.want)
		}
	}
}

// A directory with no sessions, or one that does not exist, prints nothing
// and exits 0.
func TestListSessionsNoSessions(t *testing.T) {
	home := t.TempDir()
	empty := listSessProject(t)
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	for _, p := range []string{empty, missing} {
		r := listSessRun(t, home, "", "-list-sessions", "-cwd", p)
		if r.code != 0 || r.stdout != "" {
			t.Errorf("-cwd %s: exit %d, stdout %q; want exit 0 and no output", p, r.code, r.stdout)
		}
	}
}

// A session file that does not load is left out without an error; the
// valid ones are still listed.
func TestListSessionsSkipsCorruptFiles(t *testing.T) {
	home, p := t.TempDir(), listSessProject(t)
	dir := coding.SessionsDir(home, p)
	good := "2026-12-23T10-00-00_aaaaaaaa"
	listSessWrite(t, dir, good, time.Hour, listSessUser("fine"))
	listSessWrite(t, dir, "2026-12-23T09-00-00_bbbbbbbb", time.Minute, "not json")
	listSessWrite(t, dir, "2026-12-23T08-00-00_cccccccc", time.Minute, listSessUser("before"), "not json", listSessUser("after"))

	r := listSessRun(t, home, "", "-list-sessions", "-cwd", p)
	if r.code != 0 {
		t.Fatalf("exit %d, want 0; stderr %q", r.code, r.stderr)
	}
	lines := listSessLines(r.stdout)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], good+" ") {
		t.Fatalf("want only %s listed, got:\n%s", good, r.stdout)
	}
}

// -list-sessions takes only -cwd: any other flag or a prompt exits 2 with a
// malachi: message on stderr and nothing on stdout.
func TestListSessionsRejectsOtherFlags(t *testing.T) {
	home, p := t.TempDir(), listSessProject(t)
	listSessWrite(t, coding.SessionsDir(home, p), "2026-12-23T10-00-00_aaaaaaaa", time.Hour, listSessUser("x"))
	for _, extra := range [][]string{
		{"-mode", "acp"},
		{"-mode", "rpc"},
		{"-mode", "json"},
		{"-p"},
		{"-c"},
		{"-resume", "x"},
		{"-no-session"},
		{"-list-models"},
		{"-model", "m"},
		{"-vm-reset"},
		{"-json"},
		{"-readable", "/tmp"},
		{"-exec"},
		{"-embed"},
		{"a prompt"},
	} {
		args := append([]string{"-list-sessions", "-cwd", p}, extra...)
		r := listSessRun(t, home, "", args...)
		if r.code != 2 || r.stdout != "" || !strings.Contains(r.stderr, "malachi:") || !strings.Contains(r.stderr, "-list-sessions") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q; want exit 2, no stdout, a malachi: message", extra, r.code, r.stdout, r.stderr)
		}
	}
}

// The listing creates nothing under MALACHI_HOME, and needs no provider key.
func TestListSessionsWritesNothingAndNeedsNoKey(t *testing.T) {
	home, p := t.TempDir(), listSessProject(t)
	listSessWrite(t, coding.SessionsDir(home, p), "2026-12-23T10-00-00_aaaaaaaa", time.Hour, listSessUser("x"))
	// Nor does it load .env, so one that does not parse is no obstacle.
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte("not a setting\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var b strings.Builder
		err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "%s %d %d\n", path, info.Size(), info.ModTime().UnixNano())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	before := snapshot()
	r := listSessRun(t, home, "", "-list-sessions", "-cwd", p)
	if r.code != 0 || len(listSessLines(r.stdout)) != 1 {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit 0 with one session", r.code, r.stdout, r.stderr)
	}
	if after := snapshot(); after != before {
		t.Fatalf("MALACHI_HOME changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}
