package tui

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
)

// styles holds every color decision so light/dark switching is one place.
type styles struct {
	user, dim, thinking, toolOK, toolErr, toolRun, errorText, status, accent, jump lipgloss.Style
}

func newStyles(isDark bool) styles {
	ld := lipgloss.LightDark(isDark)
	return styles{
		user:      lipgloss.NewStyle().Bold(true).Foreground(ld(lipgloss.Color("25"), lipgloss.Color("117"))),
		dim:       lipgloss.NewStyle().Foreground(ld(lipgloss.Color("245"), lipgloss.Color("243"))),
		thinking:  lipgloss.NewStyle().Italic(true).Foreground(ld(lipgloss.Color("246"), lipgloss.Color("242"))),
		toolOK:    lipgloss.NewStyle().Foreground(ld(lipgloss.Color("28"), lipgloss.Color("114"))),
		toolErr:   lipgloss.NewStyle().Foreground(ld(lipgloss.Color("160"), lipgloss.Color("203"))),
		toolRun:   lipgloss.NewStyle().Foreground(ld(lipgloss.Color("130"), lipgloss.Color("221"))),
		errorText: lipgloss.NewStyle().Foreground(ld(lipgloss.Color("160"), lipgloss.Color("203"))),
		// The status bar is untinted: it sits on the last row, and terminals
		// leave the pixels a window has beyond a whole number of rows below
		// that row in the default background, so a tinted bar shows a strip
		// of plain background under it. The rule below the input separates it.
		status: lipgloss.NewStyle().
			Foreground(ld(lipgloss.Color("243"), lipgloss.Color("246"))),
		accent: lipgloss.NewStyle().Foreground(ld(lipgloss.Color("97"), lipgloss.Color("141"))),
		jump: lipgloss.NewStyle().Bold(true).
			Foreground(ld(lipgloss.Color("97"), lipgloss.Color("141"))).
			Padding(0, 1),
	}
}

// renderer turns transcript items into styled text.
type renderer struct {
	st      styles
	md      mdStyles
	ds      diffStyles
	stream  mdStream          // the reply being streamed, rendered so far
	codes   map[string]string // code blocks drawn, for their copy labels: codeKey → source
	cellBuf []cell            // scratch buffer reused across markdown inline blocks
	// replies are the finished replies drawn, for copying one by clicking
	// its icon, keyed by their first row.
	replies map[string][]drawnReply
	width   int
	isDark  bool
	icons   map[string]string
	iconW   map[string]int
	cwd     string // for shortening paths in tool summaries
	// Cached chrome rules for the current terminal width.
	ruleWidth int
	topRule   string
	lowRule   string
}

func newRenderer(width int, isDark bool, icons, cwd string) *renderer {
	return &renderer{
		st:      newStyles(isDark),
		md:      newMDStyles(isDark),
		ds:      newDiffStyles(isDark),
		codes:   map[string]string{},
		replies: map[string][]drawnReply{},
		width:   width,
		isDark:  isDark,
		icons:   iconSet(icons),
		iconW:   iconWidths(icons),
		cwd:     cwd,
	}
}

// Every transcript item starts on a new line; the transcript adds the blank
// line between items.
func item(s string) string { return "\n" + s }

// summary is coding.SummarizeToolCall with paths shown relative to the
// working directory (or ~) to keep tool lines short.
func (r *renderer) summary(name string, args map[string]any) string {
	s := coding.SummarizeToolCall(name, args)
	if r.cwd != "" {
		s = strings.ReplaceAll(s, r.cwd+string(filepath.Separator), "")
	}
	if home := homeDir(); home != "" {
		s = strings.ReplaceAll(s, home+string(filepath.Separator), "~"+string(filepath.Separator))
	}
	return s
}

