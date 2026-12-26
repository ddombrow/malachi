package coding

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// writeIn writes a file, creating any parent directories it needs.
func writeIn(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	return write(t, dir, name, content)
}

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"*.go", "main.go", true},
		{"*.go", "cmd/main.go", false},   // no slash: base name only
		{"**/*.go", "cmd/main.go", true}, // ** matches any depth
		{"**/*.go", "main.go", true},     // including zero segments
		{"**/*.go", "cmd/pkg/main.go", true},
		{"src/**/*.ts", "src/a/b.ts", true},
		{"src/**/*.ts", "src/a/b.js", false},
		{"src/*.go", "src/a/b.go", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"**", "anything/at/all", true},
		{"*_test.go", "pkg/tool_test.go", false},
		{"**/*_test.go", "pkg/tool_test.go", true},
	}
	for _, c := range cases {
		if got := matchGlob(c.pattern, c.name); got != c.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

func TestMatchFilterAnchorsSlashedPatterns(t *testing.T) {
	cases := []struct {
		pattern, rel string
		want         bool
	}{
		{"*.go", "pkg/main.go", true},     // no slash matches at any depth
		{"pkg/*.go", "pkg/main.go", true}, // slash anchors to the root
		{"pkg/*.go", "other/pkg/main.go", false},
		{"", "anything", true}, // no filter matches everything
	}
	for _, c := range cases {
		if got := matchFilter(c.pattern, c.rel); got != c.want {
			t.Errorf("matchFilter(%q, %q) = %v, want %v", c.pattern, c.rel, got, c.want)
		}
	}
}

func TestIgnores(t *testing.T) {
	ig := &ignores{}
	for _, line := range []string{
		"# a comment", "", "  ", "*.log", "build/", "/rooted.txt", "docs/**/draft.md", "!keep.log",
	} {
		if r, ok := parseIgnoreRule(line); ok {
			ig.rules = append(ig.rules, r)
		}
	}
	cases := []struct {
		rel    string
		isDir  bool
		ignore bool
	}{
		{"a.log", false, true},
		{"deep/b.log", false, true},
		{"keep.log", false, false}, // negated by a later rule
		{"build", true, true},
		{"build", false, false}, // dirOnly
		{"build/out.bin", false, false},
		{"rooted.txt", true, true},
		{"sub/rooted.txt", false, false}, // anchored: only at the root
		{"docs/x/draft.md", false, true},
		{"main.go", false, false},
	}
	for _, c := range cases {
		if got := ig.match(c.rel, c.isDir); got != c.ignore {
			t.Errorf("match(%q, dir=%v) = %v, want %v", c.rel, c.isDir, got, c.ignore)
		}
	}
}

func TestGrepFindsAndReportsScope(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "main.go", "package main\n\nfunc main() {\n\thello()\n}\n")
	write(t, dir, "util.go", "package main\n\nfunc hello() {}\n")
	write(t, dir, "main_test.go", "func TestHello(t *testing.T) { hello() }\n")

	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Text()
	for _, want := range []string{"main.go:4:", "util.go:3:", "main_test.go:1:"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	// The footer must state the scope, so an empty result is distinguishable
	// from a search that quietly skipped files.
	if !strings.Contains(out, "3 matches in 3 of 3 searched files") {
		t.Errorf("missing scope footer:\n%s", out)
	}
}

func TestGrepNoMatchIsExplicit(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "package a\n")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "nonexistent"})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.Contains(out, "0 matches in 0 of 1 searched file") {
		t.Errorf("negative result did not state the scope searched:\n%s", out)
	}
}

func TestGrepGlobFilterAndCase(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "Hello\n")
	write(t, dir, "a_test.go", "Hello\n")

	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "Hello", "glob": "*_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.Contains(out, "a_test.go:1:") || strings.Contains(out, "a.go:") {
		t.Errorf("glob filter not applied:\n%s", out)
	}

	r, err = run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "hello", "ignore_case": true})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.Contains(out, "2 matches") {
		t.Errorf("ignore_case not applied:\n%s", out)
	}
}

// literal searches for the text as it is: what would be a regexp
// metacharacter matches only itself, and it combines with ignore_case.
func TestGrepLiteral(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "x := a.b[0]\nx := axb[0]\nf(BAR)\n")
	grep := NewGrepTool(dir, ToolOptions{})

	_, err := run(t, grep, map[string]any{"pattern": "f(bar"})
	if err == nil || !strings.Contains(err.Error(), "set literal") {
		t.Fatalf("an invalid regexp must point to literal: %v", err)
	}
	r, err := run(t, grep, map[string]any{"pattern": "a.b[0]", "literal": true})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.Contains(out, "a.go:1:") || strings.Contains(out, "a.go:2:") {
		t.Errorf("literal matched a pattern, not the text:\n%s", out)
	}
	r, err = run(t, grep, map[string]any{"pattern": "f(bar", "literal": true, "ignore_case": true})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.Contains(out, "a.go:3:") {
		t.Errorf("literal with ignore_case:\n%s", out)
	}
}

