package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// ModelInfo is what an endpoint's model list says about one model. The
// OpenAI API itself gives only ids; gateways often add more, and fields they
// leave out are zero.
type ModelInfo struct {
	ID string
	// ContextWindow is the model's context window in tokens: OpenCode's and
	// models.dev's limit.context, or OpenRouter's context_length.
	ContextWindow int
	// Input lists the kinds of input the model accepts ("text", "image",
	// ...), from modalities.input or OpenRouter's
	// architecture.input_modalities; nil when not said.
	Input []string
	// Type is what the model is for, when the endpoint says: OpenCode
	// lists "chat", "embedding" and "decision".
	Type string
	// RecommendedAPI is the wire protocol the endpoint recommends for the
	// model, when it says: OpenCode gives "chat-completions", "responses",
	// "messages", "generate-content", "interactions", "embeddings" or
	// "systemone".
	RecommendedAPI string
}

// Model types an endpoint's list may give.
const (
	ModelChat      = "chat"
	ModelEmbedding = "embedding"
	ModelDecision  = "decision"
)

// Chat reports whether the model can hold a conversation: its type is chat,
// or the endpoint did not say.
func (m ModelInfo) Chat() bool { return m.Type == "" || m.Type == ModelChat }

// modalityKinds reduces media types to their kinds, as OpenCode Console
// lists "image/png" and "image/jpeg" where others list "image": each kind
// once, in the order first seen. Nil stays nil.
func modalityKinds(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, m := range in {
		kind, _, _ := strings.Cut(m, "/")
		if !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	return out
}

// ListModels fetches the model ids served by the endpoint (GET /models).
func (p *Provider) ListModels(ctx context.Context) ([]string, error) {
	infos, err := p.ListModelInfo(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(infos))
	for i, m := range infos {
		ids[i] = m.ID
	}
	return ids, nil
}

// ListModelInfo fetches the models the endpoint serves (GET /models), sorted
// by id, with whatever limits and input kinds the endpoint reports.
func (p *Provider) ListModelInfo(ctx context.Context) ([]ModelInfo, error) {
	url := strings.TrimRight(p.cfg.BaseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", p.cfg.UserAgent)
	if p.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	for k, v := range p.cfg.Headers {
		req.Header.Set(k, v)
	}
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, &httpError{status: resp.StatusCode, body: string(body)}
	}
	var parsed struct {
		Data []struct {
			ID             string `json:"id"`
			Type           string `json:"type"`
			RecommendedAPI string `json:"recommended_api"`
			Limit          struct {
				Context int `json:"context"`
			} `json:"limit"`
			ContextLength int `json:"context_length"`
			Modalities    struct {
				Input []string `json:"input"`
			} `json:"modalities"`
			Architecture struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode model list: %w", err)
	}
	out := make([]ModelInfo, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		if m.ID == "" {
			continue
		}
		info := ModelInfo{ID: m.ID, ContextWindow: m.Limit.Context, Input: m.Modalities.Input, Type: m.Type, RecommendedAPI: m.RecommendedAPI}
		if info.ContextWindow <= 0 {
			info.ContextWindow = max(m.ContextLength, 0)
		}
		if info.Input == nil {
			info.Input = m.Architecture.InputModalities
		}
		info.Input = modalityKinds(info.Input)
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
