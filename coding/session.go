package coding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/agent/session"
	"github.com/ddombrow/malachi/ai/openai"
	"github.com/ddombrow/malachi/egress"
	"github.com/ddombrow/malachi/sandbox"
)

// Options configure Open.
type Options struct {
	Cwd      string
	Home     string    // default Home()
	Settings *Settings // default LoadSettings(Home)
	// Model is a "provider/model" or "model" reference; empty uses the
	// resumed session's model, then settings defaults.
	Model         string
	ThinkingLevel string
	Continue      bool   // resume the newest session for Cwd
	Resume        string // resume a session by path or name prefix
	NoSession     bool   // keep the session in memory only
	// Provider, when set, is used instead of constructing one from the
	// resolved provider config (tests and embedding).
	Provider agent.Provider
	// Trust overrides project trust for this run only: "yes" to load the
	// working directory's instruction files, "no" to withhold them. Empty
	// defers to the saved decision and then to the configured policy.
	Trust string
	// Sandbox overrides the sandbox setting for this run: "on" or "off".
	// Empty uses settings (on by default).
	Sandbox string
	// Network overrides the sandbox's network setting: "on" or "off".
	// Empty uses settings (off by default).
	Network string
	// Loopback overrides private loopback access: "on" or "off".
	// Empty uses settings (off by default).
	Loopback string
	// VMVolumes choose whose volumes the VM gets in VM mode (a key in
	// place of the project), and what a new one starts from.
	VM VMOptions
	// CodeMode is the code mode the session opens in: CodeModeOff,
	// CodeModeOn, CodeModeExplore or CodeModeStrict. Empty uses settings.
	CodeMode string
	// PlanMode, when set, opens the session in plan mode or out of it; nil
	// uses Settings.PlanMode. See Session.SetPlanMode.
	PlanMode *bool
	// Limits bound each run of the session; see RunLimits. Frontends decide
	// whether settings' limits apply: print and RPC modes use them.
	Limits RunLimits
	// Goal, when non-empty, opens the session with this persistent goal active
	// (replacing any goal replayed from a resumed session). GoalMaxCycles caps
	// its continuation cycles when positive.
	Goal          string
	GoalMaxCycles int

	// Tools names the built-in tools to offer: read, grep, glob, bash,
	// fetch, edit, write, jobs, git, llm, agent, decide and question, the last
	// five only to scripts. Nil offers them all. The script tool and MCP servers'
	// tools are not built-ins: the code mode and mcp.json decide those, and
	// a script can call only the tools offered. An embedder that is not a
	// coding agent uses it, with Role, to leave out the tools that touch
	// files or run commands.
	Tools []string
	// Role replaces the paragraph that opens the system prompt, which
	// describes a coding assistant. The tools, MCP servers and guidelines
	// still follow it.
	Role string
	// Answer, when set, has the agent hand back its result as data that
	// fits a schema, through a tool that ends the run; see AnswerSpec and
	// Session.Answer.
	Answer *AnswerSpec
	// Questions says somebody answers the agent's questions: scripts then
	// get a tool to ask them (see QuestionEvent and SetQuestions). Leave it
	// off where nobody would, or the agent waits forever.
	Questions bool
	// Unattended tells the model that nobody can answer it, so it settles
	// open choices itself and says how.
	Unattended bool
	// Skills, when set, decides the session's skills from the ones found:
	// it may drop some, or add the embedder's own (any Source). Returning
	// nil turns skills off. Each skill's directory becomes readable to
	// commands, so the model can read it.
	Skills func(found []Skill) []Skill

	// NoMCP starts no MCP servers: mcp.json is not read and
	// ExtraMCPServers are ignored, so the tools offered are only the
	// built-ins Tools names (and code mode's script tool). A manager handed
	// over by Reopen keeps its own.
	NoMCP bool
	// ExtraMCPServers are servers added to mcp.json's for this session, such
	// as the ones an ACP client passes. They get mcp.json's rules; on a name
	// clash mcp.json wins. A manager handed over by Reopen keeps its own.
	ExtraMCPServers map[string]MCPServerConfig

	// mcp is a running MCP manager handed over by the session this one
	// replaces (Reopen).
	mcp *MCPManager
	// jobs are the background jobs of the session this one replaces, which
	// carry on under the new one.
	jobs *jobManager
	// git is the replaced session's watch on what git runs, so a change
	// made just before /new is still reported.
	git *gitWatch
	// trustFiles are what a yes carried by Reopen as Trust was for (see
	// TrustState.bound), and trustSession says it was the session's own.
	trustFiles    map[string]string
	scriptModel   *string // SetScriptModel's, carried by Reopen
	decisionModel *string // SetDecisionModel's, likewise
	trustSession  bool
	// work is the replaced session's clone of the project, in VM mode.
	work *workspace
}

