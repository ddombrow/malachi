package tui

import (
	"image/color"
	"slices"
	"strconv"
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
	"github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// The markdown renderer turns a reply into terminal text. It is our own
// rather than glamour because a reply is drawn while it streams: each
// top-level block is rendered on its own, so the blocks a stream has
// finished are drawn once and only the one still growing is redrawn per
// token (see markdownStream). Code is highlighted with fast lexers for Go
// and diff and chroma's lexers for everything else, using our own colors;
// chroma's themes are left out.

var mdParser = newFastMDParser()

// mdStyle is how a run of markdown text looks. Lip Gloss styles are not used
// for runs: Lip Gloss underlines and strikes through one rune at a time,
// an escape sequence per character.
type mdStyle struct {
	bold, italic, underline, strike bool
	fg, bg                          color.Color
	seq                             string // precomputed opening SGR escape sequence
}

func (s mdStyle) isEmpty() bool {
	return !s.bold && !s.italic && !s.underline && !s.strike && s.fg == nil && s.bg == nil
}

func (s mdStyle) compiled() mdStyle {
	if s.isEmpty() {
		s.seq = ""
		return s
	}
	var a ansi.Style
	if s.bold {
		a = a.Bold()
	}
	if s.italic {
		a = a.Italic(true)
	}
	if s.underline {
		a = a.Underline(true)
	}
	if s.strike {
		a = a.Strikethrough(true)
	}
	if s.fg != nil {
		a = a.ForegroundColor(s.fg)
	}
	if s.bg != nil {
		a = a.BackgroundColor(s.bg)
	}
	s.seq = a.String()
	return s
}

func (s mdStyle) openSeq() string {
	if s.seq != "" {
		return s.seq
	}
	if s.isEmpty() {
		return ""
	}
	return s.compiled().seq
}

// on lays s over base: s's attributes win, base fills in the rest.
func (s mdStyle) on(base mdStyle) mdStyle {
	if s.isEmpty() {
		return base
	}
	if base.isEmpty() {
		return s
	}
	s.bold, s.italic = s.bold || base.bold, s.italic || base.italic
	s.underline, s.strike = s.underline || base.underline, s.strike || base.strike
	if s.fg == nil {
		s.fg = base.fg
	}
	if s.bg == nil {
		s.bg = base.bg
	}
	s.seq = ""
	return s.compiled()
}

func (s mdStyle) render(str string) string {
	if str == "" {
		return ""
	}
	seq := s.openSeq()
	if seq == "" {
		return str
	}
	return seq + str + "\x1b[m"
}

func (s mdStyle) writeTo(b *strings.Builder, str string) {
	if str == "" {
		return
	}
	seq := s.openSeq()
	if seq == "" {
		b.WriteString(str)
		return
	}
	b.WriteString(seq)
	b.WriteString(str)
	b.WriteString("\x1b[m")
}

// mdStyles are the markdown colors, chosen once per theme.
type mdStyles struct {
	h1, h2, h3, code, codeBlock, link, rule, quote, check mdStyle
	codeBg                                                mdStyle // behind a code block
	bold, italic, strike                                  mdStyle // precompiled plain emphasis styles
	quoteOnCodeBg                                         mdStyle
	codeBgPad2                                            string
	codeBgSpace                                           string
	syn                                                   mdSyntax
	// Precomputed opening SGR sequences for codeBlock and syn laid over codeBg.
	codeBlockBgSeq string
	synBgSeq       mdSyntaxSeqs
}

// mdSyntax colors highlighted code.
type mdSyntax struct {
	keyword, str, num, comment, fn, typ, ins, del, head mdStyle
}

type mdSyntaxSeqs struct {
	keyword, str, num, comment, fn, typ, ins, del, head string
}

func newMDStyles(isDark bool) mdStyles {
	ld := lipgloss.LightDark(isDark)
	accent := ld(lipgloss.Color("97"), lipgloss.Color("141"))
	st := mdStyles{
		h1:        mdStyle{bold: true, underline: true, fg: accent}.compiled(),
		h2:        mdStyle{bold: true, fg: accent}.compiled(),
		h3:        mdStyle{bold: true}.compiled(),
		code:      mdStyle{fg: ld(lipgloss.Color("166"), lipgloss.Color("215"))}.compiled(),
		codeBlock: mdStyle{fg: ld(lipgloss.Color("238"), lipgloss.Color("252"))}.compiled(),
		link:      mdStyle{underline: true, fg: ld(lipgloss.Color("25"), lipgloss.Color("75"))}.compiled(),
		rule:      mdStyle{fg: ld(lipgloss.Color("250"), lipgloss.Color("238"))}.compiled(),
		quote:     mdStyle{fg: ld(lipgloss.Color("245"), lipgloss.Color("243"))}.compiled(),
		check:     mdStyle{fg: ld(lipgloss.Color("28"), lipgloss.Color("114"))}.compiled(),
		bold:      mdStyle{bold: true}.compiled(),
		italic:    mdStyle{italic: true}.compiled(),
		strike:    mdStyle{strike: true}.compiled(),
	}
	st.codeBg = mdStyle{bg: ld(lipgloss.Color("255"), lipgloss.Color("235"))}.compiled()
	st.quoteOnCodeBg = st.quote.on(st.codeBg)
	st.codeBgPad2 = st.codeBg.render("  ")
	st.codeBgSpace = st.codeBg.render(" ")

	st.syn.keyword = mdStyle{fg: accent}.compiled()
	st.syn.str = mdStyle{fg: ld(lipgloss.Color("28"), lipgloss.Color("150"))}.compiled()
	st.syn.num = mdStyle{fg: ld(lipgloss.Color("166"), lipgloss.Color("215"))}.compiled()
	st.syn.comment = mdStyle{italic: true, fg: ld(lipgloss.Color("245"), lipgloss.Color("243"))}.compiled()
	st.syn.fn = mdStyle{fg: ld(lipgloss.Color("25"), lipgloss.Color("117"))}.compiled()
	st.syn.typ = mdStyle{fg: ld(lipgloss.Color("31"), lipgloss.Color("80"))}.compiled()
	st.syn.ins = mdStyle{fg: ld(lipgloss.Color("28"), lipgloss.Color("114"))}.compiled()
	st.syn.del = mdStyle{fg: ld(lipgloss.Color("160"), lipgloss.Color("203"))}.compiled()
	st.syn.head = mdStyle{bold: true, fg: ld(lipgloss.Color("31"), lipgloss.Color("80"))}.compiled()

	st.codeBlockBgSeq = st.codeBlock.on(st.codeBg).openSeq()
	st.synBgSeq.keyword = st.syn.keyword.on(st.codeBg).openSeq()
	st.synBgSeq.str = st.syn.str.on(st.codeBg).openSeq()
	st.synBgSeq.num = st.syn.num.on(st.codeBg).openSeq()
	st.synBgSeq.comment = st.syn.comment.on(st.codeBg).openSeq()
	st.synBgSeq.fn = st.syn.fn.on(st.codeBg).openSeq()
	st.synBgSeq.typ = st.syn.typ.on(st.codeBg).openSeq()
	st.synBgSeq.ins = st.syn.ins.on(st.codeBg).openSeq()
	st.synBgSeq.del = st.syn.del.on(st.codeBg).openSeq()
	st.synBgSeq.head = st.syn.head.on(st.codeBg).openSeq()
	return st
}

// codeBgSeqFor returns the precomputed opening SGR sequence for a syntax style
// laid over codeBg, avoiding any per-token style composition.
func (st *mdStyles) codeBgSeqFor(s *mdStyle) string {
	switch s {
	case &st.codeBlock:
		return st.codeBlockBgSeq
	case &st.syn.keyword:
		return st.synBgSeq.keyword
	case &st.syn.str:
		return st.synBgSeq.str
	case &st.syn.num:
		return st.synBgSeq.num
	case &st.syn.comment:
		return st.synBgSeq.comment
	case &st.syn.fn:
		return st.synBgSeq.fn
	case &st.syn.typ:
		return st.synBgSeq.typ
	case &st.syn.ins:
		return st.synBgSeq.ins
	case &st.syn.del:
		return st.synBgSeq.del
	case &st.syn.head:
		return st.synBgSeq.head
	}
	if s == nil {
		return st.codeBg.openSeq()
	}
	return s.on(st.codeBg).openSeq()
}

// mdWidth is the width a reply's text wraps to, beside its icon gutter.
func (r *renderer) mdWidth() int { return max(20, r.width-r.gutterWidth(iconReply)-1) }

// markdown renders a whole document.
func (r *renderer) markdown(src string) string {
	if strings.TrimSpace(src) == "" {
		return src
	}
	return r.mdBlocks(src, r.mdWidth(), nil)
}

// mdStream caches the rendered part of a reply that has stopped changing.
type mdStream struct {
	src, out string // src is a prefix of the reply made of whole blocks
	code     codeCache
	list     listCache
	table    tableCache
}

// codeCache holds the rendered rows of complete lines of the code block a
// reply is streaming, so each token lexes and renders only the line still
// being written (and only newly completed lines when a newline arrives).
type codeCache struct {
	lang          string
	width         int
	head          string // raw complete lines (ending in '\n')
	rows          []string
	multilineSafe bool
	// Open-fence fast path state so streaming a long code block skips
	// reparsing the block with goldmark on every token.
	fenceChar    byte
	fenceLen     int
	fenceBodyOff int // byte offset in rest where the code body starts
	fenceChecked int // byte offset in rest up to which no closing fence exists
}

// listCache caches rendered top-level items of a streaming list so each token
// parses and renders only the growing tail item.
type listCache struct {
	out     string
	srcLen  int // bytes of rest already rendered into out
	ordered bool
	marker  byte
	start   int
	count   int
	markW   int
	isTight bool
	width   int
}

type tableRowCache struct {
	cells      [][]cell
	cellWidths []int
}

// tableCache caches parsed and rendered completed rows of a streaming GFM
// table so each token parses and renders only the growing last row (and
// re-renders cached cells without re-parsing if column widths change).
type tableCache struct {
	width          int
	headerLine     string
	delimLine      string
	prefixLen      int // bytes of rest consumed into cached completed rows
	alignments     []east.Alignment
	cols           int
	rows           []tableRowCache // row 0 is header, rows[1:] are completed body rows
	maxW           []int
	renderedCount  int // number of cached rows included in renderedPrefix
	lastWidths     []int
	topRule        string
	midRule        string
	botRule        string
	renderedPrefix string
}

// markdownStream renders a reply that is still arriving. Everything before
// the last top-level block is final (a later token can only extend the last
// block or start a new one), so it is rendered once and cached; each call
// parses and renders only the text after it.
func (r *renderer) markdownStream(src string) string {
	c := &r.stream
	if !strings.HasPrefix(src, c.src) {
		*c = mdStream{}
	}
	width := r.mdWidth()
	rest := src[len(c.src):]
	if c.src != "" && strings.Contains(rest, "]:") {
		// A link reference definition in rest can resolve references in earlier
		// blocks, so re-render from scratch once.
		*c = mdStream{}
		rest = src
	}
	if rest == "" {
		return c.out
	}

	// Fast path 1: an open fenced code block that has not yet been closed.
	if out, ok := r.streamOpenFence(c, rest, width); ok {
		return joinBlocks(c.out, out)
	}

	// Fast path 2: a growing top-level GFM table.
	if out, ok := r.streamTable(c, rest, width); ok {
		return joinBlocks(c.out, out)
	}

	// Fast path 3: a growing top-level list with already-finalized items.
	if c.list.srcLen > 0 {
		if out, ok := r.streamListTail(c, rest, width); ok {
			return joinBlocks(c.out, out)
		}
		c.list = listCache{}
	}

	// Parse rest once and reuse the AST to both find any block boundary and
	// render when rest is a single block.
	b := []byte(rest)
	doc := mdParser.Parse(text.NewReader(b), parser.WithContext(parser.NewContext()))
	if !strings.Contains(rest, "]:") {
		if cut := lastBlockStartOf(doc, rest); cut > 0 {
			done := rest[:cut]
			if out := r.mdBlocks(done, width, nil); out != "" {
				c.out = joinBlocks(c.out, out)
			}
			c.src += done
			c.code = codeCache{}
			c.list = listCache{}
			c.table = tableCache{}
			rest = rest[cut:]
			return joinBlocks(c.out, r.mdBlocks(rest, width, &c.code))
		}
	}

	// Check if this single top-level block is a list with multiple items that
	// can seed listCache for subsequent tokens.
	if l, ok := doc.FirstChild().(*ast.List); ok && l.NextSibling() == nil && !strings.Contains(rest, "]:") {
		if out, seeded := r.seedListCache(c, l, b, rest, width); seeded {
			return joinBlocks(c.out, out)
		}
	}

	w := mdWriter{src: b, srcStr: rest, st: &r.md, code: &c.code, cellBuf: r.cellBuf}
	out := w.children(doc, width, "\n\n")
	r.cellBuf = w.cellBuf
	return joinBlocks(c.out, out)
}

// streamOpenFence renders rest directly when rest is a single open fenced code
// block with no closing fence line yet, skipping goldmark parsing per token.
func (r *renderer) streamOpenFence(c *mdStream, rest string, width int) (string, bool) {
	cc := &c.code
	if cc.fenceLen == 0 || cc.fenceBodyOff > len(rest) {
		// Recognize only an unindented opening fence at the start of rest.
		// Indented fences (1-3 leading spaces) strip that indentation from
		// body lines per CommonMark, so leave them to goldmark.
		if len(rest) == 0 || (rest[0] != '`' && rest[0] != '~') {
			return "", false
		}
		ch := rest[0]
		j := 0
		for j < len(rest) && rest[j] == ch {
			j++
		}
		flen := j
		if flen < 3 {
			return "", false
		}
		nl := strings.IndexByte(rest[j:], '\n')
		if nl < 0 {
			return "", false
		}
		info := rest[j : j+nl]
		if ch == '`' && strings.IndexByte(info, '`') >= 0 {
			return "", false
		}
		lang := strings.TrimSpace(info)
		if sp := strings.IndexAny(lang, " \t"); sp >= 0 {
			lang = lang[:sp]
		}
		cc.fenceChar = ch
		cc.fenceLen = flen
		cc.fenceBodyOff = j + nl + 1
		cc.fenceChecked = cc.fenceBodyOff
		if cc.lang != lang {
			cc.lang = lang
			cc.head = ""
			cc.rows = nil
			cc.multilineSafe = false
		}
	}

	// Scan only newly completed lines (and the current trailing line) for a
	// closing fence. If any line could close the fence, fall back to goldmark.
	scan := cc.fenceChecked
	for scan < len(rest) {
		nl := strings.IndexByte(rest[scan:], '\n')
		var line string
		var next int
		if nl < 0 {
			line, next = rest[scan:], len(rest)
		} else {
			line, next = rest[scan:scan+nl], scan+nl+1
		}
		if isPotentialClosingFence(line, cc.fenceChar, cc.fenceLen) {
			cc.fenceLen = 0
			return "", false
		}
		if nl < 0 {
			// Incomplete line might become a closing fence on the next token;
			// leave fenceChecked at scan so we re-check it.
			break
		}
		cc.fenceChecked = next
		scan = next
	}

	raw := rest[cc.fenceBodyOff:]
	w := mdWriter{st: &r.md, code: cc}
	return w.renderCodeBlockString(raw, cc.lang, width), true
}

func isPotentialClosingFence(line string, ch byte, minLen int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || line[i] != ch {
		return false
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-i < minLen {
		return false
	}
	for j < len(line) {
		if line[j] != ' ' && line[j] != '\t' && line[j] != '\r' {
			return false
		}
		j++
	}
	return true
}

// seedListCache renders a single top-level list and caches all finalized items
// before its last item when it has at least 2 top-level items.
func (r *renderer) seedListCache(c *mdStream, l *ast.List, src []byte, rest string, width int) (string, bool) {
	n := 0
	var lastItem ast.Node
	for it := l.FirstChild(); it != nil; it = it.NextSibling() {
		n++
		lastItem = it
	}
	if n < 2 || lastItem == nil {
		return "", false
	}
	cut := blockLineStart(lastItem, rest)
	if cut <= 0 || cut >= len(rest) {
		return "", false
	}
	// If there is a blank line directly before cut on a tight list, don't split.
	if l.IsTight && strings.HasSuffix(rest[:cut], "\n\n") {
		return "", false
	}
	ordered := l.IsOrdered()
	markW := 2
	if ordered {
		markW = len(strconv.Itoa(l.Start+n-1)) + 2
	}
	sep := "\n"
	if !l.IsTight {
		sep = "\n\n"
	}
	w := mdWriter{src: src, srcStr: rest, st: &r.md}
	var prefix strings.Builder
	idx := l.Start
	cached := 0
	for it := l.FirstChild(); it != lastItem; it = it.NextSibling() {
		if cached > 0 {
			prefix.WriteString(sep)
		}
		w.writeListItem(&prefix, it, ordered, idx, markW, "•", sep, width)
		if ordered {
			idx++
		}
		cached++
	}
	lastRendered := w.renderListItem(lastItem, ordered, idx, markW, "•", sep, width)
	c.list = listCache{
		out:     prefix.String(),
		srcLen:  cut,
		ordered: ordered,
		marker:  l.Marker,
		start:   l.Start,
		count:   cached,
		markW:   markW,
		isTight: l.IsTight,
		width:   width,
	}
	return c.list.out + sep + lastRendered, true
}

// streamListTail parses and renders only the uncached tail of a streaming
// top-level list, advancing the cached prefix as new top-level items begin.
func (r *renderer) streamListTail(c *mdStream, rest string, width int) (string, bool) {
	lc := &c.list
	if lc.width != width || lc.srcLen > len(rest) {
		return "", false
	}
	tail := rest[lc.srcLen:]
	if tail == "" || strings.Contains(tail, "]:") {
		return "", false
	}
	// If a blank line appeared inside a tight list, tightness may have changed.
	if lc.isTight && (strings.HasPrefix(tail, "\n") || strings.Contains(tail, "\n\n")) {
		return "", false
	}
	tb := []byte(tail)
	doc := mdParser.Parse(text.NewReader(tb), parser.WithContext(parser.NewContext()))
	l, ok := doc.FirstChild().(*ast.List)
	if !ok {
		return "", false
	}
	// The next item's number is a paragraph until its dot arrives: show it,
	// but keep the list open.
	after := l.NextSibling()
	if after != nil && (after.NextSibling() != nil || !undecidedLine(tail[blockLineStart(after, tail):])) {
		return "", false
	}
	// The last item of a loose list looks tight by itself.
	if l.IsOrdered() != lc.ordered || l.Marker != lc.marker || (lc.isTight && !l.IsTight) {
		return "", false
	}
	tailCount := 0
	var lastItem ast.Node
	for it := l.FirstChild(); it != nil; it = it.NextSibling() {
		tailCount++
		lastItem = it
	}
	if tailCount == 0 {
		return "", false
	}
	if lc.ordered {
		newMarkW := len(strconv.Itoa(lc.start+lc.count+tailCount-1)) + 2
		if newMarkW != lc.markW {
			return "", false
		}
	}
	sep := "\n"
	if !lc.isTight {
		sep = "\n\n"
	}
	w := mdWriter{src: tb, srcStr: tail, st: &r.md}
	withAfter := func(out string) string {
		if after == nil {
			return out
		}
		return joinBlocks(out, w.block(after, width))
	}
	if tailCount >= 2 {
		if cut := blockLineStart(lastItem, tail); cut > 0 && cut < len(tail) {
			var add strings.Builder
			idx := lc.start + lc.count
			for it := l.FirstChild(); it != lastItem; it = it.NextSibling() {
				add.WriteString(sep)
				w.writeListItem(&add, it, lc.ordered, idx, lc.markW, "•", sep, width)
				if lc.ordered {
					idx++
				}
				lc.count++
			}
			lc.out += add.String()
			lc.srcLen += cut
			lastStr := w.renderListItem(lastItem, lc.ordered, idx, lc.markW, "•", sep, width)
			return withAfter(lc.out + sep + lastStr), true
		}
	}
	// Render all items in tail (typically 1 item).
	var b strings.Builder
	b.Grow(len(lc.out) + len(sep) + len(tail)*2)
	b.WriteString(lc.out)
	idx := lc.start + lc.count
	for it := l.FirstChild(); it != nil; it = it.NextSibling() {
		b.WriteString(sep)
		w.writeListItem(&b, it, lc.ordered, idx, lc.markW, "•", sep, width)
		if lc.ordered {
			idx++
		}
	}
	return withAfter(b.String()), true
}

// streamTable parses and renders only newly completed rows and the growing
// last line of a top-level GFM table while caching earlier rows.
func (r *renderer) streamTable(c *mdStream, rest string, width int) (string, bool) {
	tc := &c.table
	// A blank line ends a table; link ref defs can affect earlier cells.
	if strings.Contains(rest, "\n\n") || strings.Contains(rest, "]:") {
		*tc = tableCache{}
		return "", false
	}

	// Initialize table header + delimiter once we have at least 2 complete lines.
	if tc.cols == 0 {
		nl1 := strings.IndexByte(rest, '\n')
		if nl1 < 0 {
			return "", false
		}
		headerLine := rest[:nl1]
		if strings.IndexByte(headerLine, '|') < 0 {
			return "", false
		}
		nl2 := strings.IndexByte(rest[nl1+1:], '\n')
		if nl2 < 0 {
			return "", false
		}
		delimLine := rest[nl1+1 : nl1+1+nl2]
		if strings.IndexByte(delimLine, '|') < 0 || strings.IndexByte(delimLine, '-') < 0 {
			return "", false
		}
		headSrc := rest[:nl1+1+nl2+1]
		hb := []byte(headSrc)
		doc := mdParser.Parse(text.NewReader(hb), parser.WithContext(parser.NewContext()))
		tbl, ok := doc.FirstChild().(*east.Table)
		if !ok || tbl.NextSibling() != nil {
			return "", false
		}
		w := mdWriter{src: hb, srcStr: headSrc, st: &r.md}
		hdrRow := tbl.FirstChild()
		if hdrRow == nil {
			return "", false
		}
		hdrCells, hdrWidths := w.parseTableRow(hdrRow, true)
		cols := max(len(tbl.Alignments), len(hdrCells))
		if cols == 0 {
			return "", false
		}
		maxW := make([]int, cols)
		for i, cw := range hdrWidths {
			maxW[i] = cw
		}
		*tc = tableCache{
			width:      width,
			headerLine: headerLine,
			delimLine:  delimLine,
			prefixLen:  len(headSrc),
			alignments: slices.Clone(tbl.Alignments),
			cols:       cols,
			rows:       []tableRowCache{{cells: hdrCells, cellWidths: hdrWidths}},
			maxW:       maxW,
		}
	}

	if tc.prefixLen > len(rest) || !strings.HasPrefix(rest, tc.headerLine+"\n"+tc.delimLine+"\n") {
		*tc = tableCache{}
		return "", false
	}

	// Parse any newly completed body rows (lines terminated by '\n').
	pos := tc.prefixLen
	for pos < len(rest) {
		nl := strings.IndexByte(rest[pos:], '\n')
		if nl < 0 {
			break
		}
		line := rest[pos : pos+nl]
		if !isStreamingTableRow(line) {
			*tc = tableCache{}
			return "", false
		}
		row, ok := r.parseSingleTableBodyRow(tc.headerLine, tc.delimLine, line)
		if !ok {
			*tc = tableCache{}
			return "", false
		}
		if len(row.cells) > tc.cols {
			// Column count grew (shouldn't happen in GFM, but fall back safely).
			*tc = tableCache{}
			return "", false
		}
		tc.rows = append(tc.rows, row)
		for i, cw := range row.cellWidths {
			if cw > tc.maxW[i] {
				tc.maxW[i] = cw
			}
		}
		pos += nl + 1
		tc.prefixLen = pos
	}

	// Parse the growing incomplete trailing line, if any.
	var tailRow *tableRowCache
	if pos < len(rest) {
		tailLine := rest[pos:]
		if !isStreamingTableRow(tailLine) {
			*tc = tableCache{}
			return "", false
		}
		row, ok := r.parseSingleTableBodyRow(tc.headerLine, tc.delimLine, tailLine)
		if !ok || len(row.cells) > tc.cols {
			*tc = tableCache{}
			return "", false
		}
		tailRow = &row
	}

	// Compute column widths for all cached rows + optional tail row.
	widths := make([]int, tc.cols)
	copy(widths, tc.maxW)
	if tailRow != nil {
		for i, cw := range tailRow.cellWidths {
			if cw > widths[i] {
				widths[i] = cw
			}
		}
	}
	fitTableWidths(widths, width)

	w := mdWriter{st: &r.md}
	// Rebuild cached rendered prefix if width or column widths changed.
	if tc.width != width || !slices.Equal(tc.lastWidths, widths) {
		tc.width = width
		tc.lastWidths = widths
		tc.topRule = w.tableRule(widths, "┌", "┬", "┐")
		tc.midRule = w.tableRule(widths, "├", "┼", "┤")
		tc.botRule = w.tableRule(widths, "└", "┴", "┘")
		var b strings.Builder
		b.WriteString(tc.topRule)
		leftBar := w.st.rule.render("│") + " "
		midBar := w.st.rule.render(" │ ")
		rightBar := " " + w.st.rule.render("│")
		for ri := range tc.rows {
			if ri > 0 {
				b.WriteByte('\n')
				b.WriteString(tc.midRule)
			}
			b.WriteByte('\n')
			w.writeTableRow(&b, tc.rows[ri].cells, widths, tc.alignments, leftBar, midBar, rightBar)
		}
		tc.renderedPrefix = b.String()
		tc.renderedCount = len(tc.rows)
	} else if tc.renderedCount < len(tc.rows) {
		// Append only the newly completed rows to renderedPrefix!
		var b strings.Builder
		b.WriteString(tc.renderedPrefix)
		leftBar := w.st.rule.render("│") + " "
		midBar := w.st.rule.render(" │ ")
		rightBar := " " + w.st.rule.render("│")
		for ri := tc.renderedCount; ri < len(tc.rows); ri++ {
			b.WriteByte('\n')
			b.WriteString(tc.midRule)
			b.WriteByte('\n')
			w.writeTableRow(&b, tc.rows[ri].cells, widths, tc.alignments, leftBar, midBar, rightBar)
		}
		tc.renderedPrefix = b.String()
		tc.renderedCount = len(tc.rows)
	}

	var out strings.Builder
	out.Grow(len(tc.renderedPrefix) + len(tc.botRule) + 256)
	out.WriteString(tc.renderedPrefix)
	if tailRow != nil {
		leftBar := w.st.rule.render("│") + " "
		midBar := w.st.rule.render(" │ ")
		rightBar := " " + w.st.rule.render("│")
		out.WriteByte('\n')
		out.WriteString(tc.midRule)
		out.WriteByte('\n')
		w.writeTableRow(&out, tailRow.cells, widths, tc.alignments, leftBar, midBar, rightBar)
	}
	out.WriteByte('\n')
	out.WriteString(tc.botRule)
	return out.String(), true
}

func isStreamingTableRow(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" || trimmed == "\r" {
		return false
	}
	switch trimmed[0] {
	case '#', '>', '`', '~':
		return false
	}
	return true
}

func (r *renderer) parseSingleTableBodyRow(headerLine, delimLine, rowLine string) (tableRowCache, bool) {
	mini := headerLine + "\n" + delimLine + "\n" + rowLine + "\n"
	mb := []byte(mini)
	doc := mdParser.Parse(text.NewReader(mb), parser.WithContext(parser.NewContext()))
	tbl, ok := doc.FirstChild().(*east.Table)
	if !ok || tbl.NextSibling() != nil {
		return tableRowCache{}, false
	}
	hdr := tbl.FirstChild()
	if hdr == nil || hdr.NextSibling() == nil || hdr.NextSibling().NextSibling() != nil {
		return tableRowCache{}, false
	}
	w := mdWriter{src: mb, srcStr: mini, st: &r.md}
	cells, widths := w.parseTableRow(hdr.NextSibling(), false)
	return tableRowCache{cells: cells, cellWidths: widths}, true
}

func joinBlocks(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n\n" + b
}

// lastBlockStartOf returns where in src the line that starts doc's last
// top-level block begins, or 0 when the blocks before it are not settled: it
// is the only block, or the line that starts it is still too short to tell
// what it is.
func lastBlockStartOf(doc ast.Node, src string) int {
	last := doc.LastChild()
	if last == nil || last == doc.FirstChild() {
		return 0
	}
	cut := blockLineStart(last, src)
	if cut <= 0 || undecidedLine(src[cut:]) {
		return 0
	}
	return cut
}

// blockLineStart returns where the line that starts n begins. Text inside n
// does not tell: that of a list item or quote that opens with a code fence
// starts after the fence.
func blockLineStart(n ast.Node, src string) int {
	off := n.Pos()
	if _, ok := n.(*east.Table); ok && n.HasChildren() {
		// A table's own position is that of any text right above it.
		off = n.FirstChild().Pos()
	}
	if off < 0 {
		off = firstSegment(n)
	}
	if off <= 0 {
		return 0
	}
	return strings.LastIndexByte(src[:min(off, len(src))], '\n') + 1
}

// undecidedLine reports whether s is an unfinished line that what comes next
// can still turn into another kind of block, one that may belong to the block
// before it: "1" into a list item, "***" into bold text, an opening fence
// into inline code.
func undecidedLine(s string) bool {
	if strings.IndexByte(s, '\n') >= 0 {
		return false
	}
	t := strings.TrimLeft(s, " ")
	return strings.HasPrefix(t, "```") || strings.Trim(t, "0123456789.)-+*_=#>|:`~ \t") == ""
}

// firstSegment is the smallest source offset any part of n records, or -1.
func firstSegment(n ast.Node) int {
	best := -1
	_ = ast.Walk(n, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		off := -1
		if n.Type() == ast.TypeBlock && n.Lines().Len() > 0 {
			off = n.Lines().At(0).Start
		} else if t, ok := n.(*ast.Text); ok {
			off = t.Segment.Start
		}
		if off >= 0 && (best < 0 || off < best) {
			best = off
		}
		return ast.WalkContinue, nil
	})
	return best
}

