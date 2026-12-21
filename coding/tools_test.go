package coding

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ddombrow/malachi/agent"
)

func run(t *testing.T, tool *agent.Tool, args map[string]any) (agent.ToolResult, error) {
	t.Helper()
	return tool.Execute(context.Background(), "call", args, func(agent.ToolResult) {})
}

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadSlicesAndHints(t *testing.T) {
	for _, tool := range CodingTools(t.TempDir(), ToolOptions{}) {
		want := tool.Name == "read" || tool.Name == "grep" || tool.Name == "glob" || tool.Name == "fetch"
		if tool.Parallel != want {
			t.Fatalf("tool %s Parallel = %v, want %v", tool.Name, tool.Parallel, want)
		}
	}

	dir := t.TempDir()
	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	write(t, dir, "f.txt", strings.Join(lines, "\n"))
	read := NewReadTool(dir, ToolOptions{})

	r, err := run(t, read, map[string]any{"path": "f.txt", "offset": float64(3), "limit": float64(2)})
	if err != nil {
		t.Fatal(err)
	}
	if want := "line 3\nline 4\n\n[6 more lines in file. Use offset=5 to continue.]"; r.Text() != want {
		t.Fatalf("got %q", r.Text())
	}
	// Past the end: the end of the file and its real length, not an error.
	r, err = run(t, read, map[string]any{"path": "f.txt", "offset": float64(50), "limit": float64(3)})
	if err != nil {
		t.Fatal(err)
	}
	if want := "[Offset 50 is past the end of the file, which has 10 lines. Showing lines 8-10.]\n\nline 8\nline 9\nline 10"; r.Text() != want {
		t.Fatalf("past end: got %q", r.Text())
	}
	if _, err := run(t, read, map[string]any{"path": "missing.txt"}); err == nil {
		t.Fatal("want not found error")
	}
	if _, err := run(t, read, map[string]any{"path": "."}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("want directory error, got %v", err)
	}
}

func TestReadTruncatesLongFiles(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 2500; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	write(t, dir, "big.txt", b.String())
	r, err := run(t, NewReadTool(dir, ToolOptions{}), map[string]any{"path": "big.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(r.Text(), "[Showing lines 1-2000 of 2501. Use offset=2001 to continue.]") {
		t.Fatalf("tail: %q", r.Text()[len(r.Text())-80:])
	}
}

func TestReadImage(t *testing.T) {
	dir := t.TempDir()
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	write(t, dir, "a.png", png)
	r, err := run(t, NewReadTool(dir, ToolOptions{}), map[string]any{"path": "a.png"})
	if err != nil {
		t.Fatal(err)
	}
	if img, ok := r.Content[1].(*agent.ImageContent); !ok || img.MimeType != "image/png" {
		t.Fatalf("content: %#v", r.Content)
	}
}

// read does not convert PDFs, and says what to use instead.
func TestReadRefusesPDF(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "doc.pdf"), []byte("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := run(t, NewReadTool(dir, ToolOptions{}), map[string]any{"path": "doc.pdf"})
	if err == nil || !strings.Contains(err.Error(), "use a document conversion tool") {
		t.Fatalf("err = %v, want a pointer to a document conversion tool", err)
	}
}

func TestWriteCreatesParents(t *testing.T) {
	dir := t.TempDir()
	if _, err := run(t, NewWriteTool(dir, ToolOptions{}), map[string]any{"path": "a/b/c.txt", "content": "hi"}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a/b/c.txt"))
	if string(got) != "hi" {
		t.Fatalf("got %q", got)
	}
}

func TestEdit(t *testing.T) {
	cases := []struct {
		name, content string
		args          map[string]any
		want, errSub  string
	}{
		{
			name:    "multiple disjoint edits",
			content: "a\nb\nc\nd\n",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "a", "newText": "A"}, map[string]any{"oldText": "d", "newText": "D"}}},
			want:    "A\nb\nc\nD\n",
		},
		{
			name:    "legacy top-level args",
			content: "hello world",
			args:    map[string]any{"oldText": "world", "newText": "there"},
			want:    "hello there",
		},
		{
			name:    "json string edits",
			content: "x=1",
			args:    map[string]any{"edits": `[{"oldText":"1","newText":"2"}]`},
			want:    "x=2",
		},
		{
			name:    "preserves CRLF and BOM",
			content: "\uFEFFone\r\ntwo\r\n",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "one\ntwo", "newText": "1\n2"}}},
			want:    "\uFEFF1\r\n2\r\n",
		},
		{
			name:    "not found",
			content: "abc",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "zzz", "newText": "y"}}},
			errSub:  "Could not find the exact text",
		},
		{
			name:    "duplicate",
			content: "aa",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "a", "newText": "b"}}},
			errSub:  "Found 2 occurrences",
		},
		{
			name:    "overlap",
			content: "abcdef",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "abc", "newText": "x"}, map[string]any{"oldText": "cde", "newText": "y"}}},
			errSub:  "must not overlap",
		},
		{
			name:    "no change",
			content: "a b",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "a  b", "newText": "a b"}}},
			errSub:  "No changes made",
		},
		{
			name:    "overlap names the edits",
			content: "abcdef",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "abc", "newText": "x"}, map[string]any{"oldText": "cde", "newText": "y"}}},
			errSub:  "edits[0] and edits[1] overlap at line 1",
		},
		{
			name:    "missing oldText points at a short newText already present",
			content: "a\n}\n",
			args:    map[string]any{"edits": []any{map[string]any{"oldText": "zzz\n", "newText": "}\n"}}},
			errSub:  "newText is already in the file at line 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := write(t, dir, "f.txt", tc.content)
			tc.args["path"] = "f.txt"
			r, err := run(t, NewEditTool(dir, ToolOptions{}), tc.args)
			got, _ := os.ReadFile(p)
			if tc.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errSub) {
					t.Fatalf("want error containing %q, got %v", tc.errSub, err)
				}
				if string(got) != tc.content {
					t.Fatal("file must be unchanged on error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if r.Details.(map[string]any)["patch"] == "" {
				t.Fatal("missing patch")
			}
		})
	}
}

