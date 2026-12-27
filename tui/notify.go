package tui

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
)

// notifyMinRun is how long a run takes before its end is worth telling: a
// shorter one is over before anyone has turned to something else.
const notifyMinRun = 10 * time.Second

// notify decides when to call the user back: when the session needs them, or
// is done, and they are looking elsewhere.
type notify struct {
	// away is set while the terminal says it is not focused. One that does
	// not report focus is never away, rather than disturbing a user who is
	// watching.
	away bool
	// started is when the run going on began, cancelled that the user
	// stopped it, and failed that its last reply ended in an error.
	started           time.Time
	cancelled, failed bool
	// ended is the status the last run or /compact left, "" once the user
	// has seen it.
	ended string
}

// runStarted notes the first sign of a run; the turns and compactions that
// follow, until it settles, are the same one.
func (n *notify) runStarted() {
	if n.started.IsZero() {
		n.started = time.Now() // cancelled may be set already
	}
}

// seen notes that the user is here, so how the last work ended is not news.
func (n *notify) seen() { n.ended = "" }

// runEnded reports whether the end of the run is worth telling.
func (n *notify) runEnded() bool {
	if !n.started.IsZero() {
		switch {
		case n.cancelled:
			n.ended = statusIdle
		case n.failed:
			n.ended = statusError
		default:
			n.ended = statusDone
		}
	}
	worth := !n.cancelled && !n.started.IsZero() && time.Since(n.started) >= notifyMinRun
	n.started, n.cancelled, n.failed = time.Time{}, false, false
	return worth
}

// notifyUser tells the user text, through the terminal, if they are away, not
// quitting, and have not turned it off. It may show on a locked screen, so it says nothing
// of the conversation.
func (m *model) notifyUser(text string) tea.Cmd {
	if m.quitting || !m.notify.away || !m.s.Settings().NotifyEnabled() {
		return nil
	}
	if !showsNotifications(os.Getenv) {
		return tea.Raw("\a")
	}
	return tea.Raw(notification(text, m.s.Cwd()))
}

// notification is the OSC 9 sequence that has the terminal show text and the
// name of the directory cwd.
func notification(text, cwd string) string {
	// A directory's name is not ours: a control character in it would end
	// the sequence, and what follows would be the terminal's to obey.
	name := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, filepath.Base(cwd))
	if name != "" {
		text += " · " + truncateWidth(name, 60)
	}
	return "\x1b]9;" + text + "\x1b\\"
}

// showsNotifications reports whether the terminal is known to turn OSC 9
// into a desktop notification. Another may do nothing with it, without a
// word, so it gets the bell.
func showsNotifications(getenv func(string) string) bool {
	if getenv("TMUX") != "" || getenv("STY") != "" {
		return false // tmux and screen keep the sequence to themselves
	}
	switch getenv("TERM_PROGRAM") {
	case "rex", "ghostty", "iTerm.app", "WezTerm":
		return true
	}
	if getenv("LC_TERMINAL") == "iTerm2" { // which ssh usually passes on
		return true
	}
	switch getenv("TERM") { // as ssh does this
	case "xterm-rex", "xterm-ghostty", "xterm-kitty", "wezterm":
		return true
	}
	return false
}
