package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

const mdDoc = "# Title\n\nSome **bold** and *italic* text with `code`, a [link](http://x.y) and https://auto.link, long enough to wrap.\n\n" +
	"- one\n- **two**\n  - nested `x`\n- [x] done\n\n3. three\n4. four\n\n> a quote long enough to wrap across lines in the view\n\n" +
	"```go\nfunc main() {\n\tfmt.Println(\"hi\")\n\n\t// done\n}\n```\n\n```diff\n-old\n+new\n```\n\n```\nbare fence\n```\n\n" +
	"| name | value | note |\n|:-----|------:|------|\n| a | 1 | short |\n| bbbb | 22 | a longer note that needs wrapping in its cell |\n\n---\n\nend ~~gone~~."

// A reply drawn token by token must end up exactly as the finished message
// is drawn, or it jumps when it lands.
func TestMarkdownStreamMatchesWhole(t *testing.T) {
	r := newRenderer(50, true, "", "")
	want := r.markdown(mdDoc)
	for i := 1; i < len(mdDoc); i++ {
		r.markdownStream(mdDoc[:i])
	}
	if got := r.markdownStream(mdDoc); got != want {
		t.Fatalf("streamed:\n%s\n\nwhole:\n%s", got, want)
	}
	if !strings.HasPrefix(mdDoc, r.stream.src) || len(r.stream.src) < len(mdDoc)/2 {
		t.Fatalf("finished blocks were not cached: %q", r.stream.src)
	}
}

// A code block streamed line by line is lexed a line at a time, which must
// color it as lexing it whole does.
func TestMarkdownStreamCode(t *testing.T) {
	src := "```go\n// c\nfunc f(x int) string {\n\treturn fmt.Sprint(x)\n}\n```"
	r := newRenderer(60, true, "", "")
	want := r.markdown(src)
	for i := 1; i < len(src); i++ {
		r.markdownStream(src[:i])
	}
	if got := r.markdownStream(src); got != want {
		t.Fatalf("streamed:\n%q\nwhole:\n%q", got, want)
	}
}

// A new reply must not reuse the last one's blocks.
func TestMarkdownStreamResets(t *testing.T) {
	r := newRenderer(50, true, "", "")
	r.markdownStream("first\n\nsecond\n\nthird")
	if got := ansi.Strip(r.markdownStream("other")); got != "other" {
		t.Fatalf("got %q", got)
	}
}

func TestMarkdownFitsWidth(t *testing.T) {
	r := newRenderer(50, true, "", "")
	out := r.markdown(mdDoc)
	panel := strings.TrimSuffix(r.md.codeBg.render("x"), "x\x1b[m") // its opening escape
	for _, l := range strings.Split(out, "\n") {
		if w := ansi.StringWidth(l); w > r.mdWidth() {
			t.Errorf("line %d wide (max %d): %q", w, r.mdWidth(), ansi.Strip(l))
		}
		// A code block's panel is padded out with tinted spaces.
		if strings.HasSuffix(ansi.Strip(l), " ") && !strings.HasPrefix(l, panel) {
			t.Errorf("trailing blank: %q", ansi.Strip(l))
		}
	}
	plain := ansi.Strip(out)
	if !strings.Contains(plain, "│ a    │     1 │ short                      │\n├──────┼───────┼") {
		t.Errorf("no rule between body rows:\n%s", plain)
	}
	for _, want := range []string{"Title", "• one", "  ◦ nested x", "[x] done", "3. three", "│ a quote", "      fmt.Println", "│ name │ value │ note", "(http://x.y)"} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q in:\n%s", want, plain)
		}
	}
}

