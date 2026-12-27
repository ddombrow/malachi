package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// mentionModel is a model whose project holds files, already listed.
func mentionModel(t *testing.T, files ...string) *model {
	t.Helper()
	m := newTestModel(t)
	for _, f := range files {
		path := filepath.Join(m.s.Cwd(), filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// typeAt types text that opens the list, and waits for the files.
func typeAt(t *testing.T, m *model, text string) {
	t.Helper()
	press(m, text)
	m.mention.fetching = false
	m.mention.close()
	cmd := m.syncMention()
	if cmd == nil {
		t.Fatalf("no list was asked for after %q", text)
	}
	for _, msg := range mentionMsgs(cmd) {
		m.Update(msg)
	}
}

func mentionMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	switch msg := cmd().(type) {
	case nil:
		return nil
	case tea.BatchMsg:
		var out []tea.Msg
		for _, c := range msg {
			out = append(out, mentionMsgs(c)...)
		}
		return out
	default:
		return []tea.Msg{msg}
	}
}

func TestMentionAt(t *testing.T) {
	for before, want := range map[string]string{
		"@": "", "see @tui/hi": "tui/hi", "(@a": "a", `@"my fi`: "my fi", `say "@a`: "a",
		`@"a b.go" and @c`: "c", "é @ü": "ü",
	} {
		query, length, ok := mentionAt(before)
		if !ok || query != want {
			t.Errorf("%q: %q, %v; want %q", before, query, ok, want)
		}
		r := []rune(before)
		if ok && r[len(r)-length] != '@' {
			t.Errorf("%q: length %d does not reach the @", before, length)
		}
	}
	for _, before := range []string{"", "me@example.com", "@a ", `@"a b" `, "a @b c", `@"a.go"`, `@"a @b"`} {
		if query, _, ok := mentionAt(before); ok {
			t.Errorf("%q: found %q", before, query)
		}
	}
}

func TestMentionRanking(t *testing.T) {
	c := mention{files: mentionFiles([]string{
		"docs/history/old.md", "tui/history.go", "tui/history_test.go", "coding/prehistory.go",
		"h/i/s/t.go", "h_i_s_t.md", "README.md", "a/b/xy.go", "z/xylo.go",
	})}
	for query, want := range map[string][]string{
		"HIST": {"docs/history/", "tui/history.go", "tui/history_test.go", "coding/prehistory.go", "docs/history/old.md", "h_i_s_t.md", "h/i/s/t.go"},
		"tui/": {"tui/history.go", "tui/history_test.go"},
		"y/ol": {"docs/history/old.md"},
		"xy":   {"z/xylo.go", "a/b/xy.go"},
		"zzz":  nil,
	} {
		c.query = query
		c.match()
		if !slices.Equal(c.matches, want) {
			t.Errorf("%q: %q\nwant %q", query, c.matches, want)
		}
	}
}

func TestChoosingAMentionPutsThePathIn(t *testing.T) {
	m := mentionModel(t, "tui/history.go", "tui/my notes.md", "main.go")
	typeAt(t, m, "see @hist")
	if out := ansi.Strip(m.View().Content); !strings.Contains(out, "› tui/history.go") {
		t.Fatalf("the list is not shown:\n%s", out)
	}
	press(m, "enter")
	wantInput(t, m, "see @tui/history.go ")
	press(m, "and @tu")
	press(m, "enter") // the directory, which goes on
	wantInput(t, m, "see @tui/history.go and @tui/")
	press(m, "down")
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	wantInput(t, m, `see @tui/history.go and @"tui/my notes.md" `)
	if m.mention.open {
		t.Fatal("the list is still open")
	}
}

func TestMentionDirectoryWithASpace(t *testing.T) {
	m := mentionModel(t, "my docs/a.md", "my docs/b.md")
	typeAt(t, m, "@my")
	press(m, "enter")
	wantInput(t, m, `@"my docs/`)
	press(m, "b", "enter")
	wantInput(t, m, `@"my docs/b.md" `)
}

func TestEnterClosesAQuotedMentionTypedInFull(t *testing.T) {
	m := mentionModel(t, "my docs/b.md")
	typeAt(t, m, `@"my docs/b.md`)
	press(m, "enter")
	wantInput(t, m, `@"my docs/b.md" `)
}

func TestMentionReplacesWholeEmoji(t *testing.T) {
	for _, name := range []string{"❤️.md", "🇺🇸.md", "👋🏽.md"} {
		m := mentionModel(t, name)
		press(m, "keep")
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
		if m.input.Line() == 0 {
			m.input.InsertString("\n")
		}
		typeAt(t, m, "@"+strings.TrimSuffix(name, ".md"))
		press(m, "enter")
		wantInput(t, m, "keep\n@"+name+" ")
	}
}

func TestSelectingTextClosesTheMentionList(t *testing.T) {
	m := mentionModel(t, "foo.go")
	typeAt(t, m, "hello @fo")
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft, Mod: tea.ModShift})
	if !m.input.HasSelection() || m.mention.open {
		t.Fatalf("selection %v, list open %v", m.input.HasSelection(), m.mention.open)
	}
}

func TestMentionThatDoesNotFitKeepsWhatWasTyped(t *testing.T) {
	for _, file := range []string{strings.Repeat("long", 40) + "/a.go", strings.Repeat("long", 40) + ".go"} {
		m := mentionModel(t, file)
		m.input.InsertString(strings.Repeat("x\n", inputMaxHeight-1))
		typeAt(t, m, "@lo")
		before := m.input.Value()
		press(m, "enter")
		wantInput(t, m, before)
		if m.mention.open {
			t.Fatal("the list is still open")
		}
	}
}