func (r *renderer) userMessage(text string) string {
	// Copied text can use CRLF or legacy CR line endings. Normalize them before
	// wrapping so each pasted line stays a separate transcript line.
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	// Tabs have terminal-dependent display widths. Expand them here so pasted
	// code keeps its indentation consistently in the transcript. The original
	// message sent to the agent is unchanged.
	text = expandTabs(text, 4)
	lines := wordWrap(strings.TrimRight(text, "\n"), r.width-r.gutterWidth(iconUser)-1)
	for i, l := range lines {
		lines[i] = r.st.user.Render(l)
	}
	return item(r.gutter(iconUser, r.st.user, strings.Join(lines, "\n")))
}

// expandTabs replaces tabs with spaces at fixed-width tab stops, counting
// display cells rather than bytes.
func expandTabs(text string, tabWidth int) string {
	if tabWidth < 1 || strings.IndexByte(text, '\t') < 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text) + 16)
	column := 0
	for i := 0; i < len(text); {
		c := text[i]
		if c < 0x80 {
			switch c {
			case '\n':
				b.WriteByte('\n')
				column = 0
				i++
			case '\t':
				spaces := tabWidth - column%tabWidth
				writeSpaces(&b, spaces)
				column += spaces
				i++
			default:
				// Scan a run of printable ASCII bytes at once.
				start := i
				for i < len(text) && text[i] >= 0x20 && text[i] < 0x7f {
					i++
				}
				if i > start {
					b.WriteString(text[start:i])
					column += i - start
				} else {
					b.WriteByte(c)
					i++
				}
			}
			continue
		}
		g, rest, gw, _ := uniseg.FirstGraphemeClusterInString(text[i:], -1)
		b.WriteString(g)
		column += gw
		i = len(text) - len(rest)
	}
	return b.String()
}

// hasThinking reports whether the model reasoned before answering, even
// when the reasoning came back redacted or empty.
func hasThinking(m *agent.AssistantMessage) bool {
	for _, c := range m.Content {
		if _, ok := c.(*agent.ThinkingContent); ok {
			return true
		}
	}
	return false
}

// thoughtMarker is what reasoning leaves in the transcript: how long it
// took and how many tokens it spent, not the reasoning itself. A message
// loaded from a saved session has no timing (d is 0).
func (r *renderer) thoughtMarker(d time.Duration, u agent.Usage) string {
	text := "thought"
	if d > 0 {
		text += " for " + thoughtDuration(d)
	}
	if u.Reasoning != nil && *u.Reasoning > 0 {
		text += " · " + tokens(*u.Reasoning) + " tokens"
	}
	return r.gutter(iconThinking, r.st.thinking, r.st.thinking.Render(text))
}

func thoughtDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return "<1s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// assistantMessage renders a completed assistant message (without its tool
// calls, which are printed as they execute).
// thought is how long the model reasoned, or 0 when that is not known.
func (r *renderer) assistantMessage(m *agent.AssistantMessage, thought time.Duration) string {
	var parts []string
	if hasThinking(m) {
		parts = append(parts, item(r.thoughtMarker(thought, m.Usage)))
	}
	if text := m.Text(); strings.TrimSpace(text) != "" {
		body := r.gutter(iconReply, lipgloss.NewStyle(), r.markdown(text))
		r.rememberReply(body, text)
		parts = append(parts, item(body))
	}
	switch m.StopReason {
	case agent.StopError:
		parts = append(parts, item(r.gutter(iconError, r.st.errorText, r.st.errorText.Render(m.ErrorMessage))))
	case agent.StopAborted:
		parts = append(parts, item(r.gutter(iconCancelled, r.st.dim, r.st.dim.Render("cancelled"))))
	case agent.StopLength:
		parts = append(parts, item(r.st.dim.Render("(response hit the output token limit)")))
	}
	return strings.Join(parts, "")
}