func TestCodeBlockHighlights(t *testing.T) {
	r := newRenderer(60, true, "", "")
	plain := r.markdown("```nosuchlang\nreturn 1\n```")
	goCode := r.markdown("```go\nreturn 1\n```")
	if ansi.Strip(goCode) != ansi.Strip(plain) {
		t.Fatalf("text differs: %q vs %q", ansi.Strip(goCode), ansi.Strip(plain))
	}
	if !strings.Contains(goCode, r.md.syn.keyword.on(r.md.codeBg).render("return")) {
		t.Fatalf("keyword not colored: %q", goCode)
	}
	if strings.Contains(plain, r.md.syn.keyword.on(r.md.codeBg).render("return")) {
		t.Fatalf("unknown language colored: %q", plain)
	}
}

func TestMarkdownStreamEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "ordered_list_width_growth",
			src:  "1. a\n2. b\n3. c\n4. d\n5. e\n6. f\n7. g\n8. h\n9. i\n10. ten wraps nicely here\n11. eleven\n",
		},
		{
			name: "tight_list_turns_loose",
			src:  "- one\n- two\n- three\n\n- four\n",
		},
		{
			name: "table_grows_and_ends",
			src:  "| k | v |\n|:--|--:|\n| a | 1 |\n| longerkey | 22222 |\n| muchlongerkeyhere | 333333 |\n\nAfter table.\n",
		},
		{
			name: "go_multiline_comment_and_raw_string",
			src:  "```go\n/* multi\nline\ncomment */\nvar s = `raw\nstring\nreturn`\nfunc main() { return }\n```\n",
		},
		{
			name: "linkify_with_delimiters",
			src:  "See https://example.com/foo_bar_baz and www.example.com/a_b and user@example.com plus [md](https://x.y).\n",
		},
		{
			name: "link_ref_definition",
			src:  "Read [the docs][d] now.\n\n[d]: https://example.com/docs\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRenderer(50, true, "", "")
			want := r.markdown(tc.src)
			for i := 1; i < len(tc.src); i++ {
				r.markdownStream(tc.src[:i])
			}
			if got := r.markdownStream(tc.src); got != want {
				t.Fatalf("streamed:\n%q\n\nwhole:\n%q", got, want)
			}
		})
	}
}

// TestFastMDParserMatchesGoldmark verifies that our fast parser produces the
// exact same rendered output as stock goldmark with Table, Strikethrough,
// TaskList and Linkify across varied markdown inputs.
func TestFastMDParserMatchesGoldmark(t *testing.T) {
	stock := goldmark.New(goldmark.WithExtensions(
		extension.Table, extension.Strikethrough, extension.TaskList, extension.Linkify,
	)).Parser()
	docs := []string{
		mdDoc,
		"See https://example.com/foo_bar_baz and www.example.com/a_b and user@example.com plus [md](https://x.y) and <https://angle.example>.\n",
		"Read [the docs][d] now.\n\n[d]: https://example.com/docs\n",
		"```go\npackage main\n\nfunc main() {\n\tprintln(1)\n}\n```\n",
		"```\nplain code\n```\n",
		"    indented code\n    line two\n",
		"| a | b |\n|---|---|\n| `x|y` | z |\n",
		"Line 1\nLine 2\n| a | b |\n|---|---|\n| 1 | 2 |\n",
		"Line 1\nLine 2\nLine 3\nfoo | bar\n--- | ---\n1 | 2\n",
		"col\n:---\nval\n",
		"- item\n\n\t\tfirst\n\t\tsecond\n",
		"-\t\tfirst\n\t\tsecond\n",
		"See word(https://example.com) and word(www.example.com) and word(user@example.com) and x](https://example.com).\n",
		"- [ ] todo\n- [x] done\n  - nested ~~strike~~ *em* **strong**\n",
	}
	for i, src := range docs {
		r := newRenderer(60, true, "", "")
		got := r.markdown(src)

		b := []byte(src)
		doc := stock.Parse(text.NewReader(b), parser.WithContext(parser.NewContext()))
		w := mdWriter{src: b, srcStr: src, st: &r.md}
		want := w.children(doc, r.mdWidth(), "\n\n")
		if got != want {
			t.Errorf("doc %d mismatch:\ngot:\n%q\nwant:\n%q", i, got, want)
		}
	}
}

