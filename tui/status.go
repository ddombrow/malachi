package tui

import (
	"fmt"
	"io"

	tea "charm.land/bubbletea/v2"
)

// The Program Status Protocol (OSC 7501) tells the terminal what a program is
// doing, for it to show as it likes: Rex marks the tab.
// https://www.superlogical.com/rex/docs/build/program-status
//
// A report is sent whether or not the terminal knows the protocol, as the
// specification allows, and says nothing of the conversation.
const (
	statusIdle    = "idle"
	statusWorking = "working"
	statusBlocked = "blocked:kind=question"
	statusDone    = "done"  // and the user may not have seen it
	statusError   = "error" // it failed and stopped
	statusClear   = "clear" // not a status: forgets the last one
)

// statusReport is what the terminal was told last.
type statusReport struct {
	sent string
	// sending is set until the last report is on its way, so that two never
	// arrive in the wrong order: commands run side by side.
	sending bool
}

type statusSentMsg struct{}

func statusSequence(status string) string {
	return "\x1b]7501;state=" + status + ":app=malachi\x1b\\"
}

// clearStatus has the terminal forget the status, which would otherwise
// outlive the program.
func (m *model) clearStatus(w io.Writer) {
	if m.status.sent != "" {
		fmt.Fprint(w, statusSequence(statusClear))
	}
}

// currentStatus is what the session is doing, as the protocol puts it.
func (m *model) currentStatus() string {
	switch {
	case m.question != nil:
		return statusBlocked
	case !m.notify.started.IsZero() || m.phase != "":
		return statusWorking
	case m.notify.ended != "":
		return m.notify.ended
	}
	return statusIdle
}

// reportStatus tells the terminal the status if it has changed.
func (m *model) reportStatus() tea.Cmd {
	status := m.currentStatus()
	if m.quitting || m.status.sending || status == m.status.sent || !m.s.Settings().NotifyEnabled() {
		return nil
	}
	m.status = statusReport{sent: status, sending: true}
	return tea.Sequence(tea.Raw(statusSequence(status)), func() tea.Msg { return statusSentMsg{} })
}