// toolResult renders a finished tool call: an icon and summary line plus a
// short, tool-specific preview of the output. Failure shows as a red
// summary with a reason, since emoji icons cannot be recolored.
func (r *renderer) toolResult(name string, args map[string]any, res agent.ToolResult, isError bool) string {
	summary := r.summary(name, args)
	if isError {
		body := r.st.toolErr.Render(summary)
		if d, ok := scriptDetails(res.Details); ok && name == "script" && len(d.Calls) > 0 {
			body += "\n" + r.st.dim.Render(scriptTally(d))
		}
		body += "\n" + r.preview(r.st.errorText, firstLines(res.Text(), 4))
		return item(r.gutter(iconError, r.st.toolErr, body))
	}
	details, _ := res.Details.(map[string]any)
	kind, iconStyle, head := toolIcon(name), r.st.toolOK, summary
	switch {
	case details["cancelled"] == true:
		kind, iconStyle, head = iconCancelled, r.st.toolErr, r.st.toolErr.Render(summary)+r.st.dim.Render(" · cancelled")
	case details["timed_out"] == true:
		kind, iconStyle, head = iconTimeout, r.st.toolErr, r.st.toolErr.Render(summary)+r.st.dim.Render(" · timed out")
	case name == "bash" && nonZero(details["exit_code"]):
		iconStyle = r.st.toolErr
		head = r.st.toolErr.Render(summary) + r.st.toolErr.Render(fmt.Sprintf(" ✗ exit %v", details["exit_code"]))
	}

	var body string
	switch name {
	case "edit":
		if patch, _ := details["patch"].(string); patch != "" {
			body = r.diffPreview(patch, r.width-r.gutterWidth(kind)-1, 30)
		}
	case "read", "write":
	case "script":
		// What the script made of its calls is the answer; the calls
		// themselves are a tally, with /last for the rest.
		var parts []string
		if d, ok := scriptDetails(res.Details); ok && len(d.Calls) > 0 {
			parts = append(parts, r.st.dim.Render(scriptTally(d)))
		}
		if out := strings.TrimSpace(res.Text()); out != "" && out != "(no output)" {
			parts = append(parts, r.preview(r.st.dim, firstLines(out, 6)))
		}
		body = strings.Join(parts, "\n")
	case "grep", "glob":
		// Search results are the answer, so show more of them than the
		// generic preview, which is tuned for incidental output.
		if out := strings.TrimSpace(res.Text()); out != "" {
			body = r.preview(r.st.dim, firstLines(out, 8))
		}
	case "bash":
		if out := strings.TrimSpace(res.Text()); out != "" && out != "(no output)" {
			body = r.preview(r.st.dim, lastLines(out, 6))
		}
	default:
		if out := strings.TrimSpace(res.Text()); out != "" {
			body = r.preview(r.st.dim, firstLines(out, 4))
		}
	}
	if body != "" {
		head += "\n" + body
	}
	return item(r.gutter(kind, iconStyle, head))
}

// diffPreview draws patch within width, stopping after maxRows rows with a
// pointer to /last for the rest.
func (r *renderer) diffPreview(patch string, width, maxRows int) string {
	s, more := r.diffView(patch, diffOpts{width: width, maxRows: maxRows})
	if more > 0 {
		s += "\n" + r.st.dim.Render(fmt.Sprintf("… %d more diff lines (/last to see all)", more))
	}
	return s
}

// preview styles tool output lines for display under a tool's summary
// (the gutter supplies the indentation).
func (r *renderer) preview(style lipgloss.Style, text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = style.Render(truncateWidth(l, r.width-4))
	}
	return strings.Join(lines, "\n")
}