// mdBlocks parses src and renders its top-level blocks, a blank line apart.
// A code cache is given only for the block still streaming.
func (r *renderer) mdBlocks(src string, width int, code *codeCache) string {
	b := []byte(src)
	doc := mdParser.Parse(text.NewReader(b), parser.WithContext(parser.NewContext()))
	w := mdWriter{src: b, srcStr: src, st: &r.md, code: code, cellBuf: r.cellBuf}
	if code == nil {
		w.codes = r.codes
	}
	out := w.children(doc, width, "\n\n")
	r.cellBuf = w.cellBuf
	return out
}

type mdWriter struct {
	src     []byte
	srcStr  string
	st      *mdStyles
	code    *codeCache        // nil unless streaming
	codes   map[string]string // where finished code blocks are kept for copying
	cellBuf []cell            // scratch buffer reused across inline blocks
}

// children renders each block child of n and joins them with sep.
func (w *mdWriter) children(n ast.Node, width int, sep string) string {
	first := n.FirstChild()
	if first == nil {
		return ""
	}
	if first.NextSibling() == nil {
		return w.block(first, width)
	}
	var b strings.Builder
	wrote := false
	for c := first; c != nil; c = c.NextSibling() {
		if s := w.block(c, width); s != "" {
			if wrote {
				b.WriteString(sep)
			}
			b.WriteString(s)
			wrote = true
		}
	}
	return b.String()
}

