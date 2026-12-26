package rpc

import (
	"encoding/json"
	"math"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
)

// Wire shapes, matching what tau's RPC mode sends (rpc/testdata/tau_*.jsonl
// are recordings of it). Field order follows tau's so the output reads the
// same, though clients must not rely on order.

// response answers one command.
type response struct {
	Type    string `json:"type"` // always "response"
	Command string `json:"command"`
	Success bool   `json:"success"`
	ID      any    `json:"id,omitempty"`
	Data    any    `json:"data,omitempty"`
	Error   string `json:"error,omitempty"`
}

type modelCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

// modelWire describes a model the way Pi's frontends expect.
type modelWire struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	API           string    `json:"api"`
	Provider      string    `json:"provider"`
	BaseURL       string    `json:"baseUrl"`
	Reasoning     bool      `json:"reasoning"`
	Input         []string  `json:"input"`
	ContextWindow int       `json:"contextWindow"`
	MaxTokens     int       `json:"maxTokens"`
	Cost          modelCost `json:"cost"`
	// Type is chat, embedding or decision: a malachi extension, given when
	// get_available_models was asked for types.
	Type string `json:"type,omitempty"`
}

// defaultMaxTokens is tau's figure for a model that does not state one.
const defaultMaxTokens = 16_384

func modelOf(pc coding.ProviderConfig, model string) modelWire {
	api := pc.ModelAPI(model)
	input := []string{"text"}
	if pc.TakesImages(model) {
		input = append(input, "image")
	}
	maxTokens := defaultMaxTokens
	if pc.MaxTokens > 0 {
		maxTokens = pc.MaxTokens
	}
	return modelWire{
		ID:            model,
		Name:          model,
		API:           api,
		Provider:      pc.Name,
		BaseURL:       pc.BaseURL,
		Reasoning:     len(pc.ThinkingLevels) > 1,
		Input:         input,
		ContextWindow: pc.ContextWindowFor(model),
		MaxTokens:     maxTokens,
	}
}

// trustWire reports project trust: whether the working directory's
// instruction files are loaded, and why. Paths only, never contents, the same
// rule as coding.TrustState.TrustNotice: printing them would put unvetted
// instructions in front of the user.
type trustWire struct {
	Decision      string   `json:"decision"` // "trusted" or "untrusted"
	Pending       bool     `json:"pending"`  // withheld only because nobody has decided
	Source        string   `json:"source"`
	Path          string   `json:"path"`
	InheritedFrom string   `json:"inheritedFrom,omitempty"`
	Files         []string `json:"files"`
	Total         int      `json:"total"`
	// Changed, when pending, are the files changed or added since the
	// project was trusted ("changed <path>", "added <path>").
	Changed []string `json:"changed,omitempty"`
}

func trustOf(t coding.TrustState) trustWire {
	files := t.Resources.Files
	if files == nil {
		files = []string{}
	}
	return trustWire{
		Decision:      string(t.Decision),
		Pending:       t.Pending,
		Source:        t.Source,
		Path:          t.Path,
		InheritedFrom: t.InheritedFrom,
		Files:         files,
		Total:         t.Resources.Total,
		Changed:       t.Changed,
	}
}

