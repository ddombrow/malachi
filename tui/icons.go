package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

// Icon kinds: one per kind of transcript item.
const (
	iconUser      = "user"
	iconReply     = "reply"
	iconThinking  = "thinking"
	iconRead      = "read"
	iconGrep      = "grep"
	iconGlob      = "glob"
	iconEdit      = "edit"
	iconWrite     = "write"
	iconBash      = "bash"
	iconFetch     = "fetch"
	iconScript    = "script"
	iconTool      = "tool" // any other tool
	iconError     = "error"
	iconCancelled = "cancelled"
	iconTimeout   = "timeout"
	iconCompacted = "compacted"
	// iconTrimmed marks mechanical tool-output trimming, which is not
	// compaction and now reads differently to say so.
	iconTrimmed     = "trimmed"
	iconInterrupted = "interrupted"
	// iconWarning marks a heuristic doubt, such as a summary that may have
	// dropped names: worth a look, not a failure.
	iconWarning = "warning"
	iconGoal    = "goal"
)

// Icon sets, chosen with "icons" in settings.json. Emoji icons are single
// code points that are wide on their own (East Asian Width W), so every
// terminal draws them two cells, as lipgloss measures them. An emoji that
// needs a U+FE0F variation selector to be wide (🗂️, ✏️, ✂️) is not: lipgloss
// counts two cells, a terminal ignoring the selector draws one, and the row
// comes out a column short, pulling the sidebar's border out of line.
var iconSets = map[string]map[string]string{
	"emoji": {
		iconUser:        "❯",
		iconReply:       "💬",
		iconThinking:    "💭",
		iconRead:        "👀",
		iconGrep:        "🔍",
		iconGlob:        "📂",
		iconEdit:        "🔨",
		iconWrite:       "📝",
		iconBash:        ">_",
		iconFetch:       "🌐",
		iconScript:      "📜",
		iconTool:        "🔧",
		iconError:       "❌",
		iconCancelled:   "🛑",
		iconTimeout:     "⌛",
		iconCompacted:   "📦",
		iconTrimmed:     "🧹",
		iconInterrupted: "🛑",
		iconWarning:     "🚧",
		iconGoal:        "🎯",
	},
	// "dots" mimics Claude Code: one glyph, colored by status.
	"dots": {
		iconUser:        "❯",
		iconReply:       "⏺",
		iconThinking:    "∴",
		iconRead:        "⏺",
		iconGrep:        "⏺",
		iconGlob:        "⏺",
		iconEdit:        "⏺",
		iconWrite:       "⏺",
		iconBash:        "⏺",
		iconFetch:       "⏺",
		iconScript:      "⏺",
		iconTool:        "⏺",
		iconError:       "⏺",
		iconCancelled:   "⏺",
		iconTimeout:     "⏺",
		iconCompacted:   "⏺",
		iconTrimmed:     "⏺",
		iconInterrupted: "⏺",
		iconWarning:     "⏺",
		iconGoal:        "⏺",
	},
}

func iconSet(name string) map[string]string {
	if set, ok := iconSets[name]; ok {
		return set
	}
	return iconSets["emoji"]
}

// toolIcon picks the icon kind for a tool name.
func toolIcon(name string) string {
	switch name {
	case "read", "edit", "write", "bash", "grep", "glob", "fetch", "script":
		return name
	}
	return iconTool
}

// gutter prefixes the first line of body with the icon and indents the rest
// to align under the first line's text. The icon is colored with style
// (which matters for single-glyph sets; emoji keep their own colors).
const iconGap = "  "

// iconGapFor is the gap after an icon: the same for every kind, now that
// every icon is as wide as it measures.
func iconGapFor(string) string { return iconGap }

var iconSetWidths = func() map[string]map[string]int {
	out := make(map[string]map[string]int, len(iconSets))
	for name, set := range iconSets {
		ws := make(map[string]int, len(set))
		for k, glyph := range set {
			ws[k] = lipgloss.Width(glyph) + len(iconGap)
		}
		out[name] = ws
	}
	return out
}()

func iconWidths(name string) map[string]int {
	if ws, ok := iconSetWidths[name]; ok {
		return ws
	}
	return iconSetWidths["emoji"]
}

func (r *renderer) gutter(kind string, style lipgloss.Style, body string) string {
	glyph := r.icons[kind]
	gap := iconGapFor(kind)
	pad := spaces(r.gutterWidth(kind))
	prefix := style.Render(glyph) + gap
	nl := strings.IndexByte(body, '\n')
	if nl < 0 {
		return prefix + body
	}
	var b strings.Builder
	b.Grow(len(prefix) + len(body) + (strings.Count(body, "\n") * len(pad)))
	b.WriteString(prefix)
	b.WriteString(body[:nl])
	for pos := nl + 1; ; {
		b.WriteByte('\n')
		next := strings.IndexByte(body[pos:], '\n')
		var ln string
		if next < 0 {
			ln = body[pos:]
		} else {
			ln = body[pos : pos+next]
		}
		if ln != "" {
			b.WriteString(pad)
			b.WriteString(ln)
		}
		if next < 0 {
			break
		}
		pos += next + 1
	}
	return b.String()
}

// gutterWidth is how far gutter() indents continuation lines for kind.
func (r *renderer) gutterWidth(kind string) int {
	if w, ok := r.iconW[kind]; ok {
		return w
	}
	return lipgloss.Width(r.icons[kind]) + lipgloss.Width(iconGapFor(kind))
}