func TestGrepLimitStopsAndSaysSo(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", strings.Repeat("needle\n", 50))
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "needle", "limit": float64(5)})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Text()
	if n := strings.Count(out, "needle"); n != 5 {
		t.Errorf("got %d matches, want 5", n)
	}
	// Reaching the limit is not the same as having found everything.
	if !strings.Contains(out, "stopped at the limit of 5") {
		t.Errorf("limit not disclosed:\n%s", out)
	}
}

func TestGrepSkipsBinaryAndReportsIt(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "text.go", "needle\n")
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte("needle\x00needle"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "needle"})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Text()
	if strings.Contains(out, "blob.bin") {
		t.Errorf("binary file was searched:\n%s", out)
	}
	if !strings.Contains(out, "1 binary file(s) skipped") {
		t.Errorf("binary skip not disclosed:\n%s", out)
	}
}

func TestGrepSingleFilePath(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "needle\n")
	write(t, dir, "b.go", "needle\n")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "needle", "path": "a.go"})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); strings.Contains(out, "b.go") {
		t.Errorf("searched outside the named file:\n%s", out)
	}
}

func TestGrepClipsVeryLongLines(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "min.js", "needle "+strings.Repeat("x", 5000)+"\n")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "needle"})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Text()
	if len(out) > MaxGrepLineWidth+200 {
		t.Errorf("line not clipped: %d bytes", len(out))
	}
	if !strings.Contains(out, "…") {
		t.Error("clip should be marked")
	}
}

func TestGrepRejectsBadPattern(t *testing.T) {
	dir := t.TempDir()
	if _, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "([a-z"}); err == nil {
		t.Fatal("expected an error for an uncompilable pattern")
	} else if !strings.Contains(err.Error(), `escape literal '('`) {
		t.Fatalf("expected parenthesis escape hint, got %v", err)
	}
}

func TestGlobFindsAndReports(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "main.go", "package main\n")
	writeIn(t, dir, "pkg/util.go", "package pkg\n")
	writeIn(t, dir, "pkg/deep/nested.go", "package deep\n")

	r, err := run(t, NewGlobTool(dir, ToolOptions{}), map[string]any{"pattern": "**/*.go"})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Text()
	for _, want := range []string{"main.go", "pkg/util.go", "pkg/deep/nested.go"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "3 files") {
		t.Errorf("missing count footer:\n%s", out)
	}
}

func TestGlobSkipsIgnoredDirectories(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".gitignore", "node_modules/\n*.log\n")
	write(t, dir, "keep.go", "package keep\n")
	write(t, dir, "debug.log", "noise\n")
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "node_modules/dep/index.js", "module.exports = 1\n")

	r, err := run(t, NewGlobTool(dir, ToolOptions{}), map[string]any{"pattern": "**/*"})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Text()
	if strings.Contains(out, "node_modules") || strings.Contains(out, "debug.log") {
		t.Errorf("ignored paths leaked:\n%s", out)
	}
	if !strings.Contains(out, "keep.go") {
		t.Errorf("kept path missing:\n%s", out)
	}
}

func TestGlobLimitStopsAndSaysSo(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 10; i++ {
		write(t, dir, fmt.Sprintf("f%d.go", i), "package x\n")
	}
	r, err := run(t, NewGlobTool(dir, ToolOptions{}), map[string]any{"pattern": "*.go", "limit": float64(3)})
	if err != nil {
		t.Fatal(err)
	}
	out := r.Text()
	if n := strings.Count(out, ".go\n"); n != 3 {
		t.Errorf("got %d paths, want 3:\n%s", n, out)
	}
	if !strings.Contains(out, "stopped at the limit of 3") {
		t.Errorf("limit not disclosed:\n%s", out)
	}
}

