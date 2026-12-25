package acp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
)

// modelListTimeout bounds the background fetch of the provider's models.
const modelListTimeout = 20 * time.Second

// acpSession is one coding session a client opened on this connection.
type acpSession struct {
	sv  *Server
	id  string
	s   *coding.Session
	cwd string

	mu     sync.Mutex
	unsub  func()
	closed bool
	// turn is the prompt being answered; asking cancels a trust question
	// still waiting for the user.
	turn   *turn
	asking context.CancelFunc
	// starting is set from a prompt being accepted until its turn exists
	// (or it gives up). Between the trust question and the turn there is a
	// stretch with neither, in which a second prompt would otherwise be
	// accepted too; whichever then lost the race to start left the other's
	// turn overwritten, and that prompt was never answered.
	starting bool
	// models is every keyed provider's live model list, as
	// Session.AvailableModels gives it, nil until fetched.
	models      []coding.AvailableModel
	compactions int
	// warned is set once the session's notices, if any, have been given.
	warned bool
	// before holds an edited file's text from when its tool call started,
	// by call id, so the call's end can show the change as a diff.
	before map[string]snapshot
	// asked are the questions the agent waits on, and closeForm takes down
	// the form that asks them.
	asked     []coding.Question
	closeForm context.CancelFunc
	forms     sync.WaitGroup // forms being shown
}

// snapshot is a file's text before a tool changed it.
type snapshot struct {
	path   string
	text   string
	exists bool
}

// turn is one session/prompt waiting for its run to settle.
type turn struct {
	done      chan struct{}
	stop      string
	cancelled bool
	last      *agent.AssistantMessage
}

func newSession(sv *Server, s *coding.Session) *acpSession {
	return &acpSession{sv: sv, id: s.ID(), s: s, cwd: s.Cwd(), before: map[string]snapshot{}}
}

func (as *acpSession) attach() {
	unsub := as.s.Subscribe(as.event)
	// The harness calls its listeners synchronously, before a tool runs:
	// the session's events arrive later, when the file may have changed.
	unsnap := as.s.Harness.Subscribe(func(e agent.Event) {
		if st, ok := e.(*agent.ToolExecutionStartEvent); ok {
			as.snapshot(st.ToolCallID, st.ToolName, st.Args)
		}
	})
	as.mu.Lock()
	as.unsub = func() { unsub(); unsnap() }
	as.mu.Unlock()
}

func (as *acpSession) close() {
	as.mu.Lock()
	if as.closed {
		as.mu.Unlock()
		return
	}
	as.closed = true
	unsub, closeForm := as.unsub, as.closeForm
	as.mu.Unlock()
	if closeForm != nil {
		closeForm()
	}
	if unsub != nil {
		unsub()
	}
	as.forms.Wait()
	as.s.Close()
}

func (as *acpSession) update(u any) {
	_ = as.sv.c.notifyClient("session/update", sessionNotification{SessionID: as.id, Update: u})
}

// errBusy answers a prompt sent while another is being answered: a client
// cancels the running one first.
var errBusy = &Error{Code: codeInvalidRequest, Message: "a prompt is already running in this session; cancel it first"}

// prompt runs text and waits for all the work it starts to settle,
// returning the stop reason.
func (as *acpSession) prompt(ctx context.Context, text string) (string, error) {
	return as.runTurn(ctx, func(runCtx context.Context) error {
		return as.s.Submit(runCtx, text, "")
	})
}

