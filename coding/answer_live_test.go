package coding

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// TestLiveAnswer has real models judge a file through the answer tool:
// they must read it, find the bug, and answer in the schema. Models come
// from MALACHI_LIVE_ANSWER_MODELS (comma separated); one whose key is not
// set is skipped.
func TestLiveAnswer(t *testing.T) {
	if os.Getenv("MALACHI_LIVE") == "" {
		t.Skip("set MALACHI_LIVE=1 to call real models")
	}
	models := os.Getenv("MALACHI_LIVE_ANSWER_MODELS")
	if models == "" {
		models = "opencode-go/grok-4.7,opencode-go/gemini-4-argon,opencode-go/gpt-6-luna,opencode-go/claude-haiku-5-5,openrouter/amazon/ergo-1.0"
	}
	for _, ref := range strings.Split(models, ",") {
		t.Run(strings.ReplaceAll(ref, "/", "_"), func(t *testing.T) {
			cwd := t.TempDir()
			src := "package calc\n\n// Add returns the sum of a and b.\nfunc Add(a, b int) int {\n\treturn a - b\n}\n"
			if err := os.WriteFile(filepath.Join(cwd, "calc.go"), []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := Open(Options{Cwd: cwd, Home: t.TempDir(), Model: ref, NoSession: true, Tools: []string{"read", "grep"},
				Answer: &AnswerSpec{Schema: verdictSchema, Description: "Your verdict on the code."}})
			var mk *MissingKeyError
			if errors.As(err, &mk) {
				t.Skipf("%s is not set", mk.Env)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if err := s.Prompt(ctx, "Review calc.go against its doc comment. Pass it only if the code does what the comment says; list each problem as a finding."); err != nil {
				t.Fatal(err)
			}
			raw, ok := s.Answer()
			if !ok {
				t.Fatalf("no answer; transcript ends: %#v", s.Harness.Messages()[len(s.Harness.Messages())-1])
			}
			var v struct {
				Verdict  string
				Findings []struct{ Severity, Detail string }
			}
			if err := json.Unmarshal(raw, &v); err != nil || v.Verdict != "fail" || len(v.Findings) == 0 {
				t.Fatalf("answer %s", raw)
			}
			reminders := 0
			for _, m := range s.Harness.Messages() {
				if u, ok := m.(*agent.UserMessage); ok && strings.Contains(u.Content.String(), "You stopped without calling") {
					reminders++
				}
			}
			t.Logf("%s: %s (reminders %d)", ref, raw, reminders)
		})
	}
}
