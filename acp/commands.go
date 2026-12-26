package acp

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ddombrow/malachi/coding"
)

// commands are the slash commands malachi handles itself, never sending
// them to the model. They show the sandbox, or are the user widening it
// for one session, as the same commands do in the TUI: the model cannot type into
// the editor's prompt box, so nothing it does reaches them.
var commands = []command{
	{Name: "sandbox", Description: "Show what malachi's sandbox lets commands and file tools touch in this session"},
	{Name: "allow-read", Description: "Allow reading a directory in your home for this session", Input: &commandInput{Hint: "directory"}},
	{Name: "allow-write", Description: "Allow writes to a directory for this session", Input: &commandInput{Hint: "directory"}},
	{Name: "scriptmodel", Description: "Show or set the model that scripts' llm and agent calls use, for this session", Input: &commandInput{Hint: "a model, part of its name, or session for the session's own"}},
	{Name: "decisionmodel", Description: "Show or set the decision model that scripts' decide calls ask, for this session", Input: &commandInput{Hint: "a decision model, part of its name, or off for none"}},
	{Name: "codemode", Description: "Show or set the code mode: off, on, explore (read, grep and glob only through scripts), or strict (only the script tool is offered)", Input: &commandInput{Hint: "off, on, explore or strict"}},
	{Name: "plan", Description: "Show, or set, plan mode: a read-only workspace, and no write or edit tools", Input: &commandInput{Hint: "on or off"}},
	{Name: "goal", Description: "Set and run an autonomous goal, or manage it: pause, resume, clear", Input: &commandInput{Hint: "objective, or pause | resume | clear"}},
	{Name: "changes", Description: "VM mode: show the changes from the VM held for you, with their diffs (optionally for paths)", Input: &commandInput{Hint: "paths, or all"}},
	{Name: "apply", Description: "VM mode: bring held changes from the VM into the project", Input: &commandInput{Hint: "paths, or all"}},
	{Name: "discard", Description: "VM mode: put the project's version of held changes back in the VM", Input: &commandInput{Hint: "paths, or all"}},
	{Name: "review", Description: "VM mode: show, or set, whether every change from the VM waits for /apply", Input: &commandInput{Hint: "on or off"}},
	{Name: "autocompact", Description: "Show or set, for this session, the room automatic compaction keeps for the reply", Input: &commandInput{Hint: "tokens or default"}},
}

// advertise tells the client which commands the session has: malachi's
// own, and a skill:<name> for each skill. Those go to the model as
// prompts, which the session expands into the skill's instructions.
func (as *acpSession) advertise() {
	all := append([]command(nil), commands...)
	for _, sk := range as.s.Skills().Skills {
		all = append(all, command{Name: "skill:" + sk.Name, Description: sk.Description, Input: &commandInput{Hint: "what to do with it"}})
	}
	as.update(availableCommandsUpdate{SessionUpdate: "available_commands_update", AvailableCommands: all})
}

// slashCommand reports whether a prompt is one of commands: its first block
// is text naming one after a slash. Anything else, including a prompt that
// starts with an absolute path, goes to the model.
func slashCommand(prompt []contentBlock) (name, arg string, ok bool) {
	if len(prompt) == 0 || prompt[0].Type != "text" {
		return "", "", false
	}
	rest, found := strings.CutPrefix(strings.TrimSpace(prompt[0].Text), "/")
	if !found {
		return "", "", false
	}
	name, arg, _ = strings.Cut(rest, " ")
	for _, c := range commands {
		if c.Name == name {
			return name, strings.TrimSpace(arg), true
		}
	}
	return "", "", false
}

