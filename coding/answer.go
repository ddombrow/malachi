package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ddombrow/malachi/agent"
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

// answerState is what a session keeps for its AnswerSpec.
type answerState struct {
	spec AnswerSpec
	tool *agent.Tool
	// answer is the latest valid answer of the current or last run.
	answer json.RawMessage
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
// as JSON matching AnswerSpec.Schema; ok is false when it gave none (or the
// session has no AnswerSpec).
func (s *Session) Answer() (answer json.RawMessage, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answer == nil || s.answer.answer == nil {
		return nil, false
	}
	return s.answer.answer, true
}

func (s *Session) setAnswer(raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer.answer = raw
}

// remindToAnswer prompts once more when the run ended without an answer
// but normally: the model chose to stop. It reports whether it prompted.
func (s *Session) remindToAnswer(ctx context.Context) bool {
	if s.answer == nil || ctx.Err() != nil {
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
	_ = s.Harness.Prompt(ctx, agent.NewUserText(answerReminder(s.answer.tool.Name)))
	return true
}
