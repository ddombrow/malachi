package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

func wantInput(t *testing.T, m *model, want string) {
	t.Helper()
	if got := m.input.Value(); got != want {
		t.Fatalf("input = %q, want %q", got, want)
	}
}

func TestUpAndDownGoThroughEarlierPrompts(t *testing.T) {
	m := newTestModel(t)
	press(m, "up", "down")
	wantInput(t, m, "")
	press(m, "/session", "enter", "/ctx", "enter", "/ctx", "enter", "unsent")
	press(m, "up")
	wantInput(t, m, "/ctx")
	press(m, "up") // the repeat is one entry
	wantInput(t, m, "/session")
	press(m, "up")
	wantInput(t, m, "/session")
	press(m, "down", "down")
	wantInput(t, m, "unsent")
	press(m, "down")
	wantInput(t, m, "unsent")
}

// Each prompt keeps its own changes, and the draft its own, until one is sent.
func TestEditsAndTheDraftAreKeptApart(t *testing.T) {
	m := newTestModel(t)
	press(m, "/session", "enter", "/ctx", "enter", "draft", "up", " more", "down")
	wantInput(t, m, "draft")
	press(m, "up")
	wantInput(t, m, "/ctx more")
	press(m, "up", "down")
	wantInput(t, m, "/ctx more")
	press(m, "down")
	wantInput(t, m, "draft")
	press(m, "up", "enter", "up", "up")
	wantInput(t, m, "/ctx") // sending the changed one left the old as it was
}

func TestClearingAnEarlierPromptStartsAgainFromTheDraft(t *testing.T) {
	m := newTestModel(t)
	ctrlC := tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	press(m, "/session", "enter", "/ctx", "enter", "draft", "up", "up")
	m.Update(ctrlC)
	wantInput(t, m, "")
	press(m, "up")
	wantInput(t, m, "/ctx")
	press(m, " more", "up", "down") // away and back, so the change is stored
	wantInput(t, m, "/ctx more")
	m.Update(ctrlC)
	press(m, "down")
	wantInput(t, m, "draft")
	press(m, "up")
	wantInput(t, m, "/ctx")
}

func TestTypingAfterClearingAnEarlierPromptIsTheDraft(t *testing.T) {
	for back := 1; back <= 2; back++ {
		m := newTestModel(t)
		press(m, "/session", "enter", "/ctx", "enter")
		for range back {
			press(m, "up")
		}
		m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		press(m, "new", "up")
		wantInput(t, m, "/ctx")
		press(m, "down")
		wantInput(t, m, "new")
		m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		press(m, "up", "down")
		wantInput(t, m, "") // a cleared draft does not come back
	}
}

func TestErasingAnEarlierPromptIsLikeClearingIt(t *testing.T) {
	m := newTestModel(t)
	press(m, "/session", "enter", "/ctx", "enter", "draft", "up")
	for range len("/ctx") {
		press(m, "backspace")
	}
	wantInput(t, m, "")
	press(m, "up")
	wantInput(t, m, "/ctx")
	press(m, "down")
	wantInput(t, m, "draft")
}

func TestPasteBesideAFoldedPromptKeepsItsOwnMarker(t *testing.T) {
	m := newTestModel(t)
	m.setPrompt(prompt{strings.Repeat("line\n", 30) + "[Pasted 2 Lines]", []pastedText{{marker: "[Pasted 2 Lines]", content: "old\nold"}}})
	m.input.MoveToBegin()
	m.Update(tea.PasteMsg{Content: "new\nnew"})
	want := m.expandPastes(m.input.Value())
	p := tidy(prompt{m.input.Value(), m.pastes})
	m.pastes = p.pastes
	if got := m.expandPastes(p.text); got != want || !strings.HasPrefix(got, "new\nnew") {
		t.Fatalf("kept as %q, sent as %q", got, want)
	}
}

func TestCommandsToQuitAreNotKept(t *testing.T) {
	m := newTestModel(t)
	for _, quit := range []string{"/quit", "/exit now", "/q"} {
		m.submit(quit)
	}
	if len(m.history.entries) != 0 {
		t.Fatalf("kept %+v", m.history.entries)
	}
	m.submit("hello")
	m.submit("/skill:none")
	if n := len(m.history.entries); n != 2 {
		t.Fatalf("%d prompts kept, want 2", n)
	}
}

// Content deleted from the input must not come back in the place of another
// paste of the same length.
func TestDeletedPasteIsForgotten(t *testing.T) {
	m := newTestModel(t)
	m.Update(tea.PasteMsg{Content: "secret\none"})
	m.input.Reset()
	m.Update(tea.PasteMsg{Content: "public\ntwo"})
	if got := m.expandPastes(m.input.Value()); got != "public\ntwo" || len(m.pastes) != 1 {
		t.Fatalf("%q would be sent, with %d pastes held", got, len(m.pastes))
	}
	m.Update(tea.PasteMsg{Content: "third\nthree"})
	wantInput(t, m, "[Pasted 2 Lines][Pasted 2 Lines #2]")
	if got := m.expandPastes(m.input.Value()); got != "public\ntwothird\nthree" {
		t.Fatalf("%q would be sent", got)
	}
}

