package coding

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/agent/session"
	"github.com/ddombrow/malachi/codemode"
)

// SessionCost is what a session's model calls have cost, in USD, as their
// providers report it. A provider that reports none adds nothing.
type SessionCost struct {
	// Main is the conversation's own replies, those a compaction has since
	// replaced included.
	Main float64
	// Scripts is what scripts' llm, agent and decide calls spent.
	Scripts float64
	// Other is compaction summaries and goal reviews. Reviews, and summaries
	// that came to nothing, are not in the session file, so a resumed session
	// has forgotten them.
	Other float64
}

// Total is all of it.
func (c SessionCost) Total() float64 { return c.Main + c.Scripts + c.Other }

type costMeter struct {
	mu    sync.Mutex
	spent SessionCost
}

func (c *costMeter) add(d SessionCost) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spent.Main += d.Main
	c.spent.Scripts += d.Scripts
	c.spent.Other += d.Other
}

// Cost is what the session has cost so far, from its start even when it was
// resumed. Embed and Decide, which frontends call outside a run, are apart, in
// TypedCost.
func (s *Session) Cost() SessionCost {
	s.cost.mu.Lock()
	defer s.cost.mu.Unlock()
	return s.cost.spent
}

// spent counts a model call outside the transcript toward run, the run it
// belongs to if there is one, and toward the session. One a script made, as
// ctx tells, goes on the script's record of the call too.
func (s *Session) spent(ctx context.Context, run *runBudget, u agent.Usage) {
	run.addUsage(u)
	if codemode.InScript(ctx) {
		codemode.AddCost(ctx, u.Cost.Total)
		s.cost.add(SessionCost{Scripts: u.Cost.Total})
		return
	}
	s.cost.add(SessionCost{Other: u.Cost.Total})
}

// costOf is what the calls a session file records have cost. It takes every
// entry, not only the branch the session goes on from: leaving a branch does
// not refund it.
func costOf(entries []*session.Entry) (c SessionCost) {
	for _, e := range entries {
		switch e.Type {
		case session.TypeMessage:
			switch m := e.Message.(type) {
			case *agent.AssistantMessage:
				c.Main += m.Usage.Cost.Total
			case *agent.ToolResultMessage:
				if d, ok := m.Details.(map[string]any); ok && m.ToolName == codemode.ToolName {
					usd, _ := d["costUSD"].(float64)
					c.Scripts += usd
				}
			}
		case session.TypeCompaction:
			var u agent.Usage
			if raw, ok := e.Fields["usage"]; ok && json.Unmarshal(raw, &u) == nil {
				c.Other += u.Cost.Total
			}
		}
	}
	return c
}
