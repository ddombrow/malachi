package acp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/coding"
)

// The model menu offers every keyed provider's live models once they
// arrive, not only the current provider's: OpenRouter, which has no
// built-in list, was missing from it.
func TestModelMenuOffersOtherProvidersLiveModels(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"vendor/one"},{"id":"vec","type":"embedding"}]}`)
	}))
	defer live.Close()
	settings := testSettings()
	settings.Providers["zz-live"] = coding.ProviderConfig{BaseURL: live.URL, APIKey: "k"}

	c := start(t, t.TempDir(), settings)
	c.initialize()
	c.newSession(t.TempDir())
	u := c.until("the live models", func(m map[string]any) bool {
		return strings.Contains(mustJSON(m), `"zz-live/vendor/one"`)
	})
	if s := mustJSON(u); strings.Contains(s, "zz-live/vec") {
		t.Errorf("an embedding model is offered: %s", s)
	}
}
