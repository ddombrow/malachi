package coding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ddombrow/malachi/agent"
)

// Embedding and decision models called on their own, outside any run: what
// RPC's embed and decide commands and the CLI's -embed and -decide do. The
// JSON shapes here are those frontends' wire format (malachi extensions;
// Pi has no such calls). Neither counts against a run's limits.

// EmbedReply is an embedding call's result: one vector per input, in
// order.
type EmbedReply struct {
	Model   string      `json:"model"`
	Vectors [][]float32 `json:"vectors"`
	Usage   agent.Usage `json:"usage"`
}

// Embed turns input into vectors with the embedding model ref names
// ("provider/model"). dimensions, when above 0, shortens the vectors on
// models that support it.
func (s *Settings) Embed(ctx context.Context, ref string, input []string, dimensions int) (*EmbedReply, error) {
	if len(input) == 0 {
		return nil, errors.New("nothing to embed: input is empty")
	}
	if dimensions < 0 {
		return nil, fmt.Errorf("dimensions must be positive, not %d", dimensions)
	}
	e, model, err := s.NewEmbedder(ref)
	if err != nil {
		return nil, err
	}
	res, err := e.Embed(ctx, agent.EmbedRequest{Model: model, Input: input, Dimensions: dimensions})
	if err != nil {
		return nil, err
	}
	return &EmbedReply{Model: res.Model, Vectors: res.Vectors, Usage: res.Usage}, nil
}

// Question types on the wire. System One calls a yes/no question "noul";
// the wire says what it is.
const (
	wireYesNo  = "yesNo"
	wireChoice = "choice"
	wireScore  = "score"
)

var wireTypes = map[string]agent.QuestionType{
	wireYesNo: agent.QuestionYesNo, wireChoice: agent.QuestionChoice, wireScore: agent.QuestionScore,
}

// questionWire is one question as the wire gives it.
type questionWire struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Yes          string            `json:"yes"`
	No           string            `json:"no"`
	Options      map[string]string `json:"options"`
	Levels       []string          `json:"levels"`
}

// ParseQuestions reads questions as the wire gives them, keyed by names
// the caller chooses:
//
//	{"ui":   {"type": "yesNo", "instructions": "...", "yes": "...", "no": "..."},
//	 "area": {"type": "choice", "instructions": "...", "options": {"api": "...", "cli": "..."}},
//	 "risk": {"type": "score", "instructions": "...", "levels": ["low", "medium", "high"]}}
//
// yes and no (what each answer means) are optional. An unknown field is
// an error, so a misspelled one is not silently dropped.
func ParseQuestions(raw json.RawMessage) (map[string]agent.Question, error) {
	var named map[string]json.RawMessage
	if err := json.Unmarshal(raw, &named); err != nil || named == nil {
		return nil, errors.New("questions must be an object of named questions")
	}
	if len(named) == 0 {
		return nil, errors.New("questions is empty: ask at least one")
	}
	out := make(map[string]agent.Question, len(named))
	for name, q := range named {
		var w questionWire
		dec := json.NewDecoder(bytes.NewReader(q))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&w); err != nil {
			return nil, fmt.Errorf("question %q: %w (want type, instructions, and yes/no, options or levels)", name, err)
		}
		typ, ok := wireTypes[w.Type]
		if !ok {
			return nil, fmt.Errorf("question %q: type must be %q, %q or %q, not %q", name, wireYesNo, wireChoice, wireScore, w.Type)
		}
		q := agent.Question{Type: typ, Instructions: w.Instructions}
		switch typ {
		case agent.QuestionYesNo:
			if w.Options != nil || w.Levels != nil {
				return nil, fmt.Errorf("question %q: a yesNo question takes yes and no, not options or levels", name)
			}
			q.Yes, q.No = w.Yes, w.No
		case agent.QuestionChoice:
			if len(w.Options) < 2 || w.Levels != nil || w.Yes != "" || w.No != "" {
				return nil, fmt.Errorf("question %q: a choice takes options, two or more, naming each choice and what it means", name)
			}
			q.Options = w.Options
		case agent.QuestionScore:
			if len(w.Levels) < 2 || w.Options != nil || w.Yes != "" || w.No != "" {
				return nil, fmt.Errorf("question %q: a score takes levels, two or more, lowest first", name)
			}
			q.Levels = w.Levels
		}
		out[name] = q
	}
	return out, nil
}

// DecideReply is a decision call's result, its answers keyed like the
// questions.
type DecideReply struct {
	Model   string                    `json:"model"`
	Answers map[string]DecisionAnswer `json:"answers"`
	Usage   agent.Usage               `json:"usage"`
}

// DecisionAnswer is one answer on the wire. A yesNo answer has yes, the
// probability that the answer is yes; a choice has choice, the likeliest
// option, and every option's probability; a score has score, the
// probability-weighted mean level counting the first as 0, and
// levelProbabilities in the levels' order. confidence, from 0 to 1, is
// left out when the model gives none.
type DecisionAnswer struct {
	Type               string             `json:"type"`
	Yes                *float64           `json:"yes,omitempty"`
	Choice             string             `json:"choice,omitempty"`
	Probabilities      map[string]float64 `json:"probabilities,omitempty"`
	Score              *float64           `json:"score,omitempty"`
	LevelProbabilities []float64          `json:"levelProbabilities,omitempty"`
	Confidence         *float64           `json:"confidence,omitempty"`
}

// Decide asks the decision model ref names the questions about state:
// text, or any value that marshals to JSON.
func (s *Settings) Decide(ctx context.Context, ref string, state any, questions map[string]agent.Question) (*DecideReply, error) {
	if state == nil {
		return nil, errors.New("a decision needs a state to judge")
	}
	if len(questions) == 0 {
		return nil, errors.New("a decision needs at least one question")
	}
	d, model, err := s.NewDecider(ref)
	if err != nil {
		return nil, err
	}
	res, err := d.Decide(ctx, agent.DecideRequest{Model: model, State: state, Questions: questions})
	if err != nil {
		return nil, err
	}
	out := &DecideReply{Model: res.Model, Answers: make(map[string]DecisionAnswer, len(res.Answers)), Usage: res.Usage}
	for name, a := range res.Answers {
		w := DecisionAnswer{Confidence: a.Confidence}
		switch a.Type {
		case agent.QuestionYesNo:
			w.Type, w.Yes = wireYesNo, &a.Yes
		case agent.QuestionChoice:
			w.Type, w.Choice, w.Probabilities = wireChoice, a.Choice, a.Probabilities
		case agent.QuestionScore:
			w.Type, w.Score, w.LevelProbabilities = wireScore, &a.Score, a.LevelProbabilities
		}
		out.Answers[name] = w
	}
	return out, nil
}
