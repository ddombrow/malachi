package tui

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const spaceBuf = "                                                                                                                                                                                                                                                                "

// spaces returns a string of n ASCII spaces without allocating for n <= 256.
func spaces(n int) string {
	if n <= 0 {
		return ""
	}
	if n <= len(spaceBuf) {
		return spaceBuf[:n]
	}
	return strings.Repeat(" ", n)
}

func writeSpaces(b *strings.Builder, n int) {
	for n > len(spaceBuf) {
		b.WriteString(spaceBuf)
		n -= len(spaceBuf)
	}
	if n > 0 {
		b.WriteString(spaceBuf[:n])
	}
}

// guardedTableTransformer skips goldmark's table parser for paragraphs that
// cannot contain a table delimiter row on any line after the first.
type guardedTableTransformer struct {
	inner parser.ParagraphTransformer
}

func (g guardedTableTransformer) Transform(node *ast.Paragraph, reader text.Reader, pc parser.Context) {
	lines := node.Lines()
	n := lines.Len()
	if n < 2 {
		return
	}
	src := reader.Source()
	for i := 1; i < n; i++ {
		seg := lines.At(i)
		if isPossibleTableDelim(seg.Value(src)) {
			g.inner.Transform(node, reader, pc)
			return
		}
	}
}

// isPossibleTableDelim matches the exact character constraints of goldmark's
// isTableDelim (with at least one '-' and not solely '-'), rejecting normal
// prose lines on their first non-delimiter byte.
func isPossibleTableDelim(bs []byte) bool {
	hasDash := false
	allDash := true
	for _, b := range bs {
		switch b {
		case '-':
			hasDash = true
		case '|', ':', ' ', '\t', '\n', '\r':
			allDash = false
		default:
			return false
		}
	}
	return hasDash && !allDash
}

// fastMDParser wraps goldmark's parsers to avoid running expensive triggers
// and transformers when the input cannot use them.
type fastMDParser struct {
	// Indexed by feature bitmask:
	// bit 0: has '|' (Table)
	// bit 1: has "]:" (LinkReference)
	// bit 2: needs inline Linkify (bare URL/email containing MD delimiter)
	parsers [8]parser.Parser
	linkify parser.InlineParser
}

func newFastMDParser() parser.Parser {
	p := &fastMDParser{
		linkify: extension.NewLinkifyParser(),
	}
	tablePT := guardedTableTransformer{inner: extension.NewTableParagraphTransformer()}
	tableAT := extension.NewTableASTTransformer()
	for mask := range 8 {
		hasTable := mask&1 != 0
		hasLinkRef := mask&2 != 0
		hasLinkify := mask&4 != 0

		inlines := parser.DefaultInlineParsers()
		inlines = append(inlines,
			util.Prioritized(extension.NewStrikethroughParser(), 500),
			util.Prioritized(extension.NewTaskCheckBoxParser(), 0),
		)
		if hasLinkify {
			inlines = append(inlines, util.Prioritized(extension.NewLinkifyParser(), 999))
		}

		var pts []util.PrioritizedValue
		if hasLinkRef {
			pts = append(pts, util.Prioritized(parser.LinkReferenceParagraphTransformer, 100))
		}
		if hasTable {
			pts = append(pts, util.Prioritized(tablePT, 200))
		}

		opts := []parser.Option{
			parser.WithBlockParsers(parser.DefaultBlockParsers()...),
			parser.WithInlineParsers(inlines...),
		}
		if len(pts) > 0 {
			opts = append(opts, parser.WithParagraphTransformers(pts...))
		}
		if hasTable {
			opts = append(opts, parser.WithASTTransformers(util.Prioritized(tableAT, 0)))
		}
		p.parsers[mask] = parser.NewParser(opts...)
	}
	return p
}

func (p *fastMDParser) AddOptions(opts ...parser.Option) {
	for _, sub := range p.parsers {
		sub.AddOptions(opts...)
	}
}

type linkifyMode uint8

const (
	linkNone linkifyMode = iota
	linkPost
	linkFull
)

type linkFlags uint8

const (
	flagScheme linkFlags = 1 << iota
	flagWWW
	flagAt
)

var (
	sepScheme     = []byte("://")
	sepWWW        = []byte("www.")
	sepLinkRef    = []byte("]:")
	sepTableLeft  = []byte(":-")
	sepTableRight = []byte("-:")
)