// TestMarkdownStreamCodePrefixes checks intermediate streaming snapshots (not
// just the finished reply) so blank lines never vanish and stateful lexers
// (CSS, HTML, YAML, Ruby, Lua, SQL, Bash, Python, Go) color every completed
// line identically to a full render.
func TestMarkdownStreamCodePrefixes(t *testing.T) {
	cases := []struct {
		name            string
		src             string
		lookaheadClosed bool // chroma requires closing delimiter on tail before coloring earlier lines
	}{
		{
			name: "go_blank_lines",
			src:  "```go\nfunc a() {\n\treturn\n}\n\n\nfunc b() {\n\treturn\n}\n```\n",
		},
		{
			name: "python_blank_lines",
			src:  "```python\ndef a():\n    return 1\n\ndef b():\n    return 2\n```\n",
		},
		{
			name: "css_stateful",
			src:  "```css\nbody {\n  color: red;\n\n  margin: 0;\n}\n```\n",
		},
		{
			name:            "html_stateful",
			src:             "```html\n<style>\nbody { color: red; }\n</style>\n<div\n  class=\"a\">\n  hi\n</div>\n```\n",
			lookaheadClosed: true,
		},
		{
			name: "yaml_stateful",
			src:  "```yaml\nkey:\n  nested: |\n    line one\n\n    line two\n  num: 42\n```\n",
		},
		{
			name: "ruby_multiline",
			src:  "```ruby\nx = \"hello\nworld\"\n\ndef foo(a)\n  a + 1\nend\n```\n",
		},
		{
			name:            "lua_multiline",
			src:             "```lua\nlocal s = [[\nhello\n\nworld\n]]\nreturn s\n```\n",
			lookaheadClosed: true,
		},
		{
			name: "sql_multiline",
			src:  "```sql\nSELECT 'hello\nworld'\n\nFROM users\nWHERE id = 1;\n```\n",
		},
		{
			name: "bash_multiline",
			src:  "```bash\nmsg=\"hello\nworld\"\n\necho \"$msg\"\n```\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRenderer(60, true, "", "")
			for i := 1; i <= len(tc.src); i++ {
				prefix := tc.src[:i]
				got := r.markdownStream(prefix)
				want := newRenderer(60, true, "", "").markdown(prefix)
				// Text and blank lines must match on every single byte.
				if ansi.Strip(got) != ansi.Strip(want) {
					t.Fatalf("prefix %d (%q) plain text mismatch:\ngot:\n%s\nwant:\n%s",
						i, prefix, ansi.Strip(got), ansi.Strip(want))
				}
				if tc.lookaheadClosed && !strings.HasSuffix(prefix, "```\n") &&
					(strings.HasSuffix(prefix, "</style>") || strings.HasSuffix(prefix, "</style>\n") ||
						strings.HasSuffix(prefix, "]]") || strings.HasSuffix(prefix, "]]\n")) {
					continue
				}
				// Every completed line (all lines before the currently-typing
				// tail line) must match byte-for-byte including ANSI colors.
				gotLines := strings.Split(got, "\n")
				wantLines := strings.Split(want, "\n")
				limit := len(gotLines)
				if !strings.HasSuffix(prefix, "```\n") && limit >= 2 {
					limit -= 2
				}
				for li := 0; li < limit; li++ {
					if gotLines[li] != wantLines[li] {
						t.Fatalf("prefix %d (%q) line %d mismatch:\ngot:  %q\nwant: %q",
							i, prefix, li, gotLines[li], wantLines[li])
					}
				}
			}
		})
	}
}

