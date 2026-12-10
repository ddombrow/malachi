package acp

import (
	"slices"
	"strings"
	"testing"
)

// Plan mode is a config option the editor can offer as a picker, and a
// slash command that is advertised with the others.
func TestPlanModeIsAConfigOptionAndACommand(t *testing.T) {
	c := start(t, t.TempDir(), testSettings())
	c.initialize()
	id, r := c.newSession(t.TempDir())
	o := option(r, "plan_mode")
	if o == nil || o["currentValue"] != "off" || o["type"] != "select" {
		t.Fatalf("no plan mode option, off by default: %s", mustJSON(r["configOptions"]))
	}
	if vals := mustJSON(o["options"]); !strings.Contains(vals, `"value":"off"`) || !strings.Contains(vals, `"value":"on"`) || len(o["options"].([]any)) != 2 {
		t.Fatalf("plan mode options: %s", vals)
	}
	as, _ := c.sv.session(id)

	ad := c.until("available_commands_update", func(u map[string]any) bool { return u["sessionUpdate"] == "available_commands_update" })
	if s := mustJSON(ad["availableCommands"]); !strings.Contains(s, `"plan"`) {
		t.Fatalf("/plan not advertised: %s", s)
	}

	resp, us := c.await(c.call("session/set_config_option", map[string]any{"sessionId": id, "configId": "plan_mode", "value": "on"}))
	if o := option(result(t, resp), "plan_mode"); o == nil || o["currentValue"] != "on" || !as.s.PlanMode() {
		t.Fatalf("after set: %v", resp)
	}
	if !slices.Contains(kinds(us), "config_option_update") {
		t.Fatalf("no config_option_update before the response: %v", kinds(us))
	}

	resp, _ = c.await(c.call("session/set_config_option", map[string]any{"sessionId": id, "configId": "plan_mode", "value": "maybe"}))
	if resp["error"] == nil || !as.s.PlanMode() {
		t.Fatalf("unlisted value accepted or changed state: %v", resp)
	}
	c.await(c.call("session/set_config_option", map[string]any{"sessionId": id, "configId": "plan_mode", "value": "off"}))

	_, us = c.prompt(id, "/plan on")
	if !as.s.PlanMode() || !slices.Contains(kinds(us), "config_option_update") {
		t.Fatalf("/plan on: plan=%v kinds=%v", as.s.PlanMode(), kinds(us))
	}
	if k := kinds(us); slices.Index(k, "config_option_update") > slices.Index(k, "agent_message_chunk") {
		t.Fatalf("config_option_update came after the reply: %v", k)
	}
	if !strings.Contains(text(us, "agent_message_chunk"), "Plan mode is now on") {
		t.Fatalf("/plan on reply: %q", text(us, "agent_message_chunk"))
	}
	if _, us = c.prompt(id, "/plan"); !strings.Contains(text(us, "agent_message_chunk"), "Plan mode is on") || !as.s.PlanMode() {
		t.Fatalf("bare /plan: %q, plan=%v", text(us, "agent_message_chunk"), as.s.PlanMode())
	}
	if _, us = c.prompt(id, "/plan off"); !strings.Contains(text(us, "agent_message_chunk"), "Plan mode is now off") || as.s.PlanMode() {
		t.Fatalf("/plan off: %q, plan=%v", text(us, "agent_message_chunk"), as.s.PlanMode())
	}
	if _, us = c.prompt(id, "/plan bogus"); !strings.Contains(text(us, "agent_message_chunk"), "Usage: /plan [on|off]") || as.s.PlanMode() {
		t.Fatalf("/plan bogus: %q, plan=%v", text(us, "agent_message_chunk"), as.s.PlanMode())
	}
}
