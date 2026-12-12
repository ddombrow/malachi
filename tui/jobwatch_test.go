package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/ddombrow/malachi/agent"
)

// jobRun is a model reading job 1 while go test runs: each read comes after
// a turn in which the model only thought and called the tool.
type jobRun struct {
	turns   []*agent.AssistantMessage
	results []*agent.ToolResultMessage
}

func newJobRun(t *testing.T, reads ...[2]string) jobRun {
	t.Helper()
	var run jobRun
	for i, rd := range reads {
		status, out := rd[0], rd[1]
		id := fmt.Sprintf("c%d", i)
		turn := agent.NewAssistantMessage("m")
		turn.StopReason = agent.StopToolUse
		turn.Content = []agent.Content{
			&agent.ThinkingContent{Thinking: "is it done yet?"},
			&agent.ToolCall{ID: id, Name: "jobs", Arguments: map[string]any{"action": "output", "id": 1, "wait": 15}},
		}
		d := map[string]any{"job": 1, "command": "go test ./...", "status": status, "running": status != "exited with code 1" && status != "exited"}
		if status == "exited with code 1" {
			d["exit_code"] = 1
		} else if status == "exited" {
			d["exit_code"] = 0
		}
		text := "job 1 · " + status + " · $ go test ./...\n\n" + out
		run.turns = append(run.turns, turn)
		run.results = append(run.results, &agent.ToolResultMessage{ToolCallID: id, ToolName: "jobs", Content: []agent.Content{&agent.TextContent{Text: text}}, Details: d})
	}
	return run
}

// play feeds the run to m as the session's events would arrive.
func (run jobRun) play(m *model) {
	for i, turn := range run.turns {
		m.handleEvent(&agent.MessageEndEvent{Message: turn})
		call := turn.ToolCalls()[0]
		m.handleEvent(&agent.ToolExecutionStartEvent{ToolCallID: call.ID, ToolName: "jobs", Args: call.Arguments})
		res := run.results[i]
		m.handleEvent(&agent.ToolExecutionEndEvent{ToolCallID: call.ID, ToolName: "jobs", Result: agent.ToolResult{Content: res.Content, Details: res.Details}})
	}
}

func (run jobRun) messages() []agent.Message {
	var msgs []agent.Message
	for i := range run.turns {
		msgs = append(msgs, run.turns[i], run.results[i])
	}
	return msgs
}

var threeReads = [][2]string{
	{"running for 7s", "ok  pkg/a"},
	{"running for 20s", "(no new output)"},
	{"exited", "ok  pkg/b\nok  pkg/c"},
}

func checkFolded(t *testing.T, text string) {
	t.Helper()
	if n := strings.Count(text, "checking job 1"); n != 1 {
		t.Fatalf("%d blocks for job 1, want one:\n%s", n, text)
	}
	if !strings.Contains(text, "checking job 1 · go test ./... · 3 checks · exited") {
		t.Fatalf("title:\n%s", text)
	}
	if !strings.Contains(text, "ok  pkg/c") || strings.Contains(text, "pkg/a") {
		t.Fatalf("the block should show the newest output only:\n%s", text)
	}
	// The turn before the first read stays; those between reads go.
	if n := strings.Count(text, "thought"); n != 1 {
		t.Fatalf("%d thinking markers, want the first only:\n%s", n, text)
	}
}

func TestJobReadsFoldIntoOneBlock(t *testing.T) {
	m := newTestModel(t)
	run := newJobRun(t, threeReads...)
	run.play(m)
	checkFolded(t, ansi.Strip(m.tr.text(m.r)))
	// And they stay folded when the transcript is drawn again.
	m.r = newRenderer(70, true, "emoji", "")
	checkFolded(t, ansi.Strip(m.tr.text(m.r)))
}

func TestResumedJobReadsFold(t *testing.T) {
	m := newTestModel(t)
	m.s.Harness.ReplaceMessages(newJobRun(t, threeReads...).messages())
	m.showSession(m.s)
	checkFolded(t, ansi.Strip(m.tr.text(m.r)))
}

// Something shown between reads, here the model saying what it waits for,
// ends the run: the next read starts a block of its own.
func TestJobReadsSplitBySomethingShown(t *testing.T) {
	m := newTestModel(t)
	run := newJobRun(t, threeReads...)
	run.turns[1].Content = append([]agent.Content{&agent.TextContent{Text: "Still waiting on the race tests."}}, run.turns[1].Content...)
	run.play(m)
	text := ansi.Strip(m.tr.text(m.r))
	if n := strings.Count(text, "checking job 1"); n != 2 {
		t.Fatalf("%d blocks for job 1, want two:\n%s", n, text)
	}
	if !strings.Contains(text, "checking job 1 · go test ./... · running for 7s") || !strings.Contains(text, "2 checks · exited") {
		t.Fatalf("blocks:\n%s", text)
	}
	// Live and resumed agree.
	r := m.r
	m.s.Harness.ReplaceMessages(run.messages())
	m.showSession(m.s)
	resumed := ansi.Strip(m.tr.text(r))
	if strings.Count(resumed, "checking job 1") != 2 || !strings.Contains(resumed, "Still waiting") {
		t.Fatalf("resumed:\n%s", resumed)
	}
}

// A job that failed says so in the title's color, and a single read has no
// count.
func TestJobReadFailedAndSingle(t *testing.T) {
	m := newTestModel(t)
	newJobRun(t, [][2]string{{"exited with code 1", "FAIL pkg/a"}}...).play(m)
	text := ansi.Strip(m.tr.text(m.r))
	if !strings.Contains(text, "checking job 1 · go test ./... · exited with code 1") || strings.Contains(text, "checks") {
		t.Fatalf("title:\n%s", text)
	}
	if !strings.Contains(m.tr.text(m.r), m.r.st.toolErr.Render("checking job 1 · go test ./... · exited with code 1")) {
		t.Fatal("a failed job's title is not in the error color")
	}
}

// Reads of two jobs taking turns are not folded together.
func TestReadsOfDifferentJobsStayApart(t *testing.T) {
	m := newTestModel(t)
	run := newJobRun(t, threeReads[:2]...)
	run.turns[1].ToolCalls()[0].Arguments["id"] = 2
	run.play(m)
	text := ansi.Strip(m.tr.text(m.r))
	if !strings.Contains(text, "checking job 1") || !strings.Contains(text, "checking job 2") {
		t.Fatalf("blocks:\n%s", text)
	}
}
