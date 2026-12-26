// Package systemone calls decision models over the System One API (POST
// /systemone), as TypeSafe defines it and OpenCode Go serves it for Jev,
// Gemini Decision and GPT Luna Decision: typed questions about a state,
// answered with probabilities. https://docs.typesafe.ai/api/system-one
package systemone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
)

// API is the value recorded for providers configured with this API.
const API = "systemone"

// Config configures one System One endpoint.
type Config struct {
	Name          string // provider name, for errors
	BaseURL       string // e.g. https://opencode.ai/inference/go/systemone/v1
	APIKey        string
	Headers       map[string]string
	UserAgent     string        // default "malachi"
	MaxRetries    int           // default 3; negative disables retries
	MaxRetryDelay time.Duration // default 30s
	HTTPClient    *http.Client  // default ai.NewHTTPClient(0)
}

// Client answers decision requests.
type Client struct{ cfg Config }

// New returns a client for cfg.
func New(cfg Config) *Client {
	if cfg.Name == "" {
		cfg.Name = API
	}
	return &Client{cfg: cfg}
}

var _ agent.Decider = (*Client)(nil)

type question struct {
	Type         agent.QuestionType `json:"type"`
	Instructions string             `json:"instructions,omitempty"`
	Criteria     any                `json:"criteria,omitempty"`
}

type answer struct {
	Type          agent.QuestionType `json:"type"`
	Noul          *float64           `json:"noul"`
	Choice        string             `json:"choice"`
	Score         *float64           `json:"score"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

// Decide asks req's questions.
func (c *Client) Decide(ctx context.Context, req agent.DecideRequest) (*agent.DecideResult, error) {
	if len(req.Questions) == 0 {
		return nil, errors.New("systemone: a decision needs at least one question")
	}
	qs := make(map[string]question, len(req.Questions))
	for name, q := range req.Questions {
		wq, err := wireQuestion(q)
		if err != nil {
			return nil, fmt.Errorf("systemone: question %q: %w", name, err)
		}
		qs[name] = wq
	}
	payload := map[string]any{"model": req.Model, "state": req.State, "questions": qs}
	var reply struct {
		Model   string            `json:"model"`
		Answers map[string]answer `json:"answers"`
		Usage   json.RawMessage   `json:"usage"`
	}
	client := ai.JSONClient{
		BaseURL: c.cfg.BaseURL, APIKey: c.cfg.APIKey, Headers: c.cfg.Headers, UserAgent: c.cfg.UserAgent,
		MaxRetries: c.cfg.MaxRetries, MaxRetryDelay: c.cfg.MaxRetryDelay, HTTPClient: c.cfg.HTTPClient,
	}
	if err := client.Post(ctx, "/systemone", payload, &reply); err != nil {
		return nil, fmt.Errorf("%s decision: %w", c.cfg.Name, err)
	}
	res := &agent.DecideResult{Model: reply.Model, Answers: map[string]agent.Answer{}, Usage: usage(reply.Usage)}
	if res.Model == "" {
		res.Model = req.Model
	}
	for name, q := range req.Questions {
		a, ok := reply.Answers[name]
		if !ok {
			return nil, fmt.Errorf("%s decision: no answer to question %q", c.cfg.Name, name)
		}
		got, err := toAnswer(q, a)
		if err != nil {
			return nil, fmt.Errorf("%s decision: question %q: %w", c.cfg.Name, name, err)
		}
		res.Answers[name] = got
	}
	return res, nil
}

func wireQuestion(q agent.Question) (question, error) {
	w := question{Type: q.Type, Instructions: q.Instructions}
	switch q.Type {
	case agent.QuestionYesNo:
		if q.Yes != "" || q.No != "" {
			w.Criteria = map[string]string{"true": q.Yes, "false": q.No}
		}
	case agent.QuestionChoice:
		if len(q.Options) == 0 {
			return w, errors.New("a choice needs options")
		}
		w.Criteria = q.Options
	case agent.QuestionScore:
		if len(q.Levels) < 2 {
			return w, errors.New("a score needs at least two levels")
		}
		w.Criteria = q.Levels
	default:
		return w, fmt.Errorf("unknown question type %q", q.Type)
	}
	return w, nil
}

func toAnswer(q agent.Question, a answer) (agent.Answer, error) {
	if a.Type != q.Type {
		return agent.Answer{}, fmt.Errorf("asked for a %s, got a %s", q.Type, a.Type)
	}
	out := agent.Answer{Type: a.Type, Confidence: a.Confidence}
	switch a.Type {
	case agent.QuestionYesNo:
		if a.Noul == nil {
			return out, errors.New("the answer has no probability")
		}
		out.Yes = *a.Noul
	case agent.QuestionChoice:
		if a.Choice == "" {
			return out, errors.New("the answer has no choice")
		}
		out.Choice, out.Probabilities = a.Choice, a.Probabilities
	case agent.QuestionScore:
		if a.Score == nil {
			return out, errors.New("the answer has no score")
		}
		out.Score = *a.Score
		// Levels come back keyed "0", "1", ...: list them in order.
		out.LevelProbabilities = make([]float64, len(q.Levels))
		for k, p := range a.Probabilities {
			i, err := strconv.Atoi(k)
			if err != nil || i < 0 || i >= len(q.Levels) {
				return out, fmt.Errorf("probability for unknown level %q", k)
			}
			out.LevelProbabilities[i] = p
		}
	}
	return out, nil
}

// usage reads {input_tokens, output_tokens} and the gateway's cost.
func usage(raw json.RawMessage) agent.Usage {
	var u struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
	}
	_ = json.Unmarshal(raw, &u)
	out := agent.Usage{Input: u.Input, Output: u.Output, TotalTokens: u.Input + u.Output}
	if c, ok := ai.GatewayCost(raw); ok {
		out.Cost.Total = c
	}
	return out
}
