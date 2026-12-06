package openai

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
)

// Embed calls the endpoint's OpenAI-compatible /embeddings: one vector per
// input, in input order. The provider's BaseURL must serve embeddings, which
// on some gateways is not where they serve chat.
func (p *Provider) Embed(ctx context.Context, req agent.EmbedRequest) (*agent.EmbedResult, error) {
	if len(req.Input) == 0 {
		return &agent.EmbedResult{Model: req.Model}, nil
	}
	payload := map[string]any{"model": req.Model, "input": req.Input}
	if req.Dimensions > 0 {
		payload["dimensions"] = req.Dimensions
	}
	var reply struct {
		Model string `json:"model"`
		Data  []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := p.jsonClient().Post(ctx, "/embeddings", payload, &reply); err != nil {
		return nil, fmt.Errorf("%s embeddings: %w", p.cfg.Name, err)
	}
	if len(reply.Data) != len(req.Input) {
		return nil, fmt.Errorf("%s embeddings: %d vectors for %d inputs", p.cfg.Name, len(reply.Data), len(req.Input))
	}
	res := &agent.EmbedResult{Model: reply.Model, Vectors: make([][]float32, len(req.Input))}
	if res.Model == "" {
		res.Model = req.Model
	}
	for _, d := range reply.Data {
		if d.Index < 0 || d.Index >= len(res.Vectors) || res.Vectors[d.Index] != nil {
			return nil, fmt.Errorf("%s embeddings: bad or repeated index %d", p.cfg.Name, d.Index)
		}
		res.Vectors[d.Index] = d.Embedding
	}
	res.Usage = embedUsage(reply.Usage)
	return res, nil
}

// embedUsage reads OpenAI's {prompt_tokens, total_tokens} and the gateway's
// cost, if it gives one.
func embedUsage(raw json.RawMessage) agent.Usage {
	var u struct {
		PromptTokens int64 `json:"prompt_tokens"`
		TotalTokens  int64 `json:"total_tokens"`
	}
	_ = json.Unmarshal(raw, &u)
	usage := agent.Usage{Input: u.PromptTokens, TotalTokens: u.TotalTokens}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.Input
	}
	if c, ok := ai.GatewayCost(raw); ok {
		usage.Cost.Input, usage.Cost.Total = c, c
	}
	return usage
}

func (p *Provider) jsonClient() ai.JSONClient {
	return ai.JSONClient{
		BaseURL:       p.cfg.BaseURL,
		APIKey:        p.cfg.APIKey,
		Headers:       p.cfg.Headers,
		UserAgent:     p.cfg.UserAgent,
		MaxRetries:    p.cfg.MaxRetries,
		MaxRetryDelay: p.cfg.MaxRetryDelay,
		HTTPClient:    p.cfg.HTTPClient,
	}
}
