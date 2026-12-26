package coding

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ddombrow/malachi/ai/openai"
)

// liveModelsTTL is how long a provider's fetched model list is trusted
// before the next session fetches it again.
const liveModelsTTL = time.Hour

// modelPrefetchTimeout bounds the background fetch a session starts when it
// opens.
const modelPrefetchTimeout = 15 * time.Second

// liveModels caches each endpoint's model list for the whole process, so
// sessions that open one after another (a /new, an app switching projects)
// do not each fetch it. Keyed by provider name and base URL, since settings
// may point a preset somewhere else.
var liveModels = struct {
	sync.Mutex
	m map[string]liveModelList
}{m: map[string]liveModelList{}}

type liveModelList struct {
	models  []openai.ModelInfo
	fetched time.Time
}

func liveKey(pc ProviderConfig) string { return pc.Name + "\x00" + pc.BaseURL }

// cachedModelInfo returns the provider's fetched model list while it is
// fresh.
func cachedModelInfo(pc ProviderConfig) ([]openai.ModelInfo, bool) {
	liveModels.Lock()
	defer liveModels.Unlock()
	l, ok := liveModels.m[liveKey(pc)]
	if !ok || time.Since(l.fetched) > liveModelsTTL {
		return nil, false
	}
	return l.models, true
}

func storeModelInfo(pc ProviderConfig, models []openai.ModelInfo) {
	liveModels.Lock()
	defer liveModels.Unlock()
	liveModels.m[liveKey(pc)] = liveModelList{models: models, fetched: time.Now()}
}

// FetchModelInfo lists the models the endpoint currently serves, with the
// limits and input kinds it reports, and caches the list for the process.
func (pc ProviderConfig) FetchModelInfo(ctx context.Context) ([]openai.ModelInfo, error) {
	if cached, ok := cachedModelInfo(pc); ok {
		return cached, nil
	}
	key, err := pc.ResolveAPIKey()
	if err != nil {
		return nil, err
	}
	switch pc.API {
	case "", openai.API:
		infos, err := openai.New(openai.Config{
			Name:       pc.Name,
			BaseURL:    pc.BaseURL,
			APIKey:     key,
			Headers:    pc.Headers,
			UserAgent:  UserAgent,
			HTTPClient: pc.httpClient(pc.BaseURL),
		}).ListModelInfo(ctx)
		if err != nil {
			return nil, err
		}
		if len(infos) > 0 {
			storeModelInfo(pc, infos)
		}
		return infos, nil
	}
	return nil, fmt.Errorf("provider %s: listing models is not supported for api %q", pc.Name, pc.API)
}

// FetchModels lists the ids of the models the endpoint currently serves.
func (pc ProviderConfig) FetchModels(ctx context.Context) ([]string, error) {
	infos, err := pc.FetchModelInfo(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(infos))
	for i, m := range infos {
		ids[i] = m.ID
	}
	return ids, nil
}

// ContextWindowFor is model's context window in tokens: the user's
// contextWindows entry for it, else what the endpoint's model list reported
// (once fetched), else the provider's contextWindow, else the default.
func (pc ProviderConfig) ContextWindowFor(model string) int {
	if w := pc.ContextWindows[model]; w > 0 {
		return w
	}
	if infos, ok := cachedModelInfo(pc); ok {
		i := slices.IndexFunc(infos, func(m openai.ModelInfo) bool { return m.ID == model })
		if i >= 0 && infos[i].ContextWindow > 0 {
			return infos[i].ContextWindow
		}
	}
	return pc.ContextWindowTokens()
}

// prefetchModels fetches the provider's model list in the background when a
// session opens, so its context window is known before the first request
// rather than only once a model picker asks. Failures are left to the
// picker, which reports them.
func (s *Session) prefetchModels() {
	s.mu.Lock()
	pc := s.provider
	s.mu.Unlock()
	if _, ok := cachedModelInfo(pc); ok {
		return
	}
	if _, err := pc.ResolveAPIKey(); err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(s.life, modelPrefetchTimeout)
		defer cancel()
		_, _ = pc.FetchModelInfo(ctx)
	}()
}
