package coding

import (
	"context"
	"fmt"
	"time"

	"github.com/ddombrow/malachi/agent"
)

const (
	// maxStreamRetries is how often one model call is sent again after its
	// stream died. Each attempt may be billed for what it had written.
	maxStreamRetries = 5
	// The waits double from the first to the longest: 2, 4, 8, 16 and 30
	// seconds, about a minute in all. The attempts take time of their own:
	// one that can't connect goes through the provider's retries first.
	streamRetryFirstWait = 2 * time.Second
	streamRetryMaxWait   = 30 * time.Second
)

// StreamRetryEvent reports that a model call died partway, or failed again
// while recovering from that, and will be made again after Delay. It is a
// malachi addition; Pi clients that switch on type ignore it.
type StreamRetryEvent struct {
	Attempt     int // from 1
	MaxAttempts int
	Delay       time.Duration
	Error       string
}

func (e StreamRetryEvent) MarshalJSON() ([]byte, error) {
	return withType("stream_retry", struct {
		Attempt      int    `json:"attempt"`
		MaxAttempts  int    `json:"maxAttempts"`
		DelayMs      int64  `json:"delayMs"`
		ErrorMessage string `json:"errorMessage"`
	}{e.Attempt, e.MaxAttempts, e.Delay.Milliseconds(), e.Error})
}

// Notice is the event as one line, without the error.
func (e StreamRetryEvent) Notice() string {
	return fmt.Sprintf("the model call failed; retrying in %s (%d of %d)", e.Delay.Round(time.Second), e.Attempt, e.MaxAttempts)
}

// retryStream is the harness's RetryStream, and decides the same for the
// calls the session makes itself (summaries, goal reviews): it reports the
// retry, waits, and says whether to go ahead.
//
// It retries a stream that died after it was accepted. Until then the
// provider does its own retrying, and knows when it is no use, so a refused
// request is final here too, except while already recovering: what broke the
// stream may take longer to come back than the provider waits.
//
// The run's limits hold: a run at its cost limit is not retried, and its
// timeout and Abort both end the wait.
func (s *Session) retryStream(ctx context.Context, failed *agent.AssistantMessage, attempt int) bool {
	if attempt > maxStreamRetries || ctx.Err() != nil || s.budget.Load().overCost() {
		return false
	}
	if !agent.StreamDied(failed) {
		kind := agent.Classify(failed)
		if attempt == 1 || !kind.Retryable() || kind == agent.ErrorRateLimit {
			return false
		}
	}
	delay := min(streamRetryMaxWait, streamRetryFirstWait<<(attempt-1))
	if h := s.hooks; h != nil && h.retryDelay != nil {
		delay = h.retryDelay(attempt)
	}
	s.emit(StreamRetryEvent{Attempt: attempt, MaxAttempts: maxStreamRetries, Delay: delay, Error: failed.ErrorMessage})
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// streamRetrying makes a model call outside the transcript, whose text goes
// to onText. A call whose stream dies is retried as a run's are, after reset
// drops what the dead one had written. Every attempt's cost counts toward
// the run, if there is one, and the session, and the reply's usage is that of all of them.
func (s *Session) streamRetrying(ctx context.Context, provider agent.Provider, req agent.Request, onText func(delta string), reset func()) (*agent.AssistantMessage, error) {
	var usage agent.Usage
	for attempt := 1; ; attempt++ {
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
		if !s.retryStream(ctx, failed, attempt) {
			msg := failed.ErrorMessage
			if msg == "" {
				msg = "the provider failed"
			}
			return nil, &modelCallError{msg: msg, kind: agent.Classify(failed)}
		}
		reset()
	}
}
