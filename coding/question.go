package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/codemode"
)

// questionToolName is the tool scripts ask the user with.
const questionToolName = "question"

// Question is one thing the agent asks the user. Whatever Options offers,
// the user may answer in their own words.
type Question struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Multiple bool     `json:"multiple,omitempty"` // several options may be chosen
}

// QuestionEvent reports that the agent asks the user something and waits.
// A frontend that turned questions on (Options.Questions, SetQuestions)
// settles it with AnswerQuestion or DismissQuestion.
type QuestionEvent struct {
	ID        string     `json:"questionId"`
	Questions []Question `json:"questions"`
}

// QuestionClosedEvent reports that a question no longer waits: it was
// answered (Answers), dismissed, or the run asking it ended (neither).
type QuestionClosedEvent struct {
	ID        string     `json:"questionId"`
	Answers   [][]string `json:"answers,omitempty"`
	Dismissed bool       `json:"dismissed,omitempty"`
}

func (e QuestionEvent) MarshalJSON() ([]byte, error) {
	type a QuestionEvent
	return withType("question", a(e))
}

func (e QuestionClosedEvent) MarshalJSON() ([]byte, error) {
	type a QuestionClosedEvent
	return withType("question_closed", a(e))
}

// questionDesk holds the question the agent waits on, if any.
type questionDesk struct {
	mu      sync.Mutex
	enabled bool
	asked   int // numbers the ids
	open    *openQuestion
}

type openQuestion struct {
	id        string
	questions []Question
	settled   chan [][]string // gets the answers, or nil when dismissed
}

// Questions reports whether somebody answers questions. Scripts can then ask
// them, given a code mode that has scripts and unless Options.Tools leaves
// the tool out.
func (s *Session) Questions() bool {
	s.desk.mu.Lock()
	defer s.desk.mu.Unlock()
	return s.desk.enabled
}

// SetQuestions says whether somebody answers this session's questions:
// only then do scripts get the question tool. It is refused while the agent
// works. A session this one reopens into keeps the setting.
func (s *Session) SetQuestions(on bool) error {
	if err := s.claimChange(); err != nil {
		return err
	}
	defer s.releaseChange()
	s.desk.mu.Lock()
	same := s.desk.enabled == on
	s.desk.enabled = on
	s.desk.mu.Unlock()
	if same {
		return nil
	}
	tools := s.toolsFor(s.CodeMode().Mode)
	s.mu.Lock()
	s.baseTools = tools
	s.system = s.buildPrompt(tools)
	system := s.system
	s.mu.Unlock()
	s.Harness.Update(func(c *agent.HarnessConfig) { c.System = system })
	s.syncMCPTools()
	return nil
}

// AnswerQuestion answers the open question id: for each question asked, in
// order, the options chosen or the user's own words. An empty list leaves
// that one unanswered.
func (s *Session) AnswerQuestion(id string, answers [][]string) error {
	return s.settleQuestion(id, func(asked []Question) ([][]string, error) {
		if len(answers) != len(asked) {
			return nil, fmt.Errorf("%d answers for %d questions", len(answers), len(asked))
		}
		out := make([][]string, len(answers))
		for i, a := range answers {
			if len(a) > 1 && !asked[i].Multiple {
				return nil, fmt.Errorf("question %d takes one answer, not %d", i+1, len(a))
			}
			out[i] = append([]string{}, a...) // [] rather than null
		}
		return out, nil
	})
}

// DismissQuestion closes the open question id unanswered. The agent is told
// so and goes on.
func (s *Session) DismissQuestion(id string) error {
	return s.settleQuestion(id, func([]Question) ([][]string, error) { return nil, nil })
}

func (s *Session) settleQuestion(id string, answer func([]Question) ([][]string, error)) error {
	s.desk.mu.Lock()
	defer s.desk.mu.Unlock()
	q := s.desk.open
	if q == nil || q.id != id {
		return fmt.Errorf("no open question %q", id)
	}
	answers, err := answer(q.questions)
	if err != nil {
		return err
	}
	s.desk.open = nil
	s.emit(QuestionClosedEvent{ID: id, Answers: answers, Dismissed: answers == nil})
	q.settled <- answers
	return nil
}

// ask puts questions to the user and waits for the answers, nil if they
// were dismissed, or for ctx.
func (s *Session) ask(ctx context.Context, questions []Question) ([][]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.desk.mu.Lock()
	if s.desk.open != nil {
		s.desk.mu.Unlock()
		return nil, errors.New("another question is still waiting for its answer")
	}
	s.desk.asked++
	q := &openQuestion{id: fmt.Sprintf("q%d", s.desk.asked), questions: questions, settled: make(chan [][]string, 1)}
	s.desk.open = q
	s.emit(QuestionEvent{ID: q.id, Questions: questions})
	s.desk.mu.Unlock()

	defer codemode.PauseTimeout(ctx)()
	select {
	case answers := <-q.settled:
		return answers, nil
	case <-ctx.Done():
	}
	s.desk.mu.Lock()
	defer s.desk.mu.Unlock()
	if s.desk.open == q {
		s.desk.open = nil
		s.emit(QuestionClosedEvent{ID: q.id})
	}
	return nil, ctx.Err()
}