func TestUnifiedDiff(t *testing.T) {
	patch, first := UnifiedDiff("f", "a\nb\nc\nd\ne\nf\ng\nh\n", "a\nb\nc\nD\ne\nf\ng\nh\n")
	want := "--- f\n+++ f\n@@ -1,7 +1,7 @@\n a\n b\n c\n-d\n+D\n e\n f\n g\n"
	if patch != want || first != 4 {
		t.Fatalf("first=%d patch:\n%s", first, patch)
	}
}

func TestBash(t *testing.T) {
	dir := t.TempDir()
	bash := NewBashTool(dir, ToolOptions{})
	r, err := run(t, bash, map[string]any{"command": "echo out; echo err >&2; pwd"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text(), "out\nerr\n") || !strings.Contains(r.Text(), filepath.Base(dir)) {
		t.Fatalf("got %q", r.Text())
	}
	r, _ = run(t, bash, map[string]any{"command": "exit 3"})
	if !strings.HasSuffix(r.Text(), "Command exited with code 3") {
		t.Fatalf("got %q", r.Text())
	}
}

func TestBashTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	// The background child would keep the pipe open if only the shell died.
	r, err := run(t, NewBashTool(dir, ToolOptions{}), map[string]any{"command": "sleep 30 & sleep 30", "timeout": 0.3})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("timeout took %v", time.Since(start))
	}
	if !strings.Contains(r.Text(), "Command timed out after 0.3 seconds") {
		t.Fatalf("got %q", r.Text())
	}
}

func TestBashTruncatesAndSpills(t *testing.T) {
	r, err := run(t, NewBashTool(t.TempDir(), ToolOptions{}), map[string]any{"command": "seq 1 3000"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text(), "[Showing lines 1001-3000 of 3000. Full output: ") {
		t.Fatalf("tail: %q", r.Text()[len(r.Text())-120:])
	}
	path := r.Details.(map[string]any)["full_output_path"].(string)
	defer os.Remove(path)
	if data, _ := os.ReadFile(path); !strings.HasPrefix(string(data), "1\n2\n") {
		t.Fatal("spill file missing full output")
	}
}

func TestBashCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	r, err := NewBashTool(t.TempDir(), ToolOptions{}).Execute(ctx, "c", map[string]any{"command": "sleep 30"}, func(agent.ToolResult) {})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(r.Text(), "Command cancelled") {
		t.Fatalf("got %q", r.Text())
	}
}