func (w *mdWriter) block(n ast.Node, width int) string {
	switch n := n.(type) {
	case *ast.Paragraph, *ast.TextBlock:
		return w.wrapInline(n, mdStyle{}, width)
	case *ast.Heading:
		st := w.st.h3
		switch n.Level {
		case 1:
			st = w.st.h1
		case 2:
			st = w.st.h2
		}
		return w.wrapInline(n, st, width)
	case *ast.ThematicBreak:
		return w.st.rule.render(strings.Repeat("─", width))
	case *ast.FencedCodeBlock:
		return w.codeBlock(n.Lines(), string(n.Language(w.src)), width)
	case *ast.CodeBlock, *ast.HTMLBlock:
		return w.codeBlock(n.Lines(), "", width)
	case *ast.Blockquote:
		inner := w.children(n, width-2, "\n\n")
		bar := w.st.quote.render("│") + " "
		var b strings.Builder
		b.Grow(len(inner) + (strings.Count(inner, "\n")+1)*len(bar))
		for i := 0; ; {
			nl := strings.IndexByte(inner[i:], '\n')
			b.WriteString(bar)
			if nl < 0 {
				b.WriteString(inner[i:])
				break
			}
			b.WriteString(inner[i : i+nl+1])
			i += nl + 1
		}
		return b.String()
	case *ast.List:
		return w.list(n, width)
	case *east.Table:
		return w.table(n, width)
	}
	// Unknown blocks (an extension's) still show their text.
	if n.Type() == ast.TypeBlock && n.Lines().Len() > 0 {
		return w.codeBlock(n.Lines(), "", width)
	}
	return w.children(n, width, "\n\n")
}

