package coding

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
)

// The session's embed and decide calls share a running total under the
// cost limit: the call that crosses it is the last, and a provider that
// does not report cost is refused while a limit is set.
func TestTypedCallsShareTheCostLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"model":"vec","data":[{"index":0,"embedding":[1]}],"usage":{"prompt_tokens":1,"cost":0.4}}`)
	}))
	defer srv.Close()
	yes, no := true, false
	settings := &Settings{DefaultProvider: "p", DefaultModel: "chat", Providers: map[string]ProviderConfig{
		"p":      {BaseURL: srv.URL, APIKey: "k", ReportsCost: &yes, EmbeddingModels: []string{"vec"}},
		"silent": {BaseURL: srv.URL, APIKey: "k", ReportsCost: &no, EmbeddingModels: []string{"vec"}},
	}}
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: settings, Provider: fake.New(), NoSession: true, Limits: RunLimits{MaxCostUSD: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx := context.Background()
	for i := range 3 { // 0.4, 0.8, then 1.2: the third crosses the limit
		if _, err := s.Embed(ctx, "p/vec", []string{"x"}, 0); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	_, err = s.Embed(ctx, "p/vec", []string{"x"}, 0)
	var limit *TypedCostLimitError
	if !errors.As(err, &limit) || limit.Limit != 1 || calls.Load() != 3 {
		t.Fatalf("past the limit: %v after %d calls", err, calls.Load())
	}
	if got := s.TypedCost(); got < 1.19 || got > 1.21 {
		t.Errorf("TypedCost = %v", got)
	}
	if _, err := s.Embed(ctx, "silent/vec", []string{"x"}, 0); !errors.Is(err, ErrCostNotReported) {
		t.Errorf("a provider that reports no cost: %v", err)
	}
}

func TestUSD(t *testing.T) {
	for v, want := range map[float64]string{2: "$2.00", 0.015: "$0.01", 0.00000003: "$0.00000003", 4.000000000000001e-08: "$0.00000004", 0: "$0"} {
		if got := usd(v); got != want {
			t.Errorf("usd(%v) = %q, want %q", v, got, want)
		}
	}
}