// Session is the coding-agent environment around a Harness: tools rooted at
// a cwd, the assembled system prompt, provider/model selection, and push-based
// persistence to an append-only session file.
//
// Port of the core of tau_coding/session.py (CodingSession).
type Session struct {
	Harness *agent.Harness

	mu          sync.Mutex
	cwd         string
	home        string
	settings    *Settings
	provider    ProviderConfig
	model       string
	thinking    string
	file        *session.File // nil when NoSession
	sandboxSet  string        // Options.Sandbox, carried across Reopen
	networkSet  string        // Options.Network or the last SetNetwork, likewise
	loopbackSet string        // Options.Loopback, carried across Reopen

	// sbMu guards the sandbox policy, which tools read as they run; it is
	// separate from mu so a tool never waits on session bookkeeping.
	sbMu    sync.Mutex
	sandbox sandbox.Policy
	// netHosts and credentials are what the VM's proxy allows and adds
	// (egress.go), from settings.
	netHosts    []string
	credentials []egress.Credential
	spillDir    string // full output of truncated commands; removed on Close
	// planMode is whether plan mode is on; planTmp is the private temp
	// directory it writes to, and planRoots what it keeps readable. See
	// planmode.go.
	planMode  bool
	planTmp   string
	planRoots []string
	codeMode  codeModeCounter
	// scriptModelSet is what scripts' model calls use, "" for the session's
	// model: Settings.ScriptModel or the last SetScriptModel.
	scriptModelSet string
	// decisionModelSet is what scripts' decide calls ask, "" for no decide
	// tool: Settings.DecisionModel or the last SetDecisionModel.
	decisionModelSet string
	// decisionMu is held by SetDecisionModel throughout, so one that switches
	// models cannot slip into one turning them off. Taken before runMu and mu.
	decisionMu sync.Mutex
	// scriptProviders are the providers of Settings.ScriptModels used so
	// far, by "provider/model"; see scriptProvider.
	scriptProviders map[string]agent.Provider
	mcp             *MCPManager
	jobs            *jobManager // background jobs; nil once handed to a reopened session
	git             *gitWatch   // what git runs outside the sandbox; see gitwatch.go
	// work is the clone of the project the session works on in VM mode,
	// and toolCwd the clone's counterpart of cwd, where tools work; see
	// workspace.go. Without VM mode, work is nil and toolCwd is cwd.
	work    *workspace
	toolCwd string
	// toReal turns the clone's paths into the project's. It is set once,
	// so a background read may use it while Reopen hands work over.
	toReal     func(string) string
	header     []*session.Entry
	persistErr error
	diag       *Diagnostics
	unsub      func()
	trims      *trimLog
	preparer   *codingContextPreparer
	ctxSampler *ctxSampler
	// trust records whether the working directory's instruction files were
	// folded into the system prompt.
	trust TrustState
	// contextFiles are the instruction files as they were when trust was
	// decided. The prompt is built from these and never from the disk again:
	// it is rebuilt during a session (plan mode, code mode), and a file that
	// came or changed since, by a command or a pull, is one nobody has
	// trusted.
	contextFiles []ContextFile
	// TrustOverride is a decision made for this run only, carried across a
	// reopen so /new does not silently ask again.
	TrustOverride string
	// system and tools are kept so a request can be sized locally, without
	// sending one, before the provider has reported any usage.
	system string
	// tools are baseTools plus the tools of MCP servers offered directly,
	// which change as servers start; toolsMu guards them.
	toolsMu   sync.Mutex
	tools     []*agent.Tool
	baseTools []*agent.Tool
	// coreTools are the built-in tools before code mode is applied, and
	// toolOpts their options, so the code mode can change while it runs.
	coreTools []*agent.Tool
	// toolNames and role are Options.Tools and Options.Role, kept so a
	// session that replaces this one (Reopen) offers the same.
	toolNames []string
	role      string
	// desk holds the question the agent has put to the user; see question.go.
	desk questionDesk
	// unattended is Options.Unattended.
	unattended bool
	// baseAnswer is Options.Answer's tool: what a run asks for unless its
	// RunOptions say otherwise.
	baseAnswer *answerState
	// answerMu guards answer, the spec in force for the latest run (or the
	// next, before any), and answerVal, the answer that run gave. It is
	// taken last, after any other lock.
	answerMu  sync.Mutex
	answer    *answerState
	answerVal json.RawMessage
	// goalOpMu serializes goal state transitions end-to-end (FSM step, prompt
	// refresh, session-file persistence, and event emission) so concurrent
	// PauseGoal/ClearGoal and review verdicts can never persist or emit out
	// of order. goalMu is a leaf lock inside goalOpMu for fast state reads
	// (including from buildPrompt under s.mu).
	goalOpMu sync.Mutex
	goalMu   sync.Mutex
	goalFSM  goalMachine
	// skills are the session's skills, skillFilter Options.Skills, and
	// skillRoots the readable roots added for them (and only for them).
	skills      SkillsState
	skillFilter func([]Skill) []Skill
	skillRoots  []string
	toolOpts    ToolOptions
	// persisted maps messages to the session entries they were written as, so
	// a compaction can record where its retained tail begins.
	persisted []persistedMessage
	// runtime is the provider the session actually talks to, which may have
	// been injected rather than built from configuration. A summarisation must
	// use the same one, or an embedded session would summarise through a
	// different provider than it converses with.
	runtime agent.Provider
	// bus delivers agent and session events to Subscribe listeners.
	bus *eventBus

	// Run state; see run.go. runMu guards these and nothing else. It comes
	// first: never take it while holding mu, toolsMu, another of the session's
	// locks or the harness's. It is never held across a call to a listener or
	// a model, and into the harness only for the methods that take just the
	// harness's own lock: its queue (Steer, FollowUp, Queued), and its
	// messages when placeSummaryLocked swaps in a summary, which also takes
	// mu and writes the session file, so that no run can start halfway.
	// Queueing and settling decide under runMu so a
	// message cannot be queued to a run that has just settled. A run's
	// AgentSettledEvent is published under it too, which only queues the
	// event (bus.mu, never a listener), so a frontend that sees the session
	// idle finds the settle already queued.
	runMu      sync.Mutex
	running    bool
	compacting bool
	// changing is set while a setter (SetPlanMode, SetCodeMode, ...) changes
	// the session; no run or compaction starts meanwhile. See claimChange.
	changing bool
	// execCancel stops the command Exec runs, while one does; no run,
	// compaction or setter starts meanwhile.
	execCancel context.CancelFunc
	// vmOptions are Options.VMVolumes, kept for Reopen.
	vmOptions    VMOptions
	held         string
	runCancel    context.CancelFunc
	runCtx       context.Context // the run in progress, as startRunLocked made it
	runAborted   bool            // set by Abort under runMu before runCancel executes
	runStopTimer func() bool     // disarms Timeout's AfterFunc before settlement
	runTimerDone chan struct{}   // closed after Timeout's callback cancels runCtx
	limits       RunLimits
	// typed is what embed and decide calls have cost, against limits'
	// MaxCostUSD.
	typed typedSpend
	// cost is what the session's other model calls have cost.
	cost costMeter
	// budget tracks the run in progress against limits; nil when no run is
	// in progress or no limit is set. Set and cleared under runMu.
	budget         atomic.Pointer[runBudget]
	compactCancel  context.CancelFunc
	autoCompactOff bool
	// summary is the summary being written in the background, or written and
	// waiting for the run in progress to reach a point where it can be put
	// in place; see background.go.
	summary *backgroundSummary
	// summaryHeldTurns keeps a run from starting one between its turns, and
	// summaryHeldRun at its end too, after one failed or was cancelled.
	summaryHeldTurns, summaryHeldRun bool
	// summaryHeldAhead keeps a run from preparing another ahead of the
	// threshold after one it prepared failed.
	summaryHeldAhead bool
	// runWaits is set for a run whose caller waits for all its work, a
	// summary included.
	runWaits bool
	// autoCompactReserve is the reserve automatic compaction keeps below the
	// window, from the settings or SetAutoCompactReserve. 0 is the default.
	autoCompactReserve int
	lastQueue          string
	// sizes caches message sizes for the context estimate; see messageSizes.
	sizes messageSizes
	// life is cancelled by Close: work the session starts on its own, such
	// as a prompt held through a compaction, ends with the session.
	life       context.Context
	lifeCancel context.CancelFunc
	// hooks lets tests act inside the run lifecycle's windows; nil outside
	// tests.
	hooks *runHooks
	// sessionID is the routing and prompt-cache hint the loop sends. Anything
	// else calling the provider directly has to send it too: a gateway that
	// requires the header answers 400 when it is missing.
	sessionID string
}

// persistedMessage is one message and the entry id it was written as.
type persistedMessage struct {
	message agent.Message
	entryID string
}

// ID is the conversation's id: the session file's name without .jsonl, or
// a random id for a session kept in memory. Resuming by it finds the file.
func (s *Session) ID() string { return s.sessionID }

// SessionsDir returns the directory holding cwd's sessions, named like tau's
// project session directories: a readable slug plus a short path digest.
func SessionsDir(home, cwd string) string {
	abs, _ := filepath.Abs(cwd)
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(home, "sessions", slugify(abs)+"-"+hex.EncodeToString(sum[:])[:6])
}

var slugUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func slugify(path string) string {
	parts := strings.Split(path, string(filepath.Separator))
	if h, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(h, path); err == nil && !strings.HasPrefix(rel, "..") {
			parts = append([]string{"home"}, strings.Split(rel, string(filepath.Separator))...)
		}
	}
	var out []string
	for _, p := range parts {
		if p = strings.ToLower(strings.Trim(slugUnsafe.ReplaceAllString(p, "-"), ".-_")); p != "" {
			out = append(out, p)
		}
	}
	slug := strings.Join(out, "-")
	if len(slug) > 72 {
		slug = strings.TrimLeft(slug[len(slug)-72:], "-")
	}
	if slug == "" {
		return "project"
	}
	return slug
}

func newSessionPath(dir string) string {
	return filepath.Join(dir, time.Now().UTC().Format("2006-01-02T15-04-05")+"_"+session.NewID()[:8]+".jsonl")
}