// Memory stays bounded however much a command prints: the sink keeps a tail,
// and the spill file stops at MaxSpillBytes.
func TestOutputSinkIsBounded(t *testing.T) {
	o := &outputSink{}
	defer func() { o.close(); os.Remove(o.spillPath) }()
	line := []byte(strings.Repeat("x", 99) + "\n")
	chunk := bytes.Repeat(line, 1000) // 100 kB
	for i := 0; i < 1000; i++ {       // 100 MB in all
		if _, err := o.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if o.pending != nil || len(o.tail) > tailBytesKept {
		t.Fatalf("kept %d pending and %d tail bytes; want none and at most %d", len(o.pending), len(o.tail), tailBytesKept)
	}
	if o.spilled != MaxSpillBytes || o.dropped != o.total-MaxSpillBytes {
		t.Fatalf("spilled %d, dropped %d of %d", o.spilled, o.dropped, o.total)
	}
	if o.lines() != 1_000_000 {
		t.Fatalf("lines = %d", o.lines())
	}
	if st, _ := os.Stat(o.spillPath); st.Size() != MaxSpillBytes {
		t.Fatalf("spill file is %d bytes", st.Size())
	}
}

func TestBashReportsTheSpillCap(t *testing.T) {
	r, err := run(t, NewBashTool(t.TempDir(), ToolOptions{}), map[string]any{"command": "yes | head -c 80000000"})
	if err != nil {
		t.Fatal(err)
	}
	path := r.Details.(map[string]any)["full_output_path"].(string)
	defer os.Remove(path)
	if !strings.Contains(r.Text(), "First 64.0MB of 76.3MB saved to: "+path) {
		t.Fatalf("tail: %q", r.Text()[max(0, len(r.Text())-200):])
	}
	if !strings.Contains(r.Text(), "of 40000000.") {
		t.Fatalf("line total should count every line, not the kept tail: %q", r.Text()[max(0, len(r.Text())-200):])
	}
}

func TestBashDefaultTimeout(t *testing.T) {
	r, err := run(t, NewBashTool(t.TempDir(), ToolOptions{BashTimeout: 300 * time.Millisecond}), map[string]any{"command": "sleep 10"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text(), "Command timed out after 0.3 seconds (the default limit") {
		t.Fatalf("got %q", r.Text())
	}
	// An explicit timeout wins, and is reported without the note.
	r, _ = run(t, NewBashTool(t.TempDir(), ToolOptions{BashTimeout: time.Hour}), map[string]any{"command": "sleep 10", "timeout": 0.2})
	if !strings.HasSuffix(r.Text(), "Command timed out after 0.2 seconds") {
		t.Fatalf("got %q", r.Text())
	}
}

func TestBashTimeoutSetting(t *testing.T) {
	for secs, want := range map[int]time.Duration{0: DefaultBashTimeout, 30: 30 * time.Second, -1: -1} {
		if got := (&Settings{BashTimeoutSeconds: secs}).ToolOptions().bashTimeout(); got != want {
			t.Errorf("bashTimeoutSeconds %d → %v, want %v", secs, got, want)
		}
	}
}

// The window is streamed: a file far larger than memory needs to be is read
// with offset/limit without loading it, and the total still counts every line.
func TestReadStreamsLargeFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big.txt")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	for i := 1; i <= 2_000_000; i++ {
		fmt.Fprintf(w, "line %d\n", i)
	}
	w.Flush()
	f.Close()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	r, err := run(t, NewReadTool(dir, ToolOptions{}), map[string]any{"path": "big.txt", "offset": 1_000_000, "limit": 2})
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	want := "line 1000000\nline 1000001\n\n[1000000 more lines in file. Use offset=1000002 to continue.]"
	if r.Text() != want {
		t.Fatalf("got %q", r.Text())
	}
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 8<<20 {
		t.Fatalf("heap grew %d bytes reading a 2-line window", grew)
	}
}

