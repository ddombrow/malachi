package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/coding"
)

func TestEmbedAndDecideRun(t *testing.T) {
	var embedBody, decideBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"vec","type":"embedding"},{"id":"judge","type":"decision"}]}`)
		case "/embeddings":
			if embedBody = nil; strings.Contains(string(body), "broken") {
				http.Error(w, "upstream down", http.StatusBadRequest)
				return
			}
			_ = json.Unmarshal(body, &embedBody)
			_, _ = io.WriteString(w, `{"model":"vec","data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[2]}],"usage":{}}`)
		case "/dec/systemone":
			_ = json.Unmarshal(body, &decideBody)
			_, _ = io.WriteString(w, `{"model":"judge","answers":{"ui":{"type":"noul","noul":0.25}},"usage":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	settings := &coding.Settings{DefaultProvider: "p", Providers: map[string]coding.ProviderConfig{"p": {
		BaseURL: srv.URL, APIKey: "k", EmbeddingModels: []string{"vec"},
		DecisionModels: []string{"judge"}, DecisionsBaseURL: srv.URL + "/dec",
	}}}

	// Each argument is one text.
	var out bytes.Buffer
	o := typedOptions{model: "p/vec", stdin: strings.NewReader(""), stdout: &out}
	if code := embedRun(settings, o, []string{"one", "two"}); code != 0 {
		t.Fatalf("embed exit %d", code)
	}
	if !strings.Contains(out.String(), `"vectors":[[1],[2]]`) || len(embedBody["input"].([]any)) != 2 {
		t.Errorf("embed printed %s, sent %v", out.String(), embedBody)
	}
	// Without arguments and with nothing on stdin there is nothing to embed.
	if code := embedRun(settings, typedOptions{model: "p/vec", stdin: strings.NewReader("  "), stdout: io.Discard}, nil); code != 2 {
		t.Errorf("embedding nothing: exit %d", code)
	}

	questions := filepath.Join(t.TempDir(), "q.json")
	if err := os.WriteFile(questions, []byte(`{"ui":{"type":"yesNo","instructions":"UI?"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// A state on stdin that is a JSON object goes as JSON, numbers as written.
	out.Reset()
	o = typedOptions{model: "p/judge", questions: questions, stdin: strings.NewReader(`{"lines": 12345678901234567890}`), stdout: &out}
	if code := decideRun(settings, o, nil); code != 0 {
		t.Fatalf("decide exit %d", code)
	}
	if out.String() != `{"model":"judge","answers":{"ui":{"type":"yesNo","yes":0.25}},"usage":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"totalTokens":0,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}}`+"\n" {
		t.Errorf("decide printed %s", out.String())
	}
	if st, ok := decideBody["state"].(map[string]any); !ok || st["lines"] != 12345678901234567890.0 {
		t.Errorf("state sent: %#v", decideBody["state"])
	}
	// Arguments are text.
	if code := decideRun(settings, typedOptions{model: "p/judge", questions: questions, stdout: io.Discard}, []string{"a", "diff"}); code != 0 || decideBody["state"] != "a diff" {
		t.Errorf("text state: exit %d, sent %#v", code, decideBody["state"])
	}
	if code := decideRun(settings, typedOptions{model: "p/judge", stdout: io.Discard}, []string{"x"}); code != 2 {
		t.Errorf("no -questions: exit %d", code)
	}

	// A request wrong in itself exits 2; a call that fails, 1.
	for name, c := range map[string]struct {
		o    typedOptions
		want int
	}{
		"a decision model":    {typedOptions{model: "p/judge"}, 2},
		"negative dimensions": {typedOptions{model: "p/vec", dimensions: -3}, 2},
		"an unknown provider": {typedOptions{model: "nosuch/thing"}, 2},
		"a failing endpoint":  {typedOptions{model: "p/vec"}, 1},
	} {
		c.o.stdout = io.Discard
		text := "x"
		if c.want == 1 {
			text = "broken"
		}
		if code := embedRun(settings, c.o, []string{text}); code != c.want {
			t.Errorf("%s: exit %d, want %d", name, code, c.want)
		}
	}
}

func TestStateOf(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":1}`:   "map[string]interface {}",
		`[1,2]`:     "[]interface {}",
		`{"a":1} x`: "string",
		`{broken`:   "string",
		`42`:        "string",
		`plain`:     "string",
	} {
		if got := typeName(stateOf(in)); got != want {
			t.Errorf("stateOf(%q) is a %s, want %s", in, got, want)
		}
	}
}

func typeName(v any) string {
	switch v.(type) {
	case map[string]any:
		return "map[string]interface {}"
	case []any:
		return "[]interface {}"
	case string:
		return "string"
	}
	return "other"
}
