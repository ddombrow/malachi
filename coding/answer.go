package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/codemode"
)

// AnswerSpec asks a session's agent for its result as data rather than
// prose. The session offers a tool whose parameters are Schema; the agent
// calls it once its work is done, the session checks the arguments against
// the schema, and a call that fits ends the run. Session.Answer returns it.
//
// A call that does not fit is an error result listing what is wrong, so the
// model can call again. An agent that stops without answering is reminded,
// up to AnswerReminders times per prompt.
type AnswerSpec struct {
	// Schema is the JSON Schema of the answer, an object. Validation knows
	// the keywords schemaErrors lists; others, such as format, are passed
	// to the model but not checked.
	Schema map[string]any
	// Tool names the tool. Empty means "answer".
	Tool string
	// Description is the tool's description: what the answer is for. Empty
	// means a generic one.
	Description string
}

// AnswerReminders is how many times a run whose agent stops without
// answering is told to answer.
const AnswerReminders = 2

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (a *AnswerSpec) toolName() string {
	if a.Tool == "" {
		return "answer"
	}
	return a.Tool
}

// answerState is an AnswerSpec checked and made into a tool.
type answerState struct {
	spec AnswerSpec
	tool *agent.Tool
}

// newAnswerState checks spec and builds its tool; taken names the tools it
// must not clash with.
func newAnswerState(spec *AnswerSpec, taken []string) (*answerState, error) {
	if spec == nil {
		return nil, nil
	}
	name := spec.toolName()
	if !toolNamePattern.MatchString(name) {
		return nil, fmt.Errorf("answer tool name %q: use letters, digits, _ and -, at most 64", name)
	}
	for _, t := range taken {
		if t == name {
			return nil, fmt.Errorf("answer tool name %q is a built-in tool's", name)
		}
	}
	if spec.Schema == nil {
		return nil, errors.New("answer schema is missing")
	}
	if t, ok := spec.Schema["type"]; !ok || t != "object" {
		return nil, errors.New(`answer schema must be an object schema ("type": "object")`)
	}
	// The schema goes to providers as JSON: it must survive a round trip.
	if _, err := json.Marshal(spec.Schema); err != nil {
		return nil, fmt.Errorf("answer schema: %w", err)
	}
	st := &answerState{spec: *spec}
	desc := spec.Description
	if desc == "" {
		desc = "Give your final answer, once your work is done. The run ends when an answer fits the schema."
	}
	st.tool = &agent.Tool{
		Name:        name,
		Label:       "Answer",
		Description: desc,
		Parameters:  spec.Schema,
		PromptGuidelines: []string{
			fmt.Sprintf("When the task is done, call %s with your result; that ends your work, so call it last and only once. Put the result in its arguments, not in a message.", name),
		},
	}
	return st, nil
}

// newAnswer checks spec and builds its tool, which records answers in s.
// A nil spec is no answer.
func (s *Session) newAnswer(spec *AnswerSpec) (*answerState, error) {
	st, err := newAnswerState(spec, append(slices.Clone(BuiltinToolNames), codemode.ToolName))
	if st != nil {
		st.tool.Execute = st.execute(s.setAnswer)
	}
	return st, err
}

// execute is the answer tool's executor: it records a fitting answer and
// ends the run, or reports what does not fit. record stores the answer.
func (st *answerState) execute(record func(json.RawMessage)) agent.ToolExecutor {
	return func(_ context.Context, _ string, args map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
		if args == nil {
			args = map[string]any{}
		}
		if errs := schemaErrors("answer", st.spec.Schema, args); len(errs) > 0 {
			return agent.ToolResult{}, fmt.Errorf("the answer does not fit the schema, so it was not taken:\n- %s\nFix these and call %s again.",
				strings.Join(errs, "\n- "), st.tool.Name)
		}
		raw, err := json.Marshal(args)
		if err != nil {
			return agent.ToolResult{}, err
		}
		record(raw)
		r := agent.TextResult("Answer recorded.")
		r.Details = args
		r.Terminate = new(bool)
		*r.Terminate = true
		return r, nil
	}
}

func answerReminder(tool string) string {
	return fmt.Sprintf("You stopped without calling %s. Call %s now with your result; it is the only way your answer is received.", tool, tool)
}

// Answer returns the answer the agent gave in the session's latest run,
// as JSON matching the AnswerSpec it was given; ok is false when it gave
// none, or the run asked for none.
func (s *Session) Answer() (answer json.RawMessage, ok bool) {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	return s.answerVal, s.answerVal != nil
}

