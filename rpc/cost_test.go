package rpc

import (
	"context"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
)

// What scripts spend is in the stats beside the transcript's own cost.
func TestStatsCountWhatScriptsCost(t *testing.T) {
	priced := func(usd float64, script fake.Script) fake.Script {
		return func(ctx context.Context, req agent.Request, b *ai.Builder) {
			b.Message().Usage.Cost.Total = usd
			script(ctx, req, b)
		}
	}
	s := openSession(t, fake.New(
		priced(1, fake.ToolCalls("", fake.Call{ID: "c", Name: "script", Args: map[string]any{"code": `return (await tools.llm({prompt: "x"})).text`}})),
		priced(0.5, fake.Text("y")), priced(2, fake.Text("done"))))
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := statsOf(s); got.Cost != 3 || got.ScriptCost != 0.5 || got.TotalCost != 3.5 {
		t.Errorf("cost %v, scripts %v, total %v", got.Cost, got.ScriptCost, got.TotalCost)
	}
}
