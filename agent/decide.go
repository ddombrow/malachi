package agent

import "context"

// A decision model answers typed questions about some state (a work order,
// a diff, a message) with calibrated probabilities instead of text: a
// yes/no, one of a set of choices, or a level on a scale. It calls no tools
// and writes no prose, so its answer is never unreadable.

// QuestionType is the kind of answer a question wants.
type QuestionType string

const (
	// QuestionYesNo asks for the probability that the answer is yes.
	QuestionYesNo QuestionType = "noul"
	// QuestionChoice asks which of Options applies.
	QuestionChoice QuestionType = "choice"
	// QuestionScore asks where on the ordered Levels the state sits.
	QuestionScore QuestionType = "score"
)

// Question is one typed question. Instructions say what to judge; the other
// fields belong to one type each.
type Question struct {
	Type         QuestionType
	Instructions string
	// Yes and No optionally describe what each answer means (QuestionYesNo).
	Yes, No string
	// Options maps each choice's name to what it means (QuestionChoice).
	Options map[string]string
	// Levels describe the scale's levels, lowest first (QuestionScore).
	Levels []string
}

// DecideRequest asks Questions, keyed by names the caller chooses, about
// State: text, or any value that marshals to JSON.
type DecideRequest struct {
	Model     string
	State     any
	Questions map[string]Question
}

// Answer is the answer to one question.
type Answer struct {
	Type QuestionType
	// Yes is the probability that the answer is yes (QuestionYesNo).
	Yes float64
	// Choice is the likeliest option, and Probabilities every option's
	// probability (QuestionChoice).
	Choice        string
	Probabilities map[string]float64
	// Score is the probability-weighted mean level, counting the first as 0,
	// so it may fall between levels; LevelProbabilities holds each level's
	// probability, in Levels' order (QuestionScore).
	Score              float64
	LevelProbabilities []float64
	// Confidence is how sharply the probability is concentrated, from 0 to 1.
	// Nil when the model gives none, as some do for yes/no questions.
	Confidence *float64
}

// DecideResult is a decision model's answers, keyed like the questions.
type DecideResult struct {
	Model   string // as the endpoint reports it
	Answers map[string]Answer
	Usage   Usage
}

// Decider calls a decision model. Unlike a Provider it does not stream: a
// failed call is an error, and no answer is partial.
type Decider interface {
	Decide(ctx context.Context, req DecideRequest) (*DecideResult, error)
}