// stateWire is get_state: tau's twelve keys plus projectTrust, sandbox,
// codeMode, mcp, jobs, autoCompactReserve, autoCompactThreshold, tools and
// role.
type stateWire struct {
	Model         modelWire `json:"model"`
	ThinkingLevel string    `json:"thinkingLevel"`
	IsStreaming   bool      `json:"isStreaming"`
	IsCompacting  bool      `json:"isCompacting"`
	// BackgroundCompaction is a malachi addition: a summary is being written
	// while the session takes prompts. IsCompacting stays false for it.
	BackgroundCompaction  bool    `json:"backgroundCompaction,omitempty"`
	SteeringMode          string  `json:"steeringMode"`
	FollowUpMode          string  `json:"followUpMode"`
	SessionFile           *string `json:"sessionFile"`
	SessionID             string  `json:"sessionId"`
	SessionName           *string `json:"sessionName"`
	AutoCompactionEnabled bool    `json:"autoCompactionEnabled"`
	autoCompactWire
	MessageCount        int          `json:"messageCount"`
	PendingMessageCount int          `json:"pendingMessageCount"`
	ProjectTrust        trustWire    `json:"projectTrust"`
	Sandbox             sandboxWire  `json:"sandbox"`
	CodeMode            codeModeWire `json:"codeMode"`
	PlanMode            bool         `json:"planMode"`
	Questions           bool         `json:"questions"`
	MCP                 mcpWire      `json:"mcp"`
	Jobs                []jobWire    `json:"jobs"`
	Goal                *goalWire    `json:"goal"`
	// Tools are the tools offered to the model now (-tools picks the
	// built-ins); Role the text opening the system prompt (-role), or "".
	Tools []string `json:"tools"`
	Role  string   `json:"role"`
}

// goalWire is a malachi extension to get_state, goal commands and the
// goal_changed event: the session's persistent autonomous goal, or null when
// none is set.
type goalWire struct {
	Objective   string `json:"objective"`
	Status      string `json:"status"`
	Cycles      int    `json:"cycles"`
	MaxCycles   int    `json:"maxCycles"`
	Reason      string `json:"reason,omitempty"`
	LastVerdict string `json:"lastVerdict,omitempty"`
}

func goalOf(g coding.GoalState) *goalWire {
	if !g.Exists() {
		return nil
	}
	return &goalWire{
		Objective:   g.Objective,
		Status:      string(g.Status),
		Cycles:      g.Cycles,
		MaxCycles:   g.MaxCycles,
		Reason:      g.Reason,
		LastVerdict: g.LastVerdict,
	}
}

// jobWire is a malachi extension to get_state and the jobs_changed event:
// one background job.
type jobWire struct {
	ID          int    `json:"id"`
	Command     string `json:"command"`
	Description string `json:"description,omitempty"`
	// Status is running, exited or stopped.
	Status string `json:"status"`
	// ExitCode is set once the job has exited; -1 for a signal.
	ExitCode *int   `json:"exitCode,omitempty"`
	Started  int64  `json:"startedAt"` // Unix milliseconds
	Log      string `json:"log"`
}

func jobsOf(jobs []coding.JobState) []jobWire {
	out := []jobWire{}
	for _, j := range jobs {
		w := jobWire{ID: j.ID, Command: j.Command, Description: j.Description, Status: j.Status, Started: j.Started.UnixMilli(), Log: j.Log}
		if j.Status == coding.JobExited {
			code := j.ExitCode
			w.ExitCode = &code
		}
		out = append(out, w)
	}
	return out
}

// mcpWire is a malachi extension to get_state and the mcp_changed event:
// the MCP servers configured in mcp.json and what each is doing.
type mcpWire struct {
	Config    string          `json:"config"`
	LoadError string          `json:"loadError,omitempty"`
	Servers   []mcpServerWire `json:"servers"`
}

type mcpServerWire struct {
	Name string `json:"name"`
	// Status is disabled, invalid, starting, ready, failed or stopped.
	Status   string   `json:"status"`
	Error    string   `json:"error,omitempty"`
	Command  string   `json:"command,omitempty"`
	Args     []string `json:"args"`
	Server   string   `json:"server,omitempty"`
	Version  string   `json:"protocolVersion,omitempty"`
	Tools    []string `json:"tools"`
	Readable []string `json:"readableRoots"`
	Writable []string `json:"writableRoots"`
	// Deferred servers' tools are reached from scripts, not offered
	// directly.
	Deferred bool `json:"deferred"`
	Restarts int  `json:"restarts"`
	// Stale servers restart on their next use: the sandbox changed since
	// they started, as staleReason says.
	Stale       bool   `json:"stale"`
	StaleReason string `json:"staleReason,omitempty"`
}