// Open builds a coding session, resuming one if requested.
func Open(opts Options) (_ *Session, err error) {
	opened := false
	switch strings.ToLower(strings.TrimSpace(opts.Trust)) {
	case "", "yes", "no":
		if opts.Trust != "" {
			opts.Trust = strings.ToLower(strings.TrimSpace(opts.Trust))
		}
	default:
		return nil, fmt.Errorf("trust must be \"yes\" or \"no\", not %q", opts.Trust)
	}
	if opts.Cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		opts.Cwd = wd
	}
	cwd, err := filepath.Abs(opts.Cwd)
	if err != nil {
		return nil, err
	}
	if opts.Home == "" {
		opts.Home = Home()
	}
	if opts.Settings == nil {
		if opts.Settings, err = LoadSettings(opts.Home); err != nil {
			return nil, err
		}
	}
	if err := opts.Limits.validate(); err != nil {
		return nil, err
	}
	if opts.GoalMaxCycles < 0 {
		return nil, fmt.Errorf("goal max cycles cannot be negative: %d", opts.GoalMaxCycles)
	}
	if err := opts.VM.check(); err != nil {
		return nil, err
	}
	s := &Session{cwd: cwd, home: opts.Home, settings: opts.Settings, diag: NewDiagnostics(opts.Home), limits: opts.Limits, vmOptions: opts.VM}

	// Pick the session file and replay it.
	var state session.State
	dir := SessionsDir(opts.Home, cwd)
	switch {
	case opts.NoSession:
	case opts.Resume != "":
		path, err := session.Find(dir, opts.Resume)
		if err != nil {
			return nil, err
		}
		if s.file, state, err = loadSession(path); err != nil {
			return nil, err
		}
	case opts.Continue:
		path, err := session.Latest(dir)
		if errors.Is(err, fs.ErrNotExist) {
			s.file = session.NewFile(newSessionPath(dir))
			break
		}
		if err != nil {
			return nil, err
		}
		if s.file, state, err = loadSession(path); err != nil {
			return nil, err
		}
	default:
		s.file = session.NewFile(newSessionPath(dir))
	}
	if s.file != nil {
		s.cost.add(costOf(s.file.Entries()))
	}
	// Trust is resolved before the prompt is built: untrusted project
	// instructions must never reach the system prompt, not even briefly. A
	// session's own decision applies only to a Malachi-managed session for that
	// same working directory, and only when a command-line override or global
	// always/never policy is absent.
	trustOverride := opts.Trust
	sessionTrust := opts.trustSession && opts.Trust != ""
	// bound are the files a session's yes was for (nil: any), and holds
	// only while they are unchanged.
	bound := opts.trustFiles
	managedSession := s.file != nil && withinPath(canonicalPath(s.file.Path()), canonicalPath(dir))
	if trustOverride == "" && managedSession && opts.Settings.TrustPolicyOrDefault() == TrustAsk &&
		state.Cwd != "" && canonicalPath(state.Cwd) == canonicalPath(cwd) {
		switch state.TrustDecision {
		case string(TrustTrusted):
			trustOverride, sessionTrust, bound = "yes", true, state.TrustFiles
		case string(TrustUntrusted):
			trustOverride, sessionTrust = "no", true
		}
	}
	s.TrustOverride = trustOverride
	s.trust = ResolveTrust(opts.Home, cwd, opts.Settings.TrustPolicyOrDefault(), trustOverride)
	if changed := changesSince(bound, s.trust.Resources.Digests); bound != nil && s.trust.Trusted() && len(changed) > 0 {
		// Changed since the session said yes: what the saved decisions
		// say, or the question again.
		s.TrustOverride, sessionTrust = "", false
		s.trust = ResolveTrust(opts.Home, cwd, opts.Settings.TrustPolicyOrDefault(), "")
		if s.trust.Pending && len(s.trust.Changed) == 0 {
			s.trust.Changed = changed
		}
	}
	if sessionTrust && !s.trust.Resources.Empty() {
		s.trust.Source = "session"
	}

	// Explicit flags win over the resumed session, which wins over settings.
	ref := opts.Model
	if ref == "" && state.Model != "" {
		ref = state.Provider + "/" + state.Model
		if state.Provider == "" {
			ref = state.Model
		}
	}
	pc, model, err := opts.Settings.ResolveModel(ref)
	if err != nil {
		return nil, err
	}
	provider := opts.Provider
	if provider == nil {
		if provider, err = pc.NewProvider(model); err != nil {
			return nil, err
		}
	}
	level := opts.ThinkingLevel
	if level == "" {
		level = state.ThinkingLevel
	}
	if level == "" {
		level = opts.Settings.ThinkingLevel
	}
	s.provider, s.model, s.thinking = pc, model, pc.ValidThinking(level)

	// A stable per-conversation id: the session file name, or a random id
	// for in-memory sessions. Providers use it for routing/prompt caching.
	sessionID := session.NewID()
	if s.file != nil {
		sessionID = strings.TrimSuffix(filepath.Base(s.file.Path()), ".jsonl")
	}
	s.sessionID = sessionID
	// Spill files belong to this Session value, not the conversation: a
	// reopened conversation gets its own directory, so closing the old value
	// never deletes files the new one points at.
	sweepSpillMaybe(spillRoot(), time.Now())
	s.spillDir = filepath.Join(spillRoot(), sessionID+"-"+session.NewID()[:8])
	s.skillFilter = opts.Skills
	s.contextFiles = LoadContextFiles(s.home, s.cwd, s.trust.Trusted())
	s.skills = s.findSkills()
	s.skillRoots = skillRoots(s.skills.Skills)
	sandboxFor := func(dir string) (sandbox.Config, error) {
		c := opts.Settings.SandboxConfig(dir, opts.Home)
		addRepoRoots(&c, dir)
		c.Readable = append(c.Readable, s.skillRoots...)
		return c, applySandboxOverrides(&c, opts.Sandbox, opts.Network, opts.Loopback)
	}
	sbCfg, err := sandboxFor(cwd)
	if err != nil {
		return nil, err
	}
	s.toolCwd, s.toReal = cwd, func(p string) string { return p }
	if sbCfg.VM && !sbCfg.Disabled && !sbCfg.VMInPlace {
		// In VM mode the session works on a clone of the project, under
		// the same rules as the project would be.
		if s.work, err = openWorkspace(opts.work, cwd, sandbox.Build(sbCfg).Hidden, opts.Settings); err != nil {
			return nil, err
		}
		if s.work != opts.work {
			// A clone made for a session that fails to open is nobody's.
			defer func() {
				if !opened {
					_ = os.RemoveAll(s.work.dir)
				}
			}()
		}
		s.toolCwd = s.work.toClone(cwd)
		s.toReal = s.work.toReal
		if sbCfg, err = sandboxFor(s.toolCwd); err != nil {
			return nil, err
		}
	}
	s.sandboxSet, s.networkSet, s.loopbackSet, s.sandbox = opts.Sandbox, opts.Network, opts.Loopback, sandbox.Build(sbCfg)
	switch {
	case s.work != nil:
		s.work.configureVM(&s.sandbox, opts.Settings, opts.VM)
	case s.sandbox.VM && s.sandbox.VMInPlace:
		configureInPlace(&s.sandbox, cwd, opts.Settings, opts.VM)
	}
	toolOpts := opts.Settings.ToolOptions()
	var standIns []string
	if s.credentials, standIns, err = opts.Settings.credentials(); err != nil {
		return nil, err
	}
	if s.sandbox.VM {
		s.sandbox.VMEnv = standIns
	}
	s.netHosts = toolOpts.FetchHosts
	toolOpts.SpillDir = s.spillDir
	toolOpts.Sandbox = s.sandboxPolicy
	toolOpts.planTemp = s.planTempDir
	s.planTmp, s.planRoots = planTempDirFor(s.spillDir), planRootsOf(s.toolCwd)
	s.planMode = opts.Settings.PlanMode
	if opts.PlanMode != nil {
		s.planMode = *opts.PlanMode
	}
	if s.planMode {
		if err := os.MkdirAll(s.planTmp, 0o700); err != nil {
			return nil, fmt.Errorf("cannot make plan mode's temp directory: %w", err)
		}
	}
	// Background jobs carry over from the session this one replaces, as MCP
	// servers do: a /new should not stop the dev server.
	s.jobs = opts.jobs
	if s.jobs == nil {
		s.jobs = newJobManager(filepath.Join(spillRoot(), "jobs-"+session.NewID()[:8]))
	}
	toolOpts.jobs = s.jobs
	s.jobs.vms.store = vmStore(s.home)
	s.jobs.bind(nil) // until the session can report events
	tools, err := offeredTools(s.wrapTools(CodingTools(s.toolCwd, toolOpts)), opts.Tools)
	if err != nil {
		return nil, err
	}
	s.toolNames, s.role = slices.Clone(opts.Tools), opts.Role
	s.desk.enabled, s.unattended = opts.Questions, opts.Unattended
	if s.baseAnswer, err = s.newAnswer(opts.Answer); err != nil {
		return nil, err
	}
	s.answer = s.baseAnswer
	// MCP servers carry over from the session this one replaces, so a /new
	// or resume does not restart them; otherwise they start once the
	// session is ready, in the background.
	mode := opts.Settings.CodeModeSetting()
	if opts.CodeMode != "" {
		if !slices.Contains(codeModes, opts.CodeMode) {
			return nil, fmt.Errorf("code mode must be one of %s, not %q", strings.Join(codeModes, ", "), opts.CodeMode)
		}
		mode = opts.CodeMode
	}
	codeMode := mode != CodeModeOff
	s.git = opts.git
	if s.git == nil {
		// In VM mode these files are held, not watched: none of the VM's
		// changes reach the project unseen.
		var watched []string
		if s.work == nil {
			watched = append(slices.Clone(DefaultHeldPaths), opts.Settings.Sandbox.VMHeldPaths...)
		}
		s.git = newGitWatch(cwd, watched)
	}
	s.git.bind(s.filesChanged)
	freshMCP := opts.mcp == nil
	s.mcp = opts.mcp
	if freshMCP {
		var cfg MCPConfig
		var err error
		if !opts.NoMCP {
			cfg, err = LoadMCPConfig(s.home)
			cfg = cfg.with(opts.ExtraMCPServers)
		}
		s.mcp = newMCPManager(cfg, err, s.toolCwd, toolOpts, s.sandboxPolicy, s.diag)
	}
	s.mcp.bind(s.sandboxPolicy, nil, codeMode)
	s.mcp.setReadOnly(s.planMode)
	s.coreTools, s.toolOpts = tools, toolOpts
	s.codeMode.setMode(mode)
	s.scriptModelSet = strings.TrimSpace(opts.Settings.ScriptModel)
	if opts.scriptModel != nil {
		s.scriptModelSet = *opts.scriptModel
	}
	s.decisionModelSet = strings.TrimSpace(opts.Settings.DecisionModel)
	if opts.decisionModel != nil {
		s.decisionModelSet = *opts.decisionModel
	}
	tools = s.toolsFor(mode)
	s.trims = &trimLog{}
	s.preparer = newCodingContextPreparer(s.trims, opts.Settings.TrimToolOutput)
	s.autoCompactReserve = opts.Settings.AutoCompactReserveTokens
	s.runtime = provider
	s.baseTools = tools
	s.tools = append(slices.Clip(tools), s.mcp.AgentTools(false)...)
	initialGoal := goalFromRecord(state.Goal)
	goalSetOnOpen := false
	if goalText := strings.TrimSpace(opts.Goal); goalText != "" {
		initialGoal = GoalState{
			Objective: goalText,
			Status:    GoalActive,
			Cycles:    0,
			MaxCycles: s.resolveGoalMaxCycles(opts.GoalMaxCycles),
		}
		goalSetOnOpen = true
	}
	s.goalFSM = newGoalMachine(initialGoal)
	s.system = s.buildPrompt(tools)
	s.Harness = agent.NewHarness(agent.HarnessConfig{
		Provider:        provider,
		Model:           model,
		System:          s.system,
		Tools:           s.tools,
		ThinkingLevel:   s.thinking,
		SessionID:       sessionID,
		PrepareRequest:  s.preparer.prepare,
		RecoverOverflow: s.recoverOverflow,
		RetryStream:     s.retryStream,
		History:         s.betweenTurns,
		Budget:          func() agent.BudgetDecision { return s.budget.Load().decide() },
		BeforeToolCall: func(ctx context.Context, c *agent.ToolCall) (bool, string) {
			return s.budget.Load().allowTool(ctx, c)
		},
	}, state.Messages)
	// Messages replayed from disk are already persisted. Recording their entry
	// ids lets a compaction of a resumed session name where its retained tail
	// begins; without them it would look unpersisted and replay would drop it.
	for i, m := range state.Messages {
		if id := state.EntryIDs[i]; id != "" {
			s.persisted = append(s.persisted, persistedMessage{message: m, entryID: id})
		}
	}

	if s.file != nil {
		if !s.file.Exists() {
			s.header = []*session.Entry{session.NewSessionInfo(cwd, "")}
		}
		// Record the effective model and level whenever they differ from
		// what the file last said.
		if state.Model != model || state.Provider != pc.Name {
			s.header = append(s.header, session.NewModelChange(pc.Name, model))
		}
		if state.ThinkingLevel != s.thinking {
			s.header = append(s.header, session.NewThinkingLevelChange(s.thinking))
		}
		if s.TrustOverride != "" && state.TrustDecision != string(s.trust.Decision) {
			s.header = append(s.header, session.NewTrustChange(string(s.trust.Decision), s.trust.bound()))
		}
		if goalSetOnOpen {
			s.header = append(s.header, session.NewGoalChange(s.Goal().toRecord()))
		}
		s.unsub = s.Harness.Subscribe(s.persist)
	}
	sessionPath := ""
	if s.file != nil {
		sessionPath = s.file.Path()
	}
	s.diag.Bind(sessionPath, pc.Name, model)
	// Diagnostics follow every run, including in-memory sessions that have
	// no file to record a failure in.
	s.Harness.Subscribe(s.diag.observer(""))
	// Measurement follows the same stream, in the same dispatch, so the
	// preparer's byte count belongs to the request the usage describes.
	s.ctxSampler = newCtxSampler()
	s.Harness.Subscribe(s.observeContext)
	// The run's budget and the session count what each reply says it cost.
	s.Harness.Subscribe(func(e agent.Event) {
		if end, ok := e.(*agent.MessageEndEvent); ok {
			if a, ok := end.Message.(*agent.AssistantMessage); ok {
				s.budget.Load().addUsage(a.Usage)
				s.cost.add(SessionCost{Main: a.Usage.Cost.Total})
			}
		}
	})
	// Frontends hear about agent events last, through the session's own
	// queue, after persistence and measurement have run.
	s.bus = newEventBus()
	s.Harness.Subscribe(func(e agent.Event) {
		s.bus.publish(e)
		// The harness takes queued messages off the queue as it injects them;
		// report the change, after the message itself.
		if end, ok := e.(*agent.MessageEndEvent); ok {
			if _, isUser := end.Message.(*agent.UserMessage); isUser {
				s.emitQueue()
			}
		}
	})
	s.life, s.lifeCancel = context.WithCancel(context.Background())
	// A provider handed in (tests, embedders) is not the configured endpoint,
	// so its model list says nothing about it.
	if opts.Provider == nil {
		s.prefetchModels()
	}
	// Anything that runs a command or writes a file may have changed what
	// git runs: look after each tool call, and when a job starts or ends.
	s.Harness.Subscribe(func(e agent.Event) {
		if _, ok := e.(*agent.ToolExecutionEndEvent); ok {
			s.checkGit(false)
		}
	})
	s.mcp.bind(s.sandboxPolicy, s.mcpChanged, codeMode)
	s.jobs.bind(s.jobsChanged)
	s.jobs.bindVM(s.egressRules, s.netEvent, s.vmNoticeEvent)
	if freshMCP {
		s.mcp.startAll()
	}
	// A resumed session is already large, and the gauge that exists to say so
	// used to stay blank until the first reply arrived. Size it locally now,
	// once the sampler it feeds exists.
	s.estimateContext()
	opened = true
	return s, nil
}