// What a search of a subdirectory names can go straight to read, which takes
// paths from the working directory.
func TestSearchNamesFilesFromTheWorkingDirectory(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	writeIn(t, dir, "pkg/deep/a.go", "one\nneedle\n")
	write(t, outside, "b.go", "needle\n")
	away := filepath.Join(outside, "b.go")
	grep, glob := NewGrepTool(dir, ToolOptions{}), NewGlobTool(dir, ToolOptions{})
	for _, c := range []struct {
		tool *agent.Tool
		args map[string]any
		want string
	}{
		{glob, map[string]any{"path": "pkg", "pattern": "*.go"}, "pkg/deep/a.go"},
		{glob, map[string]any{"path": "pkg", "pattern": "deep/*.go"}, "pkg/deep/a.go"}, // the pattern is still matched from path
		{glob, map[string]any{"path": outside, "pattern": "*.go"}, away},
		{grep, map[string]any{"path": "pkg", "pattern": "needle", "context": float64(1)}, "pkg/deep/a.go-1- one\npkg/deep/a.go:2: needle"},
		{grep, map[string]any{"path": "pkg/deep/a.go", "pattern": "needle"}, "pkg/deep/a.go:2: needle"},
		{grep, map[string]any{"path": "pkg", "pattern": "needle", "output": "files"}, "pkg/deep/a.go"},
		{grep, map[string]any{"path": "pkg", "pattern": "needle", "output": "count"}, "pkg/deep/a.go: 1"},
		{grep, map[string]any{"path": outside, "pattern": "needle"}, away + ":1: needle"},
	} {
		r, err := run(t, c.tool, c.args)
		if err != nil {
			t.Fatal(err)
		}
		if got, _, _ := strings.Cut(r.Text(), "\n\n"); got != c.want {
			t.Errorf("%s %v:\n%s\nwant\n%s", c.tool.Name, c.args, got, c.want)
		}
	}
}

func TestGlobRejectsFilePath(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "package a\n")
	_, err := run(t, NewGlobTool(dir, ToolOptions{}), map[string]any{"pattern": "*", "path": "a.go"})
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("want a not-a-directory error, got %v", err)
	}
}

func TestSearchToolsRejectMissingPattern(t *testing.T) {
	dir := t.TempDir()
	if _, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{}); err == nil {
		t.Error("grep should require a pattern")
	}
	if _, err := run(t, NewGlobTool(dir, ToolOptions{}), map[string]any{}); err == nil {
		t.Error("glob should require a pattern")
	}
}

func TestSummarizeSearchCalls(t *testing.T) {
	got := SummarizeToolCall("grep", map[string]any{"pattern": "func main", "glob": "*.go"})
	if !strings.Contains(got, "func main") || !strings.Contains(got, "[*.go]") {
		t.Errorf("grep summary: %q", got)
	}
	if got := SummarizeToolCall("glob", map[string]any{"pattern": "**/*.go"}); !strings.Contains(got, "**/*.go") {
		t.Errorf("glob summary: %q", got)
	}
}

// A file named explicitly is searched even when .gitignore covers it, and
// without walking its siblings.
func TestGrepNamedFileIgnoresGitignoreAndSkipsTheWalk(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".gitignore", "*.log\n")
	write(t, dir, "build.log", "ERROR: linker failed\n")
	write(t, dir, "other.txt", "ERROR: should not be searched\n")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "ERROR", "path": "build.log"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text(), "build.log:1: ERROR: linker failed") {
		t.Fatalf("named file not searched:\n%s", r.Text())
	}
	if strings.Contains(r.Text(), "other.txt") || r.Details.(map[string]any)["searched"] != 1 {
		t.Fatalf("searched beyond the named file:\n%s", r.Text())
	}
}

// Repeated "**" against a deep path used to retry every split: exponential.
// Memoized, it is pattern segments × path segments.
func TestGlobMatchingIsPolynomial(t *testing.T) {
	pattern := strings.Repeat("**/", 20) + "x"                // 21 segments, mostly **
	name := strings.TrimSuffix(strings.Repeat("a/", 60), "/") // 60 segments, no x
	start := time.Now()
	if matchGlob(pattern, name) {
		t.Fatal("pattern ending in x matched a path without x")
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("matching took %v", d)
	}
	// Semantics are unchanged.
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"**/*.go", "a/b/c.go", true},
		{"**/*.go", "c.go", true},
		{"a/**/c.go", "a/c.go", true},
		{"a/**/c.go", "a/x/y/c.go", true},
		{"*.go", "a/c.go", false},
		{"a/**", "a/b/c", true},
		{"a/**/b", "a/c", false},
	} {
		if got := matchGlob(c.pattern, c.name); got != c.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

func TestOversizedPatternsAreRejected(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "package a\n")
	long := strings.Repeat("a", maxPatternBytes+1)
	deep := strings.Repeat("*/", maxPatternSegments) + "x"
	for _, p := range []string{long, deep} {
		if _, err := run(t, NewGlobTool(dir, ToolOptions{}), map[string]any{"pattern": p}); err == nil {
			t.Errorf("glob accepted a %d-byte pattern", len(p))
		}
		if _, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "package", "glob": p}); err == nil {
			t.Errorf("grep accepted a %d-byte glob", len(p))
		}
	}
}

