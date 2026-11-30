package coding

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// modelListServer serves an OpenCode-style model list and counts the times
// it was asked for it.
func modelListServer(t *testing.T, lists *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		lists.Add(1)
		_, _ = io.WriteString(w, `{"object":"list","data":[
			{"id":"big","limit":{"context":1000000}},
			{"id":"pinned","limit":{"context":262144}},
			{"id":"silent"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A session fetches its provider's model list when it opens, and the context
// window it measures against becomes the one the endpoint reports for its
// model. The user's contextWindows entry still wins; a model the list gives
// no window for falls back to the provider's contextWindow. Later sessions
// reuse the list instead of fetching it again.
func TestContextWindowFromModelList(t *testing.T) {
	var lists atomic.Int32
	srv := modelListServer(t, &lists)
	settings := &Settings{DefaultProvider: "p", Providers: map[string]ProviderConfig{
		"p": {BaseURL: srv.URL, DefaultModel: "big", ContextWindow: 300000, ContextWindows: map[string]int{"pinned": 5000}},
	}}
	pc := settings.ProviderConfigs()["p"]
	if got := pc.ContextWindowFor("big"); got != 300000 {
		t.Fatalf("before the list arrives, big = %d, want the provider's 300000", got)
	}

	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	deadline := time.Now().Add(5 * time.Second)
	for s.ContextWindow() != 1000000 {
		if time.Now().After(deadline) {
			t.Fatalf("window = %d, want the listed 1000000", s.ContextWindow())
		}
		time.Sleep(10 * time.Millisecond)
	}

	for model, want := range map[string]int{"big": 1000000, "pinned": 5000, "silent": 300000, "unlisted": 300000} {
		if got := pc.ContextWindowFor(model); got != want {
			t.Errorf("window of %s = %d, want %d", model, got, want)
		}
	}

	again, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if again.ContextWindow() != 1000000 {
		t.Errorf("a second session's window = %d, want the cached 1000000", again.ContextWindow())
	}
	if n := lists.Load(); n != 1 {
		t.Errorf("model list fetched %d times, want once", n)
	}
}

// contextWindows in settings.json adds to a preset's entries rather than
// replacing the preset.
func TestProviderOverrideMergesContextWindows(t *testing.T) {
	home := t.TempDir()
	body := `{"providers":{"opencode-go":{"contextWindows":{"claude-haiku-5-5":1000000}}}}`
	if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(home)
	if err != nil {
		t.Fatal(err)
	}
	pc := s.ProviderConfigs()["opencode-go"]
	if got := pc.ContextWindowFor("claude-haiku-5-5"); got != 1000000 {
		t.Errorf("claude-haiku-5-5 = %d, want 1000000", got)
	}
	if pc.BaseURL == "" {
		t.Error("override dropped the preset")
	}
}