func TestScanLinesMatchesSplitting(t *testing.T) {
	cases := []string{"", "a", "a\n", "a\r\nb", "a\rb\r", "a\r\n\r\nb\n", "\n\n", strings.Repeat("é", 70000) + "\nz"}
	for _, in := range cases {
		want := strings.Split(strings.ReplaceAll(strings.ReplaceAll(in, "\r\n", "\n"), "\r", "\n"), "\n")
		var got []string
		// A 1-byte reader splits CRLF pairs and multi-byte runes across reads.
		n, valid, err := scanLines(iotest.OneByteReader(strings.NewReader(in)), 1<<20, func(_ int, line []byte, full int) {
			if full != len(line) {
				t.Errorf("full %d, kept %d", full, len(line))
			}
			got = append(got, string(line))
		})
		if err != nil || !valid || n != len(want) || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%q: n=%d valid=%v got %q want %q", in[:min(len(in), 20)], n, valid, got, want)
		}
	}
	// A long line is clipped while streaming, but its length is reported.
	_, _, _ = scanLines(strings.NewReader(strings.Repeat("x", 100)+"\n"), 10, func(i int, line []byte, full int) {
		if i == 0 && (len(line) != 10 || full != 100) {
			t.Errorf("kept %d of %d", len(line), full)
		}
	})
	for _, bad := range []string{"ok\xff", "trailing \xe2\x82"} {
		if _, valid, _ := scanLines(iotest.OneByteReader(strings.NewReader(bad)), 1<<20, func(int, []byte, int) {}); valid {
			t.Errorf("%q reported valid", bad)
		}
	}
}

func TestReadReportsAnOversizedFirstLine(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "wide.txt", strings.Repeat("x", 3*MaxOutputBytes)+"\nshort\n")
	r, err := run(t, NewReadTool(dir, ToolOptions{}), map[string]any{"path": "wide.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Text(), "[Line 1 is 150.0KB, exceeds 50.0KB limit.") {
		t.Fatalf("got %q", r.Text())
	}
}

// Commands do not inherit malachi's API keys: neither the variables its .env
// set nor any provider's apiKeyEnv.
func TestBashDoesNotInheritAPIKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MALACHI_TEST_DOTENV_KEY", "from-shell") // shell value still must be hidden
	write(t, dir, ".env", "MALACHI_TEST_DOTENV_KEY=from-dotenv\n")
	if err := LoadDotEnv(filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Unsetenv("MALACHI_TEST_DOTENV_KEY") })
	t.Setenv("MALACHI_TEST_PROVIDER_KEY", "from-shell")
	t.Setenv("MALACHI_TEST_UNRELATED", "kept")
	t.Setenv("MALACHI_TEST_BLOCKED", "not-allowed")
	t.Setenv("MALACHI_TEST_UNLISTED", "not-allowlisted")

	s := &Settings{
		CommandEnvAllowlist: []string{"MALACHI_TEST_DOTENV_KEY", "MALACHI_TEST_UNRELATED", "MALACHI_TEST_BLOCKED"},
		Providers: map[string]ProviderConfig{
			"p": {APIKeyEnv: "MALACHI_TEST_PROVIDER_KEY"},
			"q": {APIKeyEnv: "MALACHI_TEST_BLOCKED"},
		},
	}
	r, err := run(t, NewBashTool(dir, s.ToolOptions()), map[string]any{
		"command": `echo "[$MALACHI_TEST_DOTENV_KEY][$MALACHI_TEST_PROVIDER_KEY][$MALACHI_TEST_UNRELATED][$MALACHI_TEST_BLOCKED][$MALACHI_TEST_UNLISTED]"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(r.Text()); got != "[][][kept][][]" {
		t.Fatalf("command saw %s", got)
	}
}

func TestBashAlwaysHidesInlineAPIKeyReferences(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MALACHI_TEST_INLINE_KEY", "secret")
	s := &Settings{
		CommandEnvAllowlist: []string{"MALACHI_TEST_INLINE_KEY"},
		Providers:           map[string]ProviderConfig{"p": {APIKey: "$MALACHI_TEST_INLINE_KEY"}},
	}
	r, err := run(t, NewBashTool(dir, s.ToolOptions()), map[string]any{
		"command": `printf '<%s>' "$MALACHI_TEST_INLINE_KEY"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(r.Text()); got != "<>" {
		t.Fatalf("command saw inline API key reference: %q", got)
	}
}

func TestEditMatchesLoosely(t *testing.T) {
	cases := []struct {
		name, content, old, new, want string
	}{
		{"alignment padding", "type m struct {\n\tlive    map[string]int\n\tx       int\n}\n",
			"live map[string]int", "live map[string]bool", "type m struct {\n\tlive map[string]bool\n\tx       int\n}\n"},
		{"trailing whitespace in the file", "a := 1   \nb := 2\n",
			"a := 1\nb := 2", "a := 3\nb := 4", "a := 3\nb := 4\n"},
		{"curly quotes from the model", "say(\"hi\")\n",
			"say(“hi”)", "say(\"bye\")", "say(\"bye\")\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := write(t, dir, "f.go", tc.content)
			r, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.go",
				"edits": []any{map[string]any{"oldText": tc.old, "newText": tc.new}}})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(p); string(got) != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if !strings.Contains(r.Text(), "ignoring whitespace differences") {
				t.Fatalf("result does not say the match was loose: %s", r.Text())
			}
		})
	}
}

