package acp

import (
	"strings"
	"testing"

	"github.com/ddombrow/malachi/coding"
)

func TestStrictCodeModeACPOptionAndCommand(t *testing.T) {
	c := start(t, t.TempDir(), testSettings())
	c.initialize()
	id, r := c.newSession(t.TempDir())
	o := option(r, "code_mode")
	if o == nil || len(o["options"].([]any)) != 4 {
		t.Fatalf("code mode options: %s", mustJSON(r["configOptions"]))
	}
	var values []string
	for _, v := range o["options"].([]any) {
		values = append(values, v.(map[string]any)["value"].(string))
	}
	if strings.Join(values, " ") != "off on explore strict" || o["options"].([]any)[3].(map[string]any)["name"] != "Strict" {
		t.Fatalf("options: %v", o["options"])
	}
	as, _ := c.sv.session(id)
	resp, _ := c.await(c.call("session/set_config_option", map[string]any{"sessionId": id, "configId": "code_mode", "value": "strict"}))
	if option(result(t, resp), "code_mode")["currentValue"] != "strict" || as.s.CodeMode().Mode != coding.CodeModeStrict {
		t.Fatalf("strict config option: %v", resp)
	}
	resp, _ = c.await(c.call("session/set_config_option", map[string]any{"sessionId": id, "configId": "code_mode", "value": "sideways"}))
	if resp["error"] == nil {
		t.Fatal("invalid mode accepted")
	}
	_, us := c.prompt(id, "/codemode")
	if !strings.Contains(text(us, "agent_message_chunk"), "Code mode is strict") {
		t.Fatalf("mode query: %q", text(us, "agent_message_chunk"))
	}
	_, us = c.prompt(id, "/codemode strict")
	if as.s.CodeMode().Mode != coding.CodeModeStrict || !strings.Contains(text(us, "agent_message_chunk"), "Code mode is now strict") {
		t.Fatalf("strict command: mode=%q reply=%q", as.s.CodeMode().Mode, text(us, "agent_message_chunk"))
	}
}
