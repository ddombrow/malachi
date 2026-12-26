package coding

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ddombrow/malachi/agent"

	"github.com/ddombrow/malachi/codemode"
)

// CodeModeState is what the session's script tool has done: whether it is
// offered, and how many scripts have run in this session value, with how
// many tool calls between them.
type CodeModeState struct {
	Enabled bool
	// Mode is CodeModeOff, CodeModeOn, CodeModeExplore or CodeModeStrict.
	Mode string
	// Scripts counts scripts run; Failed, those that ended in an error.
	Scripts, Failed int
	// Calls counts the tool calls scripts made; CallErrors, those that
	// failed (a script can carry on past them).
	Calls, CallErrors int
}

type codeModeCounter struct {
	mu sync.Mutex
	st CodeModeState
}

func (c *codeModeCounter) setMode(mode string) {
	c.mu.Lock()
	c.st.Mode, c.st.Enabled = mode, mode != CodeModeOff
	c.mu.Unlock()
}

func (c *codeModeCounter) record(d codemode.Details) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.st.Scripts++
	if d.Error != "" {
		c.st.Failed++
	}
	c.st.Calls += len(d.Calls)
	for _, call := range d.Calls {
		if call.Status == codemode.StatusError {
			c.st.CallErrors++
		}
	}
}

// CodeMode reports the script tool's state.
func (s *Session) CodeMode() CodeModeState {
	s.codeMode.mu.Lock()
	defer s.codeMode.mu.Unlock()
	return s.codeMode.st
}

// The code modes, in the order CycleCodeMode goes through them.
const (
	// CodeModeOff offers no script tool.
	CodeModeOff = "off"
	// CodeModeOn offers the script tool beside the other tools.
	CodeModeOn = "on"
	// CodeModeExplore offers read, grep and glob only through scripts.
	CodeModeExplore = "explore"
	// CodeModeStrict offers only the script tool; every other tool is reached
	// through scripts.
	CodeModeStrict = "strict"
)

var codeModes = []string{CodeModeOff, CodeModeOn, CodeModeExplore, CodeModeStrict}

// CodeModes lists the code modes, in the order CycleCodeMode goes through
// them.
func CodeModes() []string { return slices.Clone(codeModes) }

// CodeModeChangedEvent reports a change of code mode.
type CodeModeChangedEvent struct{ State CodeModeState }

// toolsFor is the session's built-in tools as offered in mode.
func (s *Session) toolsFor(mode string) []*agent.Tool {
	core := s.coreTools
	if s.PlanMode() {
		core = slices.DeleteFunc(slices.Clone(core), func(t *agent.Tool) bool {
			return slices.Contains(planExcludedTools, t.Name)
		})
	}
	tools := core
	if mode != CodeModeOff {
		var scriptOnly []*agent.Tool
		named := func(name string) bool { return s.toolNames == nil || slices.Contains(s.toolNames, name) }
		if named("git") {
			scriptOnly = s.wrapTools(gitToolFor(s.toolCwd, s.toolOpts))
		}
		stops := &scriptStops{}
		if named(llmToolName) {
			scriptOnly = append(slices.Clip(scriptOnly), s.newLLMTool(stops))
		}
		if named(agentToolName) {
			scriptOnly = append(slices.Clip(scriptOnly), s.newAgentTool(stops, named(llmToolName)))
		}
		if s.DecisionModel() != "" && named(decideToolName) {
			scriptOnly = append(slices.Clip(scriptOnly), s.newDecideTool(stops, named(llmToolName)))
		}
		if s.Questions() && named(questionToolName) {
			scriptOnly = append(scriptOnly, s.newQuestionTool())
		}
		tools = withScripts(core, scriptOnly, s.toolOpts, s.diag, s.codeMode.record, s.mcp, mode)
	}
	// The answer tool is called directly, never from a script: its result
	// is what ends the run.
	if st := s.answerSpec(); st != nil {
		tools = append(slices.Clip(tools), st.tool)
	}
	return tools
}

// SetCodeMode changes the code mode for the rest of this session: the tools
// offered and the prompt's advice follow from the next request. It is
// refused while the agent works, which would otherwise see its tools change
// between steps. Settings still decide the mode a new session starts in.
func (s *Session) SetCodeMode(mode string) error {
	if !slices.Contains(codeModes, mode) {
		return fmt.Errorf("code mode must be one of %s, not %q", strings.Join(codeModes, ", "), mode)
	}
	if err := s.claimChange(); err != nil {
		return err
	}
	defer s.releaseChange()
	s.setCodeModeClaimed(mode)
	return nil
}

// setCodeModeClaimed applies a valid code mode. The caller holds the setter
// claim.
func (s *Session) setCodeModeClaimed(mode string) {
	tools := s.toolsFor(mode)
	if s.mcp != nil {
		// Deferred servers' tools go through scripts only while there are
		// scripts; the prompt built below describes them either way.
		s.mcp.bind(s.sandboxPolicy, s.mcpChanged, mode != CodeModeOff)
	}
	s.mu.Lock()
	s.baseTools = tools
	s.system = s.buildPrompt(tools)
	system := s.system
	s.mu.Unlock()
	s.Harness.Update(func(c *agent.HarnessConfig) { c.System = system })
	s.codeMode.setMode(mode)
	s.syncMCPTools()
	s.emit(CodeModeChangedEvent{State: s.CodeMode()})
}

// reofferClaimed builds the tools and the prompt again in the same code mode,
// after a change in which tools scripts get. The caller holds the setter
// claim.
func (s *Session) reofferClaimed() {
	tools := s.toolsFor(s.CodeMode().Mode)
	s.mu.Lock()
	s.baseTools = tools
	s.system = s.buildPrompt(tools)
	system := s.system
	s.mu.Unlock()
	s.Harness.Update(func(c *agent.HarnessConfig) { c.System = system })
	s.syncMCPTools()
}

// CycleCodeMode moves to the code mode after the current one, from off to
// on to explore to strict and back to off. The current mode is read under the setter
// claim, so concurrent cycles and setters cannot compute from a stale mode.
func (s *Session) CycleCodeMode() (string, error) {
	if err := s.claimChange(); err != nil {
		return "", err
	}
	defer s.releaseChange()
	cur := s.CodeMode().Mode
	next := codeModes[(slices.Index(codeModes, cur)+1)%len(codeModes)]
	s.setCodeModeClaimed(next)
	return next, nil
}