func TestEditLooseMatchKeepsIndentationAndUniqueness(t *testing.T) {
	dir := t.TempDir()
	// Indentation differs: never matched loosely.
	write(t, dir, "a.go", "\tx := 1\n")
	_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "a.go",
		"edits": []any{map[string]any{"oldText": "    x := 1", "newText": "x := 2"}}})
	if err == nil {
		t.Fatal("matched across different indentation")
	}
	// Two loose matches: refused.
	write(t, dir, "b.go", "x  = 1\nx   = 1\n")
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "b.go",
		"edits": []any{map[string]any{"oldText": "x = 1", "newText": "x = 2"}}})
	if err == nil || !strings.Contains(err.Error(), "matches 2 places") {
		t.Fatalf("err %v", err)
	}
}

func TestEditMissShowsTheClosestText(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "f.go", "package f\n\nfunc alpha() int {\n\treturn 1\n}\n\nfunc beta() {}\n")
	_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.go",
		"edits": []any{map[string]any{"oldText": "func alpha() string {\n\treturn 1\n}", "newText": "x"}}})
	if err == nil {
		t.Fatal("expected a miss")
	}
	if msg := err.Error(); !strings.Contains(msg, "     3\tfunc alpha() int {\n     4\t\treturn 1\n     5\t}") {
		t.Fatalf("message:\n%s", msg)
	}
	// Nothing similar: no hint rather than a misleading one.
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.go",
		"edits": []any{map[string]any{"oldText": "completely unrelated text here", "newText": "x"}}})
	if err == nil || strings.Contains(err.Error(), "closest") {
		t.Fatalf("err %v", err)
	}
}

// Edits that leave the file as it is succeed with a note instead of failing
// the call, so a model resending a change it is unsure landed is not told
// something went wrong. Each case is a failure seen in a real session.
func TestEditSkipsEditsThatChangeNothing(t *testing.T) {
	const field = "\tPrivateLoopback bool\n\tLoopbackSession bool\n}\n"
	cases := []struct {
		name, content, want, note string
		edits                     []any
	}{
		{
			name:    "oldText equals newText",
			content: "if a || b {\n",
			want:    "if a || b {\n",
			note:    "same oldText and newText",
			edits:   []any{map[string]any{"oldText": "if a || b {\n", "newText": "if a || b {\n"}},
		},
		{
			name:    "already applied, alongside a real edit",
			content: "type spec struct {\n" + field + "\nconst x = 1\n",
			want:    "type spec struct {\n" + field + "\nconst x = 2\n",
			note:    "edits[0] was already applied (its newText is at line 2",
			edits: []any{
				map[string]any{"oldText": "\tPrivateLoopback bool\n}\n", "newText": field},
				map[string]any{"oldText": "x = 1", "newText": "x = 2"},
			},
		},
		{
			name:    "repeated replaceAll edit",
			content: "wait(jobStopGrace)\nwait(jobStopGrace)\n",
			want:    "wait(grace)\nwait(grace)\n",
			note:    "edits[1] repeats edits[0]",
			edits: []any{
				map[string]any{"oldText": "jobStopGrace", "newText": "grace", "replaceAll": true},
				map[string]any{"oldText": "jobStopGrace", "newText": "grace", "replaceAll": true},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := write(t, dir, "f.go", tc.content)
			r, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.go", "edits": tc.edits})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(p); string(got) != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if text := r.Text(); !strings.Contains(text, tc.note) {
				t.Fatalf("result %q lacks %q", text, tc.note)
			}
		})
	}
}

