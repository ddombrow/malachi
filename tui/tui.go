// Package tui is malachi's interactive terminal frontend.
//
// It runs full-screen (alternate screen): a scrollable transcript viewport
// fills the terminal above a pinned input box and status bar. Completed items
// are kept as render functions in a transcript, so everything re-wraps on
// resize; the in-progress message and running tools are appended live below
// them. The view follows new output unless the user has scrolled up.
package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
)

// Messages delivered to the Bubble Tea loop.
type (
	// sessionEventsMsg carries events from Session.Subscribe (agent.Event
	// values and coding's session events): every one that was waiting when
	// the UI came back for more, in order. Handling them in one update means
	// one redraw, so a burst (a fast stream, a chatty tool) cannot queue
	// redraws faster than they can be drawn.
	sessionEventsMsg []any
	bridgeClosedMsg  struct{}
)

// bridge forwards session events into the UI. Events are delivered through a
// channel read by a tea.Cmd, so the session's goroutines never touch UI state.
type bridge struct {
	ch    chan any
	done  chan struct{}
	unsub func()
}

func newBridge(s *coding.Session) *bridge {
	b := &bridge{ch: make(chan any, 4096), done: make(chan struct{})}
	b.unsub = s.Subscribe(func(e any) {
		select {
		case b.ch <- e:
		case <-b.done:
		}
	})
	return b
}

func (b *bridge) close() {
	if b.unsub != nil {
		b.unsub()
		b.unsub = nil
	}
	select {
	case <-b.done:
	default:
		close(b.done)
	}
}

func (b *bridge) next() tea.Cmd {
	return func() tea.Msg {
		select {
		case <-b.done:
			return bridgeClosedMsg{}
		case e := <-b.ch:
			events := sessionEventsMsg{e}
			for len(events) < cap(b.ch) {
				select {
				case <-b.done:
					return bridgeClosedMsg{}
				case e := <-b.ch:
					events = append(events, e)
					continue
				default:
				}
				break
			}
			select {
			case <-b.done:
				return bridgeClosedMsg{}
			default:
				return events
			}
		}
	}
}

type runningTool struct {
	id, name string
	summary  string
	output   string
	details  any // the latest partial result's, for a script's call list
	started  time.Time
}

type lastTool struct {
	name    string
	args    map[string]any
	result  agent.ToolResult
	isError bool
}

type pastedText struct {
	marker  string
	content string
	// whole is the prompt the marker stands for, when it is one that was
	// recalled and does not fit the input.
	whole *prompt
}

type model struct {
	s      *coding.Session
	bridge *bridge
	r      *renderer
	input  textarea.Model
	// history is what up and down in the input go through.
	history *promptHistory
	// mention is the list of files offered for an @ in the input.
	mention mention
	// notify is what decides whether to call the user back.
	notify notify
	status statusReport
	spin   spinner.Model
	vp     scroller
	tr     transcript

	width, height int
	chrome        int // rows the block under the transcript currently uses
	isDark        bool

	partial *agent.AssistantMessage
	// When the streaming message's reasoning began and ended (zero until
	// it does), for the spinner's clock and the marker it leaves behind.
	thinkStart, thinkEnd time.Time
	lastReply            string
	replyBefore          string // lastReply before the latest message, restored if that is retried
	sel                  selection
	// flash is a short confirmation (e.g. "copied selection") shown in the
	// status bar until flashUntil.
	flash      string
	flashUntil time.Time
	tools      []*runningTool
	toolArgs   map[string]map[string]any
	last       *lastTool
	pastes     []pastedText
	usage      agent.Usage
	context    int64 // tokens in the most recent request
	// trimSeq is the last trim counter rendered as a transcript marker; a
	// newer one means a request pass replaced tool output.
	trimSeq uint64
	// contextEstimated marks the gauge as sized locally rather than reported by
	// the provider, so it is drawn with a sign that says so.
	contextEstimated bool
	// phase is the current compaction step shown in the live area, empty
	// when no compaction is running. It follows the session's compaction
	// events; whether work may start is the session's business, not the UI's.
	phase       string
	phaseReason coding.CompactionReason
	phaseStart  time.Time
	// goalReviewing is set while the session's goal reviewer pass is running.
	goalReviewing   bool
	goalReviewCycle int
	goalReviewMax   int
	quitting        bool
	initial         string
	// side is the sandbox the sidebar draws; sidebarHidden is the user
	// hiding it (it also hides itself on a small terminal).
	side          sidebarState
	dp            diffPane // the working tree's diff, when open
	sidebarHidden bool
	// picker, when open, takes the input box's place to ask for a choice.
	picker *picker
	// question, when open, takes its place too, under any picker; asked are
	// the questions it is for, until the session closes them.
	question *questionForm
	asked    []coding.Question
}

// Run starts the interactive UI. initialPrompt, if non-empty, is sent first.
// A panic is recorded with its stack and reported as an error rather than
// taking the process down without a trace.
func Run(s *coding.Session, initialPrompt string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error (logged to %s): %v", s.Diagnostics().LogPanic("tui.Run", r, debug.Stack()), r)
		}
	}()
	m := newModel(s, initialPrompt)
	defer m.clearStatus(os.Stdout) // after a panic too
	p := tea.NewProgram(m)
	_, err = p.Run()
	m.bridge.close()
	m.s.Abort()
	if path := m.s.Path(); path != "" && fileExists(path) {
		fmt.Printf("\nSession saved: %s\nResume with: malachi -c\n", shortenHome(path))
	}
	return err
}

