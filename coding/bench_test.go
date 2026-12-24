package coding

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
)

// benchSource is a Go file of n functions, five lines each.
func benchSource(n int) string {
	var b strings.Builder
	b.WriteString("package p\n\n")
	for i := range n {
		fmt.Fprintf(&b, "// step%d adds to x.\nfunc step%d(x int) int {\n\treturn x + %d\n}\n\n", i, i, i)
	}
	return b.String()
}

// benchTree is a project of 1,000 files in 50 directories, one of which
// holds the text "needle".
func benchTree(b *testing.B) string {
	b.Helper()
	root := b.TempDir()
	src := benchSource(40)
	for d := range 50 {
		dir := filepath.Join(root, fmt.Sprintf("pkg%d", d))
		if err := os.Mkdir(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := range 20 {
			body := src
			if d == 25 && f == 10 {
				body += "// needle\n"
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.go", f)), []byte(body), 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\n/dist/\nbuild/**\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	return root
}

func benchTool(b *testing.B, tool *agent.Tool, args map[string]any) {
	b.Helper()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := tool.Execute(context.Background(), "id", args, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGrep(b *testing.B) {
	root := benchTree(b)
	for _, c := range []struct {
		name string
		args map[string]any
	}{
		{"rare", map[string]any{"pattern": "needle"}},
		{"common", map[string]any{"pattern": "return", "output": "count", "limit": 1000}},
		{"ignore_case", map[string]any{"pattern": "NEEDLE", "ignore_case": true}},
		// No text every match must hold, so the regexp sees every line.
		{"no_literal", map[string]any{"pattern": `[xyz]{4}\d`}},
	} {
		b.Run(c.name, func(b *testing.B) { benchTool(b, NewGrepTool(root, ToolOptions{}), c.args) })
	}
}

func BenchmarkGlob(b *testing.B) {
	benchTool(b, NewGlobTool(benchTree(b), ToolOptions{}), map[string]any{"pattern": "**/f1*.go"})
}

func BenchmarkRead(b *testing.B) {
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(benchSource(2000)), 0o644); err != nil {
		b.Fatal(err)
	}
	benchTool(b, NewReadTool(root, ToolOptions{}), map[string]any{"path": "a.go", "offset": 5000})
}

// One edit in the middle of a 10,000-line file, there and back.
func BenchmarkEdit(b *testing.B) {
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(benchSource(2000)), 0o644); err != nil {
		b.Fatal(err)
	}
	tool := NewEditTool(root, ToolOptions{})
	from, to := "return x + 1000\n", "return x - 1000\n"
	b.ReportAllocs()
	for b.Loop() {
		args := map[string]any{"path": "a.go", "edits": []any{map[string]any{"oldText": from, "newText": to}}}
		if _, err := tool.Execute(context.Background(), "id", args, nil); err != nil {
			b.Fatal(err)
		}
		from, to = to, from
	}
}

// What an edit whose text is not in the file costs: the looser matches that
// are tried next, and the search for the nearest text to show the model.
func BenchmarkEditMiss(b *testing.B) {
	content := benchSource(2000)
	old := "func step1000(y int) int {\n\treturn y + 1000\n}\n"
	b.Run("loose", func(b *testing.B) {
		for b.Loop() {
			looseIndex(content, old)
		}
	})
	b.Run("indent", func(b *testing.B) {
		for b.Loop() {
			indentIndex(content, old)
		}
	})
	b.Run("nearest", func(b *testing.B) {
		for b.Loop() {
			nearestText(content, old)
		}
	})
}

// Preparing a request late in a session, when one turn has been added since
// the last.
func BenchmarkPrepareRequest(b *testing.B) {
	req := agent.Request{Messages: longTranscript(500)}
	c := newCodingContextPreparer(&trimLog{}, false)
	c.prepare(req)
	b.ReportAllocs()
	for b.Loop() {
		c.prepare(req)
	}
}

// Starting a session, up to where it could take a prompt.
func BenchmarkOpenSession(b *testing.B) {
	cwd, home := b.TempDir(), b.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte(strings.Repeat("Keep commits atomic.\n", 100)), 0o644); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		s, err := Open(Options{
			Cwd: cwd, Home: home, Settings: &Settings{},
			Provider: fake.New(), NoSession: true,
		})
		if err != nil {
			b.Fatal(err)
		}
		s.Close()
	}
}
