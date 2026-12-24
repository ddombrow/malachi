package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// benchModel is a model whose transcript already holds blocks replies, the
// state a long session is in when the next token or keystroke arrives.
func benchModel(b *testing.B, blocks int) *model {
	b.Helper()
	s, err := coding.Open(coding.Options{
		Cwd: b.TempDir(), Home: b.TempDir(), Settings: &coding.Settings{},
		Provider: fake.New(fake.Text("hi")), NoSession: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(s.Close)
	m := newModel(s, "")
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	para := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 12)
	for i := range blocks {
		msg := agent.NewAssistantMessage("m")
		msg.Content = []agent.Content{&agent.TextContent{Text: fmt.Sprintf("## Step %d\n\n%s\n\n```go\nfunc f() int { return %d }\n```\n", i, para, i)}}
		m.handleEvent(&agent.MessageEndEvent{Message: msg})
	}
	m.refresh()
	return m
}

// The cost of one update must not grow with the transcript above it.
func BenchmarkStreamedToken(b *testing.B) {
	for _, blocks := range []int{10, 300} {
		b.Run(fmt.Sprintf("blocks=%d", blocks), func(b *testing.B) {
			m := benchModel(b, blocks)
			partial := agent.NewAssistantMessage("m")
			partial.Content = []agent.Content{&agent.TextContent{Text: strings.Repeat("Streaming some markdown text with words in it.\n", 60)}}
			for b.Loop() {
				m.Update(sessionEventsMsg{&agent.MessageUpdateEvent{Message: partial}})
				_ = m.View()
			}
		})
	}
}

func BenchmarkKeypress(b *testing.B) {
	m := benchModel(b, 300)
	for b.Loop() {
		m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
		_ = m.View()
	}
}

// A resize wraps every block again: the one redraw that does grow with the
// transcript.
func BenchmarkResize(b *testing.B) {
	m := benchModel(b, 300)
	width := 120
	for b.Loop() {
		width = 220 - width // 100, 120, 100, ...
		m.Update(tea.WindowSizeMsg{Width: width, Height: 40})
		_ = m.View()
	}
}

// Drawing a patch: parsing it, highlighting it, and marking the words that
// changed within a line.
func BenchmarkDiffView(b *testing.B) {
	var patch strings.Builder
	for f := range 5 {
		fmt.Fprintf(&patch, "diff --git a/f%d.go b/f%d.go\n--- a/f%d.go\n+++ b/f%d.go\n", f, f, f, f)
		for h := range 10 {
			at := h*20 + 1
			fmt.Fprintf(&patch, "@@ -%d,4 +%d,4 @@ func f%d()\n \tx := %d\n-\treturn fmt.Sprint(x, \"old\", %d)\n+\treturn fmt.Sprint(x, \"new\", %d)\n }\n \n", at, at, h, h, h, h+1)
		}
	}
	src := patch.String()
	r := newRenderer(120, true, "", "")
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	for b.Loop() {
		r.diffView(src, diffOpts{width: 120, files: true})
	}
}
