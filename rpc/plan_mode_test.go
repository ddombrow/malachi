package rpc

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
)

// get_state reports plan mode, off by default.
func TestGetStateReportsPlanMode(t *testing.T) {
	s := openSession(t, fake.New())
	c := serve(t, s)
	c.send(`{"id":"s","type":"get_state"}`)
	pm, ok := planData(c.response("s"))["planMode"].(bool)
	if !ok || pm != s.PlanMode() || pm {
		t.Fatalf("planMode in get_state: %v (%v)", pm, ok)
	}
	c.close()
}

// set_plan_mode switches plan mode, announces the change before the response,
// stays quiet when nothing changes, and is refused while the agent works.
func TestSetPlanMode(t *testing.T) {
	s := openSession(t, fake.New())
	c := serve(t, s)

	c.send(`{"id":"p1","type":"set_plan_mode","enabled":true}`)
	r := c.response("p1")
	if !hasType(c.seen, "plan_mode_changed") {
		t.Fatalf("plan_mode_changed did not come before the response: %v", types(c.seen))
	}
	if r["success"] != true || planData(r)["planMode"] != true || !s.PlanMode() {
		t.Fatalf("set_plan_mode on: %v plan=%v", r, s.PlanMode())
	}
	if ev := findType(c.seen, "plan_mode_changed"); ev == nil || ev["planMode"] != true {
		t.Fatalf("plan_mode_changed: %v", ev)
	}

	before := countType(c.seen, "plan_mode_changed")
	c.send(`{"id":"p2","type":"set_plan_mode","enabled":true}`)
	r = c.response("p2")
	if r["success"] != true || planData(r)["planMode"] != true {
		t.Fatalf("a no-op set_plan_mode: %v", r)
	}
	if n := countType(c.seen, "plan_mode_changed"); n != before {
		t.Fatalf("a no-op set_plan_mode emitted plan_mode_changed (%d → %d)", before, n)
	}

	c.send(`{"id":"p3","type":"set_plan_mode","enabled":"yes"}`)
	if r := c.response("p3"); r["success"] != false || r["error"] != "enabled must be a boolean" || !s.PlanMode() {
		t.Fatalf("a non-boolean enabled: %v plan=%v", r, s.PlanMode())
	}
	c.close()
}

// While a prompt streams, set_plan_mode is refused with the session's busy
// error, and plan mode is left as it was.
func TestSetPlanModeRefusedWhileStreaming(t *testing.T) {
	release := make(chan struct{})
	s := openSession(t, fake.New(blocking(release, "first")))
	c := serve(t, s)
	c.send(`{"id":"p","type":"prompt","message":"start"}`)
	c.event("agent_start")
	c.send(`{"id":"p4","type":"set_plan_mode","enabled":true}`)
	r := c.response("p4")
	if r["success"] != false || s.PlanMode() {
		t.Fatalf("set_plan_mode while streaming: %v plan=%v", r, s.PlanMode())
	}
	if msg := fmt.Sprint(r["error"]); !strings.Contains(msg, "busy") {
		t.Fatalf("the refusal does not surface the busy error: %v", r)
	}
	close(release)
	c.event("agent_settled")
	c.close()
}

// planData is a response's data, or nil when it has none.
func planData(r record) map[string]any {
	d, _ := r["data"].(map[string]any)
	return d
}

func hasType(rs []record, typ string) bool { return countType(rs, typ) > 0 }

func countType(rs []record, typ string) int {
	n := 0
	for _, r := range rs {
		if r["type"] == typ {
			n++
		}
	}
	return n
}

func findType(rs []record, typ string) record {
	for _, r := range rs {
		if r["type"] == typ {
			return r
		}
	}
	return nil
}