func TestAskingAboutADiffClosesTheMentionList(t *testing.T) {
	m := mentionModel(t, "a.go")
	typeAt(t, m, "@a")
	m.addPaste("diff a.go", "x", " ") // as [ ask ] does
	if m.mention.open {
		t.Fatal("the list is still open")
	}
}

func TestMentionStartsAfreshInANewSession(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "x") // the new session opens a provider; nothing is sent
	m := mentionModel(t, "a.go")
	old := m.s
	press(m, "@") // asked for, and not in yet
	m.reopen("")
	t.Cleanup(m.s.Close)
	if m.mention.open || m.mention.fetching {
		t.Fatal("the last session's list is still there")
	}
	m.input.Reset()
	press(m, "@")
	m.Update(mentionFilesMsg{s: old, files: mentionFiles([]string{"old.go"})})
	if !m.mention.fetching || len(m.mention.files) != 0 {
		t.Fatal("the last session's files were taken for this one's")
	}
}

func TestMentionInTheMiddleOfSeveralLines(t *testing.T) {
	m := mentionModel(t, "main.go")
	m.setPrompt(prompt{text: "first é  last\nsecond"})
	m.input.MoveToBegin()
	m.input.SetCursorColumn(8)
	typeAt(t, m, "@mai")
	press(m, "enter")
	wantInput(t, m, "first é @main.go  last\nsecond")
}

func TestMentionKeysGoBackToTheInput(t *testing.T) {
	m := mentionModel(t, "a.go", "b.go")
	m.history.add(prompt{text: "look at @a"})
	typeAt(t, m, "@")
	press(m, "up") // the list's, not history's
	wantInput(t, m, "@")
	press(m, "esc", "a")
	if m.mention.open {
		t.Fatal("esc did not keep the list closed")
	}
	press(m, "up")
	wantInput(t, m, "look at @a")
	if m.mention.open {
		t.Fatal("an earlier prompt opened the list, which takes the arrows")
	}
	press(m, "down")
	wantInput(t, m, "@a")
	press(m, "backspace", "backspace", "@zzz", "up") // nothing matches, so the list is open but empty
	wantInput(t, m, "look at @a")
	if m.mention.open {
		t.Fatal("the list is still open for the prompt that was replaced")
	}

	// Nothing matching, or a path typed in full, leaves enter to send.
	// Commands, which start no run.
	for _, text := range []string{"/ctx @nothing", "/ctx @a.go"} {
		m := mentionModel(t, "a.go")
		typeAt(t, m, text)
		press(m, "enter")
		if n := len(m.history.entries); n != 1 || m.input.Value() != "" || m.mention.open {
			t.Fatalf("%q was not sent: input %q", text, m.input.Value())
		}
	}
}

func TestMentionListRefreshes(t *testing.T) {
	m := mentionModel(t, "a.go", "b.go", "c.go")
	typeAt(t, m, "@")
	press(m, "down")
	// More files arrive: the choice stays on the file it was on.
	m.Update(mentionFilesMsg{s: m.s, files: mentionFiles([]string{"a.go", "aa.go", "b.go"})})
	if got := m.mention.matches[m.mention.cursor]; got != "b.go" {
		t.Fatalf("the choice moved to %q", got)
	}
	// Another session's files are not this one's.
	m.Update(mentionFilesMsg{files: mentionFiles([]string{"other.go"})})
	if !slices.Contains(m.mention.matches, "b.go") {
		t.Fatalf("matches = %q", m.mention.matches)
	}
	m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if m.mention.open || m.input.Value() != "" {
		t.Fatal("ctrl+c left the list open")
	}
}

func TestMentionListFitsTheScreen(t *testing.T) {
	var files []string
	for i := range 30 {
		files = append(files, fmt.Sprintf("%s/file%02d.go", strings.Repeat("deep", 20), i))
	}
	m := mentionModel(t, files...)
	typeAt(t, m, "@file")
	for _, size := range [][2]int{{100, 30}, {40, 12}, {30, 5}, {20, 3}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for range 12 {
			press(m, "down")
			lines := strings.Split(m.View().Content, "\n")
			if len(lines) > size[1] {
				t.Fatalf("%v: %d lines", size, len(lines))
			}
			rows := m.mentionRows(m.height - m.chrome - 1)
			shown := ""
			if rows > 0 {
				shown = ansi.Strip(m.mention.view(m.r.st, size[0]-1, rows))
				want := filepath.Base(m.mention.matches[m.mention.cursor])
				if size[0] >= 30 && !strings.Contains(shown, "› ") || size[0] >= 30 && !strings.Contains(shown, want) {
					t.Fatalf("%v: %q is not shown:\n%s", size, want, shown)
				}
				if size[0] < 80 && !strings.Contains(shown, "…") {
					t.Fatalf("%v: nothing says the path was cut:\n%s", size, shown)
				}
			}
			for _, l := range strings.Split(shown, "\n") {
				if lipgloss.Width(l) > size[0]-1 {
					t.Fatalf("%v: %q is too wide", size, l)
				}
			}
		}
	}
}

func BenchmarkMentionMatch(b *testing.B) {
	var paths []string
	for i := range 50_000 {
		paths = append(paths, fmt.Sprintf("packages/module%d/src/component_%d.tsx", i%200, i))
	}
	c := mention{files: mentionFiles(paths), query: "cmp12"}
	for b.Loop() {
		c.match()
	}
}