func mcpOf(st coding.MCPState) mcpWire {
	w := mcpWire{Config: st.Config, LoadError: st.LoadError, Servers: []mcpServerWire{}}
	orEmpty := func(v []string) []string {
		if v == nil {
			return []string{}
		}
		return v
	}
	for _, srv := range st.Servers {
		w.Servers = append(w.Servers, mcpServerWire{
			Name: srv.Name, Status: srv.Status, Error: srv.Error, Command: srv.Command, Args: orEmpty(srv.Args),
			Server: srv.Server, Version: srv.Version, Tools: orEmpty(srv.Tools),
			Readable: orEmpty(srv.Readable), Writable: orEmpty(srv.Writable),
			Deferred: srv.Deferred, Restarts: srv.Restarts, Stale: srv.Stale, StaleReason: srv.StaleReason,
		})
	}
	return w
}

// codeModeWire is a malachi extension to get_state: whether the script tool
// is offered, and what scripts have done in this session. A running
// script's calls arrive as tool_execution_update details.
type codeModeWire struct {
	Enabled    bool   `json:"enabled"`
	Mode       string `json:"mode"` // off, on, explore or strict
	Scripts    int    `json:"scripts"`
	Failed     int    `json:"failed"`
	Calls      int    `json:"calls"`
	CallErrors int    `json:"callErrors"`
}

func codeModeOf(c coding.CodeModeState) codeModeWire {
	return codeModeWire{Enabled: c.Enabled, Mode: c.Mode, Scripts: c.Scripts, Failed: c.Failed, Calls: c.Calls, CallErrors: c.CallErrors}
}

// sandboxWire is a malachi extension to get_state: what sandboxed commands
// and file tools may touch. available is false, with a reason, when the
// sandbox is on but cannot confine commands here (they then fail). weakness
// is what it cannot enforce here though it runs (an older kernel).
type sandboxWire struct {
	Enabled       bool     `json:"enabled"`
	Available     bool     `json:"available"`
	Reason        string   `json:"reason,omitempty"`
	Weakness      string   `json:"weakness,omitempty"`
	Network       bool     `json:"network"`
	Loopback      bool     `json:"loopback"`
	UnixSockets   bool     `json:"unixSockets"`
	GPU           bool     `json:"gpu"`
	PTY           bool     `json:"pty"`
	Services      []string `json:"services"`
	WritableRoots []string `json:"writableRoots"`
	// PrivatePaths (the user's home) are readable only under ReadableRoots
	// or WritableRoots; empty, everything not hidden is readable.
	PrivatePaths  []string `json:"privatePaths"`
	ReadableRoots []string `json:"readableRoots"`
	HiddenPaths   []string `json:"hiddenPaths"`
	// VMImage, set in VM mode, is the image of the Linux VM shell
	// commands run in.
	VMImage string `json:"vmImage,omitempty"`
}

func sandboxOf(st coding.SandboxState) sandboxWire {
	w := sandboxWire{
		Enabled: st.Enabled, Available: st.Unavailable == nil, Network: st.Network, Loopback: st.Loopback, UnixSockets: st.UnixSockets, GPU: st.GPU, PTY: st.PTY, Services: st.Services,
		WritableRoots: st.Writable, PrivatePaths: st.Private, ReadableRoots: st.Readable, HiddenPaths: st.Hidden,
	}
	if st.Unavailable != nil {
		w.Reason = st.Unavailable.Error()
	}
	if st.VM {
		w.VMImage = st.VMImage
	}
	if st.Enabled {
		w.Weakness = st.Weakness
	}
	if !st.Enabled {
		// Off, nothing is confined: the lists would only mislead.
		w.Network, w.Loopback, w.UnixSockets, w.GPU, w.PTY = true, false, true, true, true
		w.WritableRoots, w.PrivatePaths, w.ReadableRoots, w.HiddenPaths, w.Services = nil, nil, nil, nil, nil
	}
	for _, list := range []*[]string{&w.WritableRoots, &w.PrivatePaths, &w.ReadableRoots, &w.HiddenPaths, &w.Services} {
		if *list == nil {
			*list = []string{}
		}
	}
	return w
}