// command runs a slash command and reports its outcome as the turn's reply.
func (as *acpSession) command(name, arg string) {
	var msg string
	switch name {
	case "sandbox":
		// The TUI's own description, fenced so its indentation survives
		// the client's markdown.
		msg = "```text\n" + strings.TrimRight(as.s.Sandbox().Describe(), "\n") + "\n```"
	case "allow-read":
		root, err := as.s.AddReadableRoot(arg)
		if err != nil {
			msg = "Not added: " + err.Error()
			if arg == "" {
				msg = "Usage: /allow-read <directory>"
			}
			break
		}
		msg = fmt.Sprintf("Added readable root %s for this session. Whatever model-run tools read there is sent to your model provider.", root)
	case "allow-write":
		root, err := as.s.AddWritableRoot(arg)
		if err != nil {
			msg = "Not added: " + err.Error()
			if arg == "" {
				msg = "Usage: /allow-write <directory>"
			}
			break
		}
		msg = fmt.Sprintf("Added writable root %s for this session. Model-run tools can modify or delete its contents.", root)
	case "scriptmodel":
		if arg == "" {
			msg = "Now " + as.s.DescribeScriptModel() + ". Set it with /scriptmodel <model>, or /scriptmodel session for the session's own."
			break
		}
		if strings.EqualFold(arg, "session") {
			arg = ""
		}
		if err := as.s.SetScriptModel(arg); err != nil {
			msg = "Not changed: " + err.Error()
			break
		}
		msg = "From the next call, " + as.s.DescribeScriptModel() + "."
	case "decisionmodel":
		if arg == "" {
			msg = "Now " + as.s.DescribeDecisionModel() + ". Set one with /decisionmodel <model>, or /decisionmodel off for none."
			break
		}
		if strings.EqualFold(arg, "off") {
			arg = ""
		}
		if err := as.s.SetDecisionModel(arg); err != nil {
			msg = "Not changed: " + err.Error()
			break
		}
		msg = "From the next call, " + as.s.DescribeDecisionModel() + "."
		if arg == "" {
			msg = "For this session, " + as.s.DescribeDecisionModel() + "."
		}
	case "codemode":
		if arg == "" {
			msg = "Code mode is " + as.s.CodeMode().Mode + ". Set it with /codemode off, /codemode on, /codemode explore or /codemode strict, or with the Code mode option."
			break
		}
		if err := as.s.SetCodeMode(strings.ToLower(arg)); err != nil {
			msg = "Not changed: " + err.Error()
			break
		}
		msg = "Code mode is now " + as.s.CodeMode().Mode + ", from the next prompt."
	case "plan":
		switch strings.ToLower(arg) {
		case "":
			msg = "Plan mode is " + planModeWord(as.s.PlanMode()) + ". Set it with /plan on or /plan off, or with the Plan mode option."
		case "on", "off":
			on := strings.EqualFold(arg, "on")
			if err := as.s.SetPlanMode(on); err != nil {
				msg = "Not changed: " + err.Error()
				break
			}
			msg = "Plan mode is now " + planModeWord(on) + ", from the next prompt."
		default:
			msg = "Usage: /plan [on|off]"
		}
	case "changes":
		switch st, ok := as.s.Workspace(); {
		case !ok:
			msg = "No clone of the project: that is VM mode (-sandbox vm)."
		case len(st.Held) == 0 && st.Commits == nil:
			msg = "No changes from the VM are held."
		default:
			var paths []string
			if arg != "" && arg != "all" {
				paths = coding.SplitPaths(arg)
			}
			msg = heldChangesText(st, paths, as.s.HeldDiff)
		}
	case "apply", "discard":
		var paths []string
		if arg != "" && arg != "all" {
			paths = coding.SplitPaths(arg)
		}
		resolve, verb := as.s.ApplyChanges, "Applied"
		if name == "discard" {
			resolve, verb = as.s.DiscardChanges, "Discarded"
		}
		done, err := resolve(paths)
		switch {
		case err != nil:
			msg = "Not done: " + err.Error()
		case len(done) == 0:
			msg = "No changes from the VM are held."
		default:
			msg = verb + ": " + strings.Join(done, ", ")
		}
	case "review":
		switch strings.ToLower(arg) {
		case "":
			if st, ok := as.s.Workspace(); !ok {
				msg = "No clone of the project: that is VM mode (-sandbox vm)."
			} else {
				msg = "Review is " + planModeWord(st.Review) + ". Set it with /review on or /review off."
			}
		case "on", "off":
			if err := as.s.SetReview(strings.EqualFold(arg, "on")); err != nil {
				msg = "Not changed: " + err.Error()
				break
			}
			msg = "Review is now " + strings.ToLower(arg) + " for this session."
		default:
			msg = "Usage: /review [on|off]"
		}
	case "autocompact":
		switch strings.ToLower(arg) {
		case "":
		case "default":
			as.s.ResetAutoCompactReserve()
		default:
			n, err := strconv.Atoi(arg)
			if err != nil || n < 0 {
				msg = "Usage: /autocompact [tokens|default]"
				break
			}
			if err := as.s.SetAutoCompactReserve(n); err != nil {
				msg = "Not changed: " + err.Error()
				break
			}
		}
		if msg == "" {
			msg = coding.AutoCompactionLine(as.s) + " (this session; /autocompact default restores the setting)"
		}
	}
	as.s.Flush() // the change's config_option_update comes first
	as.update(chunkUpdate{SessionUpdate: "agent_message_chunk", Content: textBlock(msg)})
}

// planModeWord names plan mode's state for a reply.
func planModeWord(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// heldChangesText is /changes for the editor: what is held (when showing
// it all), each held change's diff, and the held commits' log.
func heldChangesText(st coding.WorkspaceState, paths []string, diff func([]string) (coding.HeldDiff, error)) string {
	d, err := diff(paths)
	if err != nil {
		return "Not shown: " + err.Error()
	}
	var parts []string
	if paths == nil {
		parts = append(parts, fenced("text", coding.WorkspaceSyncedEvent{Held: st.Held, HeldCommits: st.Commits}.Notice()))
	}
	if d.Patch != "" {
		parts = append(parts, fenced("diff", d.Patch))
	}
	if len(d.Unreadable) > 0 {
		parts = append(parts, "Cannot be shown:\n\n- "+strings.Join(d.Unreadable, "\n- "))
	}
	if d.Truncated {
		parts = append(parts, "More changes are held than are shown: name paths to see them.")
	}
	if d.Commits != "" {
		parts = append(parts, "Held commits:\n\n"+fenced("text", d.Commits))
	}
	return strings.Join(parts, "\n\n")
}

// fenced puts text in a code block whose fence is longer than any run of
// backticks in it, so a held file cannot end the block and write markdown
// of its own.
func fenced(lang, text string) string {
	fence, run := "```", 0
	for _, c := range text {
		if c != '`' {
			run = 0
			continue
		}
		if run++; run >= len(fence) {
			fence = strings.Repeat("`", run+1)
		}
	}
	return fence + lang + "\n" + strings.TrimSuffix(text, "\n") + "\n" + fence
}
