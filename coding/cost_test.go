package coding

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/codemode"
)

// priced is script with a reply that cost usd.
func priced(usd float64, script fake.Script) fake.Script {
	return func(ctx context.Context, req agent.Request, b *ai.Builder) {
		b.Message().Usage.Cost.Total = usd
		script(ctx, req, b)
	}
}

func sameCost(a, b SessionCost) bool {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	return near(a.Main, b.Main) && near(a.Scripts, b.Scripts) && near(a.Other, b.Other)
}

// resumedCost is what s has cost, as its file tells it.
func resumedCost(t *testing.T, s *Session) SessionCost {
	t.Helper()
	next, err := Open(Options{Cwd: s.cwd, Home: s.home, Settings: s.settings, Provider: fake.New(), Resume: s.Path()})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	return next.Cost()
}

// Every model call is counted once, whether it worked or not, on the
// script's record of it and in the session, and a resumed session agrees.
func TestSessionCost(t *testing.T) {
	code := `const a = await tools.agent({prompt: "a"});
const b = await tools.agent({prompt: "b"});
const c = await tools.llm({prompt: "c"});
const d = await tools.llm({prompt: "d", schema: {type: "object", properties: {n: {type: "integer"}}, required: ["n"]}});
await tools.glob({pattern: "*"});
return [a, b, c, d].map(r => r.isError).join()`
	bad := toolCall("answer", map[string]any{"n": "x"})
	home, cwd := t.TempDir(), t.TempDir()
	p := fake.New(
		priced(1, fake.Break("dead")), priced(2, scriptCall(code)),
		priced(0.1, toolCall("glob", map[string]any{"pattern": "*"})), priced(0.2, fake.Text("a")),
		priced(0.4, fake.Fail("bad request")),
		priced(0.01, fake.Break("x")), priced(0.02, fake.Text("c")),
		priced(0.001, bad), priced(0.002, bad), priced(0.004, bad),
		priced(4, fake.Text("done")))
	s, err := Open(Options{Cwd: cwd, Home: home, Settings: testSettings(1_000_000), Provider: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.hooks = &runHooks{retryDelay: func(int) time.Duration { return 0 }}
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if got := scriptResult(t, s); got != "false,true,false,true" {
		t.Fatalf("the script got %q", got)
	}
	calls := p.Calls()
	if want := 4 + 7; calls != want {
		t.Fatalf("%d calls, want %d", calls, want)
	}
	want := SessionCost{Main: 7, Scripts: 0.737}
	if got := s.Cost(); !sameCost(got, want) {
		t.Errorf("cost %+v, want %+v", got, want)
	}
	var d codemode.Details
	for _, m := range s.Harness.Messages() {
		if r, ok := m.(*agent.ToolResultMessage); ok {
			d = r.Details.(codemode.Details)
		}
	}
	for i, usd := range []float64{0.3, 0.4, 0.03, 0.007, 0} {
		if math.Abs(d.Calls[i].CostUSD-usd) > 1e-9 {
			t.Errorf("call %d cost %v, want %v", i, d.Calls[i].CostUSD, usd)
		}
	}
	if math.Abs(d.CostUSD-want.Scripts) > 1e-9 {
		t.Errorf("the script cost %v", d.CostUSD)
	}
	if got := resumedCost(t, s); !sameCost(got, want) {
		t.Errorf("resumed, cost %+v, want %+v", got, want)
	}
}

// Compaction takes messages out of the transcript, not off the bill, and
// adds its summary to it.
func TestSessionCostOutlivesCompaction(t *testing.T) {
	var replies []fake.Script
	for range 12 {
		replies = append(replies, priced(1, fake.Text(strings.Repeat("words and more words ", 1000))))
	}
	p := fake.New(append(replies, priced(0.5, fake.Text("## Goal\nto test")))...)
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: testSettings(1_000_000), Provider: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	for range replies {
		if err := s.Prompt(context.Background(), strings.Repeat("go on ", 200)); err != nil {
			t.Fatal(err)
		}
	}
	before := len(s.Harness.Messages())
	if _, err := s.Summarize(context.Background(), "", nil); err != nil {
		t.Fatal(err)
	}
	if len(s.Harness.Messages()) >= before {
		t.Fatal("nothing was compacted")
	}
	want := SessionCost{Main: 12, Other: 0.5}
	if got := s.Cost(); !sameCost(got, want) {
		t.Errorf("cost %+v, want %+v", got, want)
	}
	if got := resumedCost(t, s); !sameCost(got, want) {
		t.Errorf("resumed, cost %+v, want %+v", got, want)
	}
}

// A script stopped under way has still spent what it spent.
func TestSessionCostOfAnAbortedScript(t *testing.T) {
	p := fake.New(scriptCall(`return (await tools.agent({prompt: "x"})).text`),
		priced(0.25, toolCall("glob", map[string]any{"pattern": "*"})),
		func(ctx context.Context, _ agent.Request, _ *ai.Builder) { <-ctx.Done() })
	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: testSettings(1_000_000), Provider: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	time.AfterFunc(300*time.Millisecond, s.Abort)
	_ = s.Prompt(context.Background(), "go")
	want := SessionCost{Scripts: 0.25}
	if got := s.Cost(); !sameCost(got, want) {
		t.Errorf("cost %+v, want %+v", got, want)
	}
	if got := resumedCost(t, s); !sameCost(got, want) {
		t.Errorf("resumed, cost %+v, want %+v", got, want)
	}
}