// history renders a resumed transcript compactly.
func (r *renderer) history(msgs []agent.Message) []string {
	calls := map[string]*agent.ToolCall{}
	var out []string
	lastWasUser := false
	appendEntry := func(s string, isUser bool) {
		// Each rendered history item begins with one newline. Add another
		// around prompts to give them a blank line on either side.
		if len(out) > 0 && (lastWasUser || isUser) {
			out[len(out)-1] += "\n"
		}
		out = append(out, s)
		lastWasUser = isUser
	}
	// Reads of one job fold into one entry, as they do live.
	var watch *jobWatch
	watchAt := 0
	for _, m := range msgs {
		if a, ok := m.(*agent.AssistantMessage); !ok || !quietTurn(a) {
			if _, ok := m.(*agent.ToolResultMessage); !ok {
				watch = nil
			}
		}
		switch v := m.(type) {
		case *agent.UserMessage:
			appendEntry(r.userMessage(v.Content.String()), true)
		case *agent.AssistantMessage:
			if s := r.assistantMessage(v, 0); s != "" {
				appendEntry(s, false)
			}
			for _, c := range v.ToolCalls() {
				calls[c.ID] = c
			}
		case *agent.ToolResultMessage:
			args := map[string]any{}
			if c := calls[v.ToolCallID]; c != nil {
				args = c.Arguments
			}
			res := agent.ToolResult{Content: v.Content, Details: v.Details}
			id, read := jobRead(v.ToolName, args)
			if !read || v.IsError {
				watch = nil
				appendEntry(r.toolResult(v.ToolName, args, res, v.IsError), false)
				break
			}
			if watch != nil && watch.id == id {
				out = out[:watchAt]
			} else {
				watch = &jobWatch{id: id}
			}
			watch.add(res)
			watchAt = len(out)
			appendEntry(r.jobWatch(watch), false)
		case *agent.CompactionSummaryMessage:
			appendEntry(item(r.gutter(iconCompacted, r.st.dim, r.st.dim.Render("earlier conversation compacted"))), false)
		default:
			if t := agent.MessageText(m); t != "" {
				appendEntry(item(r.st.dim.Render(firstLines(t, 3))), false)
			}
		}
	}
	if lastWasUser {
		// Keep the final prompt visually separated from the input area too.
		out[len(out)-1] += "\n\n"
	}
	return out
}

// wordmark is the MALACHI wordmark, drawn at the top of a new session. It is
// shown only when it fits whole: a half-drawn wordmark reads as a rendering
// fault rather than as style.
//
// The backticks in "MALACHI" cannot appear in a raw string, so the art is
// assembled around one. Edits should keep the drawing intact on both sides of
// the splices.
const wordmark = `              _            _     _
  /\/\   __ _| | __ _  ___| |__ (_)
 /    \ / _` + "`" + ` | |/ _` + "`" + ` |/ __| '_ \| |
/ /\/\ \ (_| | | (_| | (__| | | | |
\/    \/\__,_|_|\__,_|\___|_| |_|_|`

// wordmarkWidth is the widest line of the wordmark, measured rather than
// written down so editing the art cannot make the guard wrong.
var wordmarkWidth = func() int {
	w := 0
	for _, line := range strings.Split(wordmark, "\n") {
		w = max(w, lipgloss.Width(line))
	}
	return w
}()

func (r *renderer) banner(s *coding.Session, resumed int) string {
	var b strings.Builder
	// Only for a session that starts here. A resumed one has history worth
	// reading, and a wordmark is decoration stacked on top of it.
	if resumed == 0 && r.width >= wordmarkWidth+2 {
		for _, line := range strings.Split(wordmark, "\n") {
			b.WriteString(r.st.accent.Render(strings.TrimRight(line, " \t")) + "\n")
		}
	}
	const name = "malachi"
	title := r.st.accent.Bold(true).Render(name)
	// Every line is truncated to the terminal before styling: truncation is
	// cell-based and must not have to reason about SGR sequences.
	info := fmt.Sprintf(" %s/%s · %s", s.Provider().Name, s.Model(), shortenHome(s.Cwd()))
	info = truncateLeft(info, r.width-lipgloss.Width(name)-1)
	help := "enter send · alt+enter newline · esc cancel · /help commands · ctrl+c quit"
	b.WriteString(title + r.st.dim.Render(info) + "\n" + r.st.dim.Render(truncateWidth(help, r.width)))
	if resumed > 0 {
		line := fmt.Sprintf("resumed %s (%d messages)", filepath.Base(s.Path()), resumed)
		b.WriteString("\n" + r.st.dim.Render(truncateWidth(line, r.width)))
	}
	return b.String()
}

