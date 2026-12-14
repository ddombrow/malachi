package rpc

import (
	"reflect"
	"testing"

	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

func TestStrictCodeModeRPC(t *testing.T) {
	s := openSession(t, fake.New())
	c := serve(t, s)
	c.send(`{"id":1,"type":"get_available_code_modes"}`)
	modes := c.response(1)["data"].(map[string]any)["modes"]
	if !reflect.DeepEqual(modes, []any{"off", "on", "explore", "strict"}) {
		t.Fatalf("available modes: %v", modes)
	}
	c.send(`{"id":2,"type":"set_code_mode","mode":"strict"}`)
	if ev := c.event("code_mode_changed"); ev["codeMode"].(map[string]any)["mode"] != "strict" {
		t.Fatalf("mode event: %v", ev)
	}
	if r := c.response(2); r["success"] != true || r["data"].(map[string]any)["mode"] != "strict" || s.CodeMode().Mode != coding.CodeModeStrict {
		t.Fatalf("set mode response: %v", r)
	}
	c.send(`{"id":3,"type":"get_state"}`)
	if got := c.response(3)["data"].(map[string]any)["codeMode"].(map[string]any)["mode"]; got != "strict" {
		t.Fatalf("state mode: %v", got)
	}
	c.close()
}
