package tui

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// rings reports whether cmd rings the bell.
func rings(cmd tea.Cmd) bool { return sent(cmd) == "\a" }

// sent is what cmd writes to the terminal, or "".
func sent(cmd tea.Cmd) string {
	for _, msg := range mentionMsgs(cmd) {
		if raw, ok := msg.(tea.RawMsg); ok {
			return raw.Msg.(string)
		}
		// What tea.Sequence makes is a slice of commands of a private type.
		if v := reflect.ValueOf(msg); v.Kind() == reflect.Slice {
			for i := range v.Len() {
				if c, ok := v.Index(i).Interface().(tea.Cmd); ok {
					if s := sent(c); s != "" {
						return s
					}
				}
			}
		}
	}
	return ""
}

// terminal has the test run in the terminal TERM_PROGRAM and TERM name.
func terminal(t *testing.T, program, term string) {
	t.Setenv("TERM_PROGRAM", program)
	t.Setenv("TERM", term)
	t.Setenv("TMUX", "")
	t.Setenv("STY", "")
	t.Setenv("LC_TERMINAL", "")
}

func TestNotifiesForALongRunWhenAway(t *testing.T) {
	terminal(t, "", "xterm-256color")
	const long = notifyMinRun + time.Second
	off := false
	for name, c := range map[string]struct {
		settings coding.Settings
		focus    []tea.Msg
		took     time.Duration
		setup    func(*model)
		want     bool
	}{
		"away":             {focus: []tea.Msg{tea.BlurMsg{}}, took: long, want: true},
		"focus unknown":    {took: long},
		"back again":       {focus: []tea.Msg{tea.BlurMsg{}, tea.FocusMsg{}}, took: long},
		"short run":        {focus: []tea.Msg{tea.BlurMsg{}}, took: time.Second},
		"turned off":       {settings: coding.Settings{Notify: &off}, focus: []tea.Msg{tea.BlurMsg{}}, took: long},
		"cancelled by esc": {focus: []tea.Msg{tea.BlurMsg{}}, took: long, setup: func(m *model) { m.notify.cancelled = true }},
		"quitting":         {focus: []tea.Msg{tea.BlurMsg{}}, took: long, setup: func(m *model) { m.quitting = true }},
	} {
		m := newTestModelWith(t, &c.settings)
		m.handleEvent(&agent.AgentStartEvent{})
		m.notify.started = m.notify.started.Add(-c.took)
		for _, f := range c.focus {
			m.Update(f)
		}
		m.handleEvent(&agent.AgentStartEvent{}) // a goal's next cycle: the same run
		if c.setup != nil {
			c.setup(m)
		}
		if got := rings(m.handleEvent(coding.AgentSettledEvent{})); got != c.want {
			t.Errorf("%s: rang = %v", name, got)
		}
		// The next run is timed, and cancelled, on its own.
		m.quitting = false
		m.handleEvent(&agent.AgentStartEvent{})
		if rings(m.handleEvent(coding.AgentSettledEvent{})) || m.notify.cancelled {
			t.Errorf("%s: the next run was taken for part of this one", name)
		}
	}
}