// scanLinkifyMode checks whether src may contain a GFM Linkify bare URL or
// email address, and whether any such candidate contains inline markdown
// delimiters that require running Linkify inline rather than as a post-pass.
func scanLinkifyMode(src []byte) (linkifyMode, linkFlags) {
	mode := linkNone
	var flags linkFlags

	// Check for http://, https://, ftp:// outside markdown link destinations
	// (](url)) and CommonMark autolinks (<url>).
	for off := 0; off < len(src); {
		k := bytes.Index(src[off:], sepScheme)
		if k < 0 {
			break
		}
		at := off + k
		off = at + len(sepScheme)
		protoStart := -1
		switch {
		case at >= 5 && bytes.Equal(src[at-5:at], []byte("https")):
			protoStart = at - 5
		case at >= 4 && bytes.Equal(src[at-4:at], []byte("http")):
			protoStart = at - 4
		case at >= 3 && bytes.Equal(src[at-3:at], []byte("ftp")):
			protoStart = at - 3
		}
		if protoStart < 0 {
			continue
		}
		if protoStart >= 2 && src[protoStart-1] == '(' && src[protoStart-2] == ']' &&
			bytes.IndexByte(src[:protoStart-2], '[') >= 0 {
			continue // markdown link destination [text](https://...)
		}
		if protoStart >= 1 && src[protoStart-1] == '<' {
			continue // CommonMark autolink <https://...>
		}
		if protoStart > 0 && !isLinkifyBoundary(src[protoStart-1]) {
			continue
		}
		if tokenHasMDDelim(src[protoStart:]) {
			return linkFull, 0
		}
		mode = linkPost
		flags |= flagScheme
	}

	// Check for bare www. links.
	for off := 0; off < len(src); {
		k := bytes.Index(src[off:], sepWWW)
		if k < 0 {
			break
		}
		at := off + k
		off = at + len(sepWWW)
		if at > 0 && !isLinkifyBoundary(src[at-1]) {
			continue
		}
		if tokenHasMDDelim(src[at:]) {
			return linkFull, 0
		}
		mode = linkPost
		flags |= flagWWW
	}

	// Check for bare emails.
	if bytes.IndexByte(src, '@') >= 0 {
		for off := 0; off < len(src); {
			k := bytes.IndexByte(src[off:], '@')
			if k < 0 {
				break
			}
			at := off + k
			off = at + 1
			start := at
			for start > 0 && !isWhitespace(src[start-1]) && src[start-1] != '(' && src[start-1] != '<' {
				start--
			}
			if start < at && at+1 < len(src) && !isWhitespace(src[at+1]) {
				if tokenHasMDDelim(src[start:]) {
					return linkFull, 0
				}
				mode = linkPost
				flags |= flagAt
			}
		}
	}
	return mode, flags
}

func isLinkifyBoundary(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '*' || b == '_' || b == '~' || b == '('
}

func isWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// tokenHasMDDelim reports whether the non-whitespace token starting at s[0]
// contains a character that goldmark's inline parsers could split before our
// post-pass sees the token whole.
func tokenHasMDDelim(s []byte) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isWhitespace(c) {
			return false
		}
		switch c {
		case '*', '_', '~', '[', ']', '`', '<', '>', '\\':
			return true
		}
	}
	return false
}

func (p *fastMDParser) Parse(reader text.Reader, opts ...parser.ParseOption) ast.Node {
	src := reader.Source()
	if doc := tryParseSingleFencedCode(src); doc != nil {
		return doc
	}
	mask := 0
	if bytes.IndexByte(src, '|') >= 0 || bytes.Contains(src, sepTableLeft) || bytes.Contains(src, sepTableRight) {
		mask |= 1
	}
	if bytes.Contains(src, sepLinkRef) {
		mask |= 2
	}
	mode, flags := scanLinkifyMode(src)
	if mode == linkFull {
		mask |= 4
	}
	doc := p.parsers[mask].Parse(reader, opts...)
	if mode == linkPost {
		p.linkifyAST(doc, src, flags)
	}
	return doc
}