// goalCommand handles `/goal` in ACP: status, pause and clear reply at once,
// while setting or resuming a goal runs an autonomous turn until it settles.
func (as *acpSession) goalCommand(ctx context.Context, arg string) (string, error) {
	action, objective, opts, err := coding.ParseGoalCommand(arg)
	if err != nil {
		as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock(err.Error())})
		return stopEndTurn, nil
	}
	switch action {
	case "status":
		as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock(coding.DescribeGoal(as.s.Goal()))})
		return stopEndTurn, nil
	case "pause":
		if _, err := as.s.PauseGoal("paused by user"); err != nil {
			as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock("Not paused: " + err.Error())})
			return stopEndTurn, nil
		}
		as.s.Flush()
		as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock("Goal paused. Use /goal resume to continue or /goal clear to remove it.")})
		return stopEndTurn, nil
	case "clear":
		had := as.s.Goal().Exists()
		if _, err := as.s.ClearGoal(); err != nil {
			as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock("Not cleared: " + err.Error())})
			return stopEndTurn, nil
		}
		as.s.Flush()
		msg := "Goal cleared."
		if !had {
			msg = "No goal was set."
		}
		as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock(msg)})
		return stopEndTurn, nil
	case "resume":
		return as.runTurn(ctx, func(runCtx context.Context) error {
			return as.s.ResumeGoal(runCtx)
		})
	case "set":
		return as.runTurn(ctx, func(runCtx context.Context) error {
			return as.s.StartGoal(runCtx, objective, opts)
		})
	}
	return stopEndTurn, nil
}

// runTurn settles project trust, starts a run via start, and waits for its
// AgentSettledEvent.
func (as *acpSession) runTurn(ctx context.Context, start func(context.Context) error) (string, error) {
	as.mu.Lock()
	if as.turn != nil || as.asking != nil || as.starting {
		as.mu.Unlock()
		return "", errBusy
	}
	as.starting = true
	started := func() {
		as.mu.Lock()
		as.starting = false
		as.mu.Unlock()
	}
	askCtx, cancelAsk := context.WithCancel(ctx)
	as.asking = cancelAsk
	as.mu.Unlock()
	decided, err := as.settleTrust(askCtx)
	cancelAsk()
	as.mu.Lock()
	as.asking = nil
	as.mu.Unlock()
	if err != nil {
		started()
		return "", err
	}
	if !decided {
		started()
		return stopCancelled, nil
	}

	// Events from earlier work are delivered first, so a late
	// AgentSettledEvent cannot end this turn.
	as.s.Flush()
	as.warnFirstTurn()
	t := &turn{done: make(chan struct{})}
	as.mu.Lock()
	as.turn, as.starting = t, false
	as.mu.Unlock()
	if err := start(ctx); err != nil {
		as.mu.Lock()
		as.turn = nil
		as.mu.Unlock()
		return "", err
	}
	select {
	case <-t.done:
		return t.stop, nil
	case <-ctx.Done():
		// The connection is ending: stop, and answer once the run has.
		as.cancel()
		select {
		case <-t.done:
		case <-time.After(30 * time.Second):
		}
		return stopCancelled, nil
	}
}

// cancel stops the session's work for session/cancel. The prompt it ends
// answers "cancelled", never an error.
func (as *acpSession) cancel() {
	as.mu.Lock()
	if as.turn != nil {
		as.turn.cancelled = true
	}
	ask, closeForm := as.asking, as.closeForm
	as.mu.Unlock()
	if ask != nil {
		ask()
	}
	if closeForm != nil {
		closeForm()
	}
	as.s.Abort()
}

// finish ends the current turn, if any.
func (as *acpSession) finish() {
	as.mu.Lock()
	t := as.turn
	as.turn = nil
	as.mu.Unlock()
	if t == nil {
		return
	}
	t.stop = stopEndTurn
	switch {
	case t.cancelled:
		t.stop = stopCancelled
	case t.last != nil && t.last.StopReason == agent.StopAborted:
		t.stop = stopCancelled
	case t.last != nil && t.last.StopReason == agent.StopLength:
		t.stop = stopMaxTokens
	case t.last != nil && t.last.StopReason == agent.StopError:
		// The client shows the turn's text; an error it never sees looks
		// like the agent ignoring the prompt.
		msg := t.last.ErrorMessage
		if msg == "" {
			msg = "the provider returned an error"
		}
		as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock("\n\n**Error:** " + msg)})
	}
	as.usage()
	close(t.done)
}