func stateOf(s *coding.Session) stateWire {
	st := s.State()
	pending := st.Steering + st.FollowUp
	if st.HeldPrompt != "" {
		pending++
	}
	var file *string
	if p := s.Path(); p != "" {
		file = &p
	}
	return stateWire{
		Model:                 modelOf(s.Provider(), s.Model()),
		ThinkingLevel:         s.ThinkingLevel(),
		IsStreaming:           st.Running,
		IsCompacting:          st.Compacting,
		BackgroundCompaction:  st.Summarizing,
		SteeringMode:          "one-at-a-time",
		FollowUpMode:          "one-at-a-time",
		SessionFile:           file,
		SessionID:             s.Harness.Config().SessionID,
		AutoCompactionEnabled: s.AutoCompactionEnabled(),
		PlanMode:              s.PlanMode(),
		Questions:             s.Questions(),
		autoCompactWire:       autoCompactOf(s),
		MessageCount:          len(s.Harness.Messages()),
		PendingMessageCount:   pending,
		ProjectTrust:          trustOf(s.TrustState()),
		Sandbox:               sandboxOf(s.Sandbox()),
		CodeMode:              codeModeOf(s.CodeMode()),
		MCP:                   mcpOf(s.MCPState()),
		Jobs:                  jobsOf(s.Jobs()),
		Goal:                  goalOf(s.Goal()),
		Tools:                 s.ToolNames(),
		Role:                  s.Role(),
	}
}

// autoCompactWire is the room automatic compaction keeps for the reply, and
// the estimated prompt size it compacts above, both as in force.
type autoCompactWire struct {
	Reserve   int `json:"autoCompactReserve"`
	Threshold int `json:"autoCompactThreshold"`
}

func autoCompactOf(s *coding.Session) autoCompactWire {
	threshold := s.AutoCompactionThreshold()
	return autoCompactWire{Reserve: s.ContextWindow() - threshold, Threshold: threshold}
}

type tokensWire struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Total      int64 `json:"total"`
}

type contextUsageWire struct {
	Tokens        int64   `json:"tokens"`
	ContextWindow int     `json:"contextWindow"`
	Percent       float64 `json:"percent"`
}

// statsWire is get_session_stats, summed over the transcript.
type statsWire struct {
	SessionFile       *string          `json:"sessionFile"`
	SessionID         string           `json:"sessionId"`
	UserMessages      int              `json:"userMessages"`
	AssistantMessages int              `json:"assistantMessages"`
	ToolCalls         int              `json:"toolCalls"`
	ToolResults       int              `json:"toolResults"`
	TotalMessages     int              `json:"totalMessages"`
	Tokens            tokensWire       `json:"tokens"`
	Cost              float64          `json:"cost"`
	ContextUsage      contextUsageWire `json:"contextUsage"`
	// TypedCost is what the embed and decide commands have cost in this
	// session, which the cost limit also caps: a malachi extension, left out while 0.
	TypedCost float64 `json:"typedCost,omitempty"`
	// ScriptCost is what scripts' llm, agent and decide calls have cost, and
	// TotalCost everything the session has: Cost, which counts only the
	// replies still in the transcript, those compaction replaced, scripts,
	// summaries, goal reviews and TypedCost. Extensions too, left out while 0.
	ScriptCost float64 `json:"scriptCost,omitempty"`
	TotalCost  float64 `json:"totalCost,omitempty"`
}