// codeBlock draws code on a tinted panel, highlighted when its fence names a
// language we highlight. It keeps its line breaks; a line too long for the
// screen is cut into rows rather than reflowed.
func (w *mdWriter) codeBlock(lines *text.Segments, lang string, width int) string {
	n := lines.Len()
	if n == 0 {
		return ""
	}
	var raw string
	if n == 1 {
		seg := lines.At(0)
		if seg.Padding == 0 {
			raw = w.srcStr[seg.Start:seg.Stop]
		} else {
			raw = spaces(seg.Padding) + w.srcStr[seg.Start:seg.Stop]
		}
	} else {
		// Fast check if segments are contiguous in srcStr (almost always true
		// for top-level fenced code blocks) with no tab-expansion padding.
		first := lines.At(0)
		last := lines.At(n - 1)
		contiguous := first.Padding == 0
		expect := first.Stop
		for i := 1; contiguous && i < n; i++ {
			seg := lines.At(i)
			if seg.Padding != 0 || seg.Start != expect {
				contiguous = false
				break
			}
			expect = seg.Stop
		}
		if contiguous {
			raw = w.srcStr[first.Start:last.Stop]
		} else {
			var b strings.Builder
			b.Grow(max(last.Stop-first.Start, 0))
			for i := range n {
				seg := lines.At(i)
				if seg.Padding > 0 {
					writeSpaces(&b, seg.Padding)
				}
				b.WriteString(w.srcStr[seg.Start:seg.Stop])
			}
			raw = b.String()
		}
	}
	return w.renderCodeBlockString(raw, lang, width)
}