func TestDoesNotNotifyForARunStoppedWithEsc(t *testing.T) {
	terminal(t, "", "xterm-256color")
	m := newTestModel(t)
	old := m.s
	t.Cleanup(old.Close)
	running := make(chan struct{})
	s, err := coding.Open(coding.Options{
		Cwd: t.TempDir(), Home: t.TempDir(), Settings: &coding.Settings{}, NoSession: true,
		Provider: fake.New(func(ctx context.Context, _ agent.Request, _ *ai.Builder) {
			close(running)
			<-ctx.Done()
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	settled := make(chan struct{})
	s.Subscribe(func(e any) {
		if _, ok := e.(coding.AgentSettledEvent); ok {
			close(settled)
		}
	})
	m.s = s
	m.submit("go")
	<-running
	press(m, "esc")
	<-settled
	// The run's start is only heard of now.
	m.handleEvent(&agent.AgentStartEvent{})
	m.notify.started = m.notify.started.Add(-time.Hour)
	m.Update(tea.BlurMsg{})
	if rings(m.handleEvent(coding.AgentSettledEvent{})) {
		t.Fatal("rang for a run the user stopped")
	}
}

func TestNotifiesForAQuestionWhenAway(t *testing.T) {
	terminal(t, "", "xterm-256color")
	ask := coding.QuestionEvent{Questions: []coding.Question{{Question: "Which?"}}}
	m := newTestModel(t)
	if rings(m.handleEvent(ask)) {
		t.Fatal("rang at a user who is watching")
	}
	m.Update(tea.BlurMsg{})
	if !rings(m.handleEvent(ask)) {
		t.Fatal("did not ring")
	}
}

func TestNotificationSaysHowItEnded(t *testing.T) {
	terminal(t, "rex", "xterm-256color")
	m := newTestModel(t)
	m.Update(tea.BlurMsg{})
	end := func(reasons ...agent.StopReason) string {
		m.handleEvent(&agent.AgentStartEvent{})
		for _, r := range reasons {
			m.handleEvent(&agent.MessageEndEvent{Message: &agent.AssistantMessage{StopReason: r, ErrorMessage: "secret"}})
		}
		m.notify.started = m.notify.started.Add(-time.Hour)
		return sent(m.handleEvent(coding.AgentSettledEvent{}))
	}
	name := filepath.Base(m.s.Cwd())
	for want, got := range map[string]string{
		"malachi failed":         end(agent.StopError),
		"malachi finished":       end(agent.StopError, agent.StopStop), // tried again, and it worked
		"malachi has a question": sent(m.handleEvent(coding.QuestionEvent{Questions: []coding.Question{{Question: "secret"}}})),
	} {
		if want = "\x1b]9;" + want + " · " + name + "\x1b\\"; got != want {
			t.Errorf("sent %q, want %q", got, want)
		}
	}
}

func TestNotificationCannotBeEndedByADirectoryName(t *testing.T) {
	got := notification("hi", "/src/a\x1b\\\a\u009cb\n"+strings.Repeat("x", 200))
	body, ok := strings.CutPrefix(got, "\x1b]9;")
	body, ended := strings.CutSuffix(body, "\x1b\\")
	if !ok || !ended || strings.ContainsFunc(body, unicode.IsControl) || len(body) > 100 {
		t.Fatalf("sent %q", got)
	}
	if got := notification("hi", "/src/\a"); got != "\x1b]9;hi\x1b\\" {
		t.Errorf("sent %q for a name with nothing to show", got)
	}
}

func TestWhichTerminalsShowNotifications(t *testing.T) {
	for env, want := range map[[5]string]bool{ // TERM_PROGRAM, TERM, TMUX, STY, LC_TERMINAL
		{"rex", "xterm-256color", ""}: true, {"iTerm.app", "xterm-256color", ""}: true,
		{"", "xterm-kitty", ""}: true, {"", "xterm-ghostty", ""}: true,
		{"Apple_Terminal", "xterm-256color", ""}: false, {"", "", ""}: false,
		{"rex", "xterm-rex", "/tmp/tmux"}: false, {"rex", "xterm-rex", "", "1.pts"}: false,
		{"", "xterm-256color", "", "", "iTerm2"}: true, {"tmux", "tmux-256color", "/tmp/tmux", "", "iTerm2"}: false,
	} {
		got := showsNotifications(func(k string) string {
			return map[string]string{"TERM_PROGRAM": env[0], "TERM": env[1], "TMUX": env[2], "STY": env[3], "LC_TERMINAL": env[4]}[k]
		})
		if got != want {
			t.Errorf("%q: %v", env, got)
		}
	}
}

func TestNotificationOfAGoalReviewThatFailed(t *testing.T) {
	terminal(t, "rex", "")
	m := newTestModel(t)
	m.Update(tea.BlurMsg{})
	m.handleEvent(&agent.AgentStartEvent{})
	m.notify.started = m.notify.started.Add(-time.Hour)
	m.handleEvent(&agent.MessageEndEvent{Message: &agent.AssistantMessage{StopReason: agent.StopStop}})
	m.handleEvent(coding.GoalReviewEndEvent{Verdict: "error"})
	if got := sent(m.handleEvent(coding.AgentSettledEvent{})); !strings.Contains(got, "malachi failed") {
		t.Errorf("sent %q", got)
	}
	if got := m.currentStatus(); got != statusError {
		t.Errorf("status %q", got)
	}
}

func TestNoNotificationWhenQuitting(t *testing.T) {
	terminal(t, "rex", "")
	m := newTestModel(t)
	m.Update(tea.BlurMsg{})
	m.quitting = true
	if got := sent(m.handleEvent(coding.QuestionEvent{Questions: []coding.Question{{Question: "Which?"}}})); got != "" {
		t.Errorf("sent %q", got)
	}
}

func TestOnlyACompactionOfARunStartsOne(t *testing.T) {
	for reason, want := range map[coding.CompactionReason]bool{
		coding.CompactionManual: false, coding.CompactionThreshold: true, coding.CompactionOverflow: true,
	} {
		m := newTestModel(t)
		m.handleEvent(coding.CompactionStartEvent{Reason: reason})
		if got := !m.notify.started.IsZero(); got != want {
			t.Errorf("%s: a run was started: %v", reason, got)
		}
	}
}

func TestEscDuringCompactDoesNotCancelTheNextRun(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	m := compactingModel(t, release)
	press(m, "esc")
	if m.notify.cancelled {
		t.Fatal("the next run counts as cancelled")
	}
}

func TestANewSessionKeepsWhetherTheUserIsAway(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "x") // the new session opens a provider; nothing is sent
	m := newTestModel(t)
	m.Update(tea.BlurMsg{})
	m.notify.ended, m.notify.cancelled = statusDone, true
	m.reopen("")
	t.Cleanup(m.s.Close)
	if m.notify != (notify{away: true}) {
		t.Fatalf("notify = %+v", m.notify)
	}
}