func loadSession(path string) (*session.File, session.State, error) {
	f, err := session.Load(path)
	if err != nil {
		return nil, session.State{}, err
	}
	return f, session.Replay(session.BranchPath(f.Entries(), f.TipID())), nil
}

// RecoveryNotice says that the resumed session file ended in an entry cut
// short by an interrupted write, which was dropped; "" otherwise. Frontends
// show it once, as they open the session.
func (s *Session) RecoveryNotice() string {
	if s.file == nil {
		return ""
	}
	size, savedAs := s.file.Torn()
	if size == 0 {
		return ""
	}
	return fmt.Sprintf("The session file ended in an incomplete entry (%d bytes, likely an interrupted write); it was dropped. "+
		"It will be kept in %s when the session continues.", size, savedAs)
}

// Role is Options.Role: the text that opens the system prompt in place of
// the coding assistant's, or "".
func (s *Session) Role() string { return s.role }

// ToolNames names the tools offered to the model now: the built-ins the
// session was given (Options.Tools), the script tool, MCP servers' tools
// and the answer tool, as the next request sends them.
func (s *Session) ToolNames() []string {
	tools := s.currentTools()
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Name
	}
	return names
}

func (s *Session) buildPrompt(tools []*agent.Tool) string {
	goalText := ""
	if g := s.Goal(); g.Active() {
		goalText = g.Objective
	}
	return BuildSystemPrompt(PromptOptions{
		Cwd:          s.cwd,
		Tools:        tools,
		ContextFiles: s.contextFiles,
		Skills:       formatSkills(s.skills.Skills, skillReader(tools, s.coreTools)),
		Role:         s.role,
		Append:       s.settings.AppendSystemPrompt,
		MCPServers:   s.mcp.promptServers(),
		PlanMode:     s.PlanMode(),
		Unattended:   s.unattended,
		Goal:         goalText,
		VM:           s.sandboxPolicy().VM,
		VMInPlace:    s.sandboxPolicy().VMInPlace,
	})
}

