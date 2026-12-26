package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/codemode"
	"github.com/ddombrow/malachi/sandbox"
)

// agentToolName is the tool scripts start subagents with.
const agentToolName = "agent"

const (
	// subagentsAtOnce is how many subagents run together; the others wait.
	subagentsAtOnce = 4
	// subagentsPerScript is how many one script may start.
	subagentsPerScript = 20
	// subagentTurns and subagentTimeout bound each subagent. On its last
	// turn it is told to answer with what it has.
	subagentTurns   = 50
	subagentTimeout = 10 * time.Minute
)

// subagentToolNames are the built-in tools a subagent gets, of those the session
// has. bash and git are left out where they could not run (subagentTools).
var subagentToolNames = []string{"read", "grep", "glob", "bash", "fetch", "git"}

const subagentRole = "You are a subagent of malachi, a coding agent. A script gave you one task and reads your final reply; nobody else does, and nobody can answer questions. " +
	"Investigate with your tools until you can do the task, then reply with the result only: the facts asked for, with the paths and line numbers they rest on, and what you could not find out. " +
	"You know nothing of the conversation the task comes from."

// subagentGuideline goes to the model with the script tool's own.
const subagentGuideline = "When several separate questions each take searching and reading to answer, such as how each part of a large codebase does something, write one script that gives each to an agent of its own, all together, and check what matters yourself. A single question, or one a few searches answer, is yours to answer directly."

// subagentDetails are the agent tool's result details.
type subagentDetails struct {
	// Value is the answer to a call with a schema; see llmDetails.
	Value     *any    `json:"value,omitempty"`
	Model     string  `json:"model"`
	CostUSD   float64 `json:"costUSD,omitempty"`
	Turns     int     `json:"turns"`
	ToolCalls int     `json:"toolCalls"`
	// Incomplete is set when the subagent was cut short by its turn limit
	// and answered with what it had.
	Incomplete bool `json:"incomplete,omitempty"`
}

var subagentOutputSchema = object(map[string]any{
	"value":      map[string]any{"description": "With schema: the answer, which fits it"},
	"model":      typed("string", "The model that did the work"),
	"costUSD":    typed("number", "What it cost, if the provider reports it"),
	"turns":      typed("integer", "Model calls it took"),
	"toolCalls":  typed("integer", "Tool calls it made"),
	"incomplete": typed("boolean", "Set when it ran out of turns and answered with what it had"),
}, "model", "turns", "toolCalls")

// newAgentTool is the tool a script starts a subagent with: an agent of its
// own, with its own conversation, that can look but not change anything.
// It uses the model llm does. stops is shared with llm, so a provider's limit
// one hits stops both; llm says whether scripts have it.
func (s *Session) newAgentTool(stops *scriptStops, llm bool) *agent.Tool {
	when := "Use agent when the answer takes looking around, not for text the script already holds."
	if llm {
		when = "Use agent when the answer takes looking around; when the script already holds the text, llm does it in one call."
	}
	models := s.settings.ScriptModels
	slots := make(chan struct{}, subagentsAtOnce)
	return &agent.Tool{
		Name:  agentToolName,
		Label: "Agent",
		Description: "Give one task to a subagent: it searches and reads by itself, over many steps, and text is its final reply. It is read-only. With schema, details.value is its answer as data that fits it: " +
			"`const rs = await Promise.all(dirs.map(d => tools.agent({label: d, prompt: `List the HTTP routes defined under ${d}, with file and line`})))`.",
		PromptGuidelines: []string{
			when,
			"It knows nothing of this conversation: say in the prompt what to find out, where to look and what to return.",
			fmt.Sprintf("Each is a whole agent run, which costs far more than a tool call. %d run at once, and a script may start %d.", subagentsAtOnce, subagentsPerScript),
			"It cannot edit files, start agents or ask the user. Its reply may be wrong: check what matters.",
			"The script's timeout does not count the time agents take.",
		},
		Parameters: map[string]any{"type": "object", "properties": scriptModelParams(models, map[string]any{
			"prompt": typed("string", "The task, with all it needs to know: the subagent sees nothing else"),
			"schema": typed("object", "JSON Schema the answer must fit; the checked answer is in details.value (optional)"),
			"label":  typed("string", "A few words saying what the task is, shown to the user (optional)"),
		}), "required": []string{"prompt"}},
		OutputSchema: subagentOutputSchema,
		Parallel:     true,
		Execute: func(ctx context.Context, id string, args map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			if args["system"] != nil {
				return agent.ToolResult{}, errors.New("agent takes no system: put it in the prompt")
			}
			req, err := parseLLMRequest(args, models)
			if err != nil {
				return agent.ToolResult{}, err
			}
			script := scriptOf(id)
			limited := func() error {
				if why := stops.reason(script); why != "" {
					return fmt.Errorf("not started: an earlier model call in this script hit a limit (%s)", why)
				}
				return nil
			}
			if err := limited(); err != nil {
				return agent.ToolResult{}, err // and not counted as one started
			}
			if !stops.startAgent(script) {
				return agent.ToolResult{}, fmt.Errorf("not started: a script may start %d agents", subagentsPerScript)
			}
			defer codemode.PauseTimeout(ctx)()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return agent.ToolResult{}, ctx.Err()
			}
			// Asked again: one running meanwhile may have hit the limit.
			if err := limited(); err != nil {
				return agent.ToolResult{}, err
			}
			res, err := s.runSubagent(ctx, req)
			stops.note(script, err)
			return res, err
		},
	}
}