func TestEditReplaceAll(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "f.go", "foo(1)\nbar()\nfoo(2)\n")
	_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.go",
		"edits": []any{map[string]any{"oldText": "foo(", "newText": "baz(", "replaceAll": true}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != "baz(1)\nbar()\nbaz(2)\n" {
		t.Fatalf("got %q", got)
	}
	// Without replaceAll the duplicate is refused and the error says how to
	// change them all.
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.go",
		"edits": []any{map[string]any{"oldText": "baz(", "newText": "foo("}}})
	if err == nil || !strings.Contains(err.Error(), "replaceAll") {
		t.Fatalf("err %v", err)
	}
	// replaceAll spans still must not overlap other edits.
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.go", "edits": []any{
		map[string]any{"oldText": "baz(", "newText": "q(", "replaceAll": true},
		map[string]any{"oldText": "baz(2)", "newText": "z"},
	}})
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("err %v", err)
	}
}

func TestEditMatchesUniformIndentShift(t *testing.T) {
	okCases := []struct {
		name, content, old, new, want, note string
	}{
		{
			name:    "extra leading spaces",
			content: "def f():\n                a = 1\n                b = 2\n",
			old:     "                 a = 1\n                 b = 2",
			new:     "                 a = 10\n                 b = 2",
			want:    "def f():\n                a = 10\n                b = 2\n",
			note:    "removed 1 leading space",
		},
		{
			name:    "multi-level block shifted by 4 spaces",
			content: "def f():\n            if ok:\n                run()\n\n            return\n",
			old:     "                if ok:\n                    run()\n\n                return",
			new:     "                if ok:\n                    run()\n                    done()\n\n                return",
			want:    "def f():\n            if ok:\n                run()\n                done()\n\n            return\n",
			note:    "removed 4 leading spaces",
		},
		{
			name:    "fewer leading tabs",
			content: "func f() {\n\t\t\tcreds, err := open(\n\t\t\t\ta,\n\t\t\t\tb,\n\t\t\t)\n}\n",
			old:     "\tcreds, err := open(\n\t\ta,\n\t\tb,\n\t)",
			new:     "\tcreds, err := open(\n\t\ta,\n\t\tc,\n\t)",
			want:    "func f() {\n\t\t\tcreds, err := open(\n\t\t\t\ta,\n\t\t\t\tc,\n\t\t\t)\n}\n",
			note:    "added 2 leading tabs",
		},
		{
			name:    "preserves trailing newline span",
			content: "    a = 1\n    b = 2\n",
			old:     "        a = 1\n",
			new:     "        a = 2\n",
			want:    "    a = 2\n    b = 2\n",
			note:    "removed 4 leading spaces",
		},
	}
	for _, tc := range okCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := write(t, dir, "f.py", tc.content)
			r, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.py",
				"edits": []any{map[string]any{"oldText": tc.old, "newText": tc.new}}})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(p); string(got) != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if !strings.Contains(r.Text(), tc.note) {
				t.Fatalf("result %q lacks %q", r.Text(), tc.note)
			}
		})
	}

	rejectCases := []struct {
		name, content, old, new, errSub string
	}{
		{
			name:    "non-uniform shift (only first line shifted)",
			content: "    a = {\n        k: v\n    }\n",
			old:     "        a = {\n        k: v\n    }",
			new:     "        a = {\n        k: w\n    }",
			errSub:  "Could not find",
		},
		{
			name:    "newText lacks prefix being removed",
			content: "    a = 1\n    b = 2\n",
			old:     "        a = 1\n        b = 2",
			new:     "        a = 1\n  b = 3",
			errSub:  "Could not find",
		},
		{
			name:    "ambiguous uniform shift reports lines",
			content: "    x = 1\n    y = 2\n    x = 1\n",
			old:     "        x = 1",
			new:     "        x = 2",
			errSub:  "lines 1, 3",
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := write(t, dir, "f.py", tc.content)
			_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.py",
				"edits": []any{map[string]any{"oldText": tc.old, "newText": tc.new}}})
			if err == nil || !strings.Contains(err.Error(), tc.errSub) {
				t.Fatalf("want error containing %q, got %v", tc.errSub, err)
			}
			if got, _ := os.ReadFile(p); string(got) != tc.content {
				t.Fatalf("file changed on rejected edit: %q", got)
			}
		})
	}
}