// questionDetails are the question tool's result details.
type questionDetails struct {
	Answers [][]string `json:"answers"`
}

var questionOutputSchema = object(map[string]any{
	"answers": arrayOf(arrayOf(map[string]any{"type": "string"}, "One question's answers"), "For each question, in order: the options chosen or the user's own words, or an empty array if left unanswered"),
}, "answers")

// questionGuideline goes to the model with the script tool's own.
const questionGuideline = "When a choice is the user's to make and you cannot settle it from the request or the code, ask with question in a script and go on with the answer in the same run."

// newQuestionTool is the tool a script asks the user with. An answer is
// text for the script and nothing more: it grants no permission.
func (s *Session) newQuestionTool() *agent.Tool {
	item := object(map[string]any{
		"question": typed("string", "The complete question"),
		"options":  arrayOf(map[string]any{"type": "string"}, "Answers to choose from, each short and distinct"),
		"multiple": typed("boolean", "Whether several options may be chosen"),
	}, "question")
	return &agent.Tool{
		Name:  questionToolName,
		Label: "Question",
		Description: "Ask the user questions and wait for the answers. The user can always answer in their own words, so do not add an \"other\" option. " +
			"details.answers has an array of strings per question: `const r = await tools.question({questions: [{question: \"Which database?\", options: [\"Postgres (recommended)\", \"SQLite\"]}]}); if (!r.isError) print(r.details.answers[0][0])`.",
		PromptGuidelines: []string{
			"Ask everything you need in one call. Do not ask what you can find out, whether to go on, or for passwords and keys.",
			"Print or return the answers: you do not see them otherwise.",
			"isError means there is no answer: the user dismissed the question or nobody can answer now. Go on with a reasonable assumption and state it.",
		},
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"questions": arrayOf(item, "Each {question: string, options?: string[], multiple?: boolean}; put a recommended option first, and set multiple to let the user choose several"),
			},
			"required": []string{"questions"},
		},
		OutputSchema: questionOutputSchema,
		Execute: func(ctx context.Context, _ string, args map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			questions, err := parseUserQuestions(args)
			if err != nil {
				return agent.ToolResult{}, err
			}
			if s.Goal().Active() {
				return agent.ToolResult{}, errors.New("nobody answers questions while the session works toward a goal: make a reasonable assumption, state it, and go on")
			}
			answers, err := s.ask(ctx, questions)
			if err != nil {
				return agent.ToolResult{}, err
			}
			if answers == nil {
				return agent.ToolResult{}, errors.New("the user dismissed the question without answering: do not ask it again; go on with a reasonable assumption and state it")
			}
			lines := make([]string, len(questions))
			for i, q := range questions {
				lines[i] = q.Question + " → " + answerText(answers[i])
			}
			r := agent.TextResult(strings.Join(lines, "\n"))
			r.Details = questionDetails{Answers: answers}
			return r, nil
		},
	}
}

func answerText(answers []string) string {
	if len(answers) == 0 {
		return "(no answer)"
	}
	return strings.Join(answers, ", ")
}

// Notice is the questions with their answers, a line each, or that they
// were dismissed; "" when the run ended first.
func (e QuestionClosedEvent) Notice(asked []Question) string {
	switch {
	case e.Dismissed:
		return "question dismissed"
	case len(e.Answers) != len(asked):
		return ""
	}
	lines := make([]string, len(asked))
	for i, q := range asked {
		lines[i] = q.Question + " → " + answerText(e.Answers[i])
	}
	return strings.Join(lines, "\n")
}

func parseUserQuestions(args map[string]any) ([]Question, error) {
	raw, err := json.Marshal(args["questions"])
	if err != nil {
		return nil, err
	}
	var questions []Question
	if err := json.Unmarshal(raw, &questions); err != nil || len(questions) == 0 {
		return nil, errors.New(`argument "questions" must be a non-empty array of {question: string, options?: string[], multiple?: boolean}`)
	}
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }
	for i, q := range questions {
		if blank(q.Question) {
			return nil, fmt.Errorf("questions[%d].question is empty", i)
		}
		if slices.ContainsFunc(q.Options, blank) {
			return nil, fmt.Errorf("questions[%d].options has an empty option", i)
		}
	}
	return questions, nil
}
