package coding

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"sync"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai/openai"
)

// typedSpend is what the session's embed and decide calls have cost: they
// run outside any run, so a run's budget does not see them, and they have
// their own running total under the same cost limit.
type typedSpend struct {
	mu    sync.Mutex
	spent float64
}

// TypedCostLimitError refuses an embed or decide call once the session's
// calls have cost the limit or more.
type TypedCostLimitError struct {
	Spent, Limit float64
}

func (e *TypedCostLimitError) Error() string {
	return fmt.Sprintf("embed and decide calls have cost %s in this session, reaching the cost limit (%s)", usd(e.Spent), usd(e.Limit))
}

// usd formats dollars to the cent, or a smaller amount to its digits, as
// $0.00000004, so a call's cost is never shown as $0.00.
func usd(v float64) string {
	if v >= 0.01 {
		return fmt.Sprintf("$%.2f", v)
	}
	return "$" + strconv.FormatFloat(math.Round(v*1e10)/1e10, 'f', -1, 64)
}

// TypedCost is what the session's embed and decide calls have cost so far,
// in USD, as their providers report it.
func (s *Session) TypedCost() float64 {
	s.typed.mu.Lock()
	defer s.typed.mu.Unlock()
	return s.typed.spent
}

// Embed is Settings.Embed under the session's cost limit (Limits().
// MaxCostUSD), which the session's embed and decide calls share: a running
// total, separate from any run's. Past the limit a call is refused with a
// *TypedCostLimitError. It is checked before each call, so the call that
// crosses it, and any already under way, are the last; a model whose
// provider does not report cost is refused while a limit is set.
func (s *Session) Embed(ctx context.Context, ref string, input []string, dimensions int) (*EmbedReply, error) {
	if err := s.typedAllowed(ctx, ref, openai.ModelEmbedding); err != nil {
		return nil, err
	}
	reply, err := s.settings.Embed(ctx, ref, input, dimensions)
	if reply != nil {
		s.typedSpent(reply.Usage)
	}
	return reply, err
}

// Decide is Settings.Decide under the session's cost limit, as Embed is.
func (s *Session) Decide(ctx context.Context, ref string, state any, questions map[string]agent.Question) (*DecideReply, error) {
	if err := s.typedAllowed(ctx, ref, openai.ModelDecision); err != nil {
		return nil, err
	}
	reply, err := s.settings.Decide(ctx, ref, state, questions)
	if reply != nil {
		s.typedSpent(reply.Usage)
	}
	return reply, err
}

func (s *Session) typedAllowed(ctx context.Context, ref, typ string) error {
	limit := s.limits.MaxCostUSD
	if limit <= 0 {
		return nil
	}
	if err := s.settings.typedReportsCost(ctx, ref, typ); err != nil {
		return err
	}
	if spent := s.TypedCost(); spent >= limit {
		return &TypedCostLimitError{Spent: spent, Limit: limit}
	}
	return nil
}

// typedReportsCost refuses a model of type typ whose provider does not report
// cost. A ref that is wrong in itself is refused for that instead: one naming
// no provider would resolve to the default one, and be blamed for its silence.
// Any other fault is left for the call to report.
func (s *Settings) typedReportsCost(ctx context.Context, ref, typ string) error {
	pc, _, err := s.ResolveModel(ref)
	if err != nil || pc.ReportsCost != nil && *pc.ReportsCost {
		return nil
	}
	if _, _, err := s.resolveTyped(ref, typ); err != nil {
		return err // no model, or one of another type
	}
	if err := s.checkTypedRef(ctx, ref, typ); err != nil {
		return err
	}
	return ErrCostNotReported
}

func (s *Session) typedSpent(u agent.Usage) {
	s.typed.mu.Lock()
	s.typed.spent += u.Cost.Total
	s.typed.mu.Unlock()
}
