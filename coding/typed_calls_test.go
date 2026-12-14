package coding

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

func TestParseQuestions(t *testing.T) {
	qs, err := ParseQuestions(json.RawMessage(`{
		"ui":   {"type": "yesNo", "instructions": "UI?", "yes": "changes it", "no": "does not"},
		"area": {"type": "choice", "instructions": "Where?", "options": {"api": "the API", "cli": "the CLI"}},
		"risk": {"type": "score", "instructions": "How risky?", "levels": ["low", "high"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if q := qs["ui"]; q.Type != agent.QuestionYesNo || q.Yes != "changes it" || q.No != "does not" {
		t.Errorf("ui: %+v", q)
	}
	if q := qs["area"]; q.Type != agent.QuestionChoice || q.Options["cli"] != "the CLI" {
		t.Errorf("area: %+v", q)
	}
	if q := qs["risk"]; q.Type != agent.QuestionScore || len(q.Levels) != 2 {
		t.Errorf("risk: %+v", q)
	}

	for in, want := range map[string]string{
		`[]`:                      "object of named questions",
		`{}`:                      "at least one",
		`{"q": {"type": "noul"}}`: "type must be",
		`{"q": {"type": "yesNo", "instruction": 1}}`:      "unknown field",
		`{"q": {"type": "choice", "options": {"a": ""}}}`: "two or more",
		`{"q": {"type": "score", "levels": ["only"]}}`:    "two or more",
		`{"q": {"type": "yesNo", "levels": ["a", "b"]}}`:  "not options or levels",
		`{"q": {"type": "yesNo", "instructions": " "}}`:   "instructions are empty",
	} {
		_, err := ParseQuestions(json.RawMessage(in))
		var re *RequestError
		if err == nil || !strings.Contains(err.Error(), want) || !errors.As(err, &re) {
			t.Errorf("%s: %v, want a RequestError with %q", in, err, want)
		}
	}
}

// Embed and Decide call the configured endpoints and give their results
// in the wire's shape: a yes probability of 0 and a score of 0 are kept.
func TestSettingsEmbedAndDecide(t *testing.T) {
	var decideBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/embeddings":
			_, _ = io.WriteString(w, `{"model":"vec","data":[{"index":1,"embedding":[2]},{"index":0,"embedding":[1]}],"usage":{"prompt_tokens":4,"total_tokens":4}}`)
		case "/dec/systemone":
			_ = json.Unmarshal(body, &decideBody)
			_, _ = io.WriteString(w, `{"model":"judge","answers":{
				"ui":{"type":"noul","noul":0},
				"risk":{"type":"score","score":0,"confidence":0.5,"probabilities":{"0":0.9,"1":0.1}}},"usage":{"input_tokens":7}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := &Settings{Providers: map[string]ProviderConfig{"p": {
		BaseURL: srv.URL, APIKey: "k", EmbeddingModels: []string{"vec"},
		DecisionModels: []string{"judge"}, DecisionsBaseURL: srv.URL + "/dec",
	}}}
	ctx := context.Background()

	er, err := s.Embed(ctx, "p/vec", []string{"a", "b"}, 0)
	if err != nil || len(er.Vectors) != 2 || er.Vectors[0][0] != 1 || er.Vectors[1][0] != 2 || er.Usage.Input != 4 {
		t.Fatalf("embed = %+v, %v", er, err)
	}
	if _, err := s.Embed(ctx, "p/vec", nil, 0); err == nil {
		t.Error("embedded nothing")
	}
	if _, err := s.Embed(ctx, "p/judge", []string{"a"}, 0); err == nil || !strings.Contains(err.Error(), "decision model") {
		t.Errorf("embedded with a decision model: %v", err)
	}

	qs, err := ParseQuestions(json.RawMessage(`{"ui":{"type":"yesNo","instructions":"UI?"},"risk":{"type":"score","instructions":"Risky?","levels":["low","high"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	dr, err := s.Decide(ctx, "p/judge", map[string]any{"diff": "x"}, qs)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(dr.Answers)
	want := `{"risk":{"type":"score","score":0,"levelProbabilities":[0.9,0.1],"confidence":0.5},"ui":{"type":"yesNo","yes":0}}`
	if string(got) != want {
		t.Errorf("answers = %s\nwant      %s", got, want)
	}
	if st, _ := decideBody["state"].(map[string]any); st["diff"] != "x" {
		t.Errorf("state sent: %v", decideBody["state"])
	}
	if _, err := s.Decide(ctx, "p/judge", nil, qs); err == nil {
		t.Error("decided about no state")
	}
}
