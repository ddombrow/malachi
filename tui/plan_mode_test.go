package tui

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// planRunModel returns a model whose session is in the middle of a run that
// finishes when the test returns.
func planRunModel(t *testing.T) *model {
	t.Helper()
	release := make(chan struct{})
	s, err := coding.Open(coding.Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{},
		Provider: fake.New(func(ctx context.Context, _ agent.Request, b *ai.Builder) {
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			b.Text("done")
			b.Done(agent.StopStop)
		}),
		NoSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	// Cleanups run last first: the run ends before the session closes.
	t.Cleanup(func() { close(release) })
	if err := s.Submit(context.Background(), "go", ""); err != nil {
		t.Fatal(err)
	}
	m := newModel(s, "")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return m
}

// planRow returns the sidebar's plan mode row, stripped of styling.
func planRow(m *model) string {
	for _, l := range m.sidebarLines(m.vp.Height()) {
		if s := ansi.Strip(l); strings.Contains(s, "plan mode") {
			return s
		}
	}
	return ""
}

// /plan toggles plan mode with no argument, sets it with on or off in any
// case, and refuses any other argument with the usage line.
func TestPlanModeCommand(t *testing.T) {
	m := newTestModel(t)
	out := shown(m, func() tea.Cmd { return m.command("/plan") })
	if !m.s.PlanMode() || !strings.Contains(out, "plan mode on") {
		t.Fatalf("bare /plan: plan=%v, transcript %q", m.s.PlanMode(), out)
	}
	out = shown(m, func() tea.Cmd { return m.command("/plan") })
	if m.s.PlanMode() || !strings.Contains(out, "plan mode off") {
		t.Fatalf("bare /plan again: plan=%v, transcript %q", m.s.PlanMode(), out)
	}
	m.command("/plan ON")
	if !m.s.PlanMode() {
		t.Fatal("/plan ON did not turn plan mode on")
	}
	m.command("/plan off")
	if m.s.PlanMode() {
		t.Fatal("/plan off did not turn plan mode off")
	}
	out = shown(m, func() tea.Cmd { return m.command("/plan sideways") })
	if m.s.PlanMode() || !strings.Contains(out, "usage: /plan") {
		t.Fatalf("/plan sideways: plan=%v, transcript %q", m.s.PlanMode(), out)
	}
}

// shift+tab toggles plan mode when no picker is open. With a picker open it
// moves the picker's cursor and leaves plan mode alone.
func TestPlanModeKeyAndPickerGuard(t *testing.T) {
	m := newTestModel(t)
	shiftTab := tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	out := shown(m, func() tea.Cmd {
		m.Update(shiftTab)
		return nil
	})
	if !m.s.PlanMode() || !strings.Contains(out, "plan mode on") {
		t.Fatalf("shift+tab: plan=%v, transcript %q", m.s.PlanMode(), out)
	}
	m.Update(shiftTab)
	if m.s.PlanMode() {
		t.Fatal("a second shift+tab did not turn plan mode off")
	}

	run(m, m.command("/codemode"))
	if m.picker == nil {
		t.Fatal("/codemode opened no picker")
	}
	before := m.picker.cursor
	m.Update(shiftTab)
	if m.picker == nil || m.picker.cursor == before {
		t.Fatalf("shift+tab did not move the picker cursor from %d", before)
	}
	if m.s.PlanMode() {
		t.Fatal("shift+tab in a picker toggled plan mode")
	}
}

// The status bar shows plan mode while it is on, and the sidebar shows its
// state and a row that toggles it.
func TestPlanModeStatusAndSidebar(t *testing.T) {
	m := newTestModel(t)
	if strings.Contains(ansi.Strip(m.statusLine()), "plan mode") {
		t.Fatal("status bar shows plan mode while it is off")
	}
	if row := planRow(m); row == "" || !strings.Contains(row, "off") {
		t.Fatalf("sidebar plan mode row while off: %q\n%s", row, sidebarText(m))
	}

	m.command("/plan on")
	if !strings.Contains(ansi.Strip(m.statusLine()), "plan mode") {
		t.Fatalf("status bar does not show plan mode: %q", ansi.Strip(m.statusLine()))
	}
	if row := planRow(m); row == "" || !slices.Contains(strings.Fields(row), "on") {
		t.Fatalf("sidebar plan mode row while on: %q\n%s", row, sidebarText(m))
	}

	// A click on the row toggles plan mode, as the code mode row does.
	row := slices.IndexFunc(m.sidebarLines(m.vp.Height()), func(l string) bool { return strings.Contains(ansi.Strip(l), "plan mode") })
	if row < 0 {
		t.Fatal("no plan mode row")
	}
	m.Update(tea.MouseClickMsg{X: m.contentWidth() + 3, Y: row, Button: tea.MouseLeft})
	if m.s.PlanMode() {
		t.Fatal("clicking the plan mode row did not turn plan mode off")
	}
}

// While a run is in progress, /plan on and shift+tab leave plan mode alone
// and say why, with the session's busy error.
func TestPlanModeRefusedWhileBusy(t *testing.T) {
	m := planRunModel(t)
	out := shown(m, func() tea.Cmd { return m.command("/plan on") })
	if m.s.PlanMode() || !strings.Contains(out, "busy") {
		t.Fatalf("/plan on during a run: plan=%v, transcript %q", m.s.PlanMode(), out)
	}
	out = shown(m, func() tea.Cmd {
		m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
		return nil
	})
	if m.s.PlanMode() || !strings.Contains(out, "busy") {
		t.Fatalf("shift+tab during a run: plan=%v, transcript %q", m.s.PlanMode(), out)
	}
}