// inputMaxHeight is how tall the input box may grow on a roomy terminal.
const inputMaxHeight = 10

func newModel(s *coding.Session, initialPrompt string) *model {
	ta := textarea.New()
	ta.Placeholder = "Ask malachi to do something…"
	ta.ShowLineNumbers = false
	ta.Prompt = "› " // replaced with the icon set's user glyph in applyInputStyles
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = inputMaxHeight
	ta.CharLimit = 0
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "shift+enter", "ctrl+j"))
	ta.Focus()

	m := &model{
		s:        s,
		bridge:   newBridge(s),
		input:    ta,
		spin:     spinner.New(spinner.WithSpinner(spinner.MiniDot)),
		width:    80,
		height:   24,
		chrome:   chromeRows,
		isDark:   true,
		toolArgs: map[string]map[string]any{},
		initial:  initialPrompt,
	}
	historyPath := ""
	if s.Path() != "" { // a session kept off the disk keeps its prompts off it too
		historyPath = filepath.Join(s.Home(), historyFile)
	}
	m.history = loadHistory(historyPath, s.Cwd())
	// A resumed session knows its own size before anything has been sent, so
	// the gauge starts filled rather than blank.
	if st := m.s.ContextStats(); st.PromptEstimated() {
		m.context, m.contextEstimated = st.EffectivePrompt(), true
	}
	m.syncSandbox(s.Sandbox())
	m.syncMCP(s.MCPState())
	m.syncJobs(s.Jobs())
	m.syncGoal(s.Goal())
	m.r = newRenderer(m.contentWidth(), m.isDark, m.s.Settings().Icons, m.s.Cwd())
	m.applyInputStyles()
	m.showSession(s)
	// After the banner, so a withheld project file is the first thing a new
	// session says about itself.
	m.showTrustNotice()
	m.showSandboxNotice()
	return m
}

// showSession starts the transcript with the banner and any resumed history.
func (m *model) showSession(s *coding.Session) {
	history := s.Harness.Messages()
	m.tr.reset()
	m.lastReply, m.replyBefore = "", ""
	replies := agent.WithoutRetried(history)
	for i := len(replies) - 1; i >= 0; i-- {
		if a, ok := replies[i].(*agent.AssistantMessage); ok && strings.TrimSpace(a.Text()) != "" {
			m.lastReply = a.Text()
			break
		}
	}
	m.tr.add(func(r *renderer) string { return r.banner(s, len(history)) })
	if len(history) > 0 {
		// One block: history() pairs tool results with their calls.
		m.tr.add(func(r *renderer) string { return strings.Join(r.history(history), "") })
	}
	if notice := s.RecoveryNotice(); notice != "" {
		m.tr.add(func(r *renderer) string { return item(r.st.toolErr.Render(notice)) })
	}
	if g := s.Goal(); g.Exists() && len(history) > 0 {
		summary := coding.DescribeGoal(g)
		m.tr.add(func(r *renderer) string { return item(perLine(r.st.dim, summary)) })
	}
}

// print appends a block to the transcript.
func (m *model) print(f func(r *renderer) string) tea.Cmd {
	m.tr.add(f)
	return nil
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{tea.RequestBackgroundColor, m.bridge.next()}
	if m.initial != "" {
		text := m.initial
		m.initial = ""
		cmds = append(cmds, func() tea.Msg { return submitMsg{text} })
	}
	return tea.Sequence(cmds...)
}

type submitMsg struct{ text string }

func (m *model) applyInputStyles() {
	st := textarea.DefaultStyles(m.isDark)
	st.Focused.CursorLine = st.Focused.Text
	st.Focused.Prompt = m.r.st.user
	// The input's prompt is the same glyph, and the same width, as the
	// gutter on a user message in the transcript above it.
	m.input.Prompt = m.r.icons[iconUser] + iconGap
	m.input.SetStyles(st)
	m.input.SetWidth(max(20, m.width-1))
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	m.noteTrim()
	m.refresh()
	// A resize or a new diff can leave the pane drawn at the wrong width.
	if draw := m.drawDiff(); draw != nil {
		cmd = tea.Batch(cmd, draw)
	}
	if report := m.reportStatus(); report != nil {
		cmd = tea.Batch(cmd, report)
	}
	return m, cmd
}

// noteTrim appends a marker line when a request pass has replaced tool
// output since the last time the UI looked. Trimming is otherwise invisible:
// the transcript and the session file are left alone on purpose.
// clearPhase returns the live area to idle after a compaction.
func (m *model) clearPhase() {
	m.phase, m.phaseReason = "", ""
}

// busy reports whether the session is working on something: a run, a
// compaction, or both.
func (m *model) busy() bool {
	st := m.s.State()
	return st.Running || st.Compacting
}

