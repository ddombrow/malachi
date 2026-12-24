package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yuin/goldmark/text"
)

const benchWidth = 100

// mdBenchDocs are replies of about size bytes, each made mostly of one kind
// of markdown so a slow kind shows by name, and one that mixes them.
func mdBenchDocs(size int) []struct{ name, src string } {
	fill := func(head string, item func(i int) string) string {
		var b strings.Builder
		b.WriteString(head)
		for i := 0; b.Len() < size; i++ {
			b.WriteString(item(i))
		}
		return b.String()
	}
	return []struct{ name, src string }{
		{"prose", fill("", func(i int) string {
			return fmt.Sprintf("Paragraph %d has **bold**, *italic*, `code()` and a [link](https://example.com/%d), and runs on long enough to wrap onto a second line or a third.\n\n", i, i)
		})},
		{"list", fill("", func(i int) string {
			return fmt.Sprintf("- item %d explains **something** about `thing%d`\n  - and a nested point under it\n", i, i)
		})},
		{"table", fill("| name | value | note |\n|:-----|------:|------|\n", func(i int) string {
			return fmt.Sprintf("| `key%d` | %d | a note long enough that its cell may have to wrap when the terminal is narrow |\n", i, i)
		})},
		{"code", fill("```go\n", func(i int) string {
			return fmt.Sprintf("// step%d adds one.\nfunc step%d(x int) (string, error) {\n\treturn fmt.Sprintf(\"%%d\", x+%d), nil\n}\n\n", i, i, i)
		}) + "```\n"},
		{"mixed", fill("", func(i int) string { return fmt.Sprintf("## Part %d\n\n%s\n\n", i, mdDoc) })},
	}
}

// Parsing alone: goldmark's share of what BenchmarkMarkdown measures.
func BenchmarkMarkdownParse(b *testing.B) {
	for _, d := range mdBenchDocs(16 << 10) {
		b.Run(d.name, func(b *testing.B) {
			src := []byte(d.src)
			b.SetBytes(int64(len(src)))
			b.ReportAllocs()
			for b.Loop() {
				mdParser.Parse(text.NewReader(src))
			}
		})
	}
}

// A finished reply, parsed and rendered whole.
func BenchmarkMarkdown(b *testing.B) {
	for _, d := range mdBenchDocs(16 << 10) {
		b.Run(d.name, func(b *testing.B) {
			r := newRenderer(benchWidth, true, "", "")
			b.SetBytes(int64(len(d.src)))
			b.ReportAllocs()
			for b.Loop() {
				r.markdown(d.src)
			}
		})
	}
}

// A reply drawn token by token from its first to its last. ns/token is the
// number to watch: where it grows with the size, the cost of a reply grows
// with the square of its length.
func BenchmarkMarkdownStream(b *testing.B) {
	const token = 4 // bytes, about what a model sends at a time
	for _, size := range []int{2 << 10, 8 << 10} {
		for _, d := range mdBenchDocs(size) {
			b.Run(fmt.Sprintf("%s/size=%dKB", d.name, size>>10), func(b *testing.B) {
				b.ReportAllocs()
				tokens := 0
				for b.Loop() {
					r := newRenderer(benchWidth, true, "", "")
					for end := token; end < len(d.src); end += token {
						r.markdownStream(d.src[:end])
						tokens++
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(tokens), "ns/token")
			})
		}
	}
}
