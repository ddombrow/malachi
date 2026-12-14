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

// The live models' update follows the session/new reply: a client learns
// of the session from the reply, and may drop updates for one it does not
// know. With the lists cached, the fetch is quick enough to win a race.
func TestModelUpdateFollowsTheSessionReply(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"vendor/one"}]}`)
	}))
	defer live.Close()
	settings := testSettings()
	settings.Providers["zz-live"] = coding.ProviderConfig{BaseURL: live.URL, APIKey: "k"}

	c := start(t, t.TempDir(), settings)
	c.initialize()
	known := map[any]bool{}
	for range 20 {
		id := c.call("session/new", map[string]any{"cwd": t.TempDir(), "mcpServers": []any{}})
		for replied := false; !replied; {
			m := <-c.msgs
			if m["id"] == id {
				known[result(t, m)["sessionId"]] = true
				replied = true
				continue
			}
			if p, _ := m["params"].(map[string]any); m["method"] == "session/update" && !known[p["sessionId"]] {
				t.Fatalf("an update for a session the client has not been given: %s", mustJSON(m))
			}
		}
	}
}
