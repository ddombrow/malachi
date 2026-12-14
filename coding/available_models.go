package coding

import (
	"context"
	"maps"
	"slices"
	"sync"
)

// AvailableModel is one model a frontend can offer: the provider serving
// it and its id there.
type AvailableModel struct {
	Provider ProviderConfig
	ID       string
}

// Ref is the model's reference, provider/model, as set_model and -model
// take it.
func (m AvailableModel) Ref() string { return m.Provider.Name + "/" + m.ID }

// AvailableModels lists the chat models a frontend's model menu offers: the
// current provider's first, then those of every other provider whose API
// key is set, by provider name. The lists are fetched live and at once; a
// provider whose list cannot be fetched gives its built-in one. Providers
// on this machine other than the current one are left out, since nothing
// says they are running.
func (s *Session) AvailableModels(ctx context.Context) []AvailableModel {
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

	lists := make([][]string, len(providers))
	var wg sync.WaitGroup
	for i, pc := range providers {
		wg.Go(func() {
			// On failure chatModels gives the built-in list with its error.
			lists[i], _ = chatModels(ctx, pc)
		})
	}
	wg.Wait()

	if len(lists[0]) == 0 {
		lists[0] = []string{s.Model()}
	}
	var out []AvailableModel
	for i, pc := range providers {
		for _, id := range lists[i] {
			out = append(out, AvailableModel{Provider: pc, ID: id})
		}
	}
	return out
}