// AnswerTool names the answer tool of the session's latest run (or of the
// next, before any run), or "" when it asks for no answer.
func (s *Session) AnswerTool() string {
	if st := s.answerSpec(); st != nil {
		return st.tool.Name
	}
	return ""
}

func (s *Session) answerSpec() *answerState {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	return s.answer
}

func (s *Session) setAnswer(raw json.RawMessage) {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	s.answerVal = raw
}

// useAnswer puts st in force for the run starting (nil asks for no answer)
// and forgets the last run's answer. A different spec changes the tools
// offered and the system prompt, which describes the answer tool. Only a
// run calls it, before its first request, so no setter can be changing
// the tools meanwhile.
func (s *Session) useAnswer(st *answerState) {
	s.answerMu.Lock()
	same := s.answer == st
	s.answer, s.answerVal = st, nil
	s.answerMu.Unlock()
	if same {
		return
	}
	tools := s.toolsFor(s.CodeMode().Mode)
	s.mu.Lock()
	s.baseTools = tools
	s.system = s.buildPrompt(tools)
	system := s.system
	s.mu.Unlock()
	s.Harness.Update(func(c *agent.HarnessConfig) { c.System = system })
	s.syncMCPTools()
}

// AnswerEvent reports how a run that asked for an answer (AnswerSpec) ended:
// with the answer, which fits the schema, or without one, saying why. It
// comes once per such run, after its RunLimitReachedEvent and before its
// AgentSettledEvent.
type AnswerEvent struct {
	Tool   string
	Answer json.RawMessage // nil when there is none
	Error  string          // why there is none
}

// MarshalJSON is the event on the wire, in RPC mode and print mode's JSON
// output, a malachi extension: {"type":"answer","tool":...} with "answer"
// or "error".
func (e AnswerEvent) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type   string          `json:"type"`
		Tool   string          `json:"tool"`
		Answer json.RawMessage `json:"answer,omitempty"`
		Error  string          `json:"error,omitempty"`
	}{"answer", e.Tool, e.Answer, e.Error})
}

// noAnswerReason says why a run ending now has no answer, from its
// transcript; a limit reached, which endRunIfIdle knows, says it better.
func (s *Session) noAnswerReason(ctx context.Context) string {
	st := s.answerSpec()
	if st == nil {
		return ""
	}
	if ctx.Err() != nil {
		return "no answer: the run was aborted"
	}
	msgs := s.Harness.Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		a, ok := msgs[i].(*agent.AssistantMessage)
		if !ok {
			continue
		}
		switch a.StopReason {
		case agent.StopError:
			return "no answer: the run ended in an error: " + a.ErrorMessage
		case agent.StopAborted:
			return "no answer: the run was aborted"
		case agent.StopStop:
			return fmt.Sprintf("no answer: the agent stopped without calling %s, after %d reminders", st.tool.Name, AnswerReminders)
		}
		break
	}
	return "no answer: the run ended without one"
}

// answerEvent is the AnswerEvent for the run ending, if it asked for an
// answer; limit is the limit it reached, if any, and why the reason
// noAnswerReason gave.
func (s *Session) answerEvent(limit *RunLimitReachedEvent, why string) (AnswerEvent, bool) {
	s.answerMu.Lock()
	defer s.answerMu.Unlock()
	if s.answer == nil {
		return AnswerEvent{}, false
	}
	ev := AnswerEvent{Tool: s.answer.tool.Name, Answer: s.answerVal}
	switch {
	case ev.Answer != nil:
	case limit != nil:
		ev.Error = "no answer: the run stopped at " + limit.Reason()
	case why != "":
		ev.Error = why
	default:
		ev.Error = "no answer: the run ended without one"
	}
	return ev, true
}

// remindToAnswer prompts once more when the run ended without an answer
// but normally: the model chose to stop. It reports whether it prompted.
func (s *Session) remindToAnswer(ctx context.Context) bool {
	st := s.answerSpec()
	if st == nil || ctx.Err() != nil {
		return false
	}
	if _, ok := s.Answer(); ok {
		return false
	}
	msgs := s.Harness.Messages()
	if len(msgs) == 0 {
		return false
	}
	last, ok := msgs[len(msgs)-1].(*agent.AssistantMessage)
	if !ok || last.StopReason != agent.StopStop {
		return false
	}
	_ = s.Harness.Prompt(ctx, agent.NewUserText(answerReminder(st.tool.Name)))
	return true
}
