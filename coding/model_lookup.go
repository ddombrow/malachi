package coding

import (
	"context"
	"fmt"
	"slices"

	"github.com/ddombrow/malachi/ai/openai"
)

// ModelDetails is what malachi knows about one model: enough for a
// program that lets people pick models to check a choice before a run
// fails on it.
type ModelDetails struct {
	Provider string // the provider it resolved to
	Model    string // the model id at that provider
	// Type is what it is for: openai.ModelChat, ModelEmbedding or
	// ModelDecision. A model nothing describes counts as chat.
	Type string
	// ContextWindow is its window in tokens, as a session would use it.
	ContextWindow int
	// Images says it takes images: the provider's visionModels, or the
	// endpoint's list says so.
	Images bool
	// ReportsCost says each reply's usage carries its cost
	// (ProviderConfig.ReportsCost).
	ReportsCost bool
	// Listed says the provider's configuration or the endpoint's model list
	// names it. A model neither names may still work, but most likely the
	// id is wrong.
	Listed bool
	// ListError is why the endpoint's model list could not be read, such
	// as a missing key; Listed then rests on the configuration alone.
	ListError error
}

// LookupModel describes ref ("provider/model", or a model a provider
// lists) under settings. It reads the provider's model list, which is
// cached for the process for an hour; an error is for a ref that does not
// resolve, not for a list that could not be read.
func LookupModel(ctx context.Context, settings *Settings, ref string) (ModelDetails, error) {
	pc, model, err := settings.ResolveModel(ref)
	if err != nil {
		return ModelDetails{}, err
	}
	if pc.Name == "" {
		return ModelDetails{}, fmt.Errorf("no provider for %q", ref)
	}
	infos, listErr := pc.FetchModelInfo(ctx)
	return pc.describe(model, infos, listErr), nil
}

// ListModels describes every model the provider's configuration or its
// endpoint's list names, in that order and each once. The error is the
// list's; the configured models are still described.
func (pc ProviderConfig) ListModels(ctx context.Context) ([]ModelDetails, error) {
	infos, listErr := pc.FetchModelInfo(ctx)
	var ids []string
	for _, l := range [][]string{pc.Models, pc.ResponsesModels, pc.GoogleModels, pc.AnthropicModels, pc.EmbeddingModels, pc.DecisionModels} {
		for _, id := range l {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	for _, m := range infos {
		if !slices.Contains(ids, m.ID) {
			ids = append(ids, m.ID)
		}
	}
	out := make([]ModelDetails, len(ids))
	for i, id := range ids {
		out[i] = pc.describe(id, infos, listErr)
	}
	return out, listErr
}

func (pc ProviderConfig) describe(model string, infos []openai.ModelInfo, listErr error) ModelDetails {
	d := ModelDetails{
		Provider:      pc.Name,
		Model:         model,
		Type:          pc.ModelType(model),
		ContextWindow: pc.ContextWindowFor(model),
		Images:        pc.TakesImages(model),
		ReportsCost:   pc.ReportsCost != nil && *pc.ReportsCost,
		ListError:     listErr,
	}
	for _, l := range [][]string{pc.Models, pc.ResponsesModels, pc.GoogleModels, pc.AnthropicModels, pc.EmbeddingModels, pc.DecisionModels} {
		d.Listed = d.Listed || slices.Contains(l, model)
	}
	if i := slices.IndexFunc(infos, func(m openai.ModelInfo) bool { return m.ID == model }); i >= 0 {
		d.Listed = true
		d.Images = d.Images || slices.Contains(infos[i].Input, "image")
	}
	if d.Type == "" {
		d.Type = openai.ModelChat
	}
	return d
}
