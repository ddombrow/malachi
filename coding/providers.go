package coding

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
)

// ProviderChoice is one configured provider, as a frontend's provider
// switcher lists it.
type ProviderChoice struct {
	Name        string // what a model reference starts with, as in openrouter/<model>
	DisplayName string
	// MissingKey is the variable holding the provider's API key when it is
	// not set, so the provider cannot be used yet; empty when it can.
	MissingKey string
	// Local is the host:port of a provider served on this machine, such as
	// Ollama's localhost:11434. Nothing checks that it is running, so a
	// frontend says where it is rather than presenting it as ready.
	Local string
}

// Providers lists the built-in and configured providers by name.
func (s *Session) Providers() []ProviderChoice {
	configs := s.settings.ProviderConfigs()
	out := make([]ProviderChoice, 0, len(configs))
	for _, name := range slices.Sorted(maps.Keys(configs)) {
		pc := configs[name]
		c := ProviderChoice{Name: name, DisplayName: pc.DisplayName, Local: localAddress(pc.BaseURL)}
		if _, err := pc.ResolveAPIKey(); err != nil {
			var missing *MissingKeyError
			if errors.As(err, &missing) {
				c.MissingKey = missing.Env
			}
		}
		out = append(out, c)
	}
	return out
}

// ProviderModels lists the chat models the named provider serves, as Models
// does for the current one, without switching to it. A provider whose API
// key is not set returns a *MissingKeyError rather than a list it could not
// use.
func (s *Session) ProviderModels(ctx context.Context, name string) ([]string, error) {
	pc, ok := s.settings.ProviderConfigs()[name]
	if !ok {
		return nil, fmt.Errorf("unknown provider %q", name)
	}
	if _, err := pc.ResolveAPIKey(); err != nil {
		return nil, err
	}
	return chatModels(ctx, pc)
}

// localAddress is baseURL's host:port when it names this machine, else "".
func localAddress(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if host != "localhost" {
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return ""
		}
	}
	return u.Host
}
