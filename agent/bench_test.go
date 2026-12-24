package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
)

// benchHistory is turns rounds of a prompt, a tool call, its result and an
// answer.
func benchHistory(turns int) []agent.Message {
	var ms []agent.Message
	for i := range turns {
		id := fmt.Sprintf("call-%d", i)
		call := agent.NewAssistantMessage("m")
		call.StopReason = agent.StopToolUse
		call.Content = []agent.Content{&agent.ToolCall{ID: id, Name: "read", Arguments: map[string]any{"path": "main.go"}}}
		answer := agent.NewAssistantMessage("m")
		answer.StopReason = agent.StopStop
		answer.Content = []agent.Content{&agent.TextContent{Text: strings.Repeat("It works like this. ", 20)}}
		ms = append(ms,
			agent.NewUserText("How does this work?"),
			call,
			&agent.ToolResultMessage{ToolCallID: id, ToolName: "read", Content: []agent.Content{&agent.TextContent{Text: strings.Repeat("\tx := \"y\"\n", 200)}}},
			answer,
		)
	}
	return ms
}

// One streamed reply through the builder and the loop to a listener that
// does nothing: malachi's own cost per token before a frontend draws it.
func BenchmarkLoopStream(b *testing.B) {
	for _, tokens := range []int{500, 4000} {
		b.Run(fmt.Sprintf("tokens=%d", tokens), func(b *testing.B) {
			script := func(_ context.Context, _ agent.Request, bl *ai.Builder) {
				bl.Start()
				for range tokens {
					bl.Text("word ")
				}
				bl.Done(agent.StopStop)
			}
			prompt := []agent.Message{agent.NewUserText("go")}
			b.ReportAllocs()
			for b.Loop() {
				cfg := agent.LoopConfig{Provider: fake.New(script), Model: "m"}
				agent.Run(context.Background(), cfg, nil, prompt, func(agent.Event) {})
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*tokens), "ns/token")
		})
	}
}

// Preparing the transcript, which happens before every request.
func BenchmarkProviderContext(b *testing.B) {
	ms := benchHistory(250)
	b.ReportAllocs()
	for b.Loop() {
		agent.ProviderContext(ms)
	}
}

func BenchmarkMessagesJSON(b *testing.B) {
	ms := benchHistory(250)
	data, err := json.Marshal(ms)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("encode", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := json.Marshal(ms); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("decode", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := agent.DecodeMessages(data); err != nil {
				b.Fatal(err)
			}
		}
	})
}
