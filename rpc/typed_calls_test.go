package rpc

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// typedSession is a session whose provider p serves the embedding model
// vec and the decision model judge from a fake endpoint, which tells seen
// what it was sent.
func typedSession(t *testing.T, seen func(path, body string)) *coding.Session {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if seen != nil {
			seen(r.URL.Path, string(body))
		}
		switch r.URL.Path {
		case "/embeddings":
			_, _ = io.WriteString(w, `{"model":"vec","data":[{"index":0,"embedding":[0.5,0.25]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
		case "/dec/systemone":
			_, _ = io.WriteString(w, `{"model":"judge","answers":{"area":{"type":"choice","choice":"api","confidence":0.8,"probabilities":{"api":0.9,"cli":0.1}}},"usage":{"input_tokens":5}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	settings := &coding.Settings{DefaultProvider: "p", DefaultModel: "chat", Providers: map[string]coding.ProviderConfig{"p": {
		BaseURL: srv.URL, APIKey: "k", EmbeddingModels: []string{"vec"},
		DecisionModels: []string{"judge"}, DecisionsBaseURL: srv.URL + "/dec",
	}}}
	s, err := coding.Open(coding.Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// embed and decide call the session's configured typed models outside any
// run, and answer in coding's wire shapes; bad requests are refused with
// what is wrong.
func TestEmbedAndDecideCommands(t *testing.T) {
	s := typedSession(t, func(path, body string) {
		if path == "/embeddings" && !strings.Contains(body, `"dimensions":2`) {
			t.Errorf("embed request without dimensions: %s", body)
		}
	})
	c := serve(t, s)

	c.send(`{"id":1,"type":"embed","model":"p/vec","input":"hello","dimensions":2}`)
	r := c.response(1)
	data, _ := r["data"].(map[string]any)
	vecs, _ := data["vectors"].([]any)
	if r["success"] != true || data["model"] != "vec" || len(vecs) != 1 {
		t.Fatalf("embed: %v", r)
	}

	c.send(`{"id":2,"type":"decide","model":"p/judge","state":{"title":"Add a flag"},"questions":{"area":{"type":"choice","instructions":"Where?","options":{"api":"the API","cli":"the CLI"}}}}`)
	r = c.response(2)
	data, _ = r["data"].(map[string]any)
	area, _ := data["answers"].(map[string]any)["area"].(map[string]any)
	if r["success"] != true || area["type"] != "choice" || area["choice"] != "api" || area["confidence"] != 0.8 {
		t.Fatalf("decide: %v", r)
	}

	for id, tc := range map[int]struct{ cmd, want string }{
		3: {`{"id":3,"type":"embed","model":"p/vec","input":[1]}`, "input[0] must be a string"},
		4: {`{"id":4,"type":"embed","model":"p/vec"}`, "input must be"},
		5: {`{"id":5,"type":"embed","model":"p/vec","input":"x","dimensions":-1}`, "dimensions must be"},
		6: {`{"id":6,"type":"embed","model":"p/judge","input":"x"}`, "decision model"},
		7: {`{"id":7,"type":"decide","model":"p/judge","questions":{"q":{"type":"yesNo"}}}`, "state is required"},
		8: {`{"id":8,"type":"decide","model":"p/judge","state":"s","questions":{"q":{"type":"maybe"}}}`, "type must be"},
	} {
		c.send(tc.cmd)
		r := c.response(id)
		if msg, _ := r["error"].(string); r["success"] != false || !strings.Contains(msg, tc.want) {
			t.Errorf("%s: %v, want an error with %q", tc.cmd, r, tc.want)
		}
	}
	c.close()
}