func (m *model) noteTrim() {
	c := m.s.Trim()
	// A summary replaced the transcript, so the previous figures no longer
	// describe anything: drop them silently rather than reporting zeroes.
	if c.Seq == 0 {
		m.trimSeq = 0
		return
	}
	if c.Seq == m.trimSeq {
		return
	}
	m.trimSeq = c.Seq
	word := "results"
	if c.NewResults == 1 {
		word = "result"
	}
	// Trimming is not compaction. The marker is what the model reads in place
	// of the output; calling it compaction would describe the lossy
	// conversation summary that /compact does, which this is not.
	line := fmt.Sprintf("trimmed %d tool %s · %s → %s",
		c.NewResults, word, bytesHuman(c.Before), bytesHuman(c.After))
	if total := c.Results - c.NewResults; total > 0 {
		line += fmt.Sprintf(" · %d already trimmed", total)
	}
	m.tr.add(func(r *renderer) string { return r.gutter(iconTrimmed, r.st.dim, r.st.dim.Render(line)) })
}

// bytesHuman formats a byte count for the compaction marker. These are context
// bytes, not tokens, so they must not read like the ctx figure beside them.
func bytesHuman(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// refresh lays out the viewport and fills it with the transcript plus the
// live area, keeping the view pinned to the bottom if it already was.
func (m *model) refresh() {
	follow := m.vp.AtBottom() || m.vp.TotalLineCount() == 0
	m.vp.SetWidth(m.contentWidth())
	// The input box yields rows to the transcript on a short terminal, and
	// below four spare rows the rules are dropped, so the view can never grow
	// past the screen and scroll the transcript off the top.
	m.chrome = chromeRows
	if m.height < chromeRows+2 {
		m.chrome = bareRows
	}
	avail := m.height - m.chrome - 1 // always leave the transcript a row
	m.input.MaxHeight = max(1, min(inputMaxHeight, avail))
	// Let the box hold more input than it can show, so a small terminal
	// scrolls the input instead of refusing what is typed into it.
	m.input.MaxContentHeight = inputMaxHeight
	m.vp.SetHeight(max(1, m.height-m.bottomHeight(avail)-m.chrome))
	if m.dp.open {
		m.sizeDiff()
	}
	var live []string
	if s := m.live(); s != "" {
		live = strings.Split(s, "\n")
	}
	m.vp.SetLines(m.tr.lines(m.r), live)
	if follow {
		m.vp.GotoBottom()
	}
}

// bottomHeight is the rows the input box, or a picker in its place, takes
// given at most avail.
func (m *model) bottomHeight(avail int) int {
	if m.picker != nil {
		return m.picker.height(max(1, avail))
	}
	if m.question != nil {
		return m.question.height(max(1, m.width-1), max(1, avail))
	}
	return m.input.Height() + m.mentionRows(avail)
}

func (m *model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.FocusMsg:
		m.notify.away = false
		m.notify.seen()
		return m.input.Focus()

	case tea.BlurMsg:
		if !m.notify.away {
			m.notify.seen() // they were here until now
		}
		m.notify.away = true
		m.input.Blur()
		return nil

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		// A resumed session knows its own size before anything has been sent, so
		// the gauge starts filled rather than blank.
		if st := m.s.ContextStats(); st.PromptEstimated() {
			m.context, m.contextEstimated = st.EffectivePrompt(), true
		}
		m.r = newRenderer(m.contentWidth(), m.isDark, m.s.Settings().Icons, m.s.Cwd())
		m.applyInputStyles()
		m.sel = selection{} // the transcript re-wraps; old positions are stale
		return nil

	case tea.BackgroundColorMsg:
		m.isDark = msg.IsDark()
		// A resumed session knows its own size before anything has been sent, so
		// the gauge starts filled rather than blank.
		if st := m.s.ContextStats(); st.PromptEstimated() {
			m.context, m.contextEstimated = st.EffectivePrompt(), true
		}
		m.r = newRenderer(m.contentWidth(), m.isDark, m.s.Settings().Icons, m.s.Cwd())
		m.applyInputStyles()
		return nil

	case sessionEventsMsg:
		cmds := make([]tea.Cmd, 0, len(msg)+1)
		for _, e := range msg {
			cmds = append(cmds, m.handleEvent(e), m.diffEvent(e))
			// A trim is noticed between updates; noticing it here keeps its
			// marker next to the request it belongs to.
			m.noteTrim()
		}
		return tea.Batch(append(cmds, m.bridge.next())...)

	case submitMsg:
		return m.submit(msg.text)

	case compactTickMsg:
		// One chain, re-armed only by its own message, so it cannot multiply.
		if m.phase != "" {
			return compactTick()
		}
		return nil

	case compactErrMsg:
		return m.printErr(msg.err)

	case printMsg:
		return m.print(msg.render)

	case modelsMsg:
		return m.fillModels(msg)

	case diffFetchedMsg:
		return m.diffFetched(msg)

	case diffDrawnMsg:
		m.diffDrawn(msg)
		return nil

	case tea.MouseWheelMsg:
		sc := &m.vp
		if mouse := msg.Mouse(); m.diffHit(mouse.X, mouse.Y) {
			sc = &m.dp.sc
		}
		switch msg.Button {
		case tea.MouseWheelUp:
			sc.ScrollUp(wheelLines)
		case tea.MouseWheelDown:
			sc.ScrollDown(wheelLines)
		}
		return nil

	case tea.MouseClickMsg:
		if m.jumpWidgetHit(msg) {
			m.sel = selection{}
			m.vp.GotoBottom()
			return nil
		}
		if mouse := msg.Mouse(); m.diffHit(mouse.X, mouse.Y) {
			m.sel = selection{}
			if mouse.Button == tea.MouseLeft {
				return m.diffClick(mouse.X, mouse.Y)
			}
			return nil
		}
		if mouse := msg.Mouse(); m.sidebarHit(mouse.X, mouse.Y) {
			m.sel = selection{}
			if mouse.Button == tea.MouseLeft {
				return m.sidebarClick(mouse.Y)
			}
			return nil
		}
		return m.handleMouse(msg)

	case tea.MouseMotionMsg, tea.MouseReleaseMsg:
		return m.handleMouse(msg.(tea.MouseMsg))

	case statusSentMsg:
		m.status.sending = false
		return nil

	case mentionFilesMsg:
		m.mentionFiles(msg)
		return nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		if !m.busy() && (m.picker == nil || !m.picker.loading) {
			return nil
		}
		return cmd

	case bridgeClosedMsg:
		return nil

	case tea.PasteMsg:
		if m.picker != nil {
			m.picker.filter += strings.Join(strings.Fields(msg.Content), " ")
			m.picker.cursor, m.picker.top = 0, 0
			return nil
		}
		if m.question != nil {
			m.question.typeText(msg.Content)
			return nil
		}
		if lines := pastedLineCount(msg.Content); lines > 1 {
			m.addPaste(fmt.Sprintf("Pasted %d Lines", lines), msg.Content, "")
			return nil
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return tea.Batch(cmd, m.syncMention())

	case tea.KeyPressMsg:
		m.sel = selection{} // typing dismisses a finished selection
		m.notify.seen()
		if p := m.picker; p != nil {
			cmd, done := p.key(msg)
			if done && m.picker == p { // a choice may open the next picker
				m.picker = nil
			}
			return cmd
		}
		if m.question != nil && !questionPassKeys[msg.String()] {
			return m.questionKey(msg)
		}
		if m.question == nil && m.mentionKey(msg) {
			return nil
		}
		switch msg.String() {
		case "ctrl+c":
			if m.input.Value() != "" {
				m.input.Reset()
				m.pastes = nil
				m.history.clear()
				m.mention.close()
				return nil
			}
			if m.busy() {
				// Quit once the session has stopped, so the abort is recorded
				// rather than cut off.
				m.quitting = true
				m.s.Abort()
				return nil
			}
			return tea.Quit
		case "ctrl+d":
			if m.input.Value() == "" && !m.busy() {
				return tea.Quit
			}
		case "esc":
			// The compaction end event reports the cancellation, and hands
			// back any prompt that was waiting for it.
			st := m.s.State()
			if st.Running {
				m.notify.cancelled = true // until it settles, as every run does
			}
			if st.Compacting {
				m.s.Abort()
				return nil
			} else if st.Running {
				m.s.Abort()
				m.s.ClearQueue()
				return nil
			} else if st.Summarizing {
				m.s.Abort() // nothing else is going on, so the summary it is
				return nil
			}
		case keySidebar:
			m.toggleSidebar()
			return nil
		case keyDiff:
			return m.toggleDiff()
		case keyNetwork:
			return m.toggleNetwork()
		case keyCodeMode:
			return m.cycleCodeMode()
		case keyPlanMode:
			return m.togglePlanMode()
		}
		if m.dp.open && m.diffKey(msg.String()) {
			return nil
		}
		switch msg.String() {
		case "pgup":
			m.vp.PageUp()
			return nil
		case "pgdown":
			m.vp.PageDown()
			return nil
		case "shift+up":
			m.vp.ScrollUp(3)
			return nil
		case "shift+down":
			m.vp.ScrollDown(3)
			return nil
		case "ctrl+home":
			m.vp.GotoTop()
			return nil
		case "ctrl+end":
			m.vp.GotoBottom()
			return nil
		case "enter":
			visible := strings.TrimSpace(m.input.Value())
			if visible == "" {
				return nil
			}
			m.input.Reset()
			m.mention.close()
			return m.submitInput(m.expandPastes(visible), visible)
		case "up":
			if m.recall(-1) {
				return nil
			}
		case "down":
			if m.recall(1) {
				return nil
			}
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if _, key := msg.(tea.KeyPressMsg); key {
		return tea.Batch(cmd, m.syncMention())
	}
	return cmd
}

// submit handles a line of input: a slash command, a steering message while
// the agent runs, a prompt held through a compaction, or a new prompt. Which
// of those it is, and whether it is allowed, is the session's decision.
func (m *model) submit(text string) tea.Cmd {
	return m.submitInput(text, text)
}

// submitInput submits the expanded text while keeping the shorter visible
// input available if the session refuses it.
func (m *model) submitInput(text, restore string) tea.Cmd {
	// /skill:<name> is a prompt, which the session expands into the skill.
	if strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "/skill:") {
		if !quits(text) { // it would be the first thing offered next time
			m.history.add(prompt{restore, m.pastes})
		}
		m.pastes = nil
		return m.command(text)
	}
	st := m.s.State()
	behavior := ""
	if st.Running {
		behavior = coding.BehaviorSteer
	}
	if err := m.s.Submit(context.Background(), text, behavior); err != nil {
		m.input.SetValue(restore) // refused: keep what was typed
		return m.printErr(err)
	}
	m.history.add(prompt{restore, m.pastes})
	m.pastes = nil
	switch {
	case st.Running:
		return m.printDim("queued — will be sent after the current step")
	case st.Compacting:
		return m.printDim("held — will be sent when the compaction finishes")
	}
	return m.spin.Tick
}

// handleEvent updates the live area and prints completed items.
func (m *model) handleEvent(e any) tea.Cmd {
	switch ev := e.(type) {
	case *agent.AgentStartEvent:
		m.notify.runStarted()
	case coding.SandboxChangedEvent:
		m.syncSandbox(ev.State)
	case coding.MCPChangedEvent:
		m.syncMCP(ev.State)
	case coding.JobsChangedEvent:
		m.syncJobs(ev.State)
	case coding.GoalChangedEvent:
		m.syncGoal(ev.State)
	case coding.GoalReviewStartEvent:
		m.goalReviewing = true
		m.goalReviewCycle = ev.Cycle
		m.goalReviewMax = ev.MaxCycles
		return m.spin.Tick
	case coding.GoalReviewEndEvent:
		m.goalReviewing = false
		if ev.Verdict == "error" {
			m.notify.failed = true // the run ends here, after a reply that was fine
		}
		return m.goalReviewEnded(ev)
	case coding.WorkspaceSyncedEvent:
		notice := ev.Notice()
		if len(ev.Held) == 0 && ev.HeldCommits == nil {
			return m.printDim(notice)
		}
		return m.print(func(r *renderer) string {
			return item(r.gutter(iconWarning, r.st.toolErr, r.st.toolErr.Render(notice)))
		})
	case coding.VMNoticeEvent:
		notice := "VM: " + ev.Text
		return m.print(func(r *renderer) string {
			return item(r.gutter(iconWarning, r.st.toolErr, r.st.toolErr.Render(notice)))
		})
	case coding.NetworkEvent:
		// A connection that went through plainly is not news; a refusal,
		// or your credential used, is.
		switch {
		case !ev.Allowed:
			notice := ev.Notice()
			return m.print(func(r *renderer) string {
				return item(r.gutter(iconWarning, r.st.toolErr, r.st.toolErr.Render(notice)))
			})
		case ev.Credential:
			return m.printDim(ev.Notice())
		}
		return nil
	case coding.GitHooksChangedEvent, coding.ProjectFilesChangedEvent:
		notice := ev.(interface{ Notice() string }).Notice()
		return m.print(func(r *renderer) string {
			return item(r.gutter(iconWarning, r.st.toolErr, r.st.toolErr.Render(notice)))
		})
	case coding.QuestionEvent:
		m.question, m.asked = newQuestionForm(ev), ev.Questions
		return m.notifyUser("malachi has a question")
	case coding.QuestionClosedEvent:
		return m.questionClosed(ev)
	case coding.StreamRetryEvent:
		if ev.Background {
			return m.printDim(ev.Error + " — " + ev.Notice())
		}
		// Not the conversation's own call: a summary's, a goal review's, or
		// one a running script made. No failed reply is on the screen.
		if m.phase != "" || m.goalReviewing || len(m.tools) > 0 {
			return m.printDim(ev.Error + " — " + ev.Notice())
		}
		m.lastReply = m.replyBefore    // the failed one is being replaced
		return m.printDim(ev.Notice()) // the failed reply above shows the error
	case coding.CompactionStartEvent:
		if ev.Background { // the status bar shows it; the live area is the run's
			return m.printDim("compacting in the background — keep working")
		}
		if ev.Reason != coding.CompactionManual {
			m.notify.runStarted() // a run may begin by making room
		}
		m.phaseReason, m.phaseStart = ev.Reason, time.Now()
		m.phase = compactionHead(ev.Reason)
		return tea.Batch(compactTick(), m.spin.Tick)
	case coding.CompactionProgressEvent:
		if m.phaseReason != "" && !ev.Background {
			m.phase = ev.Phase
		}
	case coding.CompactionEndEvent:
		return m.compactionEnded(ev)
	case coding.AgentSettledEvent:
		m.partial, m.tools, m.goalReviewing = nil, nil, false
		var cmds []tea.Cmd
		failed := m.notify.failed
		if m.notify.runEnded() {
			text := "malachi finished"
			if failed {
				text = "malachi failed"
			}
			cmds = append(cmds, m.notifyUser(text))
		}
		if err := m.s.PersistError(); err != nil {
			cmds = append(cmds, m.printErr(err))
		}
		if m.quitting && !m.busy() {
			cmds = append(cmds, tea.Quit)
		}
		return tea.Sequence(cmds...)
	case *agent.MessageStartEvent:
		if a, ok := ev.Message.(*agent.AssistantMessage); ok {
			m.partial, m.thinkStart, m.thinkEnd = a, time.Time{}, time.Time{}
			m.trackThinking(a)
		}
	case *agent.MessageUpdateEvent:
		if a, ok := ev.Message.(*agent.AssistantMessage); ok {
			m.partial = a
			m.trackThinking(a)
		}
	case *agent.MessageEndEvent:
		switch msg := ev.Message.(type) {
		case *agent.UserMessage:
			text := msg.Content.String()
			return m.print(func(r *renderer) string { return r.userMessage(text) })
		case *agent.AssistantMessage:
			m.partial = nil
			m.notify.failed = msg.StopReason == agent.StopError // unless a later one is not
			m.replyBefore = m.lastReply
			if strings.TrimSpace(msg.Text()) != "" {
				m.lastReply = msg.Text()
			}
			m.usage = m.usage.Add(msg.Usage)
			if t := msg.Usage.PromptTokens(); t > 0 {
				m.context, m.contextEstimated = t, false
			}
			for _, c := range msg.ToolCalls() {
				m.toolArgs[c.ID] = c.Arguments
			}
			m.trackThinking(msg)
			if !m.thinkStart.IsZero() && m.thinkEnd.IsZero() {
				m.thinkEnd = time.Now() // reasoned, then stopped without answering
			}
			thought := m.thought()
			draw := func(r *renderer) string { return r.assistantMessage(msg, thought) }
			if quietTurn(msg) {
				m.tr.addQuiet(draw) // may fold away between reads of a job
				return nil
			}
			return m.print(draw)
		case *agent.ToolResultMessage:
			// Synthetic interruption results (no execution events) still
			// deserve a line in the transcript.
			if msg.IsError && msg.Text() == agent.InterruptedToolResult {
				args := m.toolArgs[msg.ToolCallID]
				return m.print(func(r *renderer) string {
					return item(r.gutter(iconInterrupted, r.st.dim, r.st.dim.Render(r.summary(msg.ToolName, args)+" · interrupted")))
				})
			}
		}
	case *agent.ToolExecutionStartEvent:
		m.toolArgs[ev.ToolCallID] = ev.Args
		m.tools = append(m.tools, &runningTool{
			id:      ev.ToolCallID,
			name:    ev.ToolName,
			summary: m.r.summary(ev.ToolName, ev.Args),
			started: time.Now(),
		})
	case *agent.ToolExecutionUpdateEvent:
		for _, t := range m.tools {
			if t.id == ev.ToolCallID {
				t.output = ev.PartialResult.Text()
				t.details = ev.PartialResult.Details
			}
		}
	case *agent.ToolExecutionEndEvent:
		for i, t := range m.tools {
			if t.id == ev.ToolCallID {
				m.tools = append(m.tools[:i], m.tools[i+1:]...)
				break
			}
		}
		args := m.toolArgs[ev.ToolCallID]
		m.last = &lastTool{name: ev.ToolName, args: args, result: ev.Result, isError: ev.IsError}
		if id, ok := jobRead(ev.ToolName, args); ok && !ev.IsError {
			m.tr.addJobRead(id, ev.Result)
			return nil
		}
		return m.print(func(r *renderer) string { return r.toolResult(ev.ToolName, args, ev.Result, ev.IsError) })
	}
	return nil
}

// statusPad is one cell of breathing room at each end of the status bar, so
// the text doesn't sit flush against the edges.
const statusPad = " "

// gaugeWidth is how many cells the context gauge occupies in the status bar.
const gaugeWidth = 8

// Layout of the rows under the transcript viewport: a blank pad row, then
// the two rules that bracket the input box, then the status bar. refresh()
// gives the viewport whatever is left, so the view fills the terminal
// exactly at any size, dropping the rules when the terminal is too short to
// spare the rows.
const (
	chromeRows = 4 // pad + rule + rule + status bar
	bareRows   = 1 // status bar only, for very short terminals
)

// Rules that bracket the input box. Box-drawing ─ draws at mid-cell-height,
// which reads as a line floating between the transcript and the input;
// highRule and lowRule sit at the top and bottom of their cells instead, so
// each hugs the edge it belongs to. Both are block elements: terminals with
// built-in box drawing (Ghostty, kitty) draw them exactly, and fonts draw them
// edge to edge, where an overline ‾ comes out short and dashed in terminals
// that take it from the font (COSMIC Terminal).
const (
	highRule = "▔" // upper one-eighth block, at the top of the cell
	lowRule  = "▁" // lower one-eighth block, at the bottom of the cell
)

func (m *model) View() tea.View {
	v := tea.NewView("")
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.ReportFocus = true
	if m.quitting && !m.busy() {
		return v
	}
	w := max(1, m.width)
	if m.r.ruleWidth != w {
		m.r.ruleWidth = w
		m.r.topRule = m.r.st.dim.Render(strings.Repeat(highRule, w))
		m.r.lowRule = m.r.st.dim.Render(strings.Repeat(lowRule, w))
	}
	top, lower := m.r.topRule, m.r.lowRule
	input := m.input.View()
	if rows := m.mentionRows(m.height - m.chrome - 1); rows > 0 {
		input = m.mention.view(m.r.st, max(1, m.width-1), rows) + "\n" + input
	}
	if m.picker != nil {
		input = m.picker.view(m.r.st, m.spin.View(), max(1, m.width-1), m.bottomHeight(m.height-m.chrome-1))
	} else if m.question != nil {
		input = m.question.view(m.r.st, max(1, m.width-1), max(1, m.height-m.chrome-1))
	}
	transcript := m.withSidebar(m.highlightSelection(m.vp.View()))
	body := transcript + "\n" + input
	if m.chrome >= chromeRows {
		pad := m.jumpWidget()
		if pad != "" {
			pad = strings.Repeat(" ", m.jumpWidgetStart()) + pad
		}
		body = transcript + "\n" + pad + "\n" + top + "\n" + input + "\n" + lower
	}
	v.Content = body + "\n" + m.statusLine()
	return v
}

const jumpWidgetText = "↓ jump to bottom ↓"

// jumpWidget occupies the pad row below the viewport, so it never covers
// transcript text or steals rows from the pinned input.
func (m *model) jumpWidget() string {
	if m.chrome < chromeRows || m.vp.AtBottom() || m.contentWidth() < 16 || m.diffCovers() {
		return ""
	}
	return m.r.st.jump.Render(jumpWidgetText)
}

func (m *model) jumpWidgetStart() int {
	return max(0, (m.contentWidth()-lipgloss.Width(m.jumpWidget()))/2)
}

func (m *model) jumpWidgetHit(msg tea.MouseClickMsg) bool {
	widget := m.jumpWidget()
	if widget == "" {
		return false
	}
	mouse := msg.Mouse()
	start := m.jumpWidgetStart()
	return mouse.Button == tea.MouseLeft && mouse.Y == m.vp.Height() && mouse.X >= start && mouse.X < start+lipgloss.Width(widget)
}

// trackThinking notes when the streaming message starts reasoning and when
// it moves on to answering or calling a tool.
func (m *model) trackThinking(a *agent.AssistantMessage) {
	now := time.Now()
	if m.thinkStart.IsZero() && hasThinking(a) {
		m.thinkStart = now
	}
	if !m.thinkStart.IsZero() && m.thinkEnd.IsZero() && (a.Text() != "" || len(a.ToolCalls()) > 0) {
		m.thinkEnd = now
	}
}

func (m *model) thought() time.Duration {
	if m.thinkStart.IsZero() || m.thinkEnd.IsZero() {
		return 0
	}
	return max(m.thinkEnd.Sub(m.thinkStart), time.Millisecond) // nonzero: it was timed
}

// live renders the in-progress parts of the current turn: the streaming
// message, tools that are running, or a spinner while waiting.
func (m *model) live() string {
	var b strings.Builder
	if m.partial != nil {
		// Reasoning shows as a spinner with a clock while it runs, and as
		// the marker the finished message keeps once the answer starts.
		if hasThinking(m.partial) {
			if m.thinkEnd.IsZero() {
				secs := time.Since(m.thinkStart).Truncate(time.Second)
				b.WriteString(item(m.r.st.toolRun.Render(m.spin.View()) + m.r.st.dim.Render("  thinking… "+secs.String())))
			} else {
				b.WriteString(item(m.r.thoughtMarker(m.thought(), m.partial.Usage)))
			}
		}
		if text := strings.TrimLeft(m.partial.Text(), "\n"); text != "" {
			// Drawn as markdown while it streams, so the finished message
			// does not reflow when it lands.
			b.WriteString(item(m.r.gutter(iconReply, lipgloss.NewStyle(), m.r.markdownStream(text))))
		}
		for _, c := range m.partial.ToolCalls() {
			b.WriteString(item(m.r.gutter(toolIcon(c.Name), m.r.st.toolRun, m.r.st.dim.Render("preparing "+c.Name+"…"))))
		}
	}
	for _, t := range m.tools {
		elapsed := time.Since(t.started).Truncate(time.Second)
		head := t.summary + " " + m.r.st.toolRun.Render(m.spin.View()) + m.r.st.dim.Render(" "+elapsed.String())
		if d, ok := scriptDetails(t.details); ok && t.name == "script" {
			if calls := m.r.scriptCalls(d, m.spin.View(), 8); calls != "" {
				head += "\n" + calls
			}
		} else if out := strings.TrimSpace(t.output); out != "" {
			head += "\n" + m.r.preview(m.r.st.dim, strings.Join(lastN(strings.Split(out, "\n"), 8), "\n"))
		}
		b.WriteString(item(m.r.gutter(toolIcon(t.name), m.r.st.toolRun, head)))
	}
	if m.goalReviewing && m.phase == "" {
		label := fmt.Sprintf("  reviewing goal (cycle %d)…", m.goalReviewCycle)
		if m.goalReviewMax > 0 {
			label = fmt.Sprintf("  reviewing goal (cycle %d/%d)…", m.goalReviewCycle, m.goalReviewMax)
		}
		b.WriteString(item(m.r.st.toolRun.Render(m.spin.View()) + m.r.st.dim.Render(label)))
	} else if m.s.State().Running && m.phase == "" && m.partial == nil && len(m.tools) == 0 {
		b.WriteString(item(m.r.st.toolRun.Render(m.spin.View()) + m.r.st.dim.Render("  working…")))
	}
	// Summarising is its own phase, with the step named. No progress bar: a
	// summary has no length to be a fraction of, so a bar would either animate
	// without meaning or claim a total nobody knows. The streaming step instead
	// reports the characters received so far, which is real and moves only when
	// the model does. A bare step is still to come; one carrying a measurement
	// is under way.
	if m.phase != "" {
		label := "compact · " + m.phase
		// A bare step is still to come; one carrying a number is under way.
		if !strings.Contains(m.phase, " ") {
			label += "…"
		}
		// Elapsed time is what separates "the model is thinking" from "this is
		// wedged" when the character count has stopped moving.
		if m.phaseReason != "" {
			if secs := int(time.Since(m.phaseStart).Seconds()); secs >= 1 {
				label += fmt.Sprintf(" · %ds", secs)
			}
		}
		b.WriteString(item(m.r.st.toolRun.Render(m.spin.View()) + " " + m.r.st.dim.Render(label)))
	}
	return b.String()
}

func (m *model) statusLine() string {
	parts := []string{m.s.Provider().Name + "/" + m.s.Model()}
	if m.s.PlanMode() {
		parts = append(parts, "plan mode")
	}
	if g := m.s.Goal(); g.Exists() {
		switch g.Status {
		case coding.GoalActive:
			if g.MaxCycles > 0 {
				parts = append(parts, fmt.Sprintf("goal %d/%d", g.Cycles, g.MaxCycles))
			} else {
				parts = append(parts, "goal")
			}
		case coding.GoalPaused:
			parts = append(parts, "goal paused")
		case coding.GoalBlocked:
			parts = append(parts, "goal blocked")
		}
	}
	// Second, so a narrow bar drops usage figures before it drops this.
	if mark := m.s.Sandbox().Marker(); mark != "" {
		parts = append(parts, mark)
	}
	if lvl := m.s.ThinkingLevel(); lvl != "" && lvl != "off" {
		parts = append(parts, "thinking "+lvl)
	}
	if m.usage.TotalTokens > 0 {
		parts = append(parts, fmt.Sprintf("↑%s ↓%s", tokens(m.usage.Input+m.usage.CacheRead+m.usage.CacheWrite), tokens(m.usage.Output)))
		if m.usage.CacheRead > 0 {
			parts = append(parts, "cache "+tokens(m.usage.CacheRead))
		}
	}
	if m.context > 0 {
		sign := ""
		if m.contextEstimated {
			sign = "≈"
		}
		parts = append(parts, "ctx "+sign+tokens(m.context)+m.contextGauge())
	}
	if c := m.s.Cost().Total(); c > 0 {
		parts = append(parts, cost(c))
	}
	// Compaction trims what the provider sees without touching the transcript,
	// so the bar is the only always-visible trace of it.
	if c := m.s.Trim(); c.Seq > 0 {
		parts = append(parts, "cmp "+tokens(int64(c.After)))
	}
	if m.s.State().Summarizing {
		parts = append(parts, "compacting")
	}
	steer, follow := m.s.Harness.Queued()
	if n := len(steer) + len(follow); n > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", n))
	}
	right := "/help"
	if m.busy() {
		right = "esc to cancel"
	}
	if m.question != nil {
		right = "waiting for your answer"
	}
	if !m.vp.AtBottom() {
		right = "↓ more · ctrl+end"
	}
	if m.flash != "" && time.Now().Before(m.flashUntil) {
		right = m.flash
	}
	lead, trail := statusPad, statusPad
	if m.width < 2*lipgloss.Width(statusPad) {
		trail = "" // no room for a pad on each side of a one-column bar
	}
	caps := lipgloss.Width(lead) + lipgloss.Width(trail)
	right = truncateWidth(right, max(0, m.width-caps))
	avail := m.width - caps - lipgloss.Width(right)
	if avail <= 0 {
		return m.r.st.status.Render(lead + right + trail)
	}
	for len(parts) > 0 && lipgloss.Width(strings.Join(parts, " · "))+1 > avail {
		parts = parts[:len(parts)-1]
	}
	left := strings.Join(parts, " · ")
	if left != "" {
		left = truncateWidth(left, avail-1)
	}
	pad := max(0, avail-lipgloss.Width(left))
	return m.r.st.status.Render(lead + left + strings.Repeat(" ", pad) + right + trail)
}

// contextGauge renders how much of the model's context window the last request
// filled. It is empty when the provider has not said how big the window is, so
// a provider without a configured contextWindow gets no misleading gauge. The
// scale is linear: a bar that looks empty at 20k of a 128k window is telling
// the truth, and the number beside it is the more precise half.
func (m *model) contextGauge() string {
	window := m.s.ContextWindow()
	if window <= 0 || m.context <= 0 {
		return ""
	}
	full := min(float64(m.context)/float64(window), 1)
	// A clamped bar says "full" but not "over". When the provider accepted more
	// than the configured window, the configuration is what is wrong, so say so.
	over := ""
	if int(m.context) > window {
		over = "!"
	}
	return " " + renderGauge(full) + fmt.Sprintf(" %.0f%%%s", full*100, over)
}

// renderGauge draws a static filled bar. bubbles/progress would animate it and
// bring a spring-physics dependency with it; nothing here ever animates, since
// the gauge is re-rendered from the last request's usage on every update.
func renderGauge(full float64) string {
	filled := int(full*gaugeWidth + 0.5)
	if filled < 0 {
		filled = 0
	}
	if filled > gaugeWidth {
		filled = gaugeWidth
	}
	return strings.Repeat("▓", filled) + strings.Repeat("░", gaugeWidth-filled)
}

// cost formats dollars: to the cent from ten cents up, else to a tenth of one.
func cost(usd float64) string {
	switch {
	case usd >= 0.0995:
		return fmt.Sprintf("$%.2f", usd)
	case usd >= 0.001:
		return fmt.Sprintf("$%.3f", usd)
	}
	return "<$0.001"
}

func tokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func lastN[T any](s []T, n int) []T {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}
