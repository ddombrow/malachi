package acp

import (
	"testing"
)

// The plan mode option carries the category the spec requires for it.
func TestPlanModeOptionCategory(t *testing.T) {
	c := start(t, t.TempDir(), testSettings())
	c.initialize()
	_, r := c.newSession(t.TempDir())
	o := option(r, "plan_mode")
	if o == nil || o["category"] != "_plan_mode" {
		t.Fatalf("plan mode category: %s", mustJSON(r["configOptions"]))
	}
}
