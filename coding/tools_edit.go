package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/ddombrow/malachi/agent"
)

const utf8BOM = "\uFEFF"

type edit struct {
	oldText, newText string
	replaceAll       bool
}

// NewEditTool returns the edit tool rooted at cwd.
func NewEditTool(cwd string, opts ToolOptions) *agent.Tool {
	return &agent.Tool{
		Name:         "edit",
		OutputSchema: editOutputSchema,
		Label:        "Edit",
		Description: "Edit a single file using exact text replacement. Every edits[].oldText must match " +
			"a unique, non-overlapping region of the original file. If two changes affect the " +
			"same block or nearby lines, merge them into one edit instead of emitting overlapping " +
			"edits. Do not include large unchanged regions just to connect distant changes.",
		PromptSnippet: "Make precise file edits with exact text replacement, including multiple disjoint edits in one call",
		PromptGuidelines: []string{
			"Use edit for precise changes (edits[].oldText must match exactly)",
			"When changing multiple separate locations in one file, use one edit call with multiple entries in edits[] instead of multiple edit calls",
			"Each edits[].oldText is matched against the original file, not after earlier edits are applied. Do not emit overlapping or nested edits. Merge nearby changes into one edit.",
			"Keep edits[].oldText as small as possible while still being unique in the file. Do not pad with large unchanged regions.",
			"To rename or change every occurrence of a text in a file, set edits[].replaceAll instead of using sed or a script.",
		},
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Path to the file to edit"},
				"edits": map[string]any{
					"type":        "array",
					"description": "One or more targeted replacements.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"oldText": map[string]any{"type": "string"},
							"newText": map[string]any{"type": "string"},
							"replaceAll": map[string]any{
								"type":        "boolean",
								"description": "Replace every occurrence of oldText instead of requiring it to be unique",
							},
						},
						"required":             []string{"oldText", "newText"},
						"additionalProperties": false,
					},
				},
			},
			"required":             []string{"path", "edits"},
			"additionalProperties": false,
		},
		Execute: func(_ context.Context, _ string, args map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			return executeEdit(cwd, opts, args)
		},
	}
}

// parseEdits accepts the canonical edits list, a JSON-string edits value,
// and legacy top-level oldText/newText.
func parseEdits(args map[string]any) ([]edit, error) {
	value := args["edits"]
	if s, ok := value.(string); ok {
		var parsed []any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			value = parsed
		}
	}
	list, _ := value.([]any)
	if o, ok := args["oldText"].(string); ok {
		if n, ok := args["newText"].(string); ok {
			list = append(list, map[string]any{"oldText": o, "newText": n})
		}
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("Edit tool input is invalid. edits must contain at least one replacement.")
	}
	edits := make([]edit, 0, len(list))
	for i, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("edits[%d] must be an object", i)
		}
		rawOld, hasOld := obj["oldText"]
		rawNew, hasNew := obj["newText"]
		o, ok1 := rawOld.(string)
		n, ok2 := rawNew.(string)
		if !ok1 || !ok2 {
			switch {
			case !hasOld && hasNew:
				msg := fmt.Sprintf("edits[%d] is missing required oldText", i)
				if i+1 < len(list) {
					if next, ok := list[i+1].(map[string]any); ok {
						_, nextHasOld := next["oldText"]
						_, nextHasNew := next["newText"]
						if nextHasOld && !nextHasNew {
							msg += " (did you split one edit across two array entries?)"
						}
					}
				}
				return nil, errors.New(msg)
			case hasOld && !hasNew:
				msg := fmt.Sprintf("edits[%d] is missing required newText", i)
				if i+1 < len(list) {
					if next, ok := list[i+1].(map[string]any); ok {
						_, nextHasOld := next["oldText"]
						_, nextHasNew := next["newText"]
						if !nextHasOld && nextHasNew {
							msg += " (did you split one edit across two array entries?)"
						}
					}
				}
				return nil, errors.New(msg)
			default:
				return nil, fmt.Errorf("edits[%d].oldText and edits[%d].newText must be strings", i, i)
			}
		}
		all, _ := obj["replaceAll"].(bool)
		edits = append(edits, edit{o, n, all})
	}
	return edits, nil
}