func (w *mdWriter) renderCodeBlockString(raw, lang string, width int) string {
	source := strings.TrimRight(raw, "\r\n ")
	if source == "" {
		return ""
	}
	const padX = 2
	bg := w.st.codeBg
	top := bg.render(spaces(width))
	if width >= len(copyLabel)+2*padX {
		top = bg.render(spaces(width-len(copyLabel)-1)) + w.st.quoteOnCodeBg.render(copyLabel) + w.st.codeBgSpace
	}
	bottom := bg.render(spaces(width))

	// Streaming path: cache rendered rows of complete lines and only lex/render
	// newly completed lines (when safe) plus the current tail line.
	if w.code != nil {
		var headRows, tailRows []string
		nl := strings.LastIndexByte(source, '\n')
		if nl < 0 {
			tailRows, _ = renderCodeLines(expandTabs(source, 4), lang, width, w.st, false)
		} else {
			head, tail := source[:nl+1], source[nl+1:]
			c := w.code
			switch {
			case c.lang == lang && c.width == width && c.head == head:
				headRows = c.rows
			case c.lang == lang && c.width == width && c.multilineSafe && strings.HasPrefix(head, c.head):
				delta := head[len(c.head):]
				if isMultilineSafe(delta, lang) {
					addRows, _ := renderCodeLines(expandTabs(delta[:len(delta)-1], 4), lang, width, w.st, false)
					c.rows = append(c.rows, addRows...)
					c.head = head
					headRows = c.rows
				} else {
					rows, _ := renderCodeLines(expandTabs(head[:len(head)-1], 4), lang, width, w.st, false)
					c.head, c.rows, c.multilineSafe = head, rows, false
					headRows = rows
				}
			default:
				rows, _ := renderCodeLines(expandTabs(head[:len(head)-1], 4), lang, width, w.st, false)
				c.lang, c.width, c.head, c.rows = lang, width, head, rows
				c.multilineSafe = isMultilineSafe(head, lang)
				headRows = rows
			}
			tailRows, _ = renderCodeLines(expandTabs(tail, 4), lang, width, w.st, false)
		}
		totalLen := len(top) + len(bottom) + 2
		for _, r := range headRows {
			totalLen += len(r) + 1
		}
		for _, r := range tailRows {
			totalLen += len(r) + 1
		}
		var out strings.Builder
		out.Grow(totalLen)
		out.WriteString(top)
		for _, r := range headRows {
			out.WriteByte('\n')
			out.WriteString(r)
		}
		for _, r := range tailRows {
			out.WriteByte('\n')
			out.WriteString(r)
		}
		out.WriteByte('\n')
		out.WriteString(bottom)
		return out.String()
	}

	// Whole-block path: render directly from tokens into wrapped rows.
	code := expandTabs(source, 4)
	rows, plain := renderCodeLines(code, lang, width, w.st, w.codes != nil)
	if w.codes != nil {
		w.codes[codeKey(plain)] = source
	}
	totalLen := len(top) + len(bottom) + 2
	for _, r := range rows {
		totalLen += len(r) + 1
	}
	var out strings.Builder
	out.Grow(totalLen)
	out.WriteString(top)
	for _, r := range rows {
		out.WriteByte('\n')
		out.WriteString(r)
	}
	out.WriteByte('\n')
	out.WriteString(bottom)
	return out.String()
}

// isMultilineSafe reports whether lexing s line-by-line produces the exact
// same tokens as lexing it as part of a multi-line file. Only lexers we
// control and know to be stateless across lines (plain text, diff, and Go
// without raw strings or block comments) qualify; chroma's stateful lexers
// (CSS, HTML, YAML, Ruby, SQL, Bash, etc.) always re-lex complete lines whole.
func isMultilineSafe(s, lang string) bool {
	if lang == "" || isDiffLang(lang) {
		return true
	}
	if isGoLang(lang) {
		return strings.IndexByte(s, '`') < 0 && !strings.Contains(s, "/*") && !strings.Contains(s, "*/")
	}
	return false
}

// renderCodeLines highlights code and formats each wrapped line as a full-width
// tinted code-panel row directly from lexed tokens without building [][]cell.
func renderCodeLines(code, lang string, width int, st *mdStyles, wantPlain bool) (rows []string, plain []string) {
	const padX = 2
	innerW := max(width-2*padX, 1)
	bgSeq := st.codeBg.openSeq()
	pad2 := st.codeBgPad2

	expectedNewlines := strings.Count(code, "\n")
	seenNewlines := 0
	lineCount := expectedNewlines + 1
	rows = make([]string, 0, lineCount)
	if wantPlain {
		plain = make([]string, 0, lineCount)
	}

	var rowBuf strings.Builder
	var plainBuf strings.Builder
	col := 0
	var curStyle *mdStyle
	inRun := false

	startRow := func() {
		rowBuf.Reset()
		rowBuf.WriteString(pad2)
		if wantPlain {
			plainBuf.Reset()
		}
		col = 0
		curStyle = nil
		inRun = false
	}
	closeRun := func() {
		if inRun {
			rowBuf.WriteString("\x1b[m")
			inRun = false
			curStyle = nil
		}
	}
	finishRow := func() {
		closeRun()
		if right := width - padX - col; right > 0 {
			rowBuf.WriteString(bgSeq)
			writeSpaces(&rowBuf, right)
			rowBuf.WriteString("\x1b[m")
		}
		rows = append(rows, rowBuf.String())
		if wantPlain {
			plain = append(plain, plainBuf.String())
		}
	}
	ensureStyle := func(style *mdStyle) {
		if inRun && curStyle == style {
			return
		}
		closeRun()
		rowBuf.WriteString(st.codeBgSeqFor(style))
		curStyle = style
		inRun = true
	}

	startRow()
	lineEmpty := true
	lexTokens(code, lang, st, func(s string, style *mdStyle) {
		for len(s) > 0 {
			if s[0] == '\n' {
				finishRow()
				startRow()
				lineEmpty = true
				seenNewlines++
				s = s[1:]
				continue
			}
			lineEmpty = false
			// Fast path: scan a run of ASCII bytes that fit on the current row.
			if s[0] < 0x80 {
				room := innerW - col
				if room <= 0 {
					finishRow()
					startRow()
					room = innerW
				}
				limit := min(len(s), room)
				n := 0
				for n < limit && s[n] < 0x80 && s[n] != '\n' {
					n++
				}
				if n > 0 {
					chunk := s[:n]
					ensureStyle(style)
					rowBuf.WriteString(chunk)
					if wantPlain {
						plainBuf.WriteString(chunk)
					}
					col += n
					s = s[n:]
					continue
				}
			}
			// Non-ASCII grapheme cluster.
			g, rest, gw, _ := uniseg.FirstGraphemeClusterInString(s, -1)
			if col+gw > innerW && col > 0 {
				finishRow()
				startRow()
			}
			ensureStyle(style)
			rowBuf.WriteString(g)
			if wantPlain {
				plainBuf.WriteString(g)
			}
			col += gw
			s = rest
		}
	})
	// Some chroma lexers append a trailing newline of their own (EnsureNL)
	// when code does not already end with one; drop only that synthetic empty
	// trailing line, never real blank lines present in code.
	if len(rows) == 0 || !lineEmpty || seenNewlines <= expectedNewlines {
		finishRow()
	}
	return rows, plain
}

// copyLabel sits at the right of a code block's top row; clicking it
// copies the block.
const copyLabel = "[copy]"

// codeKey identifies a code block by its rows as drawn, with the padding
// (and whatever indents the block on screen) trimmed, so a click on the
// drawn block can find the source it came from.
func codeKey(rows []string) string {
	var b strings.Builder
	for i, r := range rows {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimSpace(r))
	}
	return b.String()
}

// panelSeq is the escape sequence that opens a code block's tint; every
// row of a panel carries it and no other text does.
func (r *renderer) panelSeq() string {
	return r.md.codeBg.openSeq()
}