func (as *acpSession) usage() {
	st, size := as.s.ContextStats(), as.s.ContextWindow()
	if st.Samples == 0 || size <= 0 {
		return
	}
	as.update(usageUpdate{SessionUpdate: "usage_update", Used: st.PromptTokens, Size: int64(size)})
}

// Trust option ids.
const (
	trustOnce     = "trust-once"
	trustAlways   = "trust-always"
	declineOnce   = "decline-once"
	declineAlways = "decline-always"
	trustCallID   = "malachi-trust"
)

// settleTrust asks the user, through the client's permission dialog,
// whether to load the project's instruction files, when nobody has decided
// yet. It reports false when the question was cancelled: the prompt is not
// sent with the answer still open.
func (as *acpSession) settleTrust(ctx context.Context) (bool, error) {
	ts := as.s.TrustState()
	if !ts.Pending || ts.Resources.Empty() {
		return true, nil
	}
	files := ts.Resources.Files
	var desc strings.Builder
	fmt.Fprintf(&desc, "This project has instruction files the model would read (%d):\n", ts.Resources.Total)
	for _, f := range files {
		fmt.Fprintf(&desc, "- %s\n", f)
	}
	if extra := ts.Resources.Total - len(files); extra > 0 {
		fmt.Fprintf(&desc, "- and %d more\n", extra)
	}
	if len(ts.Changed) > 0 {
		desc.WriteString("\nThey changed since you trusted this project:\n")
		for i, c := range ts.Changed {
			if i == 12 {
				fmt.Fprintf(&desc, "- and %d more\n", len(ts.Changed)-i)
				break
			}
			fmt.Fprintf(&desc, "- %s\n", c)
		}
	}
	desc.WriteString("\nLoad them only if you trust this repository: they shape what the agent does.")
	content := textBlock(desc.String())
	var res permissionResult
	err := as.sv.c.call(ctx, "session/request_permission", permissionParams{
		SessionID: as.id,
		ToolCall: toolCallUpdate{
			ToolCallID: trustCallID,
			Title:      "Load this project's instructions?",
			Kind:       "read",
			Status:     "pending",
			Content:    []toolCallContent{{Type: "content", Content: &content}},
		},
		Options: []permissionOption{
			{OptionID: trustOnce, Name: "Trust for this session", Kind: "allow_once"},
			{OptionID: trustAlways, Name: "Always trust this project", Kind: "allow_always"},
			{OptionID: declineOnce, Name: "Not now", Kind: "reject_once"},
			{OptionID: declineAlways, Name: "Never for this project", Kind: "reject_always"},
		},
	}, &res)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, errClosed) {
			return false, nil
		}
		return false, err
	}
	if res.Outcome.Outcome != "selected" {
		return false, nil
	}
	var decision coding.TrustDecision
	remember := false
	switch res.Outcome.OptionID {
	case trustOnce:
		decision = coding.TrustTrusted
	case trustAlways:
		decision, remember = coding.TrustTrusted, true
	case declineOnce:
		decision = coding.TrustUntrusted
	case declineAlways:
		decision, remember = coding.TrustUntrusted, true
	default:
		return false, nil // never read an unknown answer as consent
	}
	if err := as.s.Trust(decision, remember); err != nil {
		return false, err
	}
	return true, nil
}

// Config option ids.
const (
	configModel    = "model"
	configThinking = "thought_level"
	configNetwork  = "network"
	configCodeMode = "code_mode"
	configPlanMode = "plan_mode"
)

// codeModeValues are the code modes as the client offers them.
var codeModeValues = []configValue{
	{Value: coding.CodeModeOff, Name: "Code mode off", Description: "No script tool"},
	{Value: coding.CodeModeOn, Name: "Code mode on", Description: "The script tool beside the other tools"},
	{Value: coding.CodeModeExplore, Name: "Explore in scripts", Description: "read, grep and glob only through scripts"},
	{Value: coding.CodeModeStrict, Name: "Strict", Description: "only the script tool is offered; every other tool runs in scripts"},
}