func normalizeLF(s string) string {
	if strings.IndexByte(s, '\r') < 0 {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func detectLineEnding(s string) string {
	if strings.IndexByte(s, '\r') < 0 {
		return "\n"
	}
	crlf, lf := strings.Index(s, "\r\n"), strings.Index(s, "\n")
	if lf == -1 || crlf == -1 || crlf > lf {
		return "\n"
	}
	return "\r\n"
}

// ApplyEdits applies exact, unique, non-overlapping replacements to
// LF-normalized content. All edits are validated before any is applied.
//
// An oldText that is not found exactly is retried ignoring whitespace and
// typography differences (see looseIndex), then uniform indentation shifts
// (see indentIndex, shifting newText to match), and finally a missing trailing
// newline at EOF; each fallback is used only when unique, and notes says which
// edits matched that way so the model knows its copy of the file was off.
//
// Edits that would leave the file as it is are skipped, with a note, rather
// than failing the call: a repeat of an earlier edit in the same call, an
// edit whose oldText equals its newText, and one already applied (its
// oldText is gone and its newText is in the file, see alreadyApplied). A
// model resending an edit it is unsure landed wants the file in that state,
// and it is. applied counts the edits that changed something.
const maxEditErrors = 5

func allOffsets(content, sub string) []int {
	var out []int
	for at := 0; ; {
		k := strings.Index(content[at:], sub)
		if k < 0 {
			return out
		}
		out = append(out, at+k)
		at += k + len(sub)
	}
}

func ApplyEdits(content string, edits []edit, path string) (out string, applied int, notes []string, err error) {
	type span struct {
		start, end int
		newText    string
		edit       int
	}
	multi := len(edits) > 1
	name := func(i int) string {
		if multi {
			return fmt.Sprintf("edits[%d]", i)
		}
		return "the text"
	}
	spans := make([]span, 0, len(edits))
	seen := make(map[edit]int, len(edits))
	var errs []string
	for i, e := range edits {
		old := normalizeLF(e.oldText)
		newText := normalizeLF(e.newText)
		if old == "" {
			if multi {
				errs = append(errs, fmt.Sprintf("edits[%d].oldText must not be empty in %s.", i, path))
			} else {
				errs = append(errs, fmt.Sprintf("oldText must not be empty in %s.", path))
			}
			continue
		}
		key := edit{old, newText, e.replaceAll}
		if j, ok := seen[key]; ok {
			notes = append(notes, fmt.Sprintf("edits[%d] repeats edits[%d] and was applied once", i, j))
			continue
		}
		seen[key] = i
		first := strings.Index(content, old)
		if old == newText {
			if first >= 0 {
				notes = append(notes, fmt.Sprintf("%s has the same oldText and newText, so it changed nothing", name(i)))
				continue
			}
			if _, _, count, _ := looseIndex(content, old); count > 0 {
				notes = append(notes, fmt.Sprintf("%s has the same oldText and newText, so it changed nothing", name(i)))
				continue
			}
			if _, _, count, _, _, _ := indentIndex(content, old); count > 0 {
				notes = append(notes, fmt.Sprintf("%s has the same oldText and newText, so it changed nothing", name(i)))
				continue
			}
			if strings.HasSuffix(old, "\n") && !strings.HasSuffix(content, "\n") {
				if trimmed := strings.TrimSuffix(old, "\n"); trimmed != "" && strings.HasSuffix(content, trimmed) {
					notes = append(notes, fmt.Sprintf("%s has the same oldText and newText, so it changed nothing", name(i)))
					continue
				}
			}
		}
		if first >= 0 {
			if e.replaceAll {
				applied++
				for _, off := range allOffsets(content, old) {
					spans = append(spans, span{off, off + len(old), newText, i})
				}
				continue
			}
			if strings.Index(content[first+len(old):], old) < 0 {
				applied++
				spans = append(spans, span{first, first + len(old), newText, i})
				continue
			}
			offsets := allOffsets(content, old)
			lineList, snippets := formatMatches(content, offsets)
			errs = append(errs, fmt.Sprintf("Found %d occurrences of %s in %s (%s). Each oldText must be unique: add surrounding context, or set replaceAll to change every occurrence.\n%s", len(offsets), name(i), path, lineList, snippets))
			continue
		}
		if start, end, count, offsets := looseIndex(content, old); count == 1 {
			applied++
			spans = append(spans, span{start, end, newText, i})
			notes = append(notes, fmt.Sprintf("%s matched only after ignoring whitespace differences", name(i)))
			continue
		} else if count > 1 {
			lineList, snippets := formatMatches(content, offsets)
			errs = append(errs, fmt.Sprintf("Could not find %s exactly in %s, and ignoring whitespace it matches %d places (%s). Copy oldText exactly from the file.\n%s", name(i), path, count, lineList, snippets))
			continue
		}
		if !e.replaceAll {
			if start, end, count, add, pad, offsets := indentIndex(content, old); count == 1 {
				if shifted, ok := shiftIndent(newText, add, pad); ok {
					applied++
					spans = append(spans, span{start, end, shifted, i})
					notes = append(notes, fmt.Sprintf("%s matched after adjusting indentation (%s)", name(i), describeIndentShift(add, pad)))
					continue
				}
			} else if count > 1 {
				lineList, snippets := formatMatches(content, offsets)
				errs = append(errs, fmt.Sprintf("Could not find %s exactly in %s, and after adjusting indentation it matches %d places (%s). Copy oldText exactly from the file.\n%s", name(i), path, count, lineList, snippets))
				continue
			}
		}
		if strings.HasSuffix(old, "\n") && !strings.HasSuffix(content, "\n") {
			trimmed := strings.TrimSuffix(old, "\n")
			if trimmed != "" && strings.HasSuffix(content, trimmed) && strings.Count(content, trimmed) == 1 {
				applied++
				rep := strings.TrimSuffix(newText, "\n")
				spans = append(spans, span{len(content) - len(trimmed), len(content), rep, i})
				notes = append(notes, fmt.Sprintf("%s matched at end of file without a trailing newline", name(i)))
				continue
			}
		}
		at, sure := alreadyApplied(content, newText)
		if sure {
			notes = append(notes, fmt.Sprintf("%s was already applied (its newText is at line %d and its oldText is not in the file)", name(i), lineOf(content, at)))
			continue
		}
		msg := fmt.Sprintf("Could not find %s in %s. The oldText must match exactly including all whitespace and newlines.", name(i), path)
		if !multi {
			msg = fmt.Sprintf("Could not find the exact text in %s. The old text must match exactly including all whitespace and newlines.", path)
		}
		if at >= 0 {
			msg += fmt.Sprintf("\nIts newText is already in the file at line %d, so it may have been applied already. Read the file to check.", lineOf(content, at))
		} else if note, near := nearestText(content, old); near != "" {
			if note != "" {
				msg += "\nThe closest text in the file (" + note + "):\n" + near + "\nCopy the exact lines above to retry, or read the file if you need more context."
			} else {
				msg += "\nThe closest text in the file is:\n" + near + "\nCopy the exact lines above to retry, or read the file if you need more context."
			}
		}
		errs = append(errs, msg)
	}
	if len(errs) > 0 {
		if len(errs) > maxEditErrors {
			extra := len(errs) - maxEditErrors
			errs = append(errs[:maxEditErrors], fmt.Sprintf("... and %d more error(s).", extra))
		}
		return "", 0, nil, errors.New(strings.Join(errs, "\n\n"))
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	for i := 1; i < len(spans); i++ {
		if a, b := spans[i-1], spans[i]; b.start < a.end {
			return "", 0, nil, fmt.Errorf("%s and %s overlap at line %d of %s. Edits must not overlap: merge them into one edit.", name(a.edit), name(b.edit), lineOf(content, b.start), path)
		}
	}
	var b strings.Builder
	b.Grow(len(content))
	prev := 0
	for _, s := range spans {
		b.WriteString(content[prev:s.start])
		b.WriteString(s.newText)
		prev = s.end
	}
	b.WriteString(content[prev:])
	out = b.String()
	if out == content && applied > 0 {
		if multi {
			return "", 0, nil, fmt.Errorf("No changes made to %s. The replacements produced identical content.", path)
		}
		return "", 0, nil, fmt.Errorf("No changes made to %s. The replacement produced identical content. This might indicate an issue with special characters or the text not existing as expected.", path)
	}
	return out, applied, notes, nil
}

// minAppliedText is how much non-blank text a newText must have before its
// presence is taken as proof that an edit was applied. A short one ("}",
// "return nil") turns up by chance, and skipping a real failure on that
// coincidence would tell the model a change landed that did not.
const minAppliedText = 20

// alreadyApplied reports where newText occurs in content (-1 if nowhere), and
// whether that is enough to treat an edit whose oldText is missing as
// already applied: newText occurs exactly once and is long enough not to
// occur by chance.
func alreadyApplied(content, newText string) (at int, sure bool) {
	if strings.TrimSpace(newText) == "" {
		return -1, false
	}
	at = strings.Index(content, newText)
	if at < 0 {
		return -1, false
	}
	sure = len(strings.TrimSpace(newText)) >= minAppliedText && strings.Count(content, newText) == 1
	return at, sure
}

// lineOf is the 1-based line of byte offset at in content.
func lineOf(content string, at int) int {
	return strings.Count(content[:at], "\n") + 1
}

func executeEdit(cwd string, opts ToolOptions, args map[string]any) (agent.ToolResult, error) {
	_, path, err := pathArg(args, cwd)
	if err != nil {
		return agent.ToolResult{}, err
	}
	if err := opts.policy().CheckWrite(path); err != nil {
		return agent.ToolResult{}, err
	}
	edits, err := parseEdits(args)
	if err != nil {
		return agent.ToolResult{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return agent.ToolResult{}, fmt.Errorf("Could not edit file: %s. File not found.%s", path, notFoundHint(cwd, path, opts.policy()))
	}
	if info.IsDir() {
		return agent.ToolResult{}, fmt.Errorf("Could not edit file: %s. Path is a directory.", path)
	}

	defer lockFile(path)()
	// Read and write through one descriptor that OpenWrite has checked, so
	// nothing can swap the file in between.
	f, err := opts.policy().OpenWrite(path, os.O_RDWR, 0)
	if err != nil {
		return agent.ToolResult{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return agent.ToolResult{}, err
	}
	content := string(raw)
	bom := ""
	if strings.HasPrefix(content, utf8BOM) {
		bom, content = utf8BOM, content[len(utf8BOM):]
	}
	ending := detectLineEnding(content)
	base := normalizeLF(content)
	updated, applied, notes, err := ApplyEdits(base, edits, path)
	if err != nil {
		return agent.ToolResult{}, err
	}
	if applied == 0 {
		r := agent.TextResult(fmt.Sprintf("No changes needed in %s: %s.", path, strings.Join(notes, "; ")))
		r.Details = map[string]any{"path": path, "edits": 0, "patch": "", "first_changed_line": 0}
		return r, nil
	}
	final := updated
	if ending == "\r\n" {
		final = strings.ReplaceAll(updated, "\n", "\r\n")
	}
	if err := f.Truncate(0); err != nil {
		return agent.ToolResult{}, err
	}
	if _, err := f.WriteAt([]byte(bom+final), 0); err != nil {
		return agent.ToolResult{}, err
	}
	if err := f.Close(); err != nil {
		return agent.ToolResult{}, err
	}
	patch, first := UnifiedDiff(path, base, updated)
	text := fmt.Sprintf("Successfully replaced %d block(s) in %s.", applied, path)
	if len(notes) > 0 {
		text += " Note: " + strings.Join(notes, "; ") + "."
	}
	r := agent.TextResult(text)
	r.Details = map[string]any{"path": path, "edits": applied, "patch": patch, "first_changed_line": first}
	return r, nil
}