// perLine styles each line separately; rendering a multi-line block in one
// call pads every line to the widest one, leaving trailing blanks in
// the transcript.
func perLine(style lipgloss.Style, text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = style.Render(l)
	}
	return strings.Join(lines, "\n")
}

// nonZero reports whether v is a number other than zero. Details decoded
// from a session file hold float64; fresh ones hold int.
func nonZero(v any) bool {
	switch n := v.(type) {
	case int:
		return n != 0
	case float64:
		return n != 0
	}
	return false
}

// ---- text helpers ----

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n… (+%d lines)", len(lines)-n)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("… (%d earlier lines)\n", len(lines)-n) + strings.Join(lines[len(lines)-n:], "\n")
}

func truncateWidth(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	return ansi.Truncate(s, w, "…")
}

// truncateLeft keeps the end of s (the informative part of a path) within w.
func truncateLeft(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if isPlainASCII(s) {
		if len(s) <= w {
			return s
		}
		if w == 1 {
			return "…"
		}
		return "…" + s[len(s)-(w-1):]
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	// Collect grapheme offsets and widths once (O(n) instead of O(n^2)).
	type gspan struct {
		start int
		w     int
	}
	var spans []gspan
	total := 0
	for rest, pos := s, 0; rest != ""; {
		g, next, gw, _ := uniseg.FirstGraphemeClusterInString(rest, -1)
		spans = append(spans, gspan{start: pos, w: gw})
		total += gw
		pos += len(g)
		rest = next
	}
	for _, sp := range spans {
		if total <= w-1 {
			return "…" + s[sp.start:]
		}
		total -= sp.w
	}
	return "…"
}

func isPlainASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// wordWrap wraps text at spaces to width without normalizing the whitespace.
// Explicit newlines, indentation, and repeated spaces are part of a user's
// prompt (especially when it contains pasted code), so wrapping must not
// discard them. Words longer than a line are hard-broken.
func wordWrap(s string, width int) []string {
	width = max(width, 10)
	var out []string
	for _, para := range strings.Split(s, "\n") {
		var line, pendingSpace string
		runes := []rune(para)
		for i := 0; i < len(runes); {
			start := i
			space := unicode.IsSpace(runes[i])
			for i < len(runes) && unicode.IsSpace(runes[i]) == space {
				i++
			}
			token := string(runes[start:i])
			if space {
				pendingSpace += token
				continue
			}

			if line != "" && lipgloss.Width(line+pendingSpace+token) > width {
				out = append(out, line)
				line = pendingSpace
			} else {
				line += pendingSpace
			}
			pendingSpace = ""

			for token != "" {
				room := width - lipgloss.Width(line)
				if room <= 0 {
					out = append(out, line)
					line = ""
					room = width
				}
				part, rest := takeWidth(token, room)
				line += part
				token = rest
				if token != "" {
					out = append(out, line)
					line = ""
				}
			}
		}
		out = append(out, line+pendingSpace)
	}
	return out
}

// takeWidth returns the largest rune prefix of s that fits within width
// display cells, always taking at least one rune to make progress.
func takeWidth(s string, width int) (head, tail string) {
	runes := []rune(s)
	end := 0
	for i := range runes {
		next := i + 1
		if i > 0 && lipgloss.Width(string(runes[:next])) > width {
			break
		}
		end = next
	}
	if end == 0 {
		end = 1
	}
	return string(runes[:end]), string(runes[end:])
}

func shortenHome(p string) string {
	if home, err := filepath.Abs(homeDir()); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}