// mcpChanged hears every change in the MCP servers: the tools offered
// follow, and frontends are told.
func (s *Session) mcpChanged() {
	s.syncMCPTools()
	s.emitMCP()
}

// emitMCP tells frontends the servers' state, when there are servers.
func (s *Session) emitMCP() {
	m := s.mcp
	if m == nil || (len(m.servers) == 0 && m.loadErr == nil) {
		return
	}
	s.emit(MCPChangedEvent{State: s.MCPState()})
}

// MCPState is the session's MCP servers as frontends show them.
type MCPState struct {
	// Config is mcp.json's path; LoadError why it could not be read.
	Config    string
	LoadError string
	Servers   []MCPServerState
}

// MCPState reports the configured MCP servers.
func (s *Session) MCPState() MCPState {
	st := MCPState{Config: filepath.Join(s.home, MCPConfigFile)}
	m := s.mcp
	if m == nil {
		return st
	}
	if m.loadErr != nil {
		st.LoadError = m.loadErr.Error()
	}
	st.Servers = m.State()
	return st
}

// RestartMCP restarts a server at the user's asking: now, whatever its
// backoff, and under the current policy.
func (s *Session) RestartMCP(ctx context.Context, name string) error {
	if s.mcp == nil {
		return errors.New("no MCP servers")
	}
	return s.mcp.Restart(ctx, name)
}

// syncMCPTools offers the model the tools of the MCP servers offered
// directly, as their servers start, stop and change their tools. The change
// takes effect on the next run.
func (s *Session) syncMCPTools() {
	m := s.mcp
	if m == nil {
		return // handed to the session that replaced this one
	}
	tools := append(slices.Clip(s.baseTools), m.AgentTools(false)...)
	s.toolsMu.Lock()
	s.tools = tools
	s.toolsMu.Unlock()
	s.Harness.Update(func(c *agent.HarnessConfig) { c.Tools = tools })
	s.estimateContext()
}

func (s *Session) currentTools() []*agent.Tool {
	s.toolsMu.Lock()
	defer s.toolsMu.Unlock()
	return s.tools
}