func TestMarkdownListTabCodeKeepsFirstLineIndent(t *testing.T) {
	// In goldmark, `- item\n\n\t\tfirst\n\t\tsecond\n` sets seg.Padding on the
	// first line of the indented code block. Both lines must keep identical
	// indentation.
	src := "- item\n\n\t\tfirst\n\t\tsecond\n"
	plain := ansi.Strip(newRenderer(60, true, "", "").markdown(src))
	var firstLine, secondLine string
	for _, l := range strings.Split(plain, "\n") {
		if strings.Contains(l, "first") {
			firstLine = l
		}
		if strings.Contains(l, "second") {
			secondLine = l
		}
	}
	if firstLine == "" || secondLine == "" {
		t.Fatalf("missing code lines in:\n%s", plain)
	}
	if strings.Index(firstLine, "first") != strings.Index(secondLine, "second") {
		t.Fatalf("indentation differs:\nfirst:  %q\nsecond: %q", firstLine, secondLine)
	}
}

func TestMarkdownTableAfterMultiLineParagraph(t *testing.T) {
	src := "First line.\nSecond line.\n| A | B |\n|---|---|\n| 1 | 2 |\n"
	plain := ansi.Strip(newRenderer(60, true, "", "").markdown(src))
	if !strings.Contains(plain, "┌") || !strings.Contains(plain, "│ A │ B │") {
		t.Fatalf("expected rendered table, got:\n%s", plain)
	}
}

func TestMarkdownLinkAfterWordParen(t *testing.T) {
	r := newRenderer(60, true, "", "")
	out := r.markdown("see word(https://example.com) and call(www.example.com)")
	wantURL := r.md.link.render("https://example.com")
	wantWWW := r.md.link.render("www.example.com")
	if !strings.Contains(out, wantURL) {
		t.Fatalf("URL after word( not styled as link:\n%q", out)
	}
	if !strings.Contains(out, wantWWW) {
		t.Fatalf("www URL after word( not styled as link:\n%q", out)
	}
}

func TestMarkdownStreamIndentedFence(t *testing.T) {
	for _, indent := range []string{" ", "  ", "   "} {
		src := indent + "```go\n" + indent + "func f() {\n" + indent + "\treturn\n" + indent + "}\n" + indent + "```\n"
		r := newRenderer(60, true, "", "")
		for i := len(indent) + 1; i <= len(src); i++ {
			prefix := src[:i]
			got := r.markdownStream(prefix)
			want := newRenderer(60, true, "", "").markdown(prefix)
			if got != want {
				t.Fatalf("indent=%d prefix=%d (%q) mismatch:\ngot:\n%s\nwant:\n%s",
					len(indent), i, prefix, ansi.Strip(got), ansi.Strip(want))
			}
		}
	}
}

// Text already on screen is only settled once the block after it is known, and
// a code fence opening a list item or quote belongs to that item or quote.
// What is known depends on where the reply was split, so split it every way.
func TestMarkdownStreamSettlesWholeBlocks(t *testing.T) {
	for _, src := range []string{
		"text\n- ```sh\n  echo hi\n  ```\n",
		"text\n\n> ```go\n> x := 1\n> ```\n> after\n",
		"- a\n- ```go\n  x := 1\n\n  y\n  ```\n- c\n",
		"1. one\n\n   ```sh\n   ls\n   ```\n1. two\n",
		"1. one\n\n2. two\n\n3. three\n\n4. four\n\nafter\n",
		"- item\n***bold*** x\n",
		"text\n```inline``` x\n",
		"intro:\n| | |\n|---|---|\n| 1 | 2 |\n\nafter\n",
	} {
		whole := newRenderer(48, true, "", "")
	splits:
		for step := 1; step <= 8; step++ {
			for first := 1; first <= step; first++ {
				r := newRenderer(48, true, "", "")
				for i := first; i < len(src)+step; i += step {
					prefix := src[:min(i, len(src))]
					got := strings.TrimSpace(ansi.Strip(r.markdownStream(prefix)))
					want := strings.TrimSpace(ansi.Strip(whole.markdown(prefix)))
					if got != want {
						t.Errorf("%q in steps of %d streamed:\n%s\n\nwhole:\n%s", prefix, step, got, want)
						break splits
					}
				}
			}
		}
	}
}
