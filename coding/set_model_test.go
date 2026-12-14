package coding

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
)

// After a switch to another provider, a bare model id stays with it when
// it lists the model, rather than going to the default provider: picking
// "kimi-k3" on opencode sent it to opencode-go.
func TestSetModelKeepsBareIDsOnTheCurrentProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"live-only"}]}`)
	}))
	defer srv.Close()
	settings := &Settings{DefaultProvider: "home", DefaultModel: "shared", Providers: map[string]ProviderConfig{
		"home":  {BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"shared", "home-only"}},
		"other": {BaseURL: srv.URL, APIKey: "k", Models: []string{"shared", "other-only"}},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetModel("other/other-only"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Provider().FetchModelInfo(context.Background()); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]string{
		"shared":       "other/shared",    // both list it: the current one
		"live-only":    "other/live-only", // only the live list has it
		"home-only":    "home/home-only",  // the current one does not: as before
		"home/shared":  "home/shared",
		"other/shared": "other/shared",
	} {
		if err := s.SetModel("other/other-only"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetModel(ref); err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
		if got := s.Provider().Name + "/" + s.Model(); got != want {
			t.Errorf("SetModel(%q) on other: %s, want %s", ref, got, want)
		}
	}
}