// TrustParent extends a trust decision to this directory's parent, so it
// covers every sibling beneath it. Declining is refused on purpose: a refusal
// saved against a parent would silently withhold instructions from unrelated
// repositories that merely share an ancestor.
func (s *Session) TrustParent(remember bool) error {
	s.mu.Lock()
	decision := s.trust.Decision
	parent := filepath.Dir(s.cwd)
	if parent == s.cwd {
		s.mu.Unlock()
		return fmt.Errorf("cannot trust the parent of %s", s.cwd)
	}
	if decision != TrustTrusted {
		s.mu.Unlock()
		return fmt.Errorf("only trust can be shared with a parent; use /trust no for this directory")
	}
	if remember {
		if err := SetTrust(s.home, parent, TrustTrusted); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Unlock()
	// Resolve without a run override so the parent decision just saved is what
	// now applies: the user asked for something that outlives the session, and
	// the session's own decision would otherwise mask it.
	return s.trustNow(TrustTrusted, false, "")
}

// TrustState reports why project instructions were or were not loaded.
func (s *Session) TrustState() TrustState { return s.trust }

// Trust applies a decision about this directory's instruction files. With
// remember set it is saved in the per-directory trust store; otherwise it is
// saved in this session file only and restored when that session resumes.
//
// The system prompt is rebuilt either way. Trust is the difference between a
// project's instructions being part of the prompt and not, so a decision that
// did not change the prompt would be a decision that did nothing.
func (s *Session) Trust(decision TrustDecision, remember bool) error {
	if decision != TrustTrusted && decision != TrustUntrusted {
		return fmt.Errorf("unknown trust decision %q", decision)
	}
	override := ""
	if !remember {
		// A decision that is not saved lasts only as long as the session, so
		// it is held as an override rather than left to whatever is on disk.
		override = "yes"
		if decision == TrustUntrusted {
			override = "no"
		}
	}
	return s.trustNow(decision, remember, override)
}

// trustNow applies a decision and rebuilds everything derived from it.
// override is a session-scoped decision; it is empty when the decision should
// come from the saved store, which lets a newly saved parent decision take
// effect instead of being masked by the session's own.
func (s *Session) trustNow(decision TrustDecision, remember bool, override string) error {
	s.mu.Lock()
	if remember {
		if err := SetTrust(s.home, s.cwd, decision); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	if override == "" && decision == TrustTrusted {
		// A yes that outlives the session (saved, or a parent's) is for
		// the files as they are now, changed ones included.
		if err := AcceptTrust(s.home, s.cwd); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.TrustOverride = override
	s.trust = ResolveTrust(s.home, s.cwd, s.settings.TrustPolicyOrDefault(), s.TrustOverride)
	resolved := s.trust
	if override != "" && !resolved.Resources.Empty() {
		resolved.Source = "session"
		s.trust.Source = "session"
	}
	s.contextFiles = LoadContextFiles(s.home, s.cwd, s.trust.Trusted())
	s.reloadSkills()
	system := s.buildPrompt(s.baseTools)
	s.system = system
	s.mu.Unlock()

	s.Harness.Update(func(c *agent.HarnessConfig) { c.System = system })
	s.recordSetting(session.NewTrustChange(string(resolved.Decision), resolved.bound()))
	// The prompt grew or shrank, so every figure derived from it is stale.
	s.estimateContext()
	s.diag.LogTrust(resolved)
	return nil
}

// persist is the push-based persistence listener: each completed message is
// written before frontends see the event. Header entries are written lazily
// so an abandoned session leaves no file.
func (s *Session) persist(e agent.Event) {
	me, ok := e.(*agent.MessageEndEvent)
	if !ok {
		return
	}
	entry := session.NewMessageEntry(me.Message)
	if s.append(entry) {
		s.rememberEntry(me.Message, entry.ID)
	}
}

// rememberEntry records which session entry a message was written as, so a
// compaction can name the entry its retained tail begins at. Without that,
// replay could not find a tail that was already on disk when the compaction
// entry was appended.
func (s *Session) rememberEntry(m agent.Message, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.persisted = append(s.persisted, persistedMessage{message: m, entryID: id})
}

// entryIDFor names the entry a message was persisted as, or "" if it has not
// been written yet.
func (s *Session) entryIDFor(m agent.Message) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.persisted {
		if p.message == m {
			return p.entryID
		}
	}
	return ""
}

// append writes e, after any header entries still waiting for the file to
// exist, and reports whether e itself reached the disk. Callers record entry
// ids on the strength of that answer, so a failed write must never read as
// success.
func (s *Session) append(e *session.Entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return false
	}
	pending := append(s.header, e)
	s.header = nil
	var err error
	for _, entry := range pending {
		if err = s.file.Append(entry); err != nil && s.persistErr == nil {
			s.persistErr = fmt.Errorf("persist session: %w", err)
			// The session file is the one place that cannot report its own
			// failure, so send it somewhere that can.
			s.diag.LogPersistError(s.persistErr)
		}
	}
	return err == nil // err is e's, the last entry written
}

// recordSetting writes a settings-change entry now if the file exists,
// otherwise queues it with the header.
func (s *Session) recordSetting(e *session.Entry) {
	s.mu.Lock()
	if s.file == nil {
		s.mu.Unlock()
		return
	}
	if !s.file.Exists() {
		s.header = append(s.header, e)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.append(e)
}

// Diagnostics is the failure log for this session's home.
func (s *Session) Diagnostics() *Diagnostics { return s.diag }

// Trim reports the latest request-view tool-output reduction. Seq is 0 until
// trimming has fired. The saved transcript is not rewritten.
func (s *Session) Trim() TrimEvent { return s.trims.get() }

// ContextStats reports what the provider actually charged for each request,
// so the cost of tool output can be derived instead of guessed.
func (s *Session) ContextStats() ContextStats {
	stats := s.ctxSampler.get()
	stats.Window = s.ContextWindow()
	return stats
}

// observeContext records one request's measured shape.
func (s *Session) observeContext(e agent.Event) {
	end, ok := e.(*agent.MessageEndEvent)
	if !ok {
		return
	}
	m, ok := end.Message.(*agent.AssistantMessage)
	if !ok {
		return
	}
	seq := s.trims.get().Seq
	s.ctxSampler.observe(m, s.preparer.toolBytes(), seq, s.preparer.fixedBytes())
	stats := s.ctxSampler.get()
	s.diag.LogContextSample(m.Model, stats)
	// The ceiling follows the measurement: what the provider actually charged
	// for, minus what was tool output, is what is left for tool output.
	s.preparer.setBudget(s.toolOutputBudget(stats))
}

// estimateContext sizes the conversation without asking the provider. The
// measurement replaces it as soon as there is one.
func (s *Session) estimateContext() {
	prompt, toolBytes := s.refreshEstimate()
	s.diag.LogContextEstimate(prompt, toolBytes)
}

// refreshEstimate is estimateContext without the log line, for between turns.
func (s *Session) refreshEstimate() (prompt, toolBytes int64) {
	s.mu.Lock()
	system := s.system
	s.mu.Unlock()
	messages, ratio := s.Harness.Messages(), s.ctxSampler.get().Ratio
	fixed := fixedBytes(system, s.currentTools())
	prompt, toolBytes = s.sizes.estimate(fixed, messages, ratio)
	if last, was := s.ctxSampler.measured(); last != nil {
		// What the provider counted beats any estimate of the same messages.
		if since, ok := s.sizes.since(last, fixed-was, messages, ratio); ok {
			prompt = since
		}
	}
	s.ctxSampler.estimate(prompt, toolBytes)
	return prompt, toolBytes
}

// ContextWindow is the provider's context window in tokens, defaulting
// conservatively when the configuration does not say.
func (s *Session) ContextWindow() int {
	s.mu.Lock()
	pc, model := s.provider, s.model
	s.mu.Unlock()
	return pc.ContextWindowFor(model)
}

// toolOutputBudget derives the tool-output ceiling from the latest
// measurement and the provider's window.
func (s *Session) toolOutputBudget(c ContextStats) int {
	return toolOutputBudgetBytes(s.ContextWindow(), int(c.PromptTokens), int(c.ToolTokens()), c.Ratio)
}

// ForceTrim asks for the next provider request to trim tool output harder than
// the default ceiling: everything above budget bytes is replaced by a marker
// with the call's facts. A budget of 0 trims as much as possible. It
// reports whether there was anything left to trim, so a caller can say so
// instead of silently doing nothing.
func (s *Session) ForceTrim(budget int) bool {
	if budget < 0 {
		budget = 0
	}
	// The preparer learns sizes as requests go by; prime it so the answer is
	// honest even before the first request of a session.
	s.preparer.prime(s.Harness.Messages())
	return s.preparer.forceBudget(budget)
}

// SetModel switches provider/model for subsequent turns. A ref without a
// provider, which the current provider serves, stays with that provider:
// after switching to one, its models are picked by their bare ids.
func (s *Session) SetModel(ref string) error {
	if err := s.claimChange(); err != nil {
		return err
	}
	defer s.releaseChange()
	pc, model, err := s.settings.ResolveModel(s.currentProviderRef(ref))
	if err != nil {
		return err
	}
	provider, err := pc.NewProvider(model)
	if err != nil {
		return err
	}
	level := pc.ValidThinking(s.ThinkingLevel())
	s.Harness.Update(func(c *agent.HarnessConfig) {
		c.Provider, c.Model, c.ThinkingLevel = provider, model, level
	})
	s.mu.Lock()
	changedLevel := level != s.thinking
	changedModel := pc.Name != s.provider.Name || model != s.model
	s.provider, s.model, s.thinking = pc, model, level
	// Summarisation talks to the provider directly; it must follow the switch
	// or it would send the new model's name to the old endpoint.
	s.runtime = provider
	s.mu.Unlock()
	if changedModel {
		s.ctxSampler.modelChanged()
		s.estimateContext()
	}
	// Later log records describe the model the failure happened with.
	s.diag.Bind(s.Path(), pc.Name, model)
	s.recordSetting(session.NewModelChange(pc.Name, model))
	s.prefetchModels() // the new provider's windows
	if changedLevel {
		s.recordSetting(session.NewThinkingLevelChange(level))
		s.emit(ThinkingLevelChangedEvent{Level: level})
	}
	return nil
}

// currentProviderRef is ref as provider/model on the current provider when
// it names no provider and the current provider lists it (its configured
// models, or its live list once fetched), else ref: ResolveModel alone
// would look for a bare id on the default provider first.
func (s *Session) currentProviderRef(ref string) string {
	if prefix, _, ok := strings.Cut(ref, "/"); ok {
		if _, known := s.settings.ProviderConfigs()[prefix]; known {
			return ref
		}
	}
	if ref == "" {
		return ref
	}
	pc := s.Provider()
	if !pc.lists(ref) {
		return ref
	}
	return pc.Name + "/" + ref
}

// SetThinkingLevel changes the reasoning level for subsequent turns.
func (s *Session) SetThinkingLevel(level string) error {
	s.mu.Lock()
	pc := s.provider
	s.mu.Unlock()
	if len(pc.ThinkingLevels) > 0 && !slices.Contains(pc.ThinkingLevels, level) {
		return fmt.Errorf("provider %s supports thinking levels: %s", pc.Name, strings.Join(pc.ThinkingLevels, ", "))
	}
	s.Harness.Update(func(c *agent.HarnessConfig) { c.ThinkingLevel = level })
	s.mu.Lock()
	s.thinking = level
	s.mu.Unlock()
	s.recordSetting(session.NewThinkingLevelChange(level))
	s.emit(ThinkingLevelChangedEvent{Level: level})
	return nil
}

// Models returns the current provider's model ids, fetched live from the
// endpoint and cached for the process (see FetchModelInfo). If the fetch
// fails, the preset list is returned along with the error so callers can
// mention it.
func (s *Session) Models(ctx context.Context) ([]string, error) {
	return chatModels(ctx, s.Provider())
}

// chatModels lists the models pc serves that can hold a session, falling
// back to its built-in list when the endpoint lists none or fails.
func chatModels(ctx context.Context, pc ProviderConfig) ([]string, error) {
	infos, err := pc.FetchModelInfo(ctx)
	return chatModelsOf(pc, infos, err)
}

// chatModelsOf is chatModels with pc's model list, or the error fetching it.
func chatModelsOf(pc ProviderConfig, infos []openai.ModelInfo, err error) ([]string, error) {
	var ids []string
	for _, m := range infos {
		// Embedding and decision models cannot hold a session.
		if m.Chat() && !slices.Contains(pc.EmbeddingModels, m.ID) && !slices.Contains(pc.DecisionModels, m.ID) {
			ids = append(ids, m.ID)
		}
	}
	if err != nil || len(ids) == 0 {
		return pc.Models, err
	}
	return ids, nil
}

// Settings returns the settings the session was opened with.
func (s *Session) Settings() *Settings { return s.settings }

// Cwd, ProviderName, Model, ThinkingLevel report the current selection.
func (s *Session) Cwd() string { return s.cwd }

// Home is malachi's state directory, which commands cannot see.
func (s *Session) Home() string { return s.home }

func (s *Session) Provider() ProviderConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.provider
}

func (s *Session) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

func (s *Session) ThinkingLevel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.thinking
}

