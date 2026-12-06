package coding

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ddombrow/malachi/ai/openai"
)

func TestLookupModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[
			{"id":"chatty","limit":{"context":400000},"modalities":{"input":["text","image"]}},
			{"id":"vectors","type":"embedding"},
			{"id":"judge","type":"decision"}]}`)
	}))
	defer srv.Close()
	t.Setenv("MALACHI_TEST_LOOKUP_KEY", "k")
	settings := &Settings{DefaultProvider: "gw", Providers: map[string]ProviderConfig{
		"gw":      {BaseURL: srv.URL, APIKeyEnv: "MALACHI_TEST_LOOKUP_KEY", Models: []string{"configured"}, ReportsCost: new(bool)},
		"keyless": {BaseURL: srv.URL + "/nowhere", APIKeyEnv: "MALACHI_TEST_UNSET_KEY", Models: []string{"m"}},
	}}
	*settings.Providers["gw"].ReportsCost = true
	ctx := context.Background()
	look := func(ref string) ModelDetails {
		t.Helper()
		d, err := LookupModel(ctx, settings, ref)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	if d := look("gw/chatty"); d.Type != openai.ModelChat || d.ContextWindow != 400000 || !d.Images || !d.ReportsCost || !d.Listed || d.ListError != nil {
		t.Errorf("chatty: %+v", d)
	}
	if d := look("gw/vectors"); d.Type != openai.ModelEmbedding || !d.Listed {
		t.Errorf("vectors: %+v", d)
	}
	if d := look("gw/judge"); d.Type != openai.ModelDecision {
		t.Errorf("judge: %+v", d)
	}
	if d := look("gw/configured"); !d.Listed || d.Images || d.ContextWindow != defaultContextWindow {
		t.Errorf("configured: %+v", d)
	}
	if d := look("gw/typo"); d.Listed || d.Type != openai.ModelChat {
		t.Errorf("an unlisted model: %+v", d)
	}

	// Without a key the list cannot be read: the configuration still
	// answers, and ListError says why.
	t.Setenv("MALACHI_TEST_UNSET_KEY", "")
	d := look("keyless/m")
	var mk *MissingKeyError
	if !d.Listed || d.ReportsCost || !errors.As(d.ListError, &mk) || mk.Env != "MALACHI_TEST_UNSET_KEY" {
		t.Errorf("keyless: %+v", d)
	}

	models, err := settings.ProviderConfigs()["gw"].ListModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range models {
		ids = append(ids, m.Provider+"/"+m.Model+":"+m.Type)
	}
	// Configured models first, then the list's, each once.
	want := []string{"gw/configured:chat", "gw/chatty:chat", "gw/judge:decision", "gw/vectors:embedding"}
	if len(ids) == 0 || ids[0] != want[0] {
		t.Fatalf("ListModels = %v, want %v", ids, want)
	}
	slices.Sort(ids[1:])
	if !slices.Equal(ids, want) {
		t.Fatalf("ListModels = %v, want %v", ids, want)
	}
}

// OpenCode Go and OpenRouter report each reply's cost; a user's setting
// can say so for another gateway, or take it back.
func TestReportsCostPresets(t *testing.T) {
	ps := (&Settings{}).ProviderConfigs()
	for name, want := range map[string]bool{"opencode-go": true, "openrouter": true, "openai": false, "ollama": false} {
		if got := ps[name].ReportsCost != nil && *ps[name].ReportsCost; got != want {
			t.Errorf("%s: reportsCost %v, want %v", name, got, want)
		}
	}
	off := false
	ps = (&Settings{Providers: map[string]ProviderConfig{"openrouter": {ReportsCost: &off}}}).ProviderConfigs()
	if r := ps["openrouter"].ReportsCost; r == nil || *r {
		t.Error("a user's reportsCost false was not kept")
	}
}
