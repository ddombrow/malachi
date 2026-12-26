package coding

import (
	"context"
	"fmt"
	"time"

	"github.com/ddombrow/malachi/agent"
)

const (
	// maxStreamRetries is how often one model call is sent again because its
	// stream died. Each attempt may be billed for what it had written.
	maxStreamRetries = 5
	// maxStallRetries is the same for a provider that went silent, which
	// takes ai.DefaultStallTimeout to notice each time.
	maxStallRetries = 2
	// maxOutageRetries is how often in a row a call is sent again that the
	// provider would not take, because it is down or out of reach, and
	// maxOutage how long after the first of them. Nothing is billed.
	maxOutageRetries = 15
	maxOutage        = 15 * time.Minute
	// The waits double from the first to the longest: 2, 4, 8, 16 and then
	// 30 seconds, or in an outage up to a minute. The attempts take time of
	// their own: in an outage each goes through the provider's retries.
	streamRetryFirstWait = 2 * time.Second
	streamRetryMaxWait   = 30 * time.Second
	outageMaxWait        = time.Minute
)

// StreamRetryEvent reports that a model call died partway or went silent, or
// that the provider is down, and that it will be made again after Delay. It is a
// malachi addition; Pi clients that switch on type ignore it.
type StreamRetryEvent struct {
	Attempt int // from 1
	// MaxAttempts is how many there will be if it goes on failing this way.
	MaxAttempts int
	Delay       time.Duration
	Error       string
	// Background is set for the call of a summary written in the background.
	Background bool
}

func (e StreamRetryEvent) MarshalJSON() ([]byte, error) {
	return withType("stream_retry", struct {
		Attempt      int    `json:"attempt"`
		MaxAttempts  int    `json:"maxAttempts"`
		DelayMs      int64  `json:"delayMs"`
		ErrorMessage string `json:"errorMessage"`
		Background   bool   `json:"background,omitempty"`
	}{e.Attempt, e.MaxAttempts, e.Delay.Milliseconds(), e.Error, e.Background})
}

// Notice is the event as one line, without the error.
func (e StreamRetryEvent) Notice() string {
	call := "the model call"
	if e.Background {
		call = "the background summary's model call"
	}
	return fmt.Sprintf("%s failed; retrying in %s (%d of %d)", call, e.Delay.Round(time.Second), e.Attempt, e.MaxAttempts)
}

// retryStream is the harness's RetryStream, and decides the same for the
// calls the session makes itself (summaries, goal reviews): it reports the
// retry, waits, and says whether to go ahead.
//
// It retries what waiting may get past: see retryPlan.
//
// The run's limits hold: a run at its cost limit is not retried, and its
// timeout and Abort both end the wait.
func (s *Session) retryStream(ctx context.Context, failed []*agent.AssistantMessage) bool {
	if ctx.Err() != nil || s.budget.Load().overCost() {
		return false
	}
	delay, left, ok := retryPlan(failed, time.Now())
	if !ok {
		return false
	}
	attempt := len(failed)
	if h := s.hooks; h != nil && h.retryDelay != nil {
		delay = h.retryDelay(attempt)
	}
	if !s.preparing(ctx) {
		s.emit(StreamRetryEvent{Attempt: attempt, MaxAttempts: attempt + left, Delay: delay, Error: failed[attempt-1].ErrorMessage, Background: inBackground(ctx)})
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// retryPlan says whether a call that failed these ways, the latest last, is
// worth making again, after what wait, and how many more retries it has left
// after that if it goes on failing as it last did. Each way of failing has a
// limit of its own, so an outage waited out leaves a stream that then dies
// its retries.
//
// A refused request is final (a bad key, a used-up plan), and so is a rate
// limit: the provider has already waited as long as it was asked to, or was
// asked to wait too long.
func retryPlan(failed []*agent.AssistantMessage, now time.Time) (wait time.Duration, left int, ok bool) {
	// outage is the failures since a stream was last accepted.
	var died, stalled int
	var outage []*agent.AssistantMessage
	for _, m := range failed {
		switch {
		case agent.Stalled(m):
			stalled++
			if agent.StreamDied(m) { // partway, not before any reply
				outage = nil
			}
		case agent.StreamDied(m):
			died, outage = died+1, nil
		default:
			outage = append(outage, m)
		}
	}
	last := failed[len(failed)-1]
	n, limit, longest := len(outage), maxOutageRetries, outageMaxWait
	switch {
	case agent.Stalled(last):
		n, limit, longest = stalled, maxStallRetries, streamRetryMaxWait
	case agent.StreamDied(last):
		n, limit, longest = died, maxStreamRetries, streamRetryMaxWait
	default:
		if kind := agent.Classify(last); !kind.Retryable() || kind == agent.ErrorRateLimit {
			return 0, 0, false
		}
		// The first one's timestamp is when that call was made.
		if since := outage[0].Timestamp; since > 0 && now.Sub(time.UnixMilli(since)) >= maxOutage {
			return 0, 0, false
		}
	}
	if n > limit {
		return 0, 0, false
	}
	return min(longest, streamRetryFirstWait<<(n-1)), limit - n, true
}

// streamRetrying makes a model call outside the transcript, whose text goes
// to onText. A call that fails is retried as a run's are, after reset
// drops what the dead one had written. Every attempt's cost counts toward
// the run, if there is one, and the session, and the reply's usage is that of all of them.
func (s *Session) streamRetrying(ctx context.Context, provider agent.Provider, req agent.Request, onText func(delta string), reset func()) (*agent.AssistantMessage, error) {
	var usage agent.Usage
	var failures []*agent.AssistantMessage
	for {
		var reply, failed *agent.AssistantMessage
		for ev := range provider.Stream(ctx, req) {
			switch e := ev.(type) {
			case *agent.TextDelta:
				onText(e.Delta)
			case *agent.AssistantDone:
				reply = e.Message
			case *agent.AssistantError:
				failed = e.Error
			}
		}
		if failed == nil && reply != nil {
			s.spent(ctx, s.budget.Load(), reply.Usage)
			whole := *reply
			whole.Usage = usage.Add(reply.Usage)
			return &whole, nil
		}
		if failed == nil { // a provider that ended without a message
			failed = &agent.AssistantMessage{StopReason: agent.StopError}
		}
		s.spent(ctx, s.budget.Load(), failed.Usage)
		usage = usage.Add(failed.Usage)
		if failures = append(failures, failed); !s.retryStream(ctx, failures) {
			msg := failed.ErrorMessage
			if msg == "" {
				msg = "the provider failed"
			}
			return nil, &modelCallError{msg: msg, kind: agent.Classify(failed)}
		}
		reset()
	}
}
