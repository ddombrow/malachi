package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

// A session will not open on an embedding or a decision model, whether the
// provider's configuration lists it or only the endpoint's model list types
// it; a chat model, and one nobody typed, still opens.
func TestSessionRefusesTypedModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"chat","type":"chat"},{"id":"vec","type":"embedding"},{"id":"judge","type":"decision"},{"id":"plain"}]}`)
	}))
	defer srv.Close()
	settings := &Settings{DefaultProvider: "p", Providers: map[string]ProviderConfig{
		"p": {BaseURL: srv.URL, DefaultModel: "chat", EmbeddingModels: []string{"listed-vec"}, DecisionModels: []string{"listed-judge"}},
	}}
	pc := settings.ProviderConfigs()["p"]
	if _, err := pc.FetchModelInfo(context.Background()); err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]string{
		"listed-vec": "embedding model", "listed-judge": "decision model",
		"vec": "embedding model", "judge": "decision model",
		"chat": "", "plain": "",
	} {
		s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Model: "p/" + model, NoSession: true})
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", model, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: err = %v, want %q", model, err, want)
		}
		if s != nil {
			s.Close()
		}
	}

	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, NoSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetModel("p/judge"); err == nil {
		t.Error("SetModel switched to a decision model")
	}
	models, err := s.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(models, []string{"chat", "plain"}) {
		t.Errorf("models = %v, want only the chat ones", models)
	}
}

// NewEmbedder and NewDecider resolve a reference with the settings in home
// and call the provider's own endpoints for each, not its chat BaseURL.
func TestNewEmbedderAndDecider(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/emb/embeddings":
			_, _ = io.WriteString(w, `{"model":"vec","data":[{"index":0,"embedding":[0.5,0.25]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
		case "/dec/systemone":
			_, _ = io.WriteString(w, `{"model":"judge","answers":{"ok":{"type":"noul","noul":0.75}},"usage":{"input_tokens":5,"output_tokens":0}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	settings, _ := json.Marshal(map[string]any{"providers": map[string]any{
		"p": map[string]any{
			"baseUrl": srv.URL + "/chat", "apiKey": "secret",
			"embeddingModels": []string{"vec"}, "embeddingsBaseUrl": srv.URL + "/emb",
			"decisionModels": []string{"judge"}, "decisionsBaseUrl": srv.URL + "/dec",
		},
		"nodecide": map[string]any{"baseUrl": srv.URL + "/chat"},
	}})
	if err := os.WriteFile(filepath.Join(home, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}

	e, model, err := NewEmbedder(home, "vec") // a bare id the provider lists
	if err != nil {
		t.Fatal(err)
	}
	er, err := e.Embed(context.Background(), agent.EmbedRequest{Model: model, Input: []string{"x"}})
	if err != nil || len(er.Vectors) != 1 || er.Vectors[0][1] != 0.25 {
		t.Fatalf("embed = %+v, %v", er, err)
	}

	d, model, err := NewDecider(home, "p/judge")
	if err != nil {
		t.Fatal(err)
	}
	dr, err := d.Decide(context.Background(), agent.DecideRequest{Model: model, State: "s",
		Questions: map[string]agent.Question{"ok": {Type: agent.QuestionYesNo, Instructions: "ok?"}}})
	if err != nil || dr.Answers["ok"].Yes != 0.75 {
		t.Fatalf("decide = %+v, %v", dr, err)
	}
	if !slices.Equal(paths, []string{"/emb/embeddings", "/dec/systemone"}) {
		t.Errorf("paths = %v", paths)
	}

	if _, _, err := NewDecider(home, "p/vec"); err == nil || !strings.Contains(err.Error(), "embedding model") {
		t.Errorf("a decider on an embedding model: %v", err)
	}
	if _, _, err := NewEmbedder(home, "p/judge"); err == nil || !strings.Contains(err.Error(), "decision model") {
		t.Errorf("an embedder on a decision model: %v", err)
	}
	if _, _, err := NewDecider(home, "nodecide/x"); err == nil || !strings.Contains(err.Error(), "decisionsBaseUrl") {
		t.Errorf("a decider on a provider without decisions: %v", err)
	}
}

// OpenCode Go's preset knows its embedding and decision models and where
// they are served.
func TestOpenCodeGoTypedModels(t *testing.T) {
	pc := (&Settings{}).ProviderConfigs()["opencode-go"]
	for model, want := range map[string]string{"gemini-embedding-2": "embedding", "jev-1.14": "decision", "kimi-k2.7-code": "chat"} {
		if got := pc.ModelType(model); got != want {
			t.Errorf("%s: type %q, want %q", model, got, want)
		}
	}
	if !strings.HasPrefix(pc.EmbeddingsBaseURL, "https://opencode.ai/inference/go/") || !strings.HasPrefix(pc.DecisionsBaseURL, "https://opencode.ai/inference/go/") {
		t.Errorf("base URLs %q, %q", pc.EmbeddingsBaseURL, pc.DecisionsBaseURL)
	}
}

// OpenCode Console's preset serves GPT over /responses, Gemini over Google's
// API, Claude over Anthropic's API and the rest over chat, on the same key as
// Go, and knows its typed models.
func TestOpenCodeConsolePreset(t *testing.T) {
	pc := (&Settings{}).ProviderConfigs()["opencode"]
	if pc.APIKeyEnv != "OPENCODE_API_KEY" || !strings.HasPrefix(pc.BaseURL, "https://opencode.ai/inference/") || pc.ReportsCost == nil || !*pc.ReportsCost {
		t.Fatalf("preset: %+v", pc)
	}
	pc.APIKey = "k"
	for model, want := range map[string]string{
		"gemini-4-neon":     "*google.Provider",
		"claude-sonnet-5-5": "*anthropic.Provider",
		"gpt-6.1-sol":       "*openai.Provider",
		"deepseek-v4-pro":   "*openai.Provider",
	} {
		p, err := pc.NewProvider(model)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%T", p); got != want {
			t.Errorf("%s: %s, want %s", model, got, want)
		}
	}
	if !slices.Contains(pc.ResponsesModels, "gpt-6.1-sol") || slices.Contains(pc.ResponsesModels, "claude-sonnet-5-5") {
		t.Errorf("responses models: %v", pc.ResponsesModels)
	}
	for model, want := range map[string]string{"text-embedding-3-small": "embedding", "jev-1.14": "decision", "claude-opus-5-5": "chat"} {
		if got := pc.ModelType(model); got != want {
			t.Errorf("%s: type %q, want %q", model, got, want)
		}
	}
	if !pc.TakesImages("claude-sonnet-5-5") || pc.TakesImages("deepseek-v4-pro") {
		t.Error("vision presets")
	}
}

// TestLiveOpenCodeGo calls the real endpoints, for `go tool task live`. It
// needs MALACHI_LIVE=1 and OPENCODE_API_KEY, and models enabled in the
// OpenCode console: MALACHI_LIVE_EMBEDDING and MALACHI_LIVE_DECISION choose
// them (by default gemini-embedding-2 and jev-1.14).
func TestLiveOpenCodeGo(t *testing.T) {
	if os.Getenv("MALACHI_LIVE") == "" || os.Getenv("OPENCODE_API_KEY") == "" {
		t.Skip("set MALACHI_LIVE=1 and OPENCODE_API_KEY to call OpenCode Go")
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	ctx := context.Background()
	home := t.TempDir()

	e, model, err := NewEmbedder(home, "opencode-go/"+env("MALACHI_LIVE_EMBEDDING", "gemini-embedding-2"))
	if err != nil {
		t.Fatal(err)
	}
	er, err := e.Embed(ctx, agent.EmbedRequest{Model: model, Input: []string{"a red apple", "una manzana roja", "a tax return"}, Dimensions: 256})
	if err != nil {
		t.Fatal(err)
	}
	if len(er.Vectors) != 3 || len(er.Vectors[0]) == 0 {
		t.Fatalf("vectors: %d", len(er.Vectors))
	}
	// The two apples are closer to each other than to the tax return.
	if a, b := cosine(er.Vectors[0], er.Vectors[1]), cosine(er.Vectors[0], er.Vectors[2]); a <= b {
		t.Errorf("apple~manzana %.3f is not above apple~tax %.3f", a, b)
	}
	t.Logf("embeddings: %s, %d dims, %d tokens, $%g", er.Model, len(er.Vectors[0]), er.Usage.TotalTokens, er.Usage.Cost.Total)

	d, model, err := NewDecider(home, "opencode-go/"+env("MALACHI_LIVE_DECISION", "jev-1.14"))
	if err != nil {
		t.Fatal(err)
	}
	dr, err := d.Decide(ctx, agent.DecideRequest{Model: model,
		State: "Request: fix the crash when the settings page is opened with no user logged in.",
		Questions: map[string]agent.Question{
			"kind": {Type: agent.QuestionChoice, Instructions: "What kind of work order is this?",
				Options: map[string]string{"feature": "new behaviour", "bugfix": "fixes broken behaviour", "docs": "documentation only"}},
			"crash": {Type: agent.QuestionYesNo, Instructions: "Is this about a crash?"},
			"size":  {Type: agent.QuestionScore, Instructions: "How large is the change?", Levels: []string{"trivial", "small", "medium", "large"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if dr.Answers["kind"].Choice != "bugfix" || dr.Answers["crash"].Yes < 0.5 || len(dr.Answers["size"].LevelProbabilities) != 4 {
		t.Errorf("answers = %+v", dr.Answers)
	}
	t.Logf("decision: %s, %+v, %d tokens, $%g", dr.Model, dr.Answers, dr.Usage.TotalTokens, dr.Usage.Cost.Total)

	// Chat over Google's Gemini API and Anthropic's Messages API: a tool
	// call, then its answer.
	liveToolTurn(t, home, "opencode-go/gemini-4-argon", "low")
	liveToolTurn(t, home, "opencode-go/claude-haiku-5-5", "low")
}

// liveToolTurn has the model call a tool, then answer from its result.
func liveToolTurn(t *testing.T, home, ref, thinking string) {
	t.Helper()
	ctx := context.Background()
	settings, err := LoadSettings(home)
	if err != nil {
		t.Fatal(err)
	}
	pc, model, err := settings.ResolveModel(ref)
	if err != nil {
		t.Fatal(err)
	}
	p, err := pc.NewProvider(model)
	if err != nil {
		t.Fatal(err)
	}
	tool := &agent.Tool{Name: "get_weather", Description: "Weather for a city", Parameters: map[string]any{
		"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"}}}
	msgs := []agent.Message{agent.NewUserText("Is it raining in Paris? Use the tool, then answer in one sentence.")}
	stream := func() *agent.AssistantMessage {
		var last *agent.AssistantMessage
		for e := range p.Stream(ctx, agent.Request{Model: model, Messages: msgs, Tools: []*agent.Tool{tool}, ThinkingLevel: thinking, SessionID: "malachi-live"}) {
			switch e := e.(type) {
			case *agent.AssistantDone:
				last = e.Message
			case *agent.AssistantError:
				t.Fatalf("%s: %s", ref, e.Error.ErrorMessage)
			}
		}
		return last
	}
	first := stream()
	calls := first.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "get_weather" {
		t.Fatalf("%s first turn: %+v", ref, first.Content)
	}
	msgs = append(msgs, first, &agent.ToolResultMessage{ToolCallID: calls[0].ID, ToolName: "get_weather",
		Content: []agent.Content{&agent.TextContent{Text: "Heavy rain all day."}}})
	second := stream()
	if second.StopReason != agent.StopStop || !strings.Contains(strings.ToLower(second.Text()), "rain") {
		t.Errorf("%s answer: %q (%s)", ref, second.Text(), second.StopReason)
	}
	t.Logf("%s: %s; %d+%d tokens, thinking %q", ref, second.Text(), first.Usage.TotalTokens, second.Usage.TotalTokens, first.ThinkingText())
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// A model in googleModels is served by the Gemini client at googleBaseUrl;
// a provider whose api is Google's serves every model that way.
func TestGoogleModelsRouting(t *testing.T) {
	pc := (&Settings{}).ProviderConfigs()["opencode-go"]
	pc.APIKey = "k"
	for model, want := range map[string]string{"gemini-4-argon": "*google.Provider", "grok-4.7": "*openai.Provider"} {
		p, err := pc.NewProvider(model)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%T", p); got != want {
			t.Errorf("%s: %s, want %s", model, got, want)
		}
	}
	if pc.ModelType("gemini-4-argon") != "chat" {
		t.Error("gemini-4-argon is not typed chat")
	}

	g := (&Settings{Providers: map[string]ProviderConfig{"g": {API: "google-generative-ai", BaseURL: "https://example.invalid/v1beta"}}}).ProviderConfigs()["g"]
	if p, err := g.NewProvider("gemini-x"); err != nil || fmt.Sprintf("%T", p) != "*google.Provider" {
		t.Errorf("api google: %T, %v", p, err)
	}

	broken := pc
	broken.GoogleBaseURL = ""
	if _, err := broken.NewProvider("gemini-4-argon"); err == nil {
		t.Error("googleModels without googleBaseUrl was accepted")
	}
}

// A model in anthropicModels is served by the Anthropic Messages client at
// anthropicBaseUrl; a provider whose api is Anthropic's serves every model
// that way.
func TestAnthropicModelsRouting(t *testing.T) {
	pc := (&Settings{}).ProviderConfigs()["opencode-go"]
	pc.APIKey = "k"
	for model, want := range map[string]string{
		"claude-haiku-5-5": "*anthropic.Provider",
		"qwen4-max":        "*anthropic.Provider",
		"minimax-m3":       "*anthropic.Provider",
		"grok-4.7":         "*openai.Provider",
	} {
		p, err := pc.NewProvider(model)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%T", p); got != want {
			t.Errorf("%s: %s, want %s", model, got, want)
		}
	}
	if pc.ModelType("claude-haiku-5-5") != "chat" {
		t.Error("claude-haiku-5-5 is not typed chat")
	}

	a := (&Settings{Providers: map[string]ProviderConfig{"a": {API: "anthropic-messages", BaseURL: "https://example.invalid/v1"}}}).ProviderConfigs()["a"]
	if p, err := a.NewProvider("claude-x"); err != nil || fmt.Sprintf("%T", p) != "*anthropic.Provider" {
		t.Errorf("api anthropic: %T, %v", p, err)
	}

	broken := pc
	broken.AnthropicBaseURL = ""
	if _, err := broken.NewProvider("claude-haiku-5-5"); err == nil {
		t.Error("anthropicModels without anthropicBaseUrl was accepted")
	}
}

// A model list's recommended_api routes models that are not listed in the
// provider's presets: "messages" to Anthropic, "generate-content" and
// "interactions" to Google, and "responses" to /responses (even when the
// provider was created before the list arrived).
func TestRecommendedAPIRouting(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_, _ = io.WriteString(w, `{"object":"list","data":[
				{"id":"new-claude","type":"chat","recommended_api":"messages"},
				{"id":"new-gemini","type":"chat","recommended_api":"interactions"},
				{"id":"new-muse","type":"chat","recommended_api":"responses"},
				{"id":"new-chat","type":"chat","recommended_api":"chat-completions"}
			]}`)
			return
		}
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer srv.Close()

	pc := ProviderConfig{
		Name:             "rec-" + t.Name(),
		BaseURL:          srv.URL,
		APIKey:           "k",
		AnthropicBaseURL: srv.URL + "/anthropic",
		GoogleBaseURL:    srv.URL + "/google",
	}
	// Make the OpenAI provider before the list arrives; once FetchModelInfo
	// populates the cache, UsesResponses picks up recommended_api:"responses".
	museProv, err := pc.NewProvider("new-muse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.FetchModelInfo(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range museProv.Stream(context.Background(), agent.Request{Model: "new-muse", Messages: []agent.Message{agent.NewUserText("hi")}}) {
	}
	if len(paths) != 1 || paths[0] != "/responses" {
		t.Errorf("new-muse paths = %v, want [/responses]", paths)
	}

	for model, want := range map[string]struct{ typ, api string }{
		"new-claude": {"*anthropic.Provider", "anthropic-messages"},
		"new-gemini": {"*google.Provider", "google-generative-ai"},
		"new-muse":   {"*openai.Provider", "openai-responses"},
		"new-chat":   {"*openai.Provider", "openai-completions"},
	} {
		p, err := pc.NewProvider(model)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%T", p); got != want.typ {
			t.Errorf("%s provider = %s, want %s", model, got, want.typ)
		}
		if got := pc.ModelAPI(model); got != want.api {
			t.Errorf("%s ModelAPI = %q, want %q", model, got, want.api)
		}
	}
}

// A missing key is a *MissingKeyError naming the variable, through
// NewProvider and the typed constructors alike.
func TestMissingKeyError(t *testing.T) {
	t.Setenv("MALACHI_TEST_UNSET_KEY", "")
	pc := ProviderConfig{Name: "p", API: "openai-completions", BaseURL: "http://x", APIKeyEnv: "MALACHI_TEST_UNSET_KEY", EmbeddingModels: []string{"e"}}
	_, err1 := pc.NewProvider("m")
	_, err2 := pc.NewEmbedder()
	for _, err := range []error{err1, err2} {
		var mk *MissingKeyError
		if !errors.As(err, &mk) || mk.Env != "MALACHI_TEST_UNSET_KEY" || mk.Provider != "p" {
			t.Errorf("err = %v", err)
		}
		if !strings.Contains(err.Error(), "MALACHI_TEST_UNSET_KEY is not set (needed for provider p)") {
			t.Errorf("message = %v", err)
		}
	}
}