// Path returns the session file path, or "" for in-memory sessions.
func (s *Session) Path() string {
	if s.file == nil {
		return ""
	}
	return s.file.Path()
}

// SessionsDir returns this cwd's session directory.
func (s *Session) SessionsDir() string { return SessionsDir(s.home, s.cwd) }

// PersistError returns the first persistence failure, if any.
func (s *Session) PersistError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistErr
}

// Close detaches persistence, ends work the session started on its own, and
// stops event delivery.
func (s *Session) Close() {
	if s.unsub != nil {
		s.unsub()
	}
	s.runMu.Lock()
	execCancel := s.execCancel
	s.runMu.Unlock()
	if execCancel != nil {
		execCancel() // a command Exec runs is stopped with the session
	}
	s.lifeCancel() // first, so a summary finished now is not put in place
	s.closeSummary()
	if s.mcp != nil {
		s.mcp.Close()
	}
	if s.jobs != nil {
		s.jobs.Close()
	}
	s.git.close() // nil once handed over
	if s.work != nil {
		// What the last commands and jobs left reaches the project, or is
		// held; a clone holding changes is kept, and named.
		s.syncWorkspace()
		if kept := s.work.close(); kept != "" {
			st := s.work.state()
			s.emit(WorkspaceSyncedEvent{Held: st.Held, HeldCommits: st.Commits, Kept: kept})
			s.Flush() // the last word, before the bus closes
		}
	}
	s.bus.close()
	_ = os.RemoveAll(s.spillDir)
}

// Reopen replaces this session's state with a fresh or resumed one, keeping
// the current model unless the resumed session says otherwise. It is used by
// /new and /resume in interactive frontends.
//
// The receiver keeps working if Reopen fails; on success it is closed and
// must no longer be used.
func (s *Session) Reopen(resume string) (*Session, error) {
	if err := s.claimChange(); err != nil {
		return nil, err
	}
	defer s.releaseChange()
	opts := Options{Cwd: s.cwd, Home: s.home, Settings: s.settings, Resume: resume}
	opts.Trust = s.TrustOverride
	if s.TrustOverride != "" {
		// A yes, the session's or -trust's, is for the files as they were
		// when it was given, in the next session too.
		opts.trustFiles, opts.trustSession = s.trust.bound(), s.trust.Source == "session"
	}
	opts.Tools, opts.Role = s.toolNames, s.role
	opts.Questions, opts.Unattended = s.Questions(), s.unattended
	opts.Skills = s.skillFilter
	if s.baseAnswer != nil {
		opts.Answer = &s.baseAnswer.spec
	}
	opts.Sandbox = s.sandboxSet
	opts.VM = s.vmOptions
	s.sbMu.Lock()
	opts.Network = s.networkSet
	plan := s.planMode
	opts.PlanMode = &plan
	// The mode in effect, set by flag or switched since, carries over as
	// the network setting does.
	opts.CodeMode = s.CodeMode().Mode
	opts.Loopback = s.loopbackSet
	s.sbMu.Unlock()
	opts.Limits = s.limits
	scriptModel := s.ScriptModel()
	opts.scriptModel = &scriptModel
	decisionModel := s.DecisionModel()
	opts.decisionModel = &decisionModel
	if resume == "" {
		opts.Model = s.Provider().Name + "/" + s.Model()
		opts.ThinkingLevel = s.ThinkingLevel()
	}
	opts.mcp, opts.jobs, opts.git, opts.work = s.mcp, s.jobs, s.git, s.work
	next, err := Open(opts)
	if err != nil {
		s.mcp.bind(s.sandboxPolicy, s.mcpChanged, s.CodeMode().Enabled)
		s.jobs.bind(s.jobsChanged)
		s.jobs.bindVM(s.egressRules, s.netEvent, s.vmNoticeEvent)
		s.git.bind(s.filesChanged)
		return nil, err
	}
	s.mcp, s.jobs, s.work, s.git = nil, nil, nil, nil // handed over
	s.Close()
	return next, nil
}

// sandboxPolicy is the policy in force: plan mode's while it is on.
func (s *Session) sandboxPolicy() sandbox.Policy {
	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	return s.effectivePolicyLocked()
}