func TestArrowsMoveWithinSeveralLinesFirst(t *testing.T) {
	m := newTestModel(t)
	long := "/bogus " + strings.Repeat("word ", 40) // wraps
	m.history.add(prompt{text: "/first"})
	m.history.add(prompt{text: "/a\n/b\n/c"})
	m.history.add(prompt{text: strings.TrimSpace(long)})
	press(m, "up", "up")
	wantInput(t, m, "/a\n/b\n/c")
	press(m, "down")
	wantInput(t, m, "/a\n/b\n/c")
	if m.input.Line() != 1 {
		t.Fatalf("down moved to line %d, want the second", m.input.Line())
	}
	press(m, "up", "up")
	wantInput(t, m, "/first")
	press(m, "down")
	wantInput(t, m, "/a\n/b\n/c") // the cursor is at its end
	press(m, "down")
	wantInput(t, m, strings.TrimSpace(long))
	press(m, "up")
	wantInput(t, m, strings.TrimSpace(long)) // from its last row, up moves within it
}

func TestEarlierPromptBringsItsPasteBack(t *testing.T) {
	m := newTestModel(t)
	m.Update(tea.PasteMsg{Content: "one\ntwo"})
	marker := m.input.Value()
	m.history.add(prompt{marker + " see", append(m.pastes, pastedText{marker: "[gone]", content: "x"})})
	m.input.Reset()
	m.pastes = nil
	press(m, "up")
	if got := m.expandPastes(m.input.Value()); got != "one\ntwo see" {
		t.Fatalf("recalled as %q", got)
	}
	if n := len(m.history.entries[0].pastes); n != 1 {
		t.Fatalf("%d pastes kept, want the one still in the text", n)
	}
}

func TestEarlierPromptTooTallForTheInputIsNotCut(t *testing.T) {
	m := newTestModel(t)
	tall := strings.TrimSpace(strings.Repeat("line\n", 30))
	m.history.add(prompt{text: "/first"})
	m.history.add(prompt{text: tall})
	press(m, "draft", "up")
	if got := m.expandPastes(m.input.Value()); got != tall {
		t.Fatalf("recalled as %q", got)
	}
	press(m, "down")
	wantInput(t, m, "draft") // the stand-in is not taken for an edit
	press(m, "up")
	m.history.add(prompt{m.input.Value(), m.pastes}) // sent again as it is
	if n := len(m.history.entries); n != 2 || m.history.entries[1].text != tall {
		t.Fatalf("%d entries, the last %q", n, m.history.entries[n-1].text)
	}
	press(m, "up")
	m.input.InsertString(" and more")
	m.history.add(prompt{m.input.Value(), m.pastes})
	if got := m.history.entries[2]; got.text != tall+" and more" || len(got.pastes) != 0 {
		t.Fatalf("the changed one was kept as %+v", got)
	}
	m.setPrompt(prompt{text: "a\tb\r\nc"})
	if strings.Contains(m.input.Value(), "Earlier") {
		t.Fatalf("a tab made %q of it", m.input.Value())
	}
}

func TestDamagedHistoryIsDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), historyFile)
	if err := os.WriteFile(path, make([]byte, maxHistoryFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	loadHistory(path, "/a").add(prompt{text: "one"})
	if h := loadHistory(path, "/a"); len(h.entries) != 1 {
		t.Fatalf("%d entries", len(h.entries))
	}
}

func TestHistoryIsKeptPerDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", historyFile)
	h := loadHistory(path, "/a")
	h.add(prompt{text: "one"})
	h.add(prompt{"two [P]", []pastedText{{marker: "[P]", content: "pasted"}}})
	h.add(prompt{text: strings.Repeat("x", maxHistoryEntry)})
	loadHistory(path, "/b").add(prompt{text: "other"})
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0); err != nil {
		t.Fatal(err)
	} else {
		fmt.Fprintln(f, "not json")
		f.Close()
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	got := loadHistory(path, "/a").entries
	if len(got) != 2 || got[0].text != "one" || got[1].text != "two [P]" || got[1].pastes[0].content != "pasted" {
		t.Fatalf("loaded %+v", got)
	}
}

func TestHistoryIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), historyFile)
	h := loadHistory(path, "/a")
	big := strings.Repeat("x", maxHistoryEntry/2)
	for i := range 2*maxHistoryFile/maxHistoryEntry + 20 {
		h.add(prompt{text: fmt.Sprint(i, big)})
	}
	last := h.entries[len(h.entries)-1].text
	h = loadHistory(path, "/a")
	info, err := os.Stat(path)
	if err != nil || info.Size() > maxHistoryFile/2 || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v, %v", info, err)
	}
	if n := len(h.entries); n == 0 || h.entries[n-1].text != last {
		t.Fatalf("%d entries left, without the newest", n)
	}
	if left, _ := filepath.Glob(path + "-*"); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	for i := range maxHistory + 10 {
		h.push(prompt{text: fmt.Sprint(i)})
	}
	if len(h.entries) != maxHistory || h.at != maxHistory {
		t.Fatalf("%d entries, at %d", len(h.entries), h.at)
	}
}

func TestHistoryOutlivesTheSessionUnlessItIsNotSaved(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	open := func(noSession bool) *model {
		s, err := coding.Open(coding.Options{Cwd: cwd, Home: home, Settings: &coding.Settings{}, Provider: fake.New(), NoSession: noSession})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		m := newModel(s, "")
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		return m
	}
	press(open(true), "/ctx", "enter")
	press(open(false), "/session", "enter")
	m := open(false)
	press(m, "up", "up")
	wantInput(t, m, "/session")
}