// subagentPolicy is plan mode's sandbox, whatever mode the session is in.
func (s *Session) subagentPolicy() sandbox.Policy {
	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	return planPolicy(s.sandbox, s.planTmp, s.planRoots)
}

// subagentTools are a subagent's tools: the session's that only look, under
// plan mode's sandbox. There is no script tool among them, so a subagent
// cannot start another.
//
// bash and git, which run commands, are left out where nothing could hold
// them to that sandbox, and in VM mode: the VM's mounts are fixed, so a
// read-only one would take the place of the session's, away from the servers
// its jobs run there.
func (s *Session) subagentTools() []*agent.Tool {
	opts := s.toolOpts
	opts.Sandbox = s.subagentPolicy
	opts.planTemp = func() string { return s.planTmp }
	opts.jobs = nil // nothing it starts outlives its command
	pol := stateOf(s.subagentPolicy())
	noCommands := pol.VM || pol.Unavailable != nil
	tools := s.wrapTools(slices.Concat(CodingTools(s.toolCwd, opts), gitToolFor(s.toolCwd, opts)))
	return slices.DeleteFunc(tools, func(t *agent.Tool) bool {
		if noCommands && (t.Name == "bash" || t.Name == "git") {
			return true
		}
		return !slices.Contains(subagentToolNames, t.Name) || s.toolNames != nil && !slices.Contains(s.toolNames, t.Name)
	})
}