// tryParseSingleFencedCode parses an unindented top-level fenced code block
// directly when it is the entire document, avoiding goldmark's per-line block
// parser loop and per-line segment growth.
func tryParseSingleFencedCode(src []byte) ast.Node {
	if len(src) < 3 {
		return nil
	}
	ch := src[0]
	if ch != '`' && ch != '~' {
		return nil
	}
	j := 0
	for j < len(src) && src[j] == ch {
		j++
	}
	flen := j
	if flen < 3 {
		return nil
	}
	nl := bytes.IndexByte(src[j:], '\n')
	if nl < 0 {
		return nil
	}
	infoStart, infoStop := j, j+nl
	// Trim trailing '\r' and spaces from info string as goldmark does.
	for infoStart < infoStop && (src[infoStart] == ' ' || src[infoStart] == '\t') {
		infoStart++
	}
	for infoStop > infoStart && (src[infoStop-1] == ' ' || src[infoStop-1] == '\t' || src[infoStop-1] == '\r') {
		infoStop--
	}
	if ch == '`' && bytes.IndexByte(src[infoStart:infoStop], '`') >= 0 {
		return nil
	}

	bodyStart := j + nl + 1
	bodyStop := len(src)
	// Scan lines to find any closing fence.
	for pos := bodyStart; pos < len(src); {
		k := bytes.IndexByte(src[pos:], '\n')
		lineEnd := len(src)
		next := len(src)
		if k >= 0 {
			lineEnd = pos + k
			next = lineEnd + 1
		}
		if isClosingFenceBytes(src[pos:lineEnd], ch, flen) {
			// Ensure nothing non-blank follows the closing fence.
			if len(bytes.TrimSpace(src[next:])) > 0 {
				return nil
			}
			bodyStop = pos
			break
		}
		pos = next
	}

	var info *ast.Text
	if infoStop > infoStart {
		info = ast.NewTextSegment(text.NewSegment(infoStart, infoStop))
	}
	fc := ast.NewFencedCodeBlock(info)
	if bodyStop > bodyStart {
		fc.Lines().Append(text.NewSegment(bodyStart, bodyStop))
	}
	doc := ast.NewDocument()
	doc.AppendChild(doc, fc)
	return doc
}

func isClosingFenceBytes(line []byte, ch byte, minLen int) bool {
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

func (p *fastMDParser) linkifyAST(doc ast.Node, src []byte, flags linkFlags) {
	var pc parser.Context
	checkScheme := flags&flagScheme != 0
	checkWWW := flags&flagWWW != 0
	checkAt := flags&flagAt != 0
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		for c := n.FirstChild(); c != nil; {
			next := c.NextSibling()
			switch v := c.(type) {
			case *ast.Text:
				val := v.Segment.Value(src)
				if (checkScheme && bytes.IndexByte(val, ':') >= 0 && bytes.Contains(val, sepScheme)) ||
					(checkWWW && bytes.Contains(val, sepWWW)) ||
					(checkAt && bytes.IndexByte(val, '@') >= 0) {
					if pc == nil {
						pc = parser.NewContext()
					}
					p.linkifyTextNode(n, v, src, pc, flags)
				}
			case *ast.Link, *ast.AutoLink, *ast.CodeSpan, *ast.FencedCodeBlock, *ast.CodeBlock, *ast.HTMLBlock:
				// Never linkify inside links, code, or HTML blocks.
			default:
				if c.HasChildren() {
					walk(c)
				}
			}
			c = next
		}
	}
	walk(doc)
}

func (p *fastMDParser) linkifyTextNode(parent ast.Node, node *ast.Text, src []byte, pc parser.Context, flags linkFlags) {
	seg := node.Segment
	pos := seg.Start
	end := seg.Stop
	atBoundary := pos == 0 || isLinkifyBoundary(src[pos-1])
	checkScheme := flags&flagScheme != 0
	checkWWW := flags&flagWWW != 0
	checkAt := flags&flagAt != 0
	for pos < end {
		if !atBoundary {
			if isLinkifyBoundary(src[pos]) {
				atBoundary = true
			}
			pos++
			continue
		}
		if isLinkifyBoundary(src[pos]) {
			pos++
			continue
		}
		wordEnd := pos
		hasCand := false
		for wordEnd < end && !isWhitespace(src[wordEnd]) {
			c := src[wordEnd]
			if (checkScheme && c == ':') || (checkAt && c == '@') {
				hasCand = true
			}
			wordEnd++
		}
		if !hasCand && checkWWW && bytes.Contains(src[pos:wordEnd], sepWWW) {
			hasCand = true
		}
		if !hasCand {
			pos = wordEnd
			atBoundary = false
			continue
		}
		segs := text.NewSegments()
		segs.Append(text.NewSegment(pos, end))
		br := text.NewBlockReader(src, segs)
		al := p.linkify.Parse(parent, br, pc)
		if al == nil {
			// Stop at the next internal linkify boundary (such as '(' in
			// word(https://...)) instead of jumping past the whole token.
			for pos < wordEnd && !isLinkifyBoundary(src[pos]) {
				pos++
			}
			atBoundary = false
			continue
		}
		_, after := br.Position()
		matchStop := after.Start
		if matchStop <= pos {
			pos = wordEnd
			atBoundary = false
			continue
		}
		if pos > node.Segment.Start {
			before := ast.NewTextSegment(text.NewSegment(node.Segment.Start, pos))
			parent.InsertBefore(parent, node, before)
		}
		parent.InsertBefore(parent, node, al)
		node.Segment.Start = matchStop
		pos = matchStop
		atBoundary = false
	}
	if node.Segment.IsEmpty() && !node.SoftLineBreak() && !node.HardLineBreak() {
		parent.RemoveChild(parent, node)
	}
}
