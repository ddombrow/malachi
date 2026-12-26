package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// JSONClient makes the plain request/response calls that do not stream,
// such as embeddings and decisions: POST a JSON body, decode a JSON reply,
// retrying transient failures.
type JSONClient struct {
	BaseURL       string
	APIKey        string // sent as a bearer token
	Headers       map[string]string
	UserAgent     string        // default "malachi"
	MaxRetries    int           // default 3; negative disables retries
	MaxRetryDelay time.Duration // default 30s: the longest backoff; a server's Retry-After may be longer, as long as the waits come to at most MaxRetries × MaxRetryDelay
	HTTPClient    *http.Client  // default NewHTTPClient(0)
}

// HTTPError is a reply with an error status.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, ErrorText(e.Body))
}

// Post sends in to path and decodes the reply into out.
func (c JSONClient) Post(ctx context.Context, path string, in, out any) error {
	resp, err := c.Open(ctx, path, in, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode reply: %w", err)
	}
	return nil
}

// Open sends in to path with header added and returns the response once its
// status is a success, its body unread, for a caller that streams it.
// Transient failures are retried before any of the body is consumed; an
// error status is an *HTTPError.
func (c JSONClient) Open(ctx context.Context, path string, in any, header http.Header) (*http.Response, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	retries, maxDelay, client := c.MaxRetries, c.MaxRetryDelay, c.HTTPClient
	if retries == 0 {
		retries = 3
	}
	if maxDelay == 0 {
		maxDelay = 30 * time.Second
	}
	if client == nil {
		client = defaultClient()
	}
	ua := c.UserAgent
	if ua == "" {
		ua = "malachi"
	}
	url := strings.TrimRight(c.BaseURL, "/") + path
	// budget is the most the retries wait in all: what retries waits of
	// maxDelay come to.
	budget, waited := time.Duration(retries)*maxDelay, time.Duration(0)
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", ua)
		if c.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
		for k, v := range c.Headers {
			req.Header.Set(k, v)
		}
		for k, vs := range header {
			req.Header[k] = vs
		}
		resp, err := client.Do(req)
		var retryAfter time.Duration
		if err == nil {
			if resp.StatusCode < 400 {
				return resp, nil
			}
			raw, stall := ReadErrorBody(resp)
			if stall != nil && resp.StatusCode >= 500 {
				return nil, stall
			}
			herr := &HTTPError{Status: resp.StatusCode, Body: raw}
			if !transient(resp.StatusCode) || attempt >= retries || stall != nil {
				return nil, herr
			}
			err = herr
			if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil {
				retryAfter = time.Duration(s) * time.Second
			}
			// A server that asks for a longer wait than the retries have
			// left, as a plan's usage limit does ("resets in 55m"), will
			// refuse every retry before then: say so now.
			if waited+retryAfter > budget {
				return nil, herr
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt >= retries || !RetryInPlace(err) {
			return nil, err
		}
		// The wait asked for, which fits the budget, else a backoff.
		delay := retryAfter
		if delay <= 0 {
			delay = min(maxDelay, time.Second<<attempt)
		}
		waited += delay
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

var defaultClient = sync.OnceValue(func() *http.Client { return NewHTTPClient(0) })

// transient statuses are worth retrying; 529 is "overloaded".
func transient(status int) bool {
	switch status {
	case 408, 409, 425, 429:
		return true
	}
	return status >= 500
}

// ErrorText is the message in an error reply: OpenAI's {"error":
// {"message"}}, AWS's {"message"}, or a {"detail"} that is a string, an object with a message,
// or a list of validation errors. Otherwise the body itself, shortened.
func ErrorText(body string) string {
	var e struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Detail  json.RawMessage `json:"detail"`
		Message string          `json:"message"` // AWS: {"message"} or {"Message"}
	}
	if json.Unmarshal([]byte(body), &e) == nil {
		if e.Error != nil && e.Error.Message != "" {
			return e.Error.Message
		}
		if e.Message != "" {
			return e.Message
		}
		if t := detailText(e.Detail); t != "" {
			return t
		}
	}
	body = strings.TrimSpace(body)
	if r := []rune(body); len(r) > 300 {
		body = string(r[:300]) + "…"
	}
	return body
}

func detailText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Message   string `json:"message"`
		ErrorType string `json:"error_type"`
	}
	if json.Unmarshal(raw, &o) == nil && o.Message != "" {
		if o.ErrorType != "" {
			return o.ErrorType + ": " + o.Message
		}
		return o.Message
	}
	var list []struct {
		Loc []any  `json:"loc"`
		Msg string `json:"msg"`
	}
	if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
		parts := make([]string, 0, len(list))
		for _, v := range list {
			loc := make([]string, len(v.Loc))
			for i, l := range v.Loc {
				loc[i] = fmt.Sprint(l)
			}
			parts = append(parts, strings.Join(loc, ".")+": "+v.Msg)
		}
		return strings.Join(parts, "; ")
	}
	return string(raw)
}

// GatewayUsage is what a gateway reports a request cost, beside the token
// counts in its usage object. Embed it in a usage struct to decode both.
//
//   - OpenCode: usage.cost is what was charged and usage.opencode.list_cost
//     the request's price at list rates. The list price wins: a plan's
//     allowance charges nothing until it runs out, and a budget wants the
//     request's worth either way.
//   - OpenRouter: usage.cost is what was charged. With the user's own
//     provider key (is_byok) that is only OpenRouter's fee, and the
//     provider's charge is cost_details.upstream_inference_cost.
type GatewayUsage struct {
	Cost     *float64 `json:"cost"`
	OpenCode *struct {
		ListCost *float64 `json:"list_cost"`
	} `json:"opencode"`
	IsBYOK      bool `json:"is_byok"`
	CostDetails *struct {
		Upstream *float64 `json:"upstream_inference_cost"`
	} `json:"cost_details"`
}

// Total is the request's cost in USD; ok is false when the gateway said
// nothing about it.
func (g GatewayUsage) Total() (cost float64, ok bool) {
	if g.OpenCode != nil && g.OpenCode.ListCost != nil {
		return *g.OpenCode.ListCost, true
	}
	if g.Cost == nil {
		return 0, false
	}
	cost = *g.Cost
	if g.IsBYOK && g.CostDetails != nil && g.CostDetails.Upstream != nil {
		cost += *g.CostDetails.Upstream
	}
	return cost, true
}

// GatewayCost reads GatewayUsage from a raw usage object.
func GatewayCost(usage json.RawMessage) (cost float64, ok bool) {
	var g GatewayUsage
	if len(usage) == 0 || json.Unmarshal(usage, &g) != nil {
		return 0, false
	}
	return g.Total()
}
