package tui

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/ddombrow/malachi/coding"
)

// Typing @ in the input lists the project's files above it; choosing one puts
// its path in the prompt. That is all it does: the model opens the file with
// its own tools, under the sandbox, if it wants to.

const (
	// mentionMaxRows is how many files are shown at once.
	mentionMaxRows = 8
	// maxMentionMatches is how many can be moved through; past that, typing
	// more is quicker.
	maxMentionMatches = 100
	mentionTimeout    = 10 * time.Second
)

// mention is the list and what it is made from.
type mention struct {
	open    bool
	query   string // what follows the @, without a quote
	length  int    // runes from the @ to the cursor
	matches []string
	cursor  int
	top     int // first match on screen
	// dismissed keeps the list closed after esc until the cursor leaves
	// the mention.
	dismissed bool

	files    []mentionFile // sorted; directories end in a slash
	fetching bool
}

// mentionFile is a path and what it is matched by.
type mentionFile struct {
	path, lower, base string
	depth             int
}

type mentionFilesMsg struct {
	s     *coding.Session
	files []mentionFile
	err   error
}

func (c *mention) close() {
	c.open, c.dismissed, c.matches = false, false, nil
}

// mentionAt finds the mention being typed in before, the line up to the
// cursor: an @ that starts a word, and no space since unless it is quoted.
func mentionAt(before string) (query string, length int, ok bool) {
	at, prev, closed := -1, ' ', 0
	for i, r := range before {
		if i < closed {
			continue // in a quoted mention that is complete
		}
		switch {
		case r == '@' && (unicode.IsSpace(prev) || strings.ContainsRune("([{'\"`", prev)):
			at = i
			if rest, quoted := strings.CutPrefix(before[i+1:], `"`); quoted {
				end := strings.Index(rest, `"`)
				if end < 0 {
					return rest, len([]rune(before[i:])), true
				}
				at, closed = -1, i+len(`@"`)+end
			}
		case unicode.IsSpace(r):
			at = -1
		}
		prev = r
	}
	if at < 0 {
		return "", 0, false
	}
	return before[at+1:], len([]rune(before[at:])), true
}

// syncMention opens, updates or closes the list after the input or its
// cursor changed.
func (m *model) syncMention() tea.Cmd {
	c := &m.mention
	line := strings.Split(m.input.Value(), "\n")[m.input.Line()]
	before := []rune(line)
	before = before[:min(m.input.Column(), len(before))]
	query, length, ok := mentionAt(string(before))
	if !ok || m.input.HasSelection() {
		c.close()
		return nil
	}
	if c.dismissed {
		return nil
	}
	opened := !c.open
	if changed := opened || query != c.query; changed {
		c.query = query
		c.match()
	}
	c.open, c.length = true, length
	if !opened || c.fetching {
		return nil
	}
	// The list is fetched each time it opens, so new files are in it; until
	// it is here the last one serves.
	c.fetching = true
	s := m.s
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), mentionTimeout)
		defer cancel()
		paths, err := s.ProjectFiles(ctx)
		return mentionFilesMsg{s: s, files: mentionFiles(paths), err: err}
	}
}

func (m *model) mentionFiles(msg mentionFilesMsg) {
	c := &m.mention
	if msg.s != m.s {
		return // an earlier session's
	}
	c.fetching = false
	if msg.err != nil {
		return // the list is a convenience: the path can be typed
	}
	c.files = msg.files
	if !c.open {
		return
	}
	chosen := ""
	if c.cursor < len(c.matches) {
		chosen = c.matches[c.cursor]
	}
	c.match()
	if i := slices.Index(c.matches, chosen); i > 0 {
		c.cursor = i // the user may have moved to it already
	}
}

// mentionFiles prepares paths for matching, and adds their directories.
func mentionFiles(paths []string) []mentionFile {
	dirs := map[string]bool{}
	for _, p := range paths {
		for d := path.Dir(p); d != "." && d != "/" && !dirs[d+"/"]; d = path.Dir(d) {
			dirs[d+"/"] = true
		}
	}
	files := make([]mentionFile, 0, len(paths)+len(dirs))
	add := func(p string) {
		lower := strings.ToLower(p)
		files = append(files, mentionFile{
			path: p, lower: lower, base: path.Base(lower),
			depth: strings.Count(strings.TrimSuffix(p, "/"), "/"),
		})
	}
	for _, p := range paths {
		add(p)
	}
	for d := range dirs {
		add(d)
	}
	slices.SortFunc(files, func(a, b mentionFile) int { return cmp.Compare(a.path, b.path) })
	return files
}

