package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Transient failures are retried, waiting what Retry-After asks; one that
// asks for longer than MaxRetryDelay fails at once.
func TestJSONClientRetryAfter(t *testing.T) {
	// Retries wait up to 3 × 500ms: a wait of 1s fits, though it is longer
	// than one retry's, and is made in full; 3226s does not.
	for wait, wantHits := range map[string]int32{"0": 2, "1": 2, "3226": 1} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", wait)
				w.WriteHeader(429)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		var out struct{}
		start := time.Now()
		err := JSONClient{BaseURL: srv.URL, MaxRetryDelay: 500 * time.Millisecond}.Post(context.Background(), "/x", map[string]any{}, &out)
		srv.Close()
		if wait == "1" && time.Since(start) < time.Second {
			t.Errorf("Retry-After 1: retried after %v", time.Since(start))
		}
		var herr *HTTPError
		switch {
		case hits.Load() != wantHits:
			t.Errorf("Retry-After %s: %d requests, want %d", wait, hits.Load(), wantHits)
		case wantHits == 1 && (!errors.As(err, &herr) || herr.Status != 429):
			t.Errorf("Retry-After %s: err = %v, want the 429", wait, err)
		case wantHits == 2 && err != nil:
			t.Errorf("Retry-After %s: %v", wait, err)
		}
	}
}

func TestErrorText(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":{"type":"permission_error","message":"Model access is disabled."}}`: "Model access is disabled.",
		`{"detail":"Not found"}`: "Not found",
		`{"detail":{"error_type":"api_usage_error","message":"Invalid request."}}`:                                     "api_usage_error: Invalid request.",
		`{"detail":[{"loc":["body","model"],"msg":"Field required"},{"loc":["body","state"],"msg":"Field required"}]}`: "body.model: Field required; body.state: Field required",
		"  upstream timeout\n": "upstream timeout",
	} {
		if got := ErrorText(body); got != want {
			t.Errorf("ErrorText(%s) = %q, want %q", body, got, want)
		}
	}
}

// The list price wins over the charge, which a plan's allowance zeroes.
func TestGatewayCost(t *testing.T) {
	for raw, want := range map[string]struct {
		cost float64
		ok   bool
	}{
		`{"input_tokens":1,"cost":0,"opencode":{"billing_source":"go","list_cost":0.5}}`: {0.5, true},
		`{"prompt_tokens":1,"cost":0.25}`:                                                {0.25, true},
		`{"prompt_tokens":1}`:                                                            {0, false},
		``:                                                                               {0, false},
	} {
		c, ok := GatewayCost(json.RawMessage(raw))
		if c != want.cost || ok != want.ok {
			t.Errorf("GatewayCost(%s) = %v, %v", raw, c, ok)
		}
	}
}