// copyLabelAt reports whether raw, a rendered transcript line, is the top
// row of a code block, and the columns its copy label spans.
func (r *renderer) copyLabelAt(raw string) (start, end int, ok bool) {
	if !strings.Contains(raw, r.panelSeq()) {
		return 0, 0, false
	}
	// The viewport may pad the row, so find the label rather than
	// counting from the end.
	plain := ansi.Strip(raw)
	i := strings.LastIndex(plain, copyLabel)
	if i < 0 || strings.TrimSpace(plain[i+len(copyLabel):]) != "" {
		return 0, 0, false
	}
	start = ansi.StringWidth(plain[:i])
	end = start + len(copyLabel)
	// Only the gutter may sit before the label: the rest of the row is tint.
	if strings.TrimSpace(ansi.Cut(plain, r.gutterWidth(iconReply), start)) != "" {
		return 0, 0, false
	}
	return start, end, true
}

// codeAt returns the source of the code block whose copy label is at
// (line, col) of the content that line(i) reads, n lines long.
func (r *renderer) codeAt(line func(int) string, n, i, col int) (string, bool) {
	if i < 0 || i >= n {
		return "", false
	}
	start, end, ok := r.copyLabelAt(line(i))
	if !ok || col < start || col >= end {
		return "", false
	}
	seq := r.panelSeq()
	var rows []string
	for j := i + 1; j < n && strings.Contains(line(j), seq); j++ {
		rows = append(rows, ansi.Strip(line(j)))
	}
	if len(rows) == 0 {
		return "", false
	}
	src, ok := r.codes[codeKey(rows[:len(rows)-1])] // the last row is padding
	return src, ok
}

// token is the style for a chroma token type: a handful of colors, not a
// chroma theme, so code reads like the rest of the transcript.
func (st *mdStyles) token(t chroma.TokenType) *mdStyle {
	switch {
	case t == chroma.NameFunction || t == chroma.NameFunctionMagic:
		return &st.syn.fn
	case t == chroma.KeywordType || t == chroma.NameBuiltin || t == chroma.NameClass:
		return &st.syn.typ
	case t == chroma.GenericInserted:
		return &st.syn.ins
	case t == chroma.GenericDeleted:
		return &st.syn.del
	case t == chroma.GenericHeading || t == chroma.GenericSubheading:
		return &st.syn.head
	case t.InCategory(chroma.Comment):
		if t.InSubCategory(chroma.CommentPreproc) {
			return &st.syn.keyword
		}
		return &st.syn.comment
	case t.InCategory(chroma.Keyword), t == chroma.OperatorWord:
		return &st.syn.keyword
	case t.InSubCategory(chroma.LiteralString):
		return &st.syn.str
	case t.InSubCategory(chroma.LiteralNumber), t == chroma.KeywordConstant:
		return &st.syn.num
	}
	return &st.codeBlock
}

// hardWrapCells cuts a line of code into rows of at most width cells.
func hardWrapCells(cs []cell, width int) [][]cell {
	width = max(width, 1)
	var rows [][]cell
	start, w := 0, 0
	for i, c := range cs {
		if w+c.w > width && w > 0 {
			rows = append(rows, cs[start:i])
			start, w = i, 0
		}
		w += c.w
	}
	rows = append(rows, cs[start:])
	return rows
}

var listBullets = [3]string{"•", "◦", "▪"}

func (w *mdWriter) list(l *ast.List, width int) string {
	n, last := 0, l.Start
	for c := l.FirstChild(); c != nil; c = c.NextSibling() {
		n++
	}
	ordered := l.IsOrdered()
	if ordered {
		last += n - 1
	}
	markW := 2
	if ordered {
		markW = len(strconv.Itoa(last)) + 2
	}
	sep := "\n"
	if !l.IsTight {
		sep = "\n\n"
	}
	bullet := listBullets[listDepth(l)%3]
	var b strings.Builder
	i := l.Start
	first := true
	for c := l.FirstChild(); c != nil; c = c.NextSibling() {
		if !first {
			b.WriteString(sep)
		}
		first = false
		w.writeListItem(&b, c, ordered, i, markW, bullet, sep, width)
		if ordered {
			i++
		}
	}
	return b.String()
}

func (w *mdWriter) renderListItem(item ast.Node, ordered bool, idx, markW int, bullet, sep string, width int) string {
	var b strings.Builder
	w.writeListItem(&b, item, ordered, idx, markW, bullet, sep, width)
	return b.String()
}

func (w *mdWriter) writeListItem(b *strings.Builder, item ast.Node, ordered bool, idx, markW int, bullet, sep string, width int) {
	body := w.children(item, width-markW, sep)
	if ordered {
		num := strconv.Itoa(idx)
		writeSpaces(b, markW-2-len(num))
		b.WriteString(num)
		b.WriteString(". ")
	} else {
		b.WriteString(bullet)
		b.WriteByte(' ')
	}
	nl := strings.IndexByte(body, '\n')
	if nl < 0 {
		b.WriteString(body)
		return
	}
	b.WriteString(body[:nl])
	pad := spaces(markW)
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
}

func listDepth(n ast.Node) int {
	d := 0
	for p := n.Parent(); p != nil; p = p.Parent() {
		if _, ok := p.(*ast.List); ok {
			d++
		}
	}
	return d
}

type tableCell struct {
	start, end int // slice bounds in cellArena
	w          int
	hasBR      bool
}

type cellSpan struct {
	cells []cell
	w     int
}

type tableRowScratch struct {
	colStart []int
	colLen   []int
	spans    []cellSpan
}

var tableArenaPool = sync.Pool{
	New: func() any {
		s := make([]cell, 0, 512)
		return &s
	},
}

// table draws a GFM table in a box with a rule between rows, narrowing the
// widest columns (and wrapping their cells) until it fits.
func (w *mdWriter) table(t *east.Table, width int) string {
	cols := len(t.Alignments)
	arenaPtr := tableArenaPool.Get().(*[]cell)
	cellArena := (*arenaPtr)[:0]
	defer func() {
		if cap(cellArena) <= 65536 {
			clear(cellArena)
			*arenaPtr = cellArena[:0]
			tableArenaPool.Put(arenaPtr)
		}
	}()
	cells := make([]tableCell, 0, 64)
	rowStarts := make([]int, 0, 32)
	header := 0
	rowIdx := 0
	for r := t.FirstChild(); r != nil; r = r.NextSibling() {
		if _, ok := r.(*east.TableHeader); ok {
			header = 1
		}
		var st mdStyle
		if header == 1 && rowIdx == 0 {
			st = w.st.bold
		}
		rowStarts = append(rowStarts, len(cells))
		colCount := 0
		for c := r.FirstChild(); c != nil; c = c.NextSibling() {
			start := len(cellArena)
			cellArena = w.collectCells(cellArena, c, st)
			end := len(cellArena)
			cw, hasBR := cellsWidthAndBR(cellArena[start:end])
			cells = append(cells, tableCell{start: start, end: end, w: cw, hasBR: hasBR})
			colCount++
		}
		cols = max(cols, colCount)
		rowIdx++
	}
	rowStarts = append(rowStarts, len(cells))
	numRows := len(rowStarts) - 1
	if cols == 0 {
		return ""
	}
	widths := make([]int, cols)
	for ri := range numRows {
		rs, re := rowStarts[ri], rowStarts[ri+1]
		for ci := rs; ci < re; ci++ {
			col := ci - rs
			if cells[ci].w > widths[col] {
				widths[col] = cells[ci].w
			}
		}
	}
	fitTableWidths(widths, width)

	topRule := w.tableRule(widths, "┌", "┬", "┐")
	midRule := w.tableRule(widths, "├", "┼", "┤")
	botRule := w.tableRule(widths, "└", "┴", "┘")
	leftBar := w.st.rule.render("│") + " "
	midBar := w.st.rule.render(" │ ")
	rightBar := " " + w.st.rule.render("│")

	var out strings.Builder
	out.Grow(numRows * (len(topRule) * 2))
	out.WriteString(topRule)
	scratch := tableRowScratch{
		colStart: make([]int, cols),
		colLen:   make([]int, cols),
		spans:    make([]cellSpan, 0, cols*2),
	}
	for ri := range numRows {
		out.WriteByte('\n')
		rs, re := rowStarts[ri], rowStarts[ri+1]
		writeArenaTableRow(&out, cellArena, cells[rs:re], widths, t.Alignments, leftBar, midBar, rightBar, &scratch)
		// A rule under every row, not just the header: a wrapped cell
		// otherwise reads as rows of its own.
		if ri < numRows-1 {
			out.WriteByte('\n')
			out.WriteString(midRule)
		}
	}
	out.WriteByte('\n')
	out.WriteString(botRule)
	return out.String()
}