func statsOf(s *coding.Session) statsWire {
	msgs := s.Harness.Messages()
	out := statsWire{SessionID: s.Harness.Config().SessionID, TotalMessages: len(msgs), TypedCost: s.TypedCost()}
	spent := s.Cost()
	out.ScriptCost, out.TotalCost = spent.Scripts, spent.Total()+out.TypedCost
	if p := s.Path(); p != "" {
		out.SessionFile = &p
	}
	for _, m := range msgs {
		switch v := m.(type) {
		case *agent.UserMessage:
			out.UserMessages++
		case *agent.AssistantMessage:
			out.AssistantMessages++
			out.ToolCalls += len(v.ToolCalls())
			u := v.Usage
			out.Tokens.Input += u.Input
			out.Tokens.Output += u.Output
			out.Tokens.CacheRead += u.CacheRead
			out.Tokens.CacheWrite += u.CacheWrite
			out.Tokens.Total += u.TotalTokens
			out.Cost += u.Cost.Total
		case *agent.ToolResultMessage:
			out.ToolResults++
		}
	}
	ctx := s.ContextStats()
	window := s.ContextWindow()
	out.ContextUsage = contextUsageWire{Tokens: ctx.EffectivePrompt(), ContextWindow: window}
	if window > 0 {
		out.ContextUsage.Percent = math.Round(float64(ctx.EffectivePrompt())/float64(window)*10000) / 100
	}
	return out
}

// eventJSON encodes one event from Session.Subscribe. agent_end gains the
// willRetry field that tau's session-level agent_end carries; malachi never
// retries a finished run, so it is always false.
func eventJSON(e any) ([]byte, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if sc, ok := e.(coding.SandboxChangedEvent); ok {
		// A malachi extension carrying the sandbox as get_state reports it.
		return json.Marshal(map[string]any{"type": "sandbox_changed", "sandbox": sandboxOf(sc.State)})
	}
	if mc, ok := e.(coding.MCPChangedEvent); ok {
		return json.Marshal(map[string]any{"type": "mcp_changed", "mcp": mcpOf(mc.State)})
	}
	if cc, ok := e.(coding.CodeModeChangedEvent); ok {
		return json.Marshal(map[string]any{"type": "code_mode_changed", "codeMode": codeModeOf(cc.State)})
	}
	if pc, ok := e.(coding.PlanModeChangedEvent); ok {
		return json.Marshal(map[string]any{"type": "plan_mode_changed", "planMode": pc.Enabled})
	}
	if jc, ok := e.(coding.JobsChangedEvent); ok {
		return json.Marshal(map[string]any{"type": "jobs_changed", "jobs": jobsOf(jc.State)})
	}
	if gc, ok := e.(coding.GoalChangedEvent); ok {
		return json.Marshal(map[string]any{"type": "goal_changed", "goal": goalOf(gc.State)})
	}
	if ws, ok := e.(coding.WorkspaceSyncedEvent); ok {
		return json.Marshal(map[string]any{"type": "workspace_synced", "applied": nonNil(ws.Applied), "commits": ws.Commits,
			"held": nonNil(ws.Held), "heldCommits": ws.HeldCommits, "kept": ws.Kept})
	}
	if vn, ok := e.(coding.VMNoticeEvent); ok {
		return json.Marshal(map[string]any{"type": "vm_notice", "text": vn.Text})
	}
	if ne, ok := e.(coding.NetworkEvent); ok {
		// A malachi extension: a connection from the VM, or a request its
		// proxy read.
		b, err := json.Marshal(ne.Event)
		if err != nil {
			return nil, err
		}
		return append([]byte(`{"type":"network",`), b[1:]...), nil
	}
	if gc, ok := e.(coding.GitHooksChangedEvent); ok {
		return json.Marshal(map[string]any{"type": "git_hooks_changed", "repo": gc.Repo, "changes": gc.Changes})
	}
	if pf, ok := e.(coding.ProjectFilesChangedEvent); ok {
		return json.Marshal(map[string]any{"type": "project_files_changed", "dir": pf.Dir, "changes": pf.Changes})
	}
	if _, ok := e.(*agent.AgentEndEvent); ok {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		fields["willRetry"] = json.RawMessage("false")
		return json.Marshal(fields)
	}
	return raw, nil
}

// nonNil is s, or an empty slice for nil, so JSON says [] rather than null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
