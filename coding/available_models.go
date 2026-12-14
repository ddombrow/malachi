package coding

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/ddombrow/malachi/ai/openai"
)

// ModelTypes are the kinds of model AvailableModels lists: chat models hold
// sessions, embedding models are for Embed, decision models for Decide.
var ModelTypes = []string{openai.ModelChat, openai.ModelEmbedding, openai.ModelDecision}

// AvailableModel is one model a frontend can offer: the provider serving
// it, its id there, and its type, one of ModelTypes.
type AvailableModel struct {
	Provider ProviderConfig
	ID       string
	Type     string
}

// Ref is the model's reference, provider/model, as set_model and -model
// take it.
func (m AvailableModel) Ref() string { return m.Provider.Name + "/" + m.ID }

// BaseURL is the endpoint the model is called at: a provider may serve
// embeddings or decisions from another one than chat.
func (m AvailableModel) BaseURL() string {
	switch {
	case m.Type == openai.ModelEmbedding && m.Provider.EmbeddingsBaseURL != "":
		return m.Provider.EmbeddingsBaseURL
	case m.Type == openai.ModelDecision:
		return m.Provider.DecisionsBaseURL
	}
	return m.Provider.BaseURL
}

// CheckModelTypes refuses a type that is not one of ModelTypes.
func CheckModelTypes(types []string) error {
	for _, t := range types {
		if !slices.Contains(ModelTypes, t) {
			return fmt.Errorf("unknown model type %q: want chat, embedding or decision", t)
		}
	}
	return nil
}

// AvailableModels lists the models of the given types (chat models when
// none is given) that a frontend can offer: the current provider's first,
// then those of every other provider whose API key is set, by provider
// name; within a provider, by type in the order given. The lists are
// fetched live and at once; a provider whose list cannot be fetched gives
// its built-in ones. Providers on this machine other than the current one
// are left out, since nothing says they are running.
func (s *Session) AvailableModels(ctx context.Context, types ...string) []AvailableModel {
	if len(types) == 0 {
		types = []string{openai.ModelChat}
	}
	current := s.Provider()
	providers := []ProviderConfig{current}
	configs := s.settings.ProviderConfigs()
	for _, name := range slices.Sorted(maps.Keys(configs)) {
		pc := configs[name]
		if name == current.Name || pc.APIKeyEnv == "" && pc.APIKey == "" {
			continue
		}
		if _, err := pc.ResolveAPIKey(); err != nil {
			continue
		}
		providers = append(providers, pc)
	}

	lists := make([][]AvailableModel, len(providers))
	var wg sync.WaitGroup
	for i, pc := range providers {
		wg.Go(func() {
			infos, err := pc.FetchModelInfo(ctx)
			for _, typ := range types {
				var ids []string
				if typ == openai.ModelChat {
					// On failure the built-in list.
					ids, _ = chatModelsOf(pc, infos, err)
					if i == 0 && len(ids) == 0 {
						ids = []string{s.Model()}
					}
				} else {
					ids = typedModelsOf(pc, infos, typ)
				}
				for _, id := range ids {
					lists[i] = append(lists[i], AvailableModel{Provider: pc, ID: id, Type: typ})
				}
			}
		})
	}
	wg.Wait()
	return slices.Concat(lists...)
}

// typedModelsOf lists pc's embedding or decision models: those its
// configuration names, then any others its model list (infos) gives that
// type. A provider with no endpoint for the type serves none.
func typedModelsOf(pc ProviderConfig, infos []openai.ModelInfo, typ string) []string {
	var ids []string
	switch typ {
	case openai.ModelEmbedding:
		if pc.API != "" && pc.API != openai.API {
			return nil
		}
		ids = slices.Clone(pc.EmbeddingModels)
	case openai.ModelDecision:
		if pc.DecisionsBaseURL == "" {
			return nil
		}
		ids = slices.Clone(pc.DecisionModels)
	}
	for _, m := range infos {
		if m.Type == typ && !slices.Contains(ids, m.ID) {
			ids = append(ids, m.ID)
		}
	}
	return ids
}
