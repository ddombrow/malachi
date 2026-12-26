package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// RunLimits bound one run: everything a prompt starts until the session
// settles, its steers, follow-ups, answer reminders, overflow recovery and
// compactions included. A zero field is no limit.
type RunLimits struct {
	// MaxTurns caps the model calls that answer the run. The last one is
	// sent without tools, so the model answers with what it has gathered.
	// Compaction summaries are not turns, nor is sending a call again after
	// its stream died; their cost still counts.
	MaxTurns int
	// MaxToolCalls caps the tool calls that run. Calls past it are refused
	// with a result telling the model so, and it gets one more turn,
	// without tools, to answer.
	MaxToolCalls int
	// MaxCostUSD caps the cost the provider reports, compaction summaries
	// included. Only measured cost counts: a provider that does not report
	// it cannot run under this limit (ErrCostNotReported). It is checked
	// before each call, so the call that crosses it is the last.
	MaxCostUSD float64
	// Timeout caps the run's wall-clock time. Reaching it cancels whatever
	// is in progress, as Abort does.
	Timeout time.Duration
}

// IsZero reports that no limit is set.
func (l RunLimits) IsZero() bool { return l == RunLimits{} }

func (l RunLimits) validate() error {
	if l.MaxTurns < 0 || l.MaxToolCalls < 0 || l.MaxCostUSD < 0 || l.Timeout < 0 {
		return errors.New("run limits cannot be negative")
	}
	return nil
}

// LimitSettings are settings.json's "limits": RunLimits for headless runs
// (print and RPC modes). They are read only from malachi's home, so a
// project cannot raise them.
type LimitSettings struct {
	MaxTurns       int     `json:"maxTurns,omitempty"`
	MaxToolCalls   int     `json:"maxToolCalls,omitempty"`
	MaxCostUSD     float64 `json:"maxCostUSD,omitempty"`
	TimeoutSeconds int     `json:"timeoutSeconds,omitempty"`
}

// RunLimits converts the settings.
func (l LimitSettings) RunLimits() RunLimits {
	return RunLimits{
		MaxTurns:     l.MaxTurns,
		MaxToolCalls: l.MaxToolCalls,
		MaxCostUSD:   l.MaxCostUSD,
		Timeout:      time.Duration(l.TimeoutSeconds) * time.Second,
	}
}

// ErrCostNotReported refuses a run with a cost limit on a provider that does
// not report what its replies cost, which would leave the limit unenforced.
var ErrCostNotReported = errors.New("a cost limit needs a provider that reports cost (reportsCost in its settings); this one does not")

// RunLimit names the limit a run reached.
type RunLimit string

const (
	LimitTurns     RunLimit = "turns"
	LimitToolCalls RunLimit = "tool_calls"
	LimitCost      RunLimit = "cost"
	LimitTime      RunLimit = "time"
)

// RunSpend is what a run used.
type RunSpend struct {
	Turns     int
	ToolCalls int
	// CostUSD is the cost providers reported. Unpriced counts replies that
	// used tokens but reported no cost, whose cost is not in CostUSD.
	CostUSD  float64
	Unpriced int
	Elapsed  time.Duration
}

func (sp RunSpend) String() string {
	parts := []string{plural(sp.Turns, "turn"), plural(sp.ToolCalls, "tool call")}
	if sp.CostUSD > 0 || sp.Unpriced > 0 {
		cost := fmt.Sprintf("$%.2f", sp.CostUSD)
		if sp.Unpriced > 0 {
			cost += fmt.Sprintf(" (and %s with no reported cost)", plural(sp.Unpriced, "reply", "replies"))
		}
		parts = append(parts, cost)
	}
	parts = append(parts, sp.Elapsed.Round(time.Second).String())
	return strings.Join(parts, ", ")
}

