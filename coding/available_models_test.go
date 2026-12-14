package coding

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ddombrow/malachi/ai/fake"
)

// AvailableModels lists typed models from the configuration and from the
// live list, and only from providers with an endpoint for the type.
func TestAvailableModelsByType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"chat"},{"id":"vec"},{"id":"vec-live","type":"embedding"},{"id":"judge-live","type":"decision"}]}`)
	}))
	defer srv.Close()
	settings := &Settings{DefaultProvider: "p", DefaultModel: "chat", Providers: map[string]ProviderConfig{
		"p":    {BaseURL: srv.URL, APIKey: "k", EmbeddingModels: []string{"vec"}},
		"zz-d": {BaseURL: srv.URL + "/x", APIKey: "k", DecisionModels: []string{"judge"}, DecisionsBaseURL: srv.URL + "/dec"},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var got []string
	for _, m := range s.AvailableModels(context.Background(), "embedding", "decision", "chat") {
		if m.Provider.Name == "p" || m.Provider.Name == "zz-d" {
			got = append(got, m.Type+":"+m.Ref())
		}
	}
	// p has no decision endpoint, so judge-live is not offered there; vec
	// is an embedding model on p, by its configuration, but chat on zz-d.
	want := []string{
		"embedding:p/vec", "embedding:p/vec-live", "chat:p/chat",
		"embedding:zz-d/vec-live", "decision:zz-d/judge", "decision:zz-d/judge-live", "chat:zz-d/chat", "chat:zz-d/vec",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// A slow provider other than the current one gives its built-in list
// rather than hold up everyone's.
func TestAvailableModelsDoNotWaitForASlowProvider(t *testing.T) {
	defer func(d time.Duration) { otherProviderTimeout = d }(otherProviderTimeout)
	otherProviderTimeout = 50 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	settings := &Settings{DefaultProvider: "zz-fast", DefaultModel: "a", Providers: map[string]ProviderConfig{
		"zz-fast": {BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"a"}},
		"zz-slow": {BaseURL: slow.URL, APIKey: "k", Models: []string{"preset"}},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Now()
	var got []string
	for _, m := range s.AvailableModels(context.Background()) {
		if m.Provider.Name == "zz-slow" {
			got = append(got, m.ID)
		}
	}
	if time.Since(start) > 5*time.Second || !slices.Equal(got, []string{"preset"}) {
		t.Errorf("after %v: %v", time.Since(start), got)
	}
}
