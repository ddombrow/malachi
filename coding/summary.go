package coding

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// SummarizeToolCall renders a one-line, human-readable form of a tool call
// for frontends, e.g. "read main.go:10-50" or "$ go test ./...".
func SummarizeToolCall(name string, args map[string]any) string {
	str := func(k string) string { s, _ := args[k].(string); return s }
	num := func(k string) (int, bool) {
		f, ok := args[k].(float64)
		return int(f), ok
	}
	switch name {
	case "read":
		s := "read " + str("path")
		off, hasOff := num("offset")
		lim, hasLim := num("limit")
		switch {
		case hasOff && hasLim:
			s += fmt.Sprintf(":%d-%d", off, off+lim-1)
		case hasOff:
			s += fmt.Sprintf(":%d-", off)
		case hasLim:
			s += fmt.Sprintf(":1-%d", lim)
		}
		return s
	case "grep":
		s := "grep " + str("pattern")
		if g := str("glob"); g != "" {
			s += " [" + g + "]"
		}
		if p := strings.TrimSpace(str("path")); p != "" {
			s += " in " + p
		}
		return s
	case "glob":
		s := "glob " + str("pattern")
		if p := strings.TrimSpace(str("path")); p != "" {
			s += " in " + p
		}
		return s
	case "bash":
		cmd := strings.TrimSpace(str("command"))
		if i := strings.IndexByte(cmd, '\n'); i >= 0 {
			cmd = cmd[:i] + " …"
		}
		if args["background"] == true {
			return "$ " + cmd + " (background job)"
		}
		return "$ " + cmd
	case llmToolName, agentToolName:
		what := str("label")
		if strings.TrimSpace(what) == "" {
			what = str("prompt")
		}
		return clipLine(strings.Join(append([]string{name}, strings.Fields(what)...), " "), 100)
	case decideToolName:
		what := str("label")
		if strings.TrimSpace(what) == "" {
			// The questions' names say more than the state's first words.
			qs, _ := args["questions"].(map[string]any)
			what = strings.Join(slices.Sorted(maps.Keys(qs)), ", ")
		}
		return clipLine(strings.Join(append([]string{name}, strings.Fields(what)...), " "), 100)
	case questionToolName:
		list, _ := args["questions"].([]any)
		if len(list) == 0 {
			return "ask"
		}
		first, _ := list[0].(map[string]any)
		text, _ := first["question"].(string)
		s := strings.Join(append([]string{"ask"}, strings.Fields(text)...), " ")
		if n := len(list) - 1; n > 0 {
			s += fmt.Sprintf(" (+%d more)", n)
		}
		return s
	case "git":
		s := "git " + str("action")
		for _, k := range []string{"commit", "base", "head", "rev", "path"} {
			if v := strings.TrimSpace(str(k)); v != "" {
				s += " " + v
			}
		}
		start, hasStart := args["start"].(float64)
		end, hasEnd := args["end"].(float64)
		switch {
		case hasStart && hasEnd:
			s += fmt.Sprintf(":%d-%d", int(start), int(end))
		case hasStart:
			s += fmt.Sprintf(":%d-", int(start))
		case hasEnd:
			s += fmt.Sprintf(":1-%d", int(end))
		}
		return s
	case "jobs":
		s := "jobs " + str("action")
		if id, ok := args["id"]; ok {
			s += fmt.Sprintf(" %v", id)
		}
		return s
	case "edit":
		n := 0
		if list, ok := args["edits"].([]any); ok {
			n = len(list)
		}
		if _, ok := args["oldText"]; ok {
			n++
		}
		return fmt.Sprintf("edit %s (%d change%s)", str("path"), n, map[bool]string{true: "", false: "s"}[n == 1])
	case "fetch":
		return "fetch " + str("url")
	case "script":
		return "script " + scriptHead(str("code"))
	case "write":
		lines := strings.Count(str("content"), "\n")
		if c := str("content"); c != "" && !strings.HasSuffix(c, "\n") {
			lines++
		}
		return fmt.Sprintf("write %s (%d lines)", str("path"), lines)
	}
	var parts []string
	for k, v := range args {
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return name + " " + strings.Join(parts, " ")
}

// scriptHead is a script's first line of code, past blank lines and
// comments, with a mark when more follows.
func scriptHead(code string) string {
	lines := strings.Split(strings.TrimSpace(code), "\n")
	for i, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "//") {
			continue
		}
		if i < len(lines)-1 {
			l += " …"
		}
		return l
	}
	return "(empty)"
}
