package rpc

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// get_available_models lists every keyed provider's live models, not only
// the current one's: a provider with no presets, as OpenRouter has none,
// was missing altogether. One whose endpoint fails falls back to its
// presets, and one with no key is left out.
func TestAvailableModelsListsEveryProvidersLiveModels(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"vendor/one"},{"id":"vendor/two"}]}`)
	}))
	defer live.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer down.Close()

	settings := &coding.Settings{Providers: map[string]coding.ProviderConfig{
		"zz-live":  {BaseURL: live.URL, APIKey: "k"},
		"zz-down":  {BaseURL: down.URL, APIKey: "k", Models: []string{"preset"}},
		"zz-nokey": {BaseURL: live.URL, APIKeyEnv: "MALACHI_TEST_UNSET_KEY"},
	}}
	s, err := coding.Open(coding.Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	got := map[string][]string{}
	for _, m := range availableModels(context.Background(), s) {
		got[m.Provider] = append(got[m.Provider], m.ID)
	}
	if ids := got["zz-live"]; len(ids) != 2 || ids[0] != "vendor/one" || ids[1] != "vendor/two" {
		t.Errorf("live provider's models: %v", ids)
	}
	if ids := got["zz-down"]; len(ids) != 1 || ids[0] != "preset" {
		t.Errorf("failing provider's presets: %v", ids)
	}
	if ids, ok := got["zz-nokey"]; ok {
		t.Errorf("provider without a key listed: %v", ids)
	}
}
