package openai

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

func embedServer(t *testing.T, status int, body string, got *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		if got != nil {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, got)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A reply recorded from OpenCode Go (gemini-embedding-2, dimensions 8) gives
// one vector per input in order, its tokens, and the list cost.
func TestEmbedRecorded(t *testing.T) {
	body, err := os.ReadFile("testdata/embeddings-gemini-embedding-2.json")
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	srv := embedServer(t, 200, string(body), &sent)
	p := New(Config{BaseURL: srv.URL + "/v1", APIKey: "k"})
	res, err := p.Embed(context.Background(), agent.EmbedRequest{Model: "gemini-embedding-2", Input: []string{"a red apple", "una manzana roja"}, Dimensions: 8})
	if err != nil {
		t.Fatal(err)
	}
	if sent["model"] != "gemini-embedding-2" || sent["dimensions"] != float64(8) || len(sent["input"].([]any)) != 2 {
		t.Errorf("sent %v", sent)
	}
	if len(res.Vectors) != 2 || len(res.Vectors[0]) != 8 || res.Vectors[0][0] != -0.21376173 || res.Vectors[1][0] != 0.2985559 {
		t.Errorf("vectors = %v", res.Vectors)
	}
	if res.Usage.Input != 6 || res.Usage.TotalTokens != 6 || math.Abs(res.Usage.Cost.Total-0.0000012) > 1e-12 {
		t.Errorf("usage = %+v", res.Usage)
	}
}

// Vectors are placed by their index, whatever order they arrive in; a reply
// with too few is an error.
func TestEmbedOrderAndCount(t *testing.T) {
	srv := embedServer(t, 200, `{"data":[{"index":1,"embedding":[2]},{"index":0,"embedding":[1]}],"usage":{"prompt_tokens":2,"total_tokens":2}}`, nil)
	res, err := New(Config{BaseURL: srv.URL + "/v1"}).Embed(context.Background(), agent.EmbedRequest{Model: "m", Input: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Vectors[0][0] != 1 || res.Vectors[1][0] != 2 || res.Model != "m" {
		t.Errorf("res = %+v", res)
	}

	short := embedServer(t, 200, `{"data":[{"index":0,"embedding":[1]}]}`, nil)
	if _, err := New(Config{BaseURL: short.URL + "/v1"}).Embed(context.Background(), agent.EmbedRequest{Model: "m", Input: []string{"a", "b"}}); err == nil {
		t.Fatal("no error for a missing vector")
	}
}

// The gateway's refusal reaches the caller as its message.
func TestEmbedError(t *testing.T) {
	srv := embedServer(t, 403, `{"error":{"type":"permission_error","message":"Model access is disabled."}}`, nil)
	_, err := New(Config{Name: "opencode-go", BaseURL: srv.URL + "/v1"}).Embed(context.Background(), agent.EmbedRequest{Model: "m", Input: []string{"a"}})
	if err == nil || !strings.Contains(err.Error(), "Model access is disabled.") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v", err)
	}
}

// The model list's type says which models are not for chat.
func TestModelListType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"c","type":"chat"},{"id":"e","type":"embedding"},{"id":"d","type":"decision"},{"id":"u"}]}`)
	}))
	defer srv.Close()
	infos, err := New(Config{BaseURL: srv.URL}).ListModelInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	chat := map[string]bool{}
	for _, m := range infos {
		chat[m.ID] = m.Chat()
	}
	if !chat["c"] || chat["e"] || chat["d"] || !chat["u"] {
		t.Fatalf("chat = %v", chat)
	}
}
