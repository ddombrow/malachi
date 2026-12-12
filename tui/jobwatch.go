package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/agent"
)

// A model waiting on a background job reads its output again and again
// (jobs action=output), and each read wakes as soon as the job prints, so
// a test run is read once per package. Drawn one block per read, that is a
// screenful of near-copies; instead a run of reads of one job is one block,
// redrawn as each read comes in, which says how many there were and shows
// the newest output.

// jobWatch is a run of successful reads of one job's output.
type jobWatch struct {
	id      string // the job, as the model named it
	command string
	status  string // the job's status at the newest read, e.g. "running for 7s"
	failed  bool   // it ended with an error
	checks  int
	output  string // the newest output that was not empty
}

// jobRead reports whether a tool call reads a job's output, and which job.
func jobRead(name string, args map[string]any) (string, bool) {
	if name != "jobs" || args["action"] != "output" {
		return "", false
	}
	id, ok := args["id"]
	if !ok {
		return "", false
	}
	return fmt.Sprint(id), true // 1 and 1.0 (from a session file) alike
}

// add takes in one more read's result.
func (w *jobWatch) add(res agent.ToolResult) {
	w.checks++
	d, _ := res.Details.(map[string]any)
	if c, ok := d["command"].(string); ok {
		w.command = c
	}
	if s, ok := d["status"].(string); ok {
		w.status = s
	}
	w.failed = d["running"] == false && nonZero(d["exit_code"])
	// The text is a head line, a blank line, then what was printed since
	// the last read.
	if _, out, ok := strings.Cut(res.Text(), "\n\n"); ok {
		if out = strings.TrimSpace(out); out != "" && out != "(no new output)" {
			w.output = out
		}
	}
}

// jobWatch draws w as one block.
func (r *renderer) jobWatch(w *jobWatch) string {
	parts := []string{"checking job " + w.id}
	if w.command != "" {
		parts = append(parts, jobCommandLine(w.command))
	}
	if w.checks > 1 {
		parts = append(parts, fmt.Sprintf("%d checks", w.checks))
	}
	if w.status != "" {
		parts = append(parts, w.status)
	}
	style := r.st.toolOK
	if w.failed {
		style = r.st.toolErr
	}
	head := truncateWidth(strings.Join(parts, " · "), r.width-r.gutterWidth(iconTool)-1)
	if w.failed {
		head = style.Render(head)
	}
	if w.output != "" {
		head += "\n" + r.preview(r.st.dim, lastLines(w.output, 4))
	}
	return item(r.gutter(iconTool, style, head))
}

// jobCommandLine is a command's first line, marked when there is more.
func jobCommandLine(s string) string {
	s = strings.TrimSpace(s)
	if first, _, more := strings.Cut(s, "\n"); more {
		return first + " …"
	}
	return s
}

// quietTurn reports whether an assistant message shows nothing but, at
// most, how long the model thought: no text and no error. Such turns
// between two reads of a job are folded away with them.
func quietTurn(m *agent.AssistantMessage) bool {
	if strings.TrimSpace(m.Text()) != "" {
		return false
	}
	return !slices.Contains([]agent.StopReason{agent.StopError, agent.StopAborted, agent.StopLength}, m.StopReason)
}