// planModeValues are plan mode's states as the client offers them.
var planModeValues = []configValue{
	{Value: "off", Name: "Plan mode off", Description: "Normal sandbox and tools"},
	{Value: "on", Name: "Plan mode on", Description: "Read-only workspace, no write or edit tools"},
}

// configOptions are the session's model, thinking level, and whether
// sandboxed commands reach the network. The network is the user's to
// switch, as /sandbox is in the TUI; it is offered only while the sandbox
// is on, since commands otherwise have the network anyway.
func (as *acpSession) configOptions() []configOption {
	pc := as.s.Provider()
	current := pc.Name + "/" + as.s.Model()
	as.mu.Lock()
	live := as.models
	as.mu.Unlock()

	seen := map[string]bool{}
	var values []configValue
	add := func(provider, model string) {
		ref := provider + "/" + model
		if model == "" || seen[ref] {
			return
		}
		seen[ref] = true
		values = append(values, configValue{Value: ref, Name: model, Description: provider})
	}
	add(pc.Name, as.s.Model())
	for _, m := range live {
		add(m.Provider.Name, m.ID)
	}
	if live == nil {
		// Until the live lists arrive, the built-in ones.
		for _, p := range as.s.MenuProviders() {
			for _, m := range p.Models {
				add(p.Name, m)
			}
		}
	}
	opts := []configOption{{
		ID: configModel, Name: "Model", Category: "model", Type: "select",
		CurrentValue: current, Options: values,
	}}
	if levels := pc.ThinkingLevels; len(levels) > 1 {
		lv := make([]configValue, len(levels))
		for i, l := range levels {
			lv[i] = configValue{Value: l, Name: l}
		}
		opts = append(opts, configOption{
			ID: configThinking, Name: "Thinking", Category: "thought_level", Type: "select",
			CurrentValue: as.s.ThinkingLevel(), Options: lv,
		})
	}
	opts = append(opts, configOption{
		ID: configCodeMode, Name: "Code mode", Category: "_code_mode", Type: "select",
		Description:  "Whether the model can write scripts that call its tools, and whether it must to explore",
		CurrentValue: as.s.CodeMode().Mode, Options: codeModeValues,
	})
	planMode := "off"
	if as.s.PlanMode() {
		planMode = "on"
	}
	opts = append(opts, configOption{
		ID: configPlanMode, Name: "Plan mode", Category: "_plan_mode", Type: "select",
		Description:  "Whether the session is in plan mode: a read-only workspace, and no write or edit tools",
		CurrentValue: planMode, Options: planModeValues,
	})
	if sb := as.s.Sandbox(); sb.Enabled {
		current := "off"
		if sb.Network {
			current = "on"
		}
		opts = append(opts, configOption{
			ID: configNetwork, Name: "Network", Category: "_sandbox", Type: "select",
			Description:  "Whether commands in the sandbox can reach the network",
			CurrentValue: current,
			Options: []configValue{
				{Value: "off", Name: "Network off", Description: "Commands cannot reach the network"},
				{Value: "on", Name: "Network on", Description: "Commands can reach the network; files stay confined"},
			},
		})
	}
	return opts
}

func (as *acpSession) setConfig(id, value string) error {
	for _, o := range as.configOptions() {
		if o.ID != id {
			continue
		}
		listed := false
		for _, v := range o.Options {
			listed = listed || v.Value == value
		}
		if !listed {
			return invalidParams(fmt.Errorf("%q is not one of %s's values", value, id))
		}
		var err error
		switch id {
		case configModel:
			err = as.s.SetModel(value)
		case configThinking:
			err = as.s.SetThinkingLevel(value)
		case configNetwork:
			err = as.s.SetNetwork(value == "on")
		case configCodeMode:
			err = as.s.SetCodeMode(value)
		case configPlanMode:
			err = as.s.SetPlanMode(value == "on")
		}
		as.s.Flush() // the change's config_option_update comes before the reply
		return err
	}
	return invalidParams(fmt.Errorf("unknown config option %q", id))
}