func TestEditMatchesEOFTrailingNewline(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, ".shellcheckrc", "# keep\ndisable=SC2317")
	r, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": ".shellcheckrc",
		"edits": []any{map[string]any{"oldText": "# keep\ndisable=SC2317\n", "newText": "# keep\ndisable=SC2317\ndisable=SC2034\n"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := "# keep\ndisable=SC2317\ndisable=SC2034"
	if got, _ := os.ReadFile(p); string(got) != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if !strings.Contains(r.Text(), "without a trailing newline") {
		t.Fatalf("result %q lacks EOF note", r.Text())
	}
}

func TestEditAmbiguousShowsLineNumbersAndContext(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "f.py", "def a():\n    if role == 'x':\n        return 1\n\ndef b():\n    if role == 'x':\n        return 2\n")
	_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.py",
		"edits": []any{map[string]any{"oldText": "    if role == 'x':", "newText": "    if role == 'y':"}}})
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{"Found 2 occurrences", "lines 2, 6", "def a():", "def b():"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message missing %q:\n%s", want, msg)
		}
	}

	// More than 5 occurrences: snippets are capped while line numbers are listed.
	var b strings.Builder
	for range 7 {
		b.WriteString("dup()\nkeep\n")
	}
	write(t, dir, "many.py", b.String())
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "many.py",
		"edits": []any{map[string]any{"oldText": "dup()", "newText": "one()"}}})
	if err == nil {
		t.Fatal("expected error")
	}
	if got := strings.Count(err.Error(), "   ..."); got != 4 {
		t.Fatalf("want 4 snippet separators for 5 snippets, got %d:\n%s", got, err.Error())
	}
	if !strings.Contains(err.Error(), "lines 1, 3, 5, 7, 9, 11, 13") {
		t.Fatalf("missing line list:\n%s", err.Error())
	}

	// Multiple matches on the same line: snippet is shown once, not duplicated.
	write(t, dir, "same.py", "header()\nx = foo + foo\ndone()\n")
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "same.py",
		"edits": []any{map[string]any{"oldText": "foo", "newText": "bar"}}})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "   ...") {
		t.Fatalf("same-line matches should not duplicate snippets:\n%s", err.Error())
	}
}

func TestEditNearestTextMultiAnchorAndDiffCentered(t *testing.T) {
	dir := t.TempDir()
	// Repeated first line: should pick the second call site whose body matches.
	content := strings.Join([]string{
		"generate_cert(",
		"    subject=other,",
		"    key=other_key,",
		"    sans=[node_id],",
		")",
		"",
		"generate_cert(",
		"    subject=cluster_subject,",
		"    key=cluster_key,",
		"    sans=[cluster_id],",
		")",
		"",
	}, "\n")
	write(t, dir, "calls.py", content)
	_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "calls.py",
		"edits": []any{map[string]any{
			"oldText": "generate_cert(\n    subject=cluster_subject,\n    key=cluster_key,\n    sans=[wrong_id],\n)",
			"newText": "x",
		}}})
	if err == nil {
		t.Fatal("expected miss")
	}
	if !strings.Contains(err.Error(), "cluster_subject") || !strings.Contains(err.Error(), "first difference at line 10") {
		t.Fatalf("expected second call site centered on line 10:\n%s", err.Error())
	}

	// Long oldText (>12 lines) differing near the bottom: center on the diff line.
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, fmt.Sprintf("line_%02d = %d", i, i))
	}
	write(t, dir, "long.py", strings.Join(lines, "\n")+"\n")
	oldLines := append([]string(nil), lines...)
	oldLines[15] = "line_16 = WRONG"
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "long.py",
		"edits": []any{map[string]any{"oldText": strings.Join(oldLines, "\n"), "newText": "x"}}})
	if err == nil {
		t.Fatal("expected miss")
	}
	if !strings.Contains(err.Error(), "first difference at line 16") || !strings.Contains(err.Error(), "line_16 = 16") {
		t.Fatalf("expected window centered on line 16:\n%s", err.Error())
	}

	// Non-uniform whitespace-only difference calls it out explicitly.
	write(t, dir, "ws.py", "    a = 1\n        b = 2\n")
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "ws.py",
		"edits": []any{map[string]any{"oldText": "        a = 1\n        b = 2", "newText": "x"}}})
	if err == nil || !strings.Contains(err.Error(), "indentation/whitespace only") {
		t.Fatalf("expected whitespace hint:\n%v", err)
	}

	// Repeated boilerplate anchors (>nearestMaxCands) must not starve a target later in the file.
	var big strings.Builder
	for i := range 300 {
		fmt.Fprintf(&big, "if err != nil {\n\treturn fmt.Errorf(\"step %d: %%w\", err)\n}\n", i)
	}
	big.WriteString("if err != nil {\n\tlog.Println(err)\n\treturn target_sentinel_value\n}\n")
	write(t, dir, "big.go", big.String())
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "big.go",
		"edits": []any{map[string]any{
			"oldText": "if err != nil {\n\tlog.Println(err)\n\treturn target_sentinel_wrong\n}",
			"newText": "x",
		}}})
	if err == nil || !strings.Contains(err.Error(), "target_sentinel_value") {
		t.Fatalf("expected late-file target despite boilerplate anchors:\n%v", err)
	}
}

