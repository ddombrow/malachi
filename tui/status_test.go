package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
)

func TestStatusFollowsTheSession(t *testing.T) {
	m := newTestModel(t)
	// step applies change and returns the status the terminal is then told.
	step := func(change func()) string {
		change()
		_, cmd := m.Update(statusSentMsg{})
		return sent(cmd)
	}
	event := func(e any) func() { return func() { m.handleEvent(e) } }
	settle := event(coding.AgentSettledEvent{})
	reply := func(r agent.StopReason) func() {
		return event(&agent.MessageEndEvent{Message: &agent.AssistantMessage{StopReason: r}})
	}
	compact := event(coding.CompactionStartEvent{Reason: coding.CompactionManual})
	for i, c := range []struct {
		change func()
		want   string
	}{
		{func() {}, ""}, // idle went out with the first update
		{event(&agent.AgentStartEvent{}), "working"},
		{event(&agent.AgentStartEvent{}), ""}, // nothing new
		{event(coding.QuestionEvent{Questions: []coding.Question{{Question: "secret?"}}}), "blocked:kind=question"},
		{func() { m.question = nil }, "working"},
		{settle, "done"},
		{event(&agent.AgentStartEvent{}), "working"},
		{func() { reply(agent.StopError)(); settle() }, "error"},
		{event(&agent.AgentStartEvent{}), "working"},
		{func() { m.notify.cancelled = true; settle() }, "idle"},
		// /compact, whose end is its own and not the last run's.
		{compact, "working"},
		{event(coding.CompactionEndEvent{Reason: coding.CompactionManual, Result: &coding.SummarizeResult{}}), "done"},
		{compact, "working"},
		{event(coding.CompactionEndEvent{Reason: coding.CompactionManual, ErrorMessage: "no"}), "error"},
		{compact, "working"},
		{event(coding.CompactionEndEvent{Reason: coding.CompactionManual, Aborted: true}), "idle"},
	} {
		want := c.want
		if want != "" {
			want = "\x1b]7501;state=" + want + ":app=malachi\x1b\\"
		}
		if got := step(c.change); got != want {
			t.Fatalf("step %d: sent %q, want %q", i, got, want)
		}
	}
}

func TestStatusReportsGoOneAtATime(t *testing.T) {
	m := newTestModel(t) // its first update sent idle
	m.handleEvent(&agent.AgentStartEvent{})
	if _, cmd := m.Update(tea.FocusMsg{}); m.status.sent != statusIdle {
		t.Fatalf("sent %q while idle was on its way", sent(cmd))
	}
	m.handleEvent(coding.AgentSettledEvent{})
	if _, cmd := m.Update(statusSentMsg{}); sent(cmd) != statusSequence(statusDone) {
		t.Fatalf("sent %q, not how things are by now", sent(cmd))
	}
}

func TestStatusIsIdleOnceTheEndWasSeen(t *testing.T) {
	for name, c := range map[string]struct {
		before, after []tea.Msg
		want          string
	}{
		"nobody came":         {nil, nil, statusDone},
		"still away":          {[]tea.Msg{tea.BlurMsg{}}, []tea.Msg{tea.BlurMsg{}}, statusDone},
		"came back":           {[]tea.Msg{tea.BlurMsg{}}, []tea.Msg{tea.FocusMsg{}}, statusIdle},
		"watched, then left":  {nil, []tea.Msg{tea.BlurMsg{}}, statusIdle},
		"watched, then typed": {nil, []tea.Msg{tea.KeyPressMsg{Code: 'x', Text: "x"}}, statusIdle},
	} {
		m := newTestModel(t)
		for _, msg := range c.before {
			m.Update(msg)
		}
		m.handleEvent(&agent.AgentStartEvent{})
		m.handleEvent(coding.AgentSettledEvent{})
		for _, msg := range c.after {
			m.Update(msg)
		}
		if got := m.currentStatus(); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestStatusIsClearedAtTheEnd(t *testing.T) {
	m := newTestModel(t)
	m.quitting = true
	m.handleEvent(&agent.AgentStartEvent{})
	if _, cmd := m.Update(statusSentMsg{}); sent(cmd) != "" {
		t.Errorf("sent %q while quitting", sent(cmd))
	}
	var out strings.Builder
	m.clearStatus(&out)
	if out.String() != statusSequence(statusClear) {
		t.Errorf("wrote %q", out.String())
	}
}

func TestStatusIsNotReportedWhenTurnedOff(t *testing.T) {
	off := false
	m := newTestModelWith(t, &coding.Settings{Notify: &off})
	if m.status.sent != "" {
		t.Fatalf("sent %q", m.status.sent)
	}
	var out strings.Builder
	if m.clearStatus(&out); out.String() != "" {
		t.Errorf("wrote %q", out.String())
	}
}