// fetchModels asks every keyed provider for its models in the background,
// so opening a session never waits on the network, and offers them once
// they arrive.
func (as *acpSession) fetchModels() {
	ctx, cancel := context.WithTimeout(context.Background(), modelListTimeout)
	defer cancel()
	ids := as.s.AvailableModels(ctx)
	as.mu.Lock()
	if as.closed {
		as.mu.Unlock()
		return
	}
	as.models = ids
	as.mu.Unlock()
	as.update(configOptionUpdate{SessionUpdate: "config_option_update", ConfigOptions: as.configOptions()})
}

// replay sends the session's history as session/update notifications, for
// session/load: user text, the assistant's text and thinking, and each tool
// call with its outcome.
func (as *acpSession) replay() {
	results := map[string]*agent.ToolResultMessage{}
	msgs := as.s.Harness.Messages()
	for _, m := range msgs {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			results[r.ToolCallID] = r
		}
	}
	for _, m := range msgs {
		switch m := m.(type) {
		case *agent.UserMessage:
			if text := m.Content.String(); strings.TrimSpace(text) != "" {
				as.update(chunkUpdate{SessionUpdate: "user_message_chunk", Content: textBlock(text)})
			}
		case *agent.AssistantMessage:
			for _, c := range m.Content {
				switch c := c.(type) {
				case *agent.ThinkingContent:
					if c.Thinking != "" && !c.Redacted {
						as.update(chunkUpdate{SessionUpdate: "agent_thought_chunk", Content: textBlock(c.Thinking)})
					}
				case *agent.TextContent:
					if c.Text != "" {
						as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock(c.Text)})
					}
				case *agent.ToolCall:
					u := as.toolStart(c.ID, c.Name, c.Arguments)
					if r := results[c.ID]; r != nil {
						end := as.toolEnd(c.ID, c.Name, agent.ToolResult{Content: r.Content, Details: r.Details}, r.IsError)
						u.Status, u.Content = end.Status, end.Content
					} else {
						u.Status = toolFailed // never finished
					}
					as.update(u)
				}
			}
		}
	}
}

// opened runs once the client has the session's id: the commands it has,
// the session's notices (see notices), and the fetch of the live model
// lists, whose update must not reach the client before the session does.
func (as *acpSession) opened() {
	go as.fetchModels()
	as.advertise()
	if as.sv.clientCaps().Session.Notices == nil {
		return // said at the start of the first turn instead
	}
	ns := as.notices()
	if len(ns) == 0 {
		return
	}
	as.mu.Lock()
	as.warned = true
	as.mu.Unlock()
	for _, n := range ns {
		as.update(noticeUpdate{SessionUpdate: "notice", Severity: "warning", Title: n})
	}
}

// warnFirstTurn says what opened could not, to a client without notices:
// once, as the start of the first reply.
func (as *acpSession) warnFirstTurn() {
	as.mu.Lock()
	warned := as.warned
	as.warned = true
	as.mu.Unlock()
	if warned {
		return
	}
	for _, n := range as.notices() {
		as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock("**" + n + "**\n\n")})
	}
}

// notices are what the user is told once about the session as it opens: a
// sandbox that is off or cannot confine commands here, and a resumed session
// file whose incomplete last entry was dropped.
func (as *acpSession) notices() []string {
	var out []string
	for _, n := range []string{as.s.Sandbox().Notice(), as.s.RecoveryNotice()} {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

// addDirectories makes the client's additional workspace roots readable for
// this session, as /allow-read would. They are the user's folders, open in
// the editor beside the project; writing to them still takes /allow-write
// or writableRoots, so opening a folder never lets the model change it.
func (as *acpSession) addDirectories(dirs []string) {
	for _, d := range dirs {
		if err := as.s.Sandbox().CheckRead(d); err == nil {
			continue // already readable: outside your home, or a root already
		}
		if _, err := as.s.AddReadableRoot(d); err != nil {
			as.sv.logf("additional directory %s not made readable: %v", d, err)
		}
	}
}