func TestEditReportsMultipleErrorsAtomically(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "f.txt", "keep\nok\n")
	_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.txt", "edits": []any{
		map[string]any{"oldText": "missing_one", "newText": "a"},
		map[string]any{"oldText": "ok", "newText": "changed"},
		map[string]any{"oldText": "missing_two", "newText": "b"},
	}})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "edits[0]") || !strings.Contains(err.Error(), "edits[2]") {
		t.Fatalf("expected both edits[0] and edits[2] reported:\n%s", err.Error())
	}
	if got, _ := os.ReadFile(p); string(got) != "keep\nok\n" {
		t.Fatalf("file modified on partial failure: %q", got)
	}
}

func TestEditParseErrorsDistinguishSplitObjects(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "f.txt", "a\n")
	_, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.txt", "edits": []any{
		map[string]any{"newText": "b"},
		map[string]any{"oldText": "a"},
	}})
	if err == nil || !strings.Contains(err.Error(), "missing required oldText") || !strings.Contains(err.Error(), "split one edit") {
		t.Fatalf("unexpected err: %v", err)
	}
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.txt", "edits": []any{
		map[string]any{"oldText": "a"},
		map[string]any{"newText": "b"},
	}})
	if err == nil || !strings.Contains(err.Error(), "missing required newText") || !strings.Contains(err.Error(), "split one edit") {
		t.Fatalf("unexpected err: %v", err)
	}
	_, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "f.txt", "edits": []any{
		map[string]any{"oldText": "a"},
	}})
	if err == nil || !strings.Contains(err.Error(), "missing required newText") || strings.Contains(err.Error(), "split one edit") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestEditNoOpFallbackSkipsWithoutError(t *testing.T) {
	dir := t.TempDir()
	// Uniform indent shift with oldText == newText should skip as a no-op.
	write(t, dir, "indent.py", "    a = 1\n    b = 2\n")
	r, err := run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "indent.py",
		"edits": []any{map[string]any{"oldText": "        a = 1\n        b = 2", "newText": "        a = 1\n        b = 2"}}})
	if err != nil {
		t.Fatalf("unexpected error for indent-shifted no-op: %v", err)
	}
	if !strings.Contains(r.Text(), "No changes needed") {
		t.Fatalf("expected no-op message, got %q", r.Text())
	}

	// EOF trailing-newline mismatch with oldText == newText should skip as a no-op.
	write(t, dir, "eof.txt", "alpha\nbeta")
	r, err = run(t, NewEditTool(dir, ToolOptions{}), map[string]any{"path": "eof.txt",
		"edits": []any{map[string]any{"oldText": "alpha\nbeta\n", "newText": "alpha\nbeta\n"}}})
	if err != nil {
		t.Fatalf("unexpected error for EOF-newline no-op: %v", err)
	}
	if !strings.Contains(r.Text(), "No changes needed") {
		t.Fatalf("expected no-op message, got %q", r.Text())
	}
}

// A command runs in a session of its own, so it has no controlling
// terminal: it cannot write over malachi's interface through /dev/tty, or
// type into it.
func TestBashHasNoControllingTerminal(t *testing.T) {
	tool := NewBashTool(t.TempDir(), ToolOptions{})
	// Run from a terminal, this is the terminal the test would write to.
	r, err := run(t, tool, map[string]any{"command": "(: > /dev/tty) 2>/dev/null && echo has-a-terminal; true", "description": "Opening the terminal"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.Text(), "has-a-terminal") {
		t.Fatalf("the command could open /dev/tty:\n%s", r.Text())
	}
	if runtime.GOOS != "linux" {
		return // ps names the session differently elsewhere
	}
	r, err = run(t, tool, map[string]any{"command": `test "$(ps -o sid= -p $$ | tr -d ' ')" = "$$" && echo leads-its-session`, "description": "Checking the session"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text(), "leads-its-session") {
		t.Fatalf("the command is not in a session of its own:\n%s", r.Text())
	}
}
