package systemone

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// questions are the ones in testdata/request.json, which was sent to
// OpenCode Go to record testdata/<model>.json.
var questions = map[string]agent.Question{
	"kind": {Type: agent.QuestionChoice, Instructions: "What kind of work order is this?", Options: map[string]string{
		"feature":  "new behaviour",
		"bugfix":   "fixes broken behaviour",
		"refactor": "restructures code without changing behaviour",
		"docs":     "documentation only",
	}},
	"ui":   {Type: agent.QuestionYesNo, Instructions: "Does the request change the user interface?"},
	"size": {Type: agent.QuestionScore, Instructions: "How large is the change?", Levels: []string{"trivial", "small", "medium", "large"}},
}

const state = "Request: add a dark mode toggle to the settings page, persisted per user."

// replay serves a recorded reply and keeps the request body.
func replay(t *testing.T, status int, body string, got *[]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if got != nil {
			*got, _ = io.ReadAll(r.Body)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The request goes out in System One's shape: each type's criteria as the
// API wants them (an object of options, a list of levels), as recorded.
func TestRequestShape(t *testing.T) {
	var body []byte
	srv := replay(t, 200, fixture(t, "jev-1.14.json"), &body)
	c := New(Config{BaseURL: srv.URL + "/v1", APIKey: "k"})
	if _, err := c.Decide(context.Background(), agent.DecideRequest{Model: "jev-1.14", State: state, Questions: questions}); err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(fixture(t, "request.json")), &want); err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Fatalf("request\n got %s\nwant %s", g, w)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Recorded replies become typed answers: the yes/no probability, the
// likeliest choice with every option's probability, and the score with its
// levels' probabilities in level order. Usage carries the list cost.
func TestRecordedAnswers(t *testing.T) {
	for _, tc := range []struct {
		model          string
		yes, score     float64
		yesConfidence  bool
		inTok, outTok  int64
		cost, levelOne float64
	}{
		{"jev-1.14", 0.96, 1.33, false, 420, 77, 0.00001764, 0.67},
		{"gemini-decision-1", 0.9868952420269752, 1.3940026001939583, true, 234, 0, 0.0000234, 0.5133757767300601},
	} {
		t.Run(tc.model, func(t *testing.T) {
			srv := replay(t, 200, fixture(t, tc.model+".json"), nil)
			res, err := New(Config{BaseURL: srv.URL + "/v1", APIKey: "k"}).Decide(context.Background(),
				agent.DecideRequest{Model: tc.model, State: state, Questions: questions})
			if err != nil {
				t.Fatal(err)
			}
			if res.Model != tc.model {
				t.Errorf("model = %q", res.Model)
			}
			ui := res.Answers["ui"]
			if ui.Type != agent.QuestionYesNo || !near(ui.Yes, tc.yes) || (ui.Confidence != nil) != tc.yesConfidence {
				t.Errorf("ui = %+v", ui)
			}
			kind := res.Answers["kind"]
			if kind.Choice != "feature" || kind.Confidence == nil || len(kind.Probabilities) != 4 || kind.Probabilities["feature"] < 0.9 {
				t.Errorf("kind = %+v", kind)
			}
			size := res.Answers["size"]
			if !near(size.Score, tc.score) || len(size.LevelProbabilities) != 4 || !near(size.LevelProbabilities[1], tc.levelOne) {
				t.Errorf("size = %+v", size)
			}
			u := res.Usage
			if u.Input != tc.inTok || u.Output != tc.outTok || u.TotalTokens != tc.inTok+tc.outTok || !near(u.Cost.Total, tc.cost) {
				t.Errorf("usage = %+v", u)
			}
		})
	}
}

// Questions that cannot be asked fail before any request.
func TestInvalidQuestions(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL})
	for name, qs := range map[string]map[string]agent.Question{
		"none":         {},
		"no options":   {"q": {Type: agent.QuestionChoice}},
		"one level":    {"q": {Type: agent.QuestionScore, Levels: []string{"only"}}},
		"unknown type": {"q": {Type: "box"}},
		"empty type":   {"q": {}},
	} {
		if _, err := c.Decide(context.Background(), agent.DecideRequest{Model: "m", State: "s", Questions: qs}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("%d requests sent", calls.Load())
	}
}

// A reply that leaves out a question, or answers it with another type, is
// an error, not a zero answer.
func TestIncompleteReply(t *testing.T) {
	for name, body := range map[string]string{
		"missing":    `{"model":"m","answers":{},"usage":{}}`,
		"wrong type": `{"model":"m","answers":{"ui":{"type":"choice","choice":"a"}},"usage":{}}`,
		"no value":   `{"model":"m","answers":{"ui":{"type":"noul"}},"usage":{}}`,
	} {
		srv := replay(t, 200, body, nil)
		_, err := New(Config{BaseURL: srv.URL + "/v1", APIKey: "k"}).Decide(context.Background(),
			agent.DecideRequest{Model: "m", State: "s", Questions: map[string]agent.Question{"ui": questions["ui"]}})
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// Error replies say what the endpoint said: the recorded 400 and the
// documented 422 validation list.
func TestErrorReplies(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{400, `{"detail":{"error_type":"api_usage_error","message":"Invalid request."}}`, "api_usage_error: Invalid request."},
		{422, `{"detail":[{"loc":["body","questions","q","type"],"msg":"Input should be 'noul'","type":"literal_error"}]}`, "body.questions.q.type: Input should be 'noul'"},
		{401, `{"error":{"type":"authentication_error","message":"OpenCode Go requires an API key"}}`, "OpenCode Go requires an API key"},
	} {
		srv := replay(t, tc.status, tc.body, nil)
		_, err := New(Config{Name: "opencode-go", BaseURL: srv.URL + "/v1", APIKey: "k"}).Decide(context.Background(),
			agent.DecideRequest{Model: "m", State: "s", Questions: map[string]agent.Question{"ui": questions["ui"]}})
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "opencode-go") {
			t.Errorf("%d: err = %v, want it to contain %q", tc.status, err, tc.want)
		}
	}
}

// An overloaded endpoint (529) is retried; the answer that follows counts.
func TestRetriesOverloaded(t *testing.T) {
	var calls atomic.Int32
	body := fixture(t, "jev-1.14.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(529)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL + "/v1", MaxRetryDelay: time.Millisecond})
	if _, err := c.Decide(context.Background(), agent.DecideRequest{Model: "jev-1.14", State: state, Questions: questions}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}