// A repository's .gitignore is input too: rules beyond the limit are not
// applied, and the footer says so instead of searching silently differently.
func TestIgnoreRulesAreBoundedAndReported(t *testing.T) {
	dir := t.TempDir()
	var rules strings.Builder
	for i := 0; i < maxIgnoreRules+5; i++ {
		fmt.Fprintf(&rules, "gen%d/\n", i)
	}
	rules.WriteString(strings.Repeat("y", maxPatternBytes+1) + "\n")
	write(t, dir, ".gitignore", rules.String())
	write(t, dir, "a.go", "package a\n")
	r, err := run(t, NewGlobTool(dir, ToolOptions{}), map[string]any{"pattern": "**/*.go"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text(), "6 .gitignore rule(s) beyond the first 1000") {
		t.Fatalf("footer: %q", r.Text())
	}
}

func TestGrepContextGroupsAndSeparates(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "l1\nl2\nhit3\nl4\nhit5\nl6\nl7\nl8\nl9\nhit10\nl11\n")
	write(t, dir, "b.go", "hit1\nl2\n")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "hit", "context": float64(1), "path": "a.go"})
	if err != nil {
		t.Fatal(err)
	}
	// 2-6 overlap into one group; 9-11 is separate.
	want := "a.go-2- l2\na.go:3: hit3\na.go-4- l4\na.go:5: hit5\na.go-6- l6\n--\na.go-9- l9\na.go:10: hit10\na.go-11- l11\n\n3 matches in 1 of 1 searched file"
	if got := r.Text(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	// A new file always starts a new group.
	r, err = run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "hit1", "context": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Text(), "\n--\n") {
		t.Fatalf("no separator between files:\n%s", r.Text())
	}
}

func TestGrepContextStopsAtTheLimit(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "hit1\nl2\nhit3\nl4\n")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "hit", "context": float64(2), "limit": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	// The trailing context ends before the next match, which is past the limit.
	if out := r.Text(); !strings.HasPrefix(out, "a.go:1: hit1\na.go-2- l2\n\n") || !strings.Contains(out, "stopped at the limit") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestGrepOutputModes(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "x\nx\nx\n")
	write(t, dir, "b.go", "x\n")
	write(t, dir, "c.go", "y\n")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "x", "output": "files"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Text(); got != "a.go\nb.go\n\n2 of 3 searched files match" {
		t.Fatalf("files:\n%s", got)
	}
	r, err = run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "x", "output": "count"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Text(); got != "a.go: 3\nb.go: 1\n\n4 matches in 2 of 3 searched files" {
		t.Fatalf("count:\n%s", got)
	}
	r, err = run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "x", "output": "files", "limit": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Text(); !strings.HasPrefix(got, "a.go\n\n") || !strings.Contains(got, "stopped at the limit of 1") {
		t.Fatalf("files limit:\n%s", got)
	}
	if _, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "x", "output": "paths"}); err == nil {
		t.Fatal("accepted an unknown output mode")
	}
}

// Lines are split the way a line scanner splits them, whatever their endings.
func TestGrepLineEndings(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "crlf.txt", "one\r\nneedle two\r\n\r\nneedle four")
	r, err := run(t, NewGrepTool(dir, ToolOptions{}), map[string]any{"pattern": "needle \\w+$"})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.HasPrefix(out, "crlf.txt:2: needle two\ncrlf.txt:4: needle four\n\n") {
		t.Fatalf("output:\n%q", out)
	}
}

// Files without the pattern's literal prefix are skipped unread by the
// regexp, but they are still files that were searched, and a search that hit
// its limit still stops at them.
func TestGrepCountsFilesItRulesOutEarly(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.go", "needle1\nafter\n")
	write(t, dir, "b.go", "nothing here\n")
	write(t, dir, "c.go", "needle2\n")
	tool := NewGrepTool(dir, ToolOptions{})

	r, err := run(t, tool, map[string]any{"pattern": "needle\\d"})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.Contains(out, "2 matches in 2 of 3 searched files") {
		t.Fatalf("output:\n%s", out)
	}

	r, err = run(t, tool, map[string]any{"pattern": "needle\\d", "context": float64(3), "limit": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	if out := r.Text(); !strings.HasPrefix(out, "a.go:1: needle1\na.go-2- after\n\n") || strings.Contains(out, "c.go") {
		t.Fatalf("output:\n%s", out)
	}
}
