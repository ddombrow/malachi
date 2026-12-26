package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
)

// decideToolName is the tool scripts ask a decision model with.
const decideToolName = "decide"

// decideGuideline goes to the model with the script tool's own.
const decideGuideline = "To rank, score, filter or sort more than a few items by judgment, such as files by risk or issues by urgency, do not score them yourself: write one script that reads every item and calls decide once for each, all together, then sorts by the numbers. They are comparable, and none is skipped. Then look yourself at the top ones and those near the cut."

// llmGuidelineWithDecide is llmGuideline where there is a decide tool, which
// takes over the judgments that come down to a number or a label.
const llmGuidelineWithDecide = "To extract from, summarize or explain many files, or more text than a few files hold, write one script that calls llm once per file, all together, and returns only the findings; then check the ones that matter yourself. For a score, a yes or no, or a label per file, call decide instead. Do not split the reading over several turns. When it is only a few files, read them yourself."

// decideQuestions describes the questions in full: the tool's listing does not
// go into nested arguments, and a model left to guess makes up types.
const decideQuestions = "By names you choose, each one of these three and nothing else: " +
	"{type: \"yesNo\", instructions}, answered by yes, the probability of yes; " +
	"{type: \"score\", instructions, levels: [\"low\", \"medium\", \"high\"]}, two or more levels, lowest first, answered by score, the mean level counting from 0; " +
	"{type: \"choice\", instructions, options: {name: \"what it means\"}}, two or more options, answered by choice and probabilities"

// decideDetails are the decide tool's result details.
type decideDetails struct {
	Answers map[string]DecisionAnswer `json:"answers"`
	Model   string                    `json:"model"`
	CostUSD float64                   `json:"costUSD,omitempty"`
}

var decideOutputSchema = object(map[string]any{
	"answers": map[string]any{
		"type":        "object",
		"description": "The answers, named as the questions are",
		"additionalProperties": object(map[string]any{
			"type":               map[string]any{"enum": []string{wireYesNo, wireChoice, wireScore}},
			"yes":                typed("number", "yesNo: the probability, 0 to 1, that the answer is yes"),
			"choice":             typed("string", "choice: the likeliest option"),
			"probabilities":      map[string]any{"type": "object", "description": "choice: each option's probability", "additionalProperties": map[string]any{"type": "number"}},
			"score":              typed("number", "score: the mean level, counting the first as 0; it may fall between levels"),
			"levelProbabilities": map[string]any{"type": "array", "description": "score: each level's probability, in order", "items": map[string]any{"type": "number"}},
			"confidence":         typed("number", "How sharp the probabilities are, 0 to 1, if the model says"),
		}, "type"),
	},
	"model":   typed("string", "The model that answered"),
	"costUSD": typed("number", "What the call cost, if the provider reports it"),
}, "answers", "model")

// newDecideTool is the tool a script asks the user's decision model with
// (Settings.DecisionModel). stops is shared with the other tools that call
// models.
func (s *Session) newDecideTool(stops *scriptStops) *agent.Tool {
	return &agent.Tool{
		Name:  decideToolName,
		Label: "Decide",
		Description: "Ask a decision model typed questions about one state. It gives probabilities, not prose, in details.answers: " +
			"`const r = await tools.decide({state: diff, questions: {ui: {type: \"yesNo\", instructions: \"Does this change the user interface?\"}}}); if (!r.isError) print(r.details.answers.ui.yes)`.",
		PromptGuidelines: []string{
			"Give each item a call of its own, all made together, and ask everything about an item in its one call.",
			"Use llm instead when you need reasons, quotes or any text back.",
			"The model knows only the state and the questions: put what it must know in them, and say in instructions exactly what is asked.",
			"An answer is an estimate: 0.5 means it cannot tell. Check what matters.",
			"A failed call was retried already. After a rate or usage limit, the script's later calls are refused.",
		},
		Parameters: map[string]any{"type": "object", "properties": map[string]any{
			"state": map[string]any{"description": "What to judge: text, or any JSON value"},
			"questions": map[string]any{
				"type":        "object",
				"description": decideQuestions,
				"additionalProperties": object(map[string]any{
					"type":         map[string]any{"enum": []string{wireYesNo, wireChoice, wireScore}},
					"instructions": typed("string", "What is asked"),
					"yes":          typed("string", "yesNo: what yes means (optional)"),
					"no":           typed("string", "yesNo: what no means (optional)"),
					"options":      map[string]any{"type": "object", "description": "choice: two or more, each name with what it means", "additionalProperties": map[string]any{"type": "string"}},
					"levels":       map[string]any{"type": "array", "description": "score: two or more, lowest first", "items": map[string]any{"type": "string"}},
				}, "type", "instructions"),
			},
			"label": typed("string", "A few words saying what the call is for, shown to the user (optional)"),
		}, "required": []string{"state", "questions"}},
		OutputSchema: decideOutputSchema,
		Parallel:     true,
		Execute: func(ctx context.Context, id string, args map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			state := args["state"]
			if state == nil || state == "" {
				return agent.ToolResult{}, errors.New(`argument "state" is required: what to judge`)
			}
			raw, err := json.Marshal(args["questions"])
			if err != nil {
				return agent.ToolResult{}, err
			}
			questions, err := ParseQuestions(raw)
			if err != nil {
				return agent.ToolResult{}, err
			}
			script := scriptOf(id)
			if why := stops.reason(script); why != "" {
				return agent.ToolResult{}, fmt.Errorf("not called: an earlier model call in this script hit a limit (%s)", why)
			}
			res, err := s.callDecider(ctx, state, questions)
			stops.note(script, err)
			return res, err
		},
	}
}

// callDecider asks the decision model. Its cost counts toward the run and the
// session as any script's model call does, not toward TypedCost, which is for
// calls outside a run.
func (s *Session) callDecider(ctx context.Context, state any, questions map[string]agent.Question) (agent.ToolResult, error) {
	none := agent.ToolResult{}
	ref, run := strings.TrimSpace(s.settings.DecisionModel), s.budget.Load()
	if run.overCost() {
		return none, errors.New("not called: the run has reached its cost limit")
	}
	if s.limits.MaxCostUSD > 0 {
		if pc, _, err := s.settings.ResolveModel(ref); err == nil && (pc.ReportsCost == nil || !*pc.ReportsCost) {
			return none, fmt.Errorf("model %q: %w", ref, ErrCostNotReported)
		}
	}
	reply, err := s.settings.Decide(ctx, ref, state, questions)
	if ctx.Err() != nil {
		return none, ctx.Err()
	}
	if err != nil {
		var refused *ai.HTTPError
		if errors.As(err, &refused) {
			return none, &modelCallError{msg: err.Error(), kind: agent.ClassifyHTTP(refused.Status, refused.Body)}
		}
		return none, err
	}
	s.spent(ctx, run, reply.Usage)
	text, err := json.Marshal(reply.Answers)
	if err != nil {
		return none, err
	}
	res := agent.TextResult(string(text))
	res.Details = decideDetails{Answers: reply.Answers, Model: reply.Model, CostUSD: reply.Usage.Cost.Total}
	return res, nil
}
