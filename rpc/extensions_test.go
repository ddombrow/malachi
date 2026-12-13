package rpc

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
	"github.com/ddombrow/malachi/coding"
)

// The extension goldens cover what malachi adds to the tau/Pi protocol,
// which tau cannot record: testdata/malachi/<name>.cmds.jsonl is replayed
// as the tau scripts are, and the output compared with malachi's own
// recording, testdata/malachi/<name>.jsonl, the same way (sequence, keys,
// errors). Records whose values are the point (extensionValues) are
// compared whole. Regenerate the recordings after a deliberate change with
//
//	go test ./rpc -run TestGoldenExtensions -update
var update = flag.Bool("update", false, "rewrite testdata/malachi's recordings from this run")

// extensionValues are the records compared value for value, by signature.
var extensionValues = map[string]bool{
	"answer":                    true,
	"response:get_answer:true":  true,
	"response:prompt:false":     true,
	"response:follow_up:false":  true,
	"response:steer:false":      true,
	"response:get_answer:false": true,
	"response:embed:true":       true,
	"response:embed:false":      true,
	"response:decide:true":      true,
	"response:decide:false":     true,
}

var verdictSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"verdict": map[string]any{"type": "string", "enum": []any{"pass", "fail"}},
		"summary": map[string]any{"type": "string"},
	},
	"required":             []any{"verdict", "summary"},
	"additionalProperties": false,
}

func extensionScenarios() map[string]func(t *testing.T) *coding.Session {
	call := func(id string, args map[string]any) fake.Script {
		return fake.ToolCalls("", fake.Call{ID: id, Name: "verdict", Args: args})
	}
	plain := func(scripts ...fake.Script) func(t *testing.T) *coding.Session {
		return func(t *testing.T) *coding.Session { return openSession(t, fake.New(scripts...)) }
	}
	return map[string]func(t *testing.T) *coding.Session{
		// A prompt asks for an answer; the first call does not fit the
		// schema, the second does. Then a plain prompt asks for none.
		"answer": plain(
			call("c1", map[string]any{"verdict": "maybe"}),
			call("c2", map[string]any{"verdict": "pass", "summary": "the tests pass"}),
			fake.Text("plain"),
		),
		// An agent that never calls the answer tool, reminders and all.
		"answer_missing": plain(fake.Text("It passes."), fake.Text("Really."), fake.Text("Truly.")),
		// Answers asked for where they cannot apply, and malformed specs.
		"answer_refused": plain(slowText("working", 600*time.Millisecond)),
		// Embedding and decision models called outside any run, and
		// requests refused.
		"typed_calls": func(t *testing.T) *coding.Session { return typedSession(t, nil) },
	}
}

func TestGoldenExtensions(t *testing.T) {
	for name, setup := range extensionScenarios() {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join("testdata", "malachi")
			cmds := readJSONL(t, filepath.Join(dir, name+".cmds.jsonl"))
			c := serve(t, setup(t))
			for _, cmd := range cmds {
				if w, ok := cmd["__wait"].(float64); ok {
					time.Sleep(time.Duration(w * float64(time.Second)))
					continue
				}
				raw, _ := json.Marshal(cmd)
				c.send(string(raw))
			}
			c.close()
			path := filepath.Join(dir, name+".jsonl")
			if *update {
				writeJSONL(t, path, c.seen)
				return
			}
			want := readJSONL(t, path)
			compareToTau(t, want, c.seen)
			compareValues(t, want, c.seen)
		})
	}
}

// compareValues requires the records in extensionValues to be equal, in
// order of appearance.
func compareValues(t *testing.T, want, got []record) {
	t.Helper()
	pick := func(rs []record) []string {
		var out []string
		for _, r := range rs {
			if extensionValues[signature(r)] {
				raw, _ := json.Marshal(r)
				out = append(out, string(raw))
			}
		}
		return out
	}
	w, g := pick(want), pick(got)
	if len(w) != len(g) {
		t.Fatalf("%d compared records, recording has %d:\n%v\nwant\n%v", len(g), len(w), g, w)
	}
	for i := range w {
		if w[i] != g[i] {
			t.Errorf("record differs:\n got %s\nwant %s", g[i], w[i])
		}
	}
}

func writeJSONL(t *testing.T, path string, rs []record) {
	t.Helper()
	var b []byte
	for _, r := range rs {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b = append(append(b, raw...), '\n')
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func slowText(text string, d time.Duration) fake.Script {
	return fake.Script(func(ctx context.Context, _ agent.Request, b *ai.Builder) {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return
		}
		b.Text(text)
		b.Done(agent.StopStop)
	})
}