// runSubagent runs one subagent to its answer. Everything it spends counts
// toward the session's run, whose cost limit stops it too.
func (s *Session) runSubagent(parent context.Context, r llmRequest) (agent.ToolResult, error) {
	none := agent.ToolResult{}
	provider, model, thinking, err := s.scriptModel(r.model)
	if err != nil {
		return none, err
	}
	if err := os.MkdirAll(s.planTmp, 0o700); err != nil {
		return none, fmt.Errorf("cannot make the agent's temp directory: %w", err)
	}
	tools := s.subagentTools()
	run, own := s.budget.Load(), newRunBudget(RunLimits{MaxTurns: subagentTurns})
	var answer json.RawMessage
	answerTool := ""
	if r.schema != nil {
		st, err := newAnswerState(&AnswerSpec{Schema: r.schema}, nil)
		if err != nil {
			return none, err
		}
		st.tool.Execute = st.execute(func(raw json.RawMessage) { answer = raw })
		answerTool = st.tool.Name
		own.setAnswerTool(answerTool)
		tools = append(tools, st.tool)
	}
	s.mu.Lock()
	contextFiles := s.contextFiles // a trust decision replaces them
	s.mu.Unlock()
	preparer := newCodingContextPreparer(&trimLog{}, false)
	var h *agent.Harness
	h = agent.NewHarness(agent.HarnessConfig{
		Provider:      provider,
		Model:         model,
		Tools:         tools,
		ThinkingLevel: thinking,
		SessionID:     s.sessionID,
		System: BuildSystemPrompt(PromptOptions{
			Cwd: s.cwd, Tools: tools, Role: subagentRole, ContextFiles: contextFiles,
			Append: s.settings.AppendSystemPrompt, PlanMode: true, Unattended: true,
		}),
		PrepareRequest: preparer.prepare,
		// It has no compaction: each time its context is full, the older half
		// of the tool output still in it makes way.
		RecoverOverflow: func(ctx context.Context, req agent.Request, failed *agent.AssistantMessage) (agent.Request, []agent.Message, bool) {
			if ctx.Err() != nil || !isContextLimit(failed) {
				return req, nil, false
			}
			history := h.Messages()
			req.Messages = agent.ProviderContext(history)
			req, ok := preparer.trimHalf(req)
			return req, history, ok
		},
		RetryStream: s.retryStream,
		Budget: func() agent.BudgetDecision {
			if run.overCost() {
				return agent.BudgetDecision{Stop: "the run has reached its cost limit"}
			}
			return own.decide()
		},
		BeforeToolCall: own.allowTool,
	}, nil)
	h.Subscribe(s.diag.observer(agentToolName + ":"))
	h.Subscribe(func(e agent.Event) {
		if end, ok := e.(*agent.MessageEndEvent); ok {
			if a, ok := end.Message.(*agent.AssistantMessage); ok {
				s.spent(parent, run, a.Usage)
				own.addUsage(a.Usage)
			}
		}
	})

	timeout := subagentTimeout
	if s.hooks != nil && s.hooks.subagentTimeout > 0 {
		timeout = s.hooks.subagentTimeout
	}
	// Its tool calls are its own, not the script's.
	ctx, cancel := context.WithTimeout(codemode.WithoutScript(parent), timeout)
	defer cancel()
	prompt := r.prompt
	var last *agent.AssistantMessage
	for reminders := 0; ; reminders++ {
		if err := h.Prompt(ctx, agent.NewUserText(prompt)); err != nil {
			return none, err
		}
		if parent.Err() != nil {
			return none, parent.Err()
		}
		last = lastReply(h.Messages())
		if answer != nil {
			break // given in time, whatever came after
		}
		if ctx.Err() != nil {
			return none, fmt.Errorf("the agent was stopped after %s without an answer: give it a smaller task", timeout)
		}
		if last == nil {
			return none, errors.New("the agent ended without a reply")
		}
		if own.outOfTurns() && (last.StopReason == agent.StopStop && answerTool != "" || agent.Classify(last) == agent.ErrorRunLimit && !run.overCost()) {
			return none, fmt.Errorf("the agent used up its %d turns without giving an answer: give it a smaller task", subagentTurns)
		}
		if last.StopReason == agent.StopError {
			return none, &modelCallError{msg: last.ErrorMessage, kind: agent.Classify(last)}
		}
		if answerTool == "" || last.StopReason != agent.StopStop {
			break
		}
		if reminders == AnswerReminders {
			return none, fmt.Errorf("the agent stopped without giving an answer that fits the schema, after %d reminders", reminders)
		}
		prompt = answerReminder(answerTool)
	}

	d := subagentDetails{Model: model}
	d.Incomplete = own.outOfTurns()
	own.mu.Lock()
	d.CostUSD, d.Turns, d.ToolCalls = own.spent.CostUSD, own.spent.Turns, own.spent.ToolCalls
	own.mu.Unlock()
	if answerTool != "" {
		if answer == nil {
			return none, errors.New("the agent gave no answer: its last reply was cut off")
		}
		var value any
		if err := json.Unmarshal(answer, &value); err != nil {
			return none, err
		}
		if r.wrapped {
			value = value.(map[string]any)["value"]
		}
		d.Value = &value
		raw, err := json.Marshal(value)
		if err != nil {
			return none, err
		}
		res := agent.TextResult(string(raw))
		res.Details = d
		return res, nil
	}
	text := strings.TrimSpace(last.Text())
	switch {
	case last.StopReason == agent.StopLength:
		return none, errors.New("the agent's reply was cut off at the model's output limit: ask for less")
	case text == "":
		return none, errors.New("the agent replied with nothing")
	}
	res := agent.TextResult(text)
	res.Details = d
	return res, nil
}

func lastReply(ms []agent.Message) *agent.AssistantMessage {
	for _, m := range slices.Backward(ms) {
		if a, ok := m.(*agent.AssistantMessage); ok {
			return a
		}
	}
	return nil
}