// match fills matches for the query, best first.
func (c *mention) match() {
	type scored struct {
		file *mentionFile
		rank int
	}
	query := strings.ToLower(c.query)
	var found []scored
	for i := range c.files {
		if rank, ok := c.files[i].rank(query); ok {
			found = append(found, scored{&c.files[i], rank})
		}
	}
	slices.SortStableFunc(found, func(a, b scored) int { // files are in order already
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.file.depth, b.file.depth),
			cmp.Compare(len(a.file.path), len(b.file.path)))
	})
	c.matches = c.matches[:0]
	for _, f := range found[:min(len(found), maxMentionMatches)] {
		c.matches = append(c.matches, f.file.path)
	}
	c.cursor, c.top = 0, 0
}

// rank says how well f matches a lowercase query, 0 the best: by its name
// before by its directories, and by letters in a row before scattered ones.
func (f *mentionFile) rank(query string) (rank int, ok bool) {
	if strings.Contains(query, "/") {
		switch {
		case f.lower == query && strings.HasSuffix(query, "/"):
			return 0, false // what is in it is wanted
		case strings.HasPrefix(f.lower, query):
			return 0, true
		case strings.Contains(f.lower, query):
			return 1, true
		}
		return 2, scattered(f.lower, query)
	}
	switch {
	case query == "":
		return 0, true
	case strings.HasPrefix(f.base, query):
		return 0, true
	case strings.Contains(f.base, query):
		return 1, true
	case strings.Contains(f.lower, query):
		return 2, true
	case scattered(f.base, query):
		return 3, true
	}
	return 4, scattered(f.lower, query)
}

// scattered reports whether s has the letters of query in order.
func scattered(s, query string) bool {
	for _, r := range query {
		i := strings.IndexRune(s, r)
		if i < 0 {
			return false
		}
		s = s[i+utf8.RuneLen(r):]
	}
	return true
}

// mentionRows is how many rows the list takes above the input, given at most
// avail for both.
func (m *model) mentionRows(avail int) int {
	if !m.mention.open || m.picker != nil || m.question != nil {
		return 0
	}
	return max(0, min(len(m.mention.matches), mentionMaxRows, avail-m.input.Height()))
}

// mentionKey handles a key while the list is on screen, and reports whether
// it was one of the list's.
func (m *model) mentionKey(msg tea.KeyPressMsg) bool {
	c := &m.mention
	if m.mentionRows(m.height-m.chrome-1) == 0 {
		return false
	}
	n := len(c.matches)
	switch msg.String() {
	case "up", "ctrl+p":
		c.cursor = (c.cursor - 1 + n) % n
	case "down", "ctrl+n":
		c.cursor = (c.cursor + 1) % n
	case "esc":
		c.close()
		c.dismissed = true
	case "enter":
		quoted := c.length > len([]rune(c.query))+1
		if c.matches[c.cursor] == c.query && !quoted {
			c.close()
			return false // it is typed in full: enter sends
		}
		m.insertMention(c.matches[c.cursor])
	case "tab":
		m.insertMention(c.matches[c.cursor])
	default:
		return false
	}
	return true
}

// insertMention puts path in place of the mention being typed. After a
// directory the list goes on with what is in it.
func (m *model) insertMention(path string) {
	c := &m.mention
	line := []rune(strings.Split(m.input.Value(), "\n")[m.input.Line()])
	end := m.input.Column()
	start := max(0, end-c.length)
	typed := string(line[start:end])
	for m.input.Column() > start { // one backspace may take a whole emoji
		m.input, _ = m.input.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	dir := strings.HasSuffix(path, "/")
	text := "@" + path
	if strings.ContainsFunc(path, unicode.IsSpace) {
		text = `@"` + path
		if !dir {
			text += `"`
		}
	}
	if !dir {
		text += " "
	}
	m.input.InsertString(text)
	if m.input.Column() == start { // the input is full: keep what was typed
		m.input.InsertString(typed)
		c.close()
		return
	}
	if !dir {
		c.close()
		return
	}
	c.query, c.length = path, len([]rune(text))
	c.match()
}

// view draws rows of the list, scrolled to keep the cursor on screen.
func (c *mention) view(st styles, width, rows int) string {
	c.top = max(min(c.top, c.cursor), c.cursor-rows+1)
	c.top = max(0, min(c.top, len(c.matches)-rows))
	lines := make([]string, 0, rows)
	for i := c.top; i < c.top+rows; i++ {
		name := c.matches[i]
		// The end of a path says more than its start.
		if over := lipgloss.Width(name) - (width - 2); over > 0 {
			name = ansi.TruncateLeft(name, over+1, "…")
		}
		if i == c.cursor {
			lines = append(lines, truncateWidth(st.accent.Render("› "+name), width))
		} else {
			lines = append(lines, truncateWidth("  "+st.dim.Render(name), width))
		}
	}
	return strings.Join(lines, "\n")
}
