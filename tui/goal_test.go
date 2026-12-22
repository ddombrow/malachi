package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

func TestGoalCommandSidebarAndStatus(t *testing.T) {
	m := newTestModel(t)

	// Bare /goal with nothing set explains how to set one.
	out := shown(m, func() tea.Cmd { return m.command("/goal") })
	if !strings.Contains(out, "No goal is set") {
		t.Fatalf("bare /goal: %q", out)
	}
	if strings.Contains(sidebarText(m), "goal") {
		t.Fatalf("sidebar showed goal section when none is set:\n%s", sidebarText(m))
	}

	// Set a goal via session and verify sidebar + status bar + pause + clear.
	if _, err := m.s.SetGoal("make all tests pass", coding.GoalOptions{MaxCycles: 12}); err != nil {
		t.Fatal(err)
	}
	m.handleEvent(coding.GoalChangedEvent{State: m.s.Goal()})

	sb := sidebarText(m)
	if !strings.Contains(sb, "goal") || !strings.Contains(sb, "active") || !strings.Contains(sb, "cycle 0/12") {
		t.Fatalf("sidebar missing active goal:\n%s", sb)
	}
	if status := ansi.Strip(m.statusLine()); !strings.Contains(status, "goal 0/12") {
		t.Fatalf("status bar missing goal: %q", status)
	}

	out = shown(m, func() tea.Cmd { return m.command("/goal pause") })
	if !strings.Contains(out, "goal paused") || m.s.Goal().Status != coding.GoalPaused {
		t.Fatalf("/goal pause: %q state=%+v", out, m.s.Goal())
	}
	if status := ansi.Strip(m.statusLine()); !strings.Contains(status, "goal paused") {
		t.Fatalf("status bar missing paused goal: %q", status)
	}

	out = shown(m, func() tea.Cmd { return m.command("/goal") })
	if !strings.Contains(out, "make all tests pass") || !strings.Contains(out, "paused") {
		t.Fatalf("/goal status: %q", out)
	}

	out = shown(m, func() tea.Cmd { return m.command("/goal clear") })
	if !strings.Contains(out, "goal cleared") || m.s.Goal().Exists() {
		t.Fatalf("/goal clear: %q state=%+v", out, m.s.Goal())
	}
	if strings.Contains(sidebarText(m), "make all tests") {
		t.Fatalf("sidebar kept cleared goal:\n%s", sidebarText(m))
	}
}

func TestGoalReviewSpinnerAndTranscriptNotice(t *testing.T) {
	s, err := coding.Open(coding.Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{},
		Provider: fake.New(), NoSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	m := newModel(s, "")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.handleEvent(coding.GoalReviewStartEvent{Cycle: 2, MaxCycles: 10, Objective: "ship feature"})
	if !m.goalReviewing || !strings.Contains(ansi.Strip(m.live()), "reviewing goal (cycle 2/10)") {
		t.Fatalf("live area missing review spinner: %q", ansi.Strip(m.live()))
	}

	out := shown(m, func() tea.Cmd {
		return m.handleEvent(coding.GoalReviewEndEvent{
			Cycle: 2, MaxCycles: 10, Verdict: "complete", Reason: "all tests green",
		})
	})
	if m.goalReviewing {
		t.Fatal("goalReviewing still true after GoalReviewEndEvent")
	}
	if !strings.Contains(out, "goal complete: all tests green") {
		t.Fatalf("transcript missing completion notice: %q", out)
	}
}
