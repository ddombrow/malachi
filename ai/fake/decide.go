package fake

import (
	"context"
	"errors"
	"sync"

	"github.com/ddombrow/malachi/agent"
)

// Decider replays one scripted reply per Decide call, in order, and records
// the requests.
type Decider struct {
	mu       sync.Mutex
	replies  []func(agent.DecideRequest) (*agent.DecideResult, error)
	Requests []agent.DecideRequest
}

// NewDecider returns a decider that answers with replies, in order.
func NewDecider(replies ...func(agent.DecideRequest) (*agent.DecideResult, error)) *Decider {
	return &Decider{replies: replies}
}

// Answers is a reply giving answers, with the request's model.
func Answers(answers map[string]agent.Answer) func(agent.DecideRequest) (*agent.DecideResult, error) {
	return func(req agent.DecideRequest) (*agent.DecideResult, error) {
		return &agent.DecideResult{Model: req.Model, Answers: answers}, nil
	}
}

func (d *Decider) Decide(ctx context.Context, req agent.DecideRequest) (*agent.DecideResult, error) {
	d.mu.Lock()
	d.Requests = append(d.Requests, req)
	var reply func(agent.DecideRequest) (*agent.DecideResult, error)
	if len(d.replies) > 0 {
		reply, d.replies = d.replies[0], d.replies[1:]
	}
	d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reply == nil {
		return nil, errors.New("fake decider: no scripted reply left")
	}
	return reply(req)
}

// Embedder returns vectors from Vector, which is deterministic per text so
// tests can compare them; by default each text's vector counts its bytes
// into 8 buckets. It records the requests.
type Embedder struct {
	mu       sync.Mutex
	Vector   func(text string) []float32
	Requests []agent.EmbedRequest
}

func (e *Embedder) Embed(ctx context.Context, req agent.EmbedRequest) (*agent.EmbedResult, error) {
	e.mu.Lock()
	e.Requests = append(e.Requests, req)
	vec := e.Vector
	e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if vec == nil {
		vec = buckets
	}
	res := &agent.EmbedResult{Model: req.Model}
	for _, t := range req.Input {
		res.Vectors = append(res.Vectors, vec(t))
		res.Usage.Input += int64(len(t))
	}
	res.Usage.TotalTokens = res.Usage.Input
	return res, nil
}

func buckets(text string) []float32 {
	v := make([]float32, 8)
	for i := 0; i < len(text); i++ {
		v[int(text[i])%8]++
	}
	return v
}

var (
	_ agent.Decider  = (*Decider)(nil)
	_ agent.Embedder = (*Embedder)(nil)
)
