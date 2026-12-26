package coding

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/openai"
	"github.com/ddombrow/malachi/ai/systemone"
)

// ModelType is what model is for: openai.ModelEmbedding or
// openai.ModelDecision when the provider's configuration lists it so, else
// what the endpoint's model list said (once fetched), else "" (unknown,
// taken to be chat).
func (pc ProviderConfig) ModelType(model string) string {
	switch {
	case slices.Contains(pc.EmbeddingModels, model):
		return openai.ModelEmbedding
	case slices.Contains(pc.DecisionModels, model):
		return openai.ModelDecision
	case slices.Contains(pc.Models, model), slices.Contains(pc.ResponsesModels, model), slices.Contains(pc.GoogleModels, model), slices.Contains(pc.AnthropicModels, model):
		return openai.ModelChat
	}
	if infos, ok := cachedModelInfo(pc); ok {
		if i := slices.IndexFunc(infos, func(m openai.ModelInfo) bool { return m.ID == model }); i >= 0 {
			return infos[i].Type
		}
	}
	return ""
}

// lists reports whether pc names model: in its configuration, or in its
// endpoint's model list once fetched.
func (pc ProviderConfig) lists(model string) bool {
	if pc.ModelType(model) != "" {
		return true
	}
	infos, _ := cachedModelInfo(pc)
	return slices.ContainsFunc(infos, func(m openai.ModelInfo) bool { return m.ID == model })
}

// checkChat refuses a model that is not for conversation.
func (pc ProviderConfig) checkChat(model string) error {
	switch pc.ModelType(model) {
	case openai.ModelEmbedding:
		return fmt.Errorf("%s/%s is an embedding model, not a chat model: it turns text into vectors (coding.NewEmbedder)", pc.Name, model)
	case openai.ModelDecision:
		return fmt.Errorf("%s/%s is a decision model, not a chat model: it answers typed questions (coding.NewDecider)", pc.Name, model)
	}
	return nil
}

// NewEmbedder builds an embedder on pc's embeddings endpoint.
func (pc ProviderConfig) NewEmbedder() (agent.Embedder, error) {
	key, err := pc.ResolveAPIKey()
	if err != nil {
		return nil, err
	}
	switch pc.API {
	case "", openai.API:
		base := pc.EmbeddingsBaseURL
		if base == "" {
			base = pc.BaseURL
		}
		return openai.New(openai.Config{
			Name:       pc.Name,
			BaseURL:    base,
			HTTPClient: pc.httpClient(base),
			APIKey:     key,
			Headers:    pc.Headers,
			UserAgent:  UserAgent,
		}), nil
	}
	return nil, badRequest(fmt.Errorf("provider %s: embeddings are not supported for api %q", pc.Name, pc.API))
}

// NewDecider builds a decider on pc's System One endpoint.
func (pc ProviderConfig) NewDecider() (agent.Decider, error) {
	if pc.DecisionsBaseURL == "" {
		return nil, badRequest(fmt.Errorf("provider %s serves no decision models (no decisionsBaseUrl)", pc.Name))
	}
	key, err := pc.ResolveAPIKey()
	if err != nil {
		return nil, err
	}
	return systemone.New(systemone.Config{
		Name:       pc.Name,
		BaseURL:    pc.DecisionsBaseURL,
		HTTPClient: pc.httpClient(pc.DecisionsBaseURL),
		APIKey:     key,
		Headers:    pc.Headers,
		UserAgent:  UserAgent,
	}), nil
}

// NewEmbedder resolves ref ("provider/model", or a model that a provider
// lists) with the settings in home (Home() when empty) and returns an
// embedder for it, with the model id to put in its requests. It refuses a
// model known to be for something else.
func NewEmbedder(home, ref string) (agent.Embedder, string, error) {
	settings, err := loadTypedSettings(home)
	if err != nil {
		return nil, "", err
	}
	return settings.NewEmbedder(ref)
}

// NewDecider is NewEmbedder for decision models.
func NewDecider(home, ref string) (agent.Decider, string, error) {
	settings, err := loadTypedSettings(home)
	if err != nil {
		return nil, "", err
	}
	return settings.NewDecider(ref)
}

// NewEmbedder is the package's NewEmbedder with these settings, as a
// session's (Session.Settings).
func (s *Settings) NewEmbedder(ref string) (agent.Embedder, string, error) {
	pc, model, err := s.resolveTyped(ref, openai.ModelEmbedding)
	if err != nil {
		return nil, "", err
	}
	e, err := pc.NewEmbedder()
	return e, model, err
}

// NewDecider is the package's NewDecider with these settings.
func (s *Settings) NewDecider(ref string) (agent.Decider, string, error) {
	pc, model, err := s.resolveTyped(ref, openai.ModelDecision)
	if err != nil {
		return nil, "", err
	}
	d, err := pc.NewDecider()
	return d, model, err
}

func loadTypedSettings(home string) (*Settings, error) {
	if home == "" {
		home = Home()
	}
	return LoadSettings(home)
}

func (s *Settings) resolveTyped(ref, want string) (ProviderConfig, string, error) {
	if ref == "" {
		return ProviderConfig{}, "", badRequest(fmt.Errorf("no %s model given", want))
	}
	pc, model, err := s.ResolveModel(ref)
	if err != nil {
		return pc, model, badRequest(err)
	}
	if got := pc.ModelType(model); got != "" && got != want {
		return pc, model, badRequest(fmt.Errorf("%s/%s is %s model, but %s model is wanted", pc.Name, model, withArticle(got), withArticle(want)))
	}
	return pc, model, nil
}

// TakesImages reports whether model accepts images: the provider's
// visionModels lists it, or the endpoint's model list (once fetched) says so.
func (pc ProviderConfig) TakesImages(model string) bool {
	if slices.Contains(pc.VisionModels, model) {
		return true
	}
	if infos, ok := cachedModelInfo(pc); ok {
		if i := slices.IndexFunc(infos, func(m openai.ModelInfo) bool { return m.ID == model }); i >= 0 {
			return slices.Contains(infos[i].Input, "image")
		}
	}
	return false
}

// recommendedAPI is the wire protocol the endpoint's model list recommends
// for model, or "" when the list has not arrived or did not say.
func (pc ProviderConfig) recommendedAPI(model string) string {
	if infos, ok := cachedModelInfo(pc); ok {
		if i := slices.IndexFunc(infos, func(m openai.ModelInfo) bool { return m.ID == model }); i >= 0 {
			return infos[i].RecommendedAPI
		}
	}
	return ""
}

// usesResponses reports whether the endpoint's model list recommends
// /responses for model.
func (pc ProviderConfig) usesResponses(model string) bool {
	return pc.recommendedAPI(model) == openai.WireAPIResponses
}

// withArticle is a model type with "a" or "an" before it.
func withArticle(typ string) string {
	if strings.ContainsAny(typ[:min(1, len(typ))], "aeiou") {
		return "an " + typ
	}
	return "a " + typ
}
