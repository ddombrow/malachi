package ai

import (
	"encoding/json"
	"testing"
)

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