// plural is "1 turn" or "3 turns"; other names the plural when adding an
// s does not.
func plural(n int, one string, other ...string) string {
	if n == 1 {
		return "1 " + one
	}
	if len(other) > 0 {
		return fmt.Sprintf("%d %s", n, other[0])
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// RunLimitReachedEvent reports that a run reached one of its RunLimits and
// was stopped or cut short. It comes before the run's AgentSettledEvent.
type RunLimitReachedEvent struct {
	Limit  RunLimit
	Limits RunLimits
	Spent  RunSpend
}

// Reason says which limit was reached, as "the turn limit (25)".
func (e RunLimitReachedEvent) Reason() string {
	switch e.Limit {
	case LimitTurns:
		return fmt.Sprintf("the turn limit (%d)", e.Limits.MaxTurns)
	case LimitToolCalls:
		return fmt.Sprintf("the tool call limit (%d)", e.Limits.MaxToolCalls)
	case LimitCost:
		return fmt.Sprintf("the cost limit ($%.2f)", e.Limits.MaxCostUSD)
	case LimitTime:
		return fmt.Sprintf("the time limit (%s)", e.Limits.Timeout)
	}
	return "a run limit"
}

// Notice is the event as one line: what was reached, then what was used.
func (e RunLimitReachedEvent) Notice() string {
	return "stopped at " + e.Reason() + "; used " + e.Spent.String()
}

// MarshalJSON is the event on the wire, the same in RPC mode and print
// mode's JSON output: limits in settings.json's shape, and what was used.
func (e RunLimitReachedEvent) MarshalJSON() ([]byte, error) {
	type limits struct {
		MaxTurns       int     `json:"maxTurns,omitempty"`
		MaxToolCalls   int     `json:"maxToolCalls,omitempty"`
		MaxCostUSD     float64 `json:"maxCostUSD,omitempty"`
		TimeoutSeconds float64 `json:"timeoutSeconds,omitempty"`
	}
	type spent struct {
		Turns           int     `json:"turns"`
		ToolCalls       int     `json:"toolCalls"`
		CostUSD         float64 `json:"costUSD"`
		UnpricedReplies int     `json:"unpricedReplies"`
		ElapsedMs       int64   `json:"elapsedMs"`
	}
	return json.Marshal(struct {
		Type    string   `json:"type"`
		Limit   RunLimit `json:"limit"`
		Message string   `json:"message"`
		Limits  limits   `json:"limits"`
		Spent   spent    `json:"spent"`
	}{
		Type: "run_limit_reached", Limit: e.Limit, Message: e.Notice(),
		Limits: limits{e.Limits.MaxTurns, e.Limits.MaxToolCalls, e.Limits.MaxCostUSD, e.Limits.Timeout.Seconds()},
		Spent:  spent{e.Spent.Turns, e.Spent.ToolCalls, e.Spent.CostUSD, e.Spent.Unpriced, e.Spent.Elapsed.Milliseconds()},
	})
}

// errRunTimedOut is the cause of a run context's cancellation at its
// Timeout, which tells it from an Abort.
var errRunTimedOut = errors.New("run time limit reached")

// runBudget tracks one run against its limits. The harness asks it before
// each provider call (decide) and each tool call (allowTool), from the run's
// goroutine and tools' goroutines; cost arrives from the run's events.
type runBudget struct {
	limits RunLimits
	start  time.Time

	mu sync.Mutex
	// answerTool is the run's answer tool (see AnswerSpec), or "". It is
	// not counted as a tool call, and stays callable on the last turn, so
	// a run cut short can still hand back its result.
	answerTool string
	// final is set once the last turn is sent to a run expecting an answer:
	// from then on only the answer tool runs.
	final    bool
	spent    RunSpend
	answered bool     // the tool-less turn past the tool call limit was sent
	reached  RunLimit // the first limit reached, or ""
	reported bool
}

func newRunBudget(l RunLimits) *runBudget {
	return &runBudget{limits: l, start: time.Now()}
}

// decide is the harness's LoopConfig.Budget. A limit reached stops the run
// at the next call, except the tool call limit, which first gets one turn
// without tools to answer in. The turn limit's last turn goes without tools
// too, and counts as reaching it: the model was cut short.
func (b *runBudget) decide() agent.BudgetDecision {
	if b == nil {
		return agent.BudgetDecision{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	l := &b.limits
	overCost := l.MaxCostUSD > 0 && b.spent.CostUSD >= l.MaxCostUSD
	outOfTurns := l.MaxTurns > 0 && b.spent.Turns >= l.MaxTurns
	switch {
	case b.reached != "":
	case overCost:
		b.reached = LimitCost
	case outOfTurns:
		b.reached = LimitTurns
	}
	if overCost || outOfTurns || b.reached != "" && (b.reached != LimitToolCalls || b.answered) {
		ev := RunLimitReachedEvent{Limit: b.reached, Limits: b.limits}
		return agent.BudgetDecision{Stop: "Run stopped: reached " + ev.Reason()}
	}
	b.spent.Turns++
	answer := false
	if l.MaxTurns > 0 && b.spent.Turns == l.MaxTurns {
		answer = true
		if b.reached == "" {
			b.reached = LimitTurns
		}
	}
	if l.MaxToolCalls > 0 && b.spent.ToolCalls >= l.MaxToolCalls {
		answer, b.answered = true, true
		if b.reached == "" {
			b.reached = LimitToolCalls
		}
	}
	if !answer {
		return agent.BudgetDecision{}
	}
	// The last turn: a run expecting an answer keeps its answer tool (the
	// others are refused), any other answers in text.
	ev := RunLimitReachedEvent{Limit: b.reached, Limits: b.limits}
	if b.answerTool != "" {
		b.final = true
		return agent.BudgetDecision{Note: fmt.Sprintf("This run has reached %s, so this is your last turn. "+
			"Call %s now with your result, from what you have found so far; no other tool will run.", ev.Reason(), b.answerTool)}
	}
	return agent.BudgetDecision{AnswerOnly: true, Note: fmt.Sprintf("This run has reached %s, so this is your last turn and no tool will run. "+
		"Answer now, in text, with what you have found so far: say what you did, what you found, and what is left undone.", ev.Reason())}
}

// outOfTurns reports whether the run has come to its last turn.
func (b *runBudget) outOfTurns() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reached == LimitTurns
}

// setAnswerTool names the run's answer tool.
func (b *runBudget) setAnswerTool(name string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answerTool = name
}

// allowTool is the harness's BeforeToolCall: it counts the call, or refuses
// it once the tool call limit is spent.
func (b *runBudget) allowTool(_ context.Context, c *agent.ToolCall) (bool, string) {
	if b == nil {
		return false, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.answerTool != "" && c.Name == b.answerTool {
		return false, ""
	}
	if b.final {
		return true, fmt.Sprintf("Not run: this is the run's last turn. Call %s with what you have.", b.answerTool)
	}
	if n := b.limits.MaxToolCalls; n > 0 && b.spent.ToolCalls >= n {
		if b.reached == "" {
			b.reached = LimitToolCalls
		}
		if b.answerTool != "" {
			return true, fmt.Sprintf("Not run: this run's tool call limit (%d) is spent. Call %s with what you have.", n, b.answerTool)
		}
		return true, fmt.Sprintf("Not run: this run's tool call limit (%d) is spent. Answer with what you have.", n)
	}
	b.spent.ToolCalls++
	return false, ""
}

// addUsage counts a model call's reported cost.
func (b *runBudget) addUsage(u agent.Usage) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.spent.CostUSD += u.Cost.Total
	if u.Cost.Total == 0 && u.TotalTokens > 0 {
		b.spent.Unpriced++
	}
}

// overCost reports that the run has reached its cost limit.
func (b *runBudget) overCost() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limits.MaxCostUSD > 0 && b.spent.CostUSD >= b.limits.MaxCostUSD
}

// stopped reports that the run must do no more work: a limit was reached,
// its cost passed the limit (a reply with no tool calls can cross it with no
// call after it to notice), or its time ran out (ctx is the run's).
func (b *runBudget) stopped(ctx context.Context) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reached == "" {
		switch {
		case b.limits.MaxCostUSD > 0 && b.spent.CostUSD >= b.limits.MaxCostUSD:
			b.reached = LimitCost
		case errors.Is(context.Cause(ctx), errRunTimedOut):
			b.reached = LimitTime
		}
	}
	return b.reached != ""
}

// limitReason describes which limit stopped the run, or "" if none did.
func (b *runBudget) limitReason(ctx context.Context) string {
	if !b.stopped(ctx) {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return (RunLimitReachedEvent{Limit: b.reached, Limits: b.limits}).Reason()
}

// report returns the event for the limit reached, once; ok is false when no
// limit was reached or it was already reported.
func (b *runBudget) report(ctx context.Context) (RunLimitReachedEvent, bool) {
	ev, limited, emit := b.tryReport(errors.Is(context.Cause(ctx), errRunTimedOut), false)
	if !limited || !emit {
		return RunLimitReachedEvent{}, false
	}
	return ev, true
}

// tryReport atomically checks whether a limit has been reached (using the
// caller's frozen timedOut snapshot) and, unless deferOnLimit is true, marks
// it reported. Returning limited == true with deferOnLimit == true lets
// endRunIfIdle defer settlement so an active goal is paused before
// RunLimitReachedEvent and AgentSettledEvent are emitted, with zero race
// window between checking and reporting a deadline expiry.
func (b *runBudget) tryReport(timedOut, deferOnLimit bool) (ev RunLimitReachedEvent, limited, emit bool) {
	if b == nil {
		return RunLimitReachedEvent{}, false, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reached == "" {
		switch {
		case b.limits.MaxCostUSD > 0 && b.spent.CostUSD >= b.limits.MaxCostUSD:
			b.reached = LimitCost
		case timedOut:
			b.reached = LimitTime
		}
	}
	if b.reached == "" {
		return RunLimitReachedEvent{}, false, false
	}
	if deferOnLimit {
		return RunLimitReachedEvent{}, true, false
	}
	if b.reported {
		return RunLimitReachedEvent{}, true, false
	}
	b.reported = true
	spent := b.spent
	spent.Elapsed = time.Since(b.start)
	return RunLimitReachedEvent{Limit: b.reached, Limits: b.limits, Spent: spent}, true, true
}
