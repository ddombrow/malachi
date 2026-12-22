package rpc

import (
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
)

func TestRPCGoalCommandsAndEvents(t *testing.T) {
	s := openSession(t, fake.New(
		// set_goal start:true -> turn 1 -> review complete
		fake.Text("implemented feature"),
		fake.Text(`{"verdict":"complete","reason":"verified implementation"}`),
	))
	c := serve(t, s)

	// get_state reports goal: null initially.
	c.send(`{"id":"st1","type":"get_state"}`)
	if g, present := planData(c.response("st1"))["goal"]; !present || g != nil {
		t.Fatalf("initial goal in get_state: present=%v val=%v", present, g)
	}

	// set_goal without start sets it, emits goal_changed before the response.
	c.send(`{"id":"g1","type":"set_goal","objective":"fix lint","maxCycles":5}`)
	r := c.response("g1")
	if r["success"] != true {
		t.Fatalf("set_goal failed: %v", r)
	}
	if !hasType(c.seen, "goal_changed") {
		t.Fatalf("goal_changed missing before response: %v", types(c.seen))
	}
	goalObj, _ := planData(r)["goal"].(map[string]any)
	if goalObj["objective"] != "fix lint" || goalObj["status"] != "active" || goalObj["maxCycles"] != float64(5) {
		t.Fatalf("unexpected goal in set_goal response: %v", goalObj)
	}

	// pause_goal pauses it.
	c.send(`{"id":"g2","type":"pause_goal","reason":"waiting"}`)
	r = c.response("g2")
	if r["success"] != true || planData(r)["goal"].(map[string]any)["status"] != "paused" {
		t.Fatalf("pause_goal: %v", r)
	}

	// clear_goal clears it.
	c.send(`{"id":"g3","type":"clear_goal"}`)
	r = c.response("g3")
	if r["success"] != true || planData(r)["goal"] != nil {
		t.Fatalf("clear_goal: %v", r)
	}

	// set_goal with start:true starts a run and streams review events before agent_settled.
	c.send(`{"id":"g4","type":"set_goal","objective":"build feature","start":true}`)
	r = c.response("g4")
	if r["success"] != true {
		t.Fatalf("set_goal start=true failed: %v", r)
	}
	c.event("agent_settled")
	if !hasType(c.seen, "goal_review_start") || !hasType(c.seen, "goal_review_end") {
		t.Fatalf("missing goal review events: %v", types(c.seen))
	}

	c.send(`{"id":"g5","type":"get_goal"}`)
	r = c.response("g5")
	got := planData(r)["goal"].(map[string]any)
	if got["status"] != "completed" || got["lastVerdict"] != "complete" {
		t.Fatalf("get_goal after completion: %v", got)
	}
	c.close()
}