// Jobs reports the session's background jobs, in the order they started.
func (s *Session) Jobs() []JobState {
	if s.jobs == nil {
		return nil // handed to the session that replaced this one
	}
	return s.jobs.states()
}

// MCP is the session's MCP servers.
func (s *Session) MCP() *MCPManager { return s.mcp }

// SandboxState is the sandbox in force and whether it can confine commands
// here.
type SandboxState struct {
	sandbox.Policy
	// Unavailable is why commands cannot be confined on this system, with
	// the sandbox on; they then fail rather than run unconfined. The file
	// tools enforce the policy either way.
	Unavailable error
	// Weakness is what the sandbox cannot enforce on this system even
	// though it runs (an older kernel), or "".
	Weakness string
}

// Sandbox reports the sandbox in force.
func (s *Session) Sandbox() SandboxState {
	return stateOf(s.sandboxPolicy())
}

func stateOf(p sandbox.Policy) SandboxState {
	st := SandboxState{Policy: p}
	if st.Enabled {
		if st.Unavailable = sandbox.Available(); st.Unavailable == nil {
			st.Weakness = sandbox.Weakness(p)
		}
		if st.Unavailable == nil && p.VM {
			st.Unavailable = sandbox.VMAvailable()
		}
	}
	// What is in force, not what was asked for; Weakness says when they differ.
	st.Loopback = sandbox.LoopbackInForce(p)
	return st
}

// SetNetwork turns sandboxed commands' network access on or off for the
// rest of the session (and sessions it reopens into). It takes effect from
// the next command; one already running keeps what it started with, but in
// VM mode, where the way out follows the policy, turned off it ends their
// connections at once. It is for the user: no tool calls it.
func (s *Session) SetNetwork(on bool) error {
	// Servers' staleness follows the policy; reported after sbMu is free.
	defer s.emitMCP()
	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	if !s.sandbox.Enabled {
		return errors.New("the sandbox is off, so commands already have the network")
	}
	s.sandbox.Network = on
	s.networkSet = "off"
	if on {
		s.networkSet = "on"
	} else {
		s.jobs.cutNet()
	}
	s.emitSandboxLocked()
	return nil
}

// AddWritableRoot grants model-run commands and file tools write access to an
// existing directory for this session only. The grant is in-memory and takes
// effect on the next tool call. Hidden paths still win over writable roots.
func (s *Session) AddWritableRoot(path string) (string, error) {
	defer s.emitMCP()
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("usage: /allow-write <existing directory>")
	}
	resolved := resolvePath(s.cwd, path)
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("cannot access %q: %w", path, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", path)
	}
	root := sandbox.Canonical(resolved)
	if s.work != nil {
		// The VM works on the clone: the project, or a directory holding
		// it, mounted writable would let it write the project unsynced.
		if withinPath(root, s.work.real) {
			root = s.work.toClone(root)
		} else if withinPath(s.work.real, root) {
			return "", fmt.Errorf("%s holds the project, which the VM works on a clone of; choose a directory beside it", root)
		}
	}

	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	if s.planMode {
		return "", errPlanModeWritableRoot
	}
	if !s.sandbox.Enabled {
		return "", errors.New("the sandbox is off; writable roots have no effect")
	}
	if err := s.sandbox.CheckWrite(root); err == nil {
		return "", fmt.Errorf("%s is already writable", root)
	}
	volumeRoot := filepath.Clean(filepath.VolumeName(root) + string(filepath.Separator))
	if root == volumeRoot {
		return "", errors.New("refusing to add a filesystem root; choose a narrower directory")
	}
	if home, err := os.UserHomeDir(); err == nil && root == sandbox.Canonical(home) {
		return "", errors.New("refusing to add your entire home directory; choose a narrower directory")
	}
	for _, hidden := range s.sandbox.Hidden {
		if withinPath(root, hidden) || withinPath(hidden, root) {
			return "", fmt.Errorf("%s overlaps hidden path %s", root, hidden)
		}
	}

	s.sandbox.Writable = addRoot(s.sandbox.Writable, root)
	s.emitSandboxLocked()
	return root, nil
}

// AddReadableRoot lets model-run commands and file tools read an existing
// directory inside the user's home for this session only, like
// AddWritableRoot. Hidden paths stay unreadable.
func (s *Session) AddReadableRoot(path string) (string, error) {
	defer s.emitMCP()
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("usage: /allow-read <existing directory>")
	}
	resolved := resolvePath(s.cwd, path)
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("cannot access %q: %w", path, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", path)
	}
	root := sandbox.Canonical(resolved)
	if s.work != nil && withinPath(root, s.work.real) {
		root = s.work.toClone(root) // the VM sees the clone at the project's path
	}

	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	p := s.sandbox
	if !p.Enabled {
		return "", fmt.Errorf("the sandbox is off; everything is %w", ErrReadableAlready)
	}
	if h := p.HiddenAtCanonical(root); h != "" {
		return "", fmt.Errorf("%s is hidden (%s), and hidden paths stay unreadable", root, h)
	}
	if volumeRoot := filepath.Clean(filepath.VolumeName(root) + string(filepath.Separator)); root == volumeRoot {
		return "", errors.New("refusing to add a filesystem root; choose a narrower directory")
	}
	holdsPrivate := slices.ContainsFunc(p.Private, func(priv string) bool { return withinPath(priv, root) })
	if p.PrivateAtCanonical(root) == "" && !holdsPrivate {
		return "", fmt.Errorf("%s is %w", root, ErrReadableAlready)
	}
	s.sandbox.Readable = addRoot(s.sandbox.Readable, root)
	s.emitSandboxLocked()
	return root, nil
}

// ErrReadableAlready is AddReadableRoot's answer for a directory the
// sandbox already lets commands read, or for any directory with the sandbox
// off. A program that only needs the directory readable can treat it as
// success.
var ErrReadableAlready = errors.New("readable already")

// emitSandboxLocked tells frontends the sandbox in force changed. The caller
// holds sbMu; emit only queues the event.
func (s *Session) emitSandboxLocked() {
	s.emit(SandboxChangedEvent{State: stateOf(s.effectivePolicyLocked())})
}

// addRoot returns roots with root added, sorted and without duplicates.
func addRoot(roots []string, root string) []string {
	out := append(slices.Clone(roots), root)
	slices.Sort(out)
	return slices.Compact(out)
}

// withinPath reports whether path is root or one of its descendants.
func withinPath(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func (s *Session) jobsChanged() {
	s.emit(JobsChangedEvent{State: s.Jobs()})
	s.afterWork() // a job that ended may have left something behind
}

// afterWork reports what commands left: changes from the VM, and what they
// changed in what git runs.
func (s *Session) afterWork() {
	s.syncWorkspace()
	s.checkGit(true)
}

// checkGit reports what commands changed in what git runs outside the
// sandbox since the last look, and in the project's other files that run
// outside it: those now when wait is set (a run settles, a job ends), else
// in the background. With the sandbox off nothing is confined, so a hook
// adds nothing a command could not already do, and only the baselines
// move.
func (s *Session) checkGit(wait bool) {
	if ev, changed := s.git.check(); changed && s.sandboxPolicy().Enabled {
		s.emit(ev)
	}
	if wait {
		s.git.checkFiles()
	} else {
		s.git.checkFilesSoon()
	}
}

// filesChanged reports what a look at the project's files found.
func (s *Session) filesChanged(ev ProjectFilesChangedEvent) {
	if s.sandboxPolicy().Enabled {
		s.emit(ev)
	}
}