func cellsWidthAndBR(cs []cell) (int, bool) {
	w, line := 0, 0
	hasBR := false
	for _, c := range cs {
		if c.br {
			hasBR = true
			w, line = max(w, line), 0
			continue
		}
		line += c.w
	}
	return max(w, line), hasBR
}

func writeArenaTableRow(b *strings.Builder, arena []cell, row []tableCell, widths []int, alignments []east.Alignment, leftBar, midBar, rightBar string, sc *tableRowScratch) {
	cols := len(widths)
	sc.spans = sc.spans[:0]
	height := 1
	for i := range cols {
		sc.colStart[i] = len(sc.spans)
		if i >= len(row) {
			sc.spans = append(sc.spans, cellSpan{})
			sc.colLen[i] = 1
			continue
		}
		tc := row[i]
		cs := arena[tc.start:tc.end]
		if len(cs) == 0 {
			sc.spans = append(sc.spans, cellSpan{})
			sc.colLen[i] = 1
			continue
		}
		if !tc.hasBR && tc.w <= widths[i] {
			end := len(cs)
			cw := tc.w
			for end > 0 && cs[end-1].space {
				cw -= cs[end-1].w
				end--
			}
			// Also trim leading spaces just as forEachWrappedLine does when lineW == 0.
			start := 0
			for start < end && cs[start].space {
				cw -= cs[start].w
				start++
			}
			sc.spans = append(sc.spans, cellSpan{cells: cs[start:end], w: cw})
			sc.colLen[i] = 1
			continue
		}
		forEachWrappedLine(cs, widths[i], func(line []cell, lineW int) {
			sc.spans = append(sc.spans, cellSpan{cells: line, w: lineW})
		})
		n := len(sc.spans) - sc.colStart[i]
		sc.colLen[i] = n
		height = max(height, n)
	}
	for h := range height {
		if h > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(leftBar)
		for i := range cols {
			if i > 0 {
				b.WriteString(midBar)
			}
			var sp cellSpan
			if h < sc.colLen[i] {
				sp = sc.spans[sc.colStart[i]+h]
			}
			align := east.AlignLeft
			if i < len(alignments) {
				align = alignments[i]
			}
			writeAlignedCells(b, sp.cells, sp.w, widths[i], align)
		}
		b.WriteString(rightBar)
	}
}

func (w *mdWriter) parseTableRow(r ast.Node, isHeader bool) ([][]cell, []int) {
	var row [][]cell
	var ws []int
	var st mdStyle
	if isHeader {
		st = w.st.bold
	}
	for c := r.FirstChild(); c != nil; c = c.NextSibling() {
		cs := w.cellsCopy(c, st)
		row = append(row, cs)
		ws = append(ws, cellsWidth(cs))
	}
	return row, ws
}

func fitTableWidths(widths []int, width int) {
	cols := len(widths)
	avail := width - 3*(cols-1) - 4 // separators and the outer border
	total := sum(widths)
	for total > avail {
		wi := 0
		for i, cw := range widths {
			if cw > widths[wi] {
				wi = i
			}
		}
		if widths[wi] <= 3 {
			break
		}
		widths[wi]--
		total--
	}
}

var ruleDashBuf = strings.Repeat("─", 256)

func writeDashes(b *strings.Builder, n int) {
	for n > 256 {
		b.WriteString(ruleDashBuf)
		n -= 256
	}
	if n > 0 {
		b.WriteString(ruleDashBuf[:n*len("─")])
	}
}

func (w *mdWriter) tableRule(widths []int, l, mid, r string) string {
	var b strings.Builder
	b.Grow((sum(widths) + 3*len(widths) + 4) * len("─"))
	b.WriteString(l)
	b.WriteString("─")
	for i, cw := range widths {
		if i > 0 {
			b.WriteString("─")
			b.WriteString(mid)
			b.WriteString("─")
		}
		writeDashes(&b, cw)
	}
	b.WriteString("─")
	b.WriteString(r)
	return w.st.rule.render(b.String())
}

func (w *mdWriter) writeTableRow(b *strings.Builder, row [][]cell, widths []int, alignments []east.Alignment, leftBar, midBar, rightBar string) {
	cols := len(widths)
	colStart := make([]int, cols)
	colLen := make([]int, cols)
	spans := make([]cellSpan, 0, cols*2)
	height := 1
	for i := range cols {
		colStart[i] = len(spans)
		var c []cell
		if i < len(row) {
			c = row[i]
		}
		forEachWrappedLine(c, widths[i], func(line []cell, lineW int) {
			spans = append(spans, cellSpan{cells: line, w: lineW})
		})
		n := len(spans) - colStart[i]
		colLen[i] = n
		height = max(height, n)
	}
	for h := range height {
		if h > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(leftBar)
		for i := range cols {
			if i > 0 {
				b.WriteString(midBar)
			}
			var sp cellSpan
			if h < colLen[i] {
				sp = spans[colStart[i]+h]
			}
			align := east.AlignLeft
			if i < len(alignments) {
				align = alignments[i]
			}
			writeAlignedCells(b, sp.cells, sp.w, widths[i], align)
		}
		b.WriteString(rightBar)
	}
}

func sum(xs []int) int {
	t := 0
	for _, x := range xs {
		t += x
	}
	return t
}

func writeAlignedCells(b *strings.Builder, cs []cell, sw, width int, a east.Alignment) {
	gap := max(0, width-sw)
	switch a {
	case east.AlignRight:
		writeSpaces(b, gap)
		writeCells(b, cs, mdStyle{})
	case east.AlignCenter:
		l := gap / 2
		writeSpaces(b, l)
		writeCells(b, cs, mdStyle{})
		writeSpaces(b, gap-l)
	default:
		writeCells(b, cs, mdStyle{})
		writeSpaces(b, gap)
	}
}

// A cell is one grapheme of inline text with its style; inline text is
// flattened to cells so wrapping can break anywhere without splitting an
// escape sequence, and every output line carries its own styling.
type cell struct {
	g     string
	w     int
	st    *mdStyle
	space bool
	br    bool // a hard line break
}

func (w *mdWriter) wrapInline(n ast.Node, base mdStyle, width int) string {
	if out, ok := w.wrapPlainASCII(n, base, width); ok {
		return out
	}
	cs := w.cellsScratch(n, base)
	return wrapCellsJoined(cs, width)
}

// wrapPlainASCII word-wraps an inline node whose children are all ASCII *ast.Text
// nodes with no hard line breaks, avoiding per-character []cell allocation.
func (w *mdWriter) wrapPlainASCII(n ast.Node, base mdStyle, width int) (string, bool) {
	totalBytes := 0
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		t, ok := c.(*ast.Text)
		if !ok || t.HardLineBreak() {
			return "", false
		}
		seg := t.Segment
		if seg.Padding != 0 {
			return "", false
		}
		s := w.srcStr[seg.Start:seg.Stop]
		for i := 0; i < len(s); i++ {
			if s[i] >= 0x80 {
				return "", false
			}
		}
		totalBytes += len(s)
		if t.SoftLineBreak() {
			totalBytes++
		}
	}
	width = max(width, 1)
	seq := base.openSeq()
	var b strings.Builder
	b.Grow(totalBytes + 32)
	lineW := 0
	pendingSpaces := 0
	firstLine := true
	lineOpened := false

	openLine := func() {
		if !lineOpened {
			if !firstLine {
				b.WriteByte('\n')
			}
			firstLine = false
			if seq != "" {
				b.WriteString(seq)
			}
			lineOpened = true
		}
	}
	flushLine := func() {
		if lineOpened {
			if seq != "" {
				b.WriteString("\x1b[m")
			}
			lineOpened = false
		} else {
			if !firstLine {
				b.WriteByte('\n')
			}
			firstLine = false
		}
		lineW = 0
		pendingSpaces = 0
	}
	emitWord := func(word string) {
		if len(word) == 0 {
			return
		}
		if lineW > 0 && lineW+pendingSpaces+len(word) > width {
			flushLine()
		} else if lineW > 0 && pendingSpaces > 0 {
			openLine()
			writeSpaces(&b, pendingSpaces)
			lineW += pendingSpaces
		}
		pendingSpaces = 0
		for len(word) > 0 {
			room := width - lineW
			if room <= 0 && lineW > 0 {
				flushLine()
				room = width
			}
			take := min(len(word), room)
			openLine()
			b.WriteString(word[:take])
			lineW += take
			word = word[take:]
		}
	}
	emitSpace := func() {
		if lineW > 0 {
			pendingSpaces++
		}
	}

	// Process each Text segment (merging a word split across consecutive Text
	// nodes without a soft break, just as collectCells does).
	var wordBuf strings.Builder
	flushWord := func() {
		if wordBuf.Len() > 0 {
			emitWord(wordBuf.String())
			wordBuf.Reset()
		}
	}
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		t := c.(*ast.Text)
		seg := t.Segment
		if seg.Padding != 0 {
			return "", false
		}
		s := w.srcStr[seg.Start:seg.Stop]
		for i := 0; i < len(s); {
			if isASCIIInlineSpace(s[i]) {
				flushWord()
				for i < len(s) && isASCIIInlineSpace(s[i]) {
					emitSpace()
					i++
				}
				continue
			}
			j := i
			for j < len(s) && !isASCIIInlineSpace(s[j]) {
				j++
			}
			// If this word hits the end of the segment and the next sibling is
			// another Text with no soft break, buffer it so the word stays whole.
			if j == len(s) && !t.SoftLineBreak() && c.NextSibling() != nil {
				wordBuf.WriteString(s[i:j])
			} else if wordBuf.Len() > 0 {
				wordBuf.WriteString(s[i:j])
				flushWord()
			} else {
				emitWord(s[i:j])
			}
			i = j
		}
		if t.SoftLineBreak() {
			flushWord()
			emitSpace()
		}
	}
	flushWord()
	if lineOpened {
		if seq != "" {
			b.WriteString("\x1b[m")
		}
	}
	return b.String(), true
}

func isASCIIInlineSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func (w *mdWriter) cellsCopy(n ast.Node, base mdStyle) []cell {
	return w.collectCells(nil, n, base)
}

func (w *mdWriter) cellsScratch(n ast.Node, base mdStyle) []cell {
	w.cellBuf = w.collectCells(w.cellBuf[:0], n, base)
	return w.cellBuf
}

// collectCells flattens n's inline children into out, styled on top of base.
func (w *mdWriter) collectCells(out []cell, n ast.Node, base mdStyle) []cell {
	var walk func(n ast.Node, st mdStyle, stPtr *mdStyle)
	add := func(s string, p *mdStyle) {
		for len(s) > 0 {
			c := s[0]
			if c < 0x80 {
				if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
					out = append(out, cell{g: " ", w: 1, st: p, space: true})
				} else {
					out = append(out, cell{g: s[:1], w: 1, st: p})
				}
				s = s[1:]
				continue
			}
			g, rest, gw, _ := uniseg.FirstGraphemeClusterInString(s, -1)
			out = append(out, cell{g: g, w: gw, st: p})
			s = rest
		}
	}
	derived := func(over, base mdStyle, basePtr *mdStyle, plainPtr *mdStyle) (mdStyle, *mdStyle) {
		if base.isEmpty() && plainPtr != nil {
			return *plainPtr, plainPtr
		}
		comb := over.on(base)
		return comb, &comb
	}
	walk = func(n ast.Node, st mdStyle, stPtr *mdStyle) {
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			switch c := c.(type) {
			case *ast.Text:
				seg := c.Segment
				if seg.Padding > 0 {
					add(spaces(seg.Padding), stPtr)
				}
				add(w.srcStr[seg.Start:seg.Stop], stPtr)
				switch {
				case c.HardLineBreak():
					out = append(out, cell{br: true})
				case c.SoftLineBreak():
					out = append(out, cell{g: " ", w: 1, st: stPtr, space: true})
				}
			case *ast.String:
				add(string(c.Value), stPtr)
			case *ast.CodeSpan:
				_, cp := derived(w.st.code, st, stPtr, &w.st.code)
				for t := c.FirstChild(); t != nil; t = t.NextSibling() {
					if t, ok := t.(*ast.Text); ok {
						seg := t.Segment
						if seg.Padding > 0 {
							add(spaces(seg.Padding), cp)
						}
						add(w.srcStr[seg.Start:seg.Stop], cp)
					}
				}
			case *ast.Emphasis:
				if c.Level >= 2 {
					ns, np := derived(w.st.bold, st, stPtr, &w.st.bold)
					walk(c, ns, np)
				} else {
					ns, np := derived(w.st.italic, st, stPtr, &w.st.italic)
					walk(c, ns, np)
				}
			case *east.Strikethrough:
				ns, np := derived(w.st.strike, st, stPtr, &w.st.strike)
				walk(c, ns, np)
			case *ast.Link:
				ns, np := derived(w.st.link, st, stPtr, &w.st.link)
				walk(c, ns, np)
				if dest := string(c.Destination); dest != "" && dest != plainText(c, w.src) {
					add(" (", &w.st.quote)
					add(dest, &w.st.quote)
					add(")", &w.st.quote)
				}
			case *ast.AutoLink:
				_, lp := derived(w.st.link, st, stPtr, &w.st.link)
				add(string(c.Label(w.src)), lp)
			case *ast.Image:
				add("[image: ", &w.st.quote)
				ns, np := derived(w.st.link, st, stPtr, &w.st.link)
				walk(c, ns, np)
				add("]", &w.st.quote)
			case *ast.RawHTML:
				for i := range c.Segments.Len() {
					seg := c.Segments.At(i)
					if seg.Padding > 0 {
						add(spaces(seg.Padding), stPtr)
					}
					add(w.srcStr[seg.Start:seg.Stop], stPtr)
				}
			case *east.TaskCheckBox:
				if c.IsChecked {
					add("[x] ", &w.st.check)
				} else {
					add("[ ] ", stPtr)
				}
			default:
				walk(c, st, stPtr)
			}
		}
	}
	var basePtr *mdStyle
	if !base.isEmpty() {
		bp := base
		basePtr = &bp
	}
	walk(n, base, basePtr)
	return out
}

// plainText is the unstyled text of n's inline content.
func plainText(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if t, ok := n.(*ast.Text); ok && entering {
			b.Write(t.Value(src))
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

func cellsWidth(cs []cell) int {
	w, line := 0, 0
	for _, c := range cs {
		if c.br {
			w, line = max(w, line), 0
			continue
		}
		line += c.w
	}
	return max(w, line)
}

// forEachWrappedLine invokes fn for every wrapped line as a contiguous subslice
// cs[start:end] and its display width w, with zero intermediate slice copies.
func forEachWrappedLine(cs []cell, width int, fn func(line []cell, lineW int)) {
	width = max(width, 1)
	start, end, lineW := 0, 0, 0
	flush := func() {
		for end > start && cs[end-1].space {
			lineW -= cs[end-1].w
			end--
		}
		fn(cs[start:end], lineW)
		start, end, lineW = 0, 0, 0
	}
	for i := 0; i < len(cs); {
		if cs[i].br {
			flush()
			i++
			continue
		}
		// The next run of spaces, then the word after it.
		j := i
		spaceW := 0
		for j < len(cs) && cs[j].space {
			spaceW += cs[j].w
			j++
		}
		k := j
		wordW := 0
		for k < len(cs) && !cs[k].space && !cs[k].br {
			wordW += cs[k].w
			k++
		}
		if lineW > 0 && lineW+spaceW+wordW > width {
			flush()
		} else if lineW > 0 {
			// Include the spaces between words on the same line.
			end = j
			lineW += spaceW
		}
		for m := j; m < k; m++ {
			cw := cs[m].w
			if lineW+cw > width && lineW > 0 {
				flush()
			}
			if lineW == 0 {
				start = m
			}
			end = m + 1
			lineW += cw
		}
		i = k
	}
	flush()
}

// wrapCellsJoined word-wraps cs to width and joins rendered lines with '\n'
// directly in one builder.
func wrapCellsJoined(cs []cell, width int) string {
	var b strings.Builder
	b.Grow(len(cs) + 32)
	first := true
	forEachWrappedLine(cs, width, func(line []cell, _ int) {
		if !first {
			b.WriteByte('\n')
		}
		first = false
		writeCells(&b, line, mdStyle{})
	})
	return b.String()
}

// renderCells styles a line, one escape sequence per run of same-styled
// cells, each laid over base.
func renderCells(cs []cell, base mdStyle) string {
	if len(cs) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(cs) + 32)
	writeCells(&b, cs, base)
	return b.String()
}

func writeCells(b *strings.Builder, cs []cell, base mdStyle) {
	if len(cs) == 0 {
		return
	}
	baseEmpty := base.isEmpty()
	var cur *mdStyle
	inStyled := false
	hasCur := false
	for _, c := range cs {
		if !hasCur || c.st != cur {
			if inStyled {
				b.WriteString("\x1b[m")
				inStyled = false
			}
			cur = c.st
			hasCur = true
			var seq string
			switch {
			case cur == nil:
				seq = base.openSeq()
			case baseEmpty:
				seq = cur.openSeq()
			default:
				seq = cur.on(base).openSeq()
			}
			if seq != "" {
				b.WriteString(seq)
				inStyled = true
			}
		}
		b.WriteString(c.g)
	}
	if inStyled {
		b.WriteString("\x1b[m")
	}
}
