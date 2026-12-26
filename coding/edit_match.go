package coding

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// looseNormalize rewrites s into the form looseIndex compares, and returns
// pos, where pos[i] is the offset in s of the byte that produced out[i], and
// pos[len(out)] is len(s). It differs from s in ways a model copying text
// from memory commonly gets wrong, and that do not change what code means:
//
//   - whitespace at the end of a line is dropped;
//   - a run of spaces and tabs inside a line becomes one space (alignment
//     padding, such as gofmt's in struct fields, is the usual victim);
//   - curly quotes, dashes and non-breaking spaces become their ASCII forms.
//
// Indentation is kept exactly here; uniform indentation shifts are handled
// separately by indentIndex so newText can be shifted to match.
// looseNormalizeText normalizes s into loose form without building the byte
// offset map, so misses skip allocating an int per byte of the file.
func looseNormalizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lineStart := true
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\n' {
			b.WriteByte('\n')
			i++
			lineStart = true
			continue
		}
		if c == ' ' || c == '\t' {
			j := i
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			switch {
			case j == len(s) || s[j] == '\n':
				// Trailing whitespace: dropped.
			case lineStart:
				b.WriteString(s[i:j])
			default:
				b.WriteByte(' ')
			}
			i = j
			continue
		}
		lineStart = false
		if c < utf8.RuneSelf {
			start := i
			i++
			for i < len(s) {
				b2 := s[i]
				if b2 >= utf8.RuneSelf || b2 == '\n' || b2 == ' ' || b2 == '\t' {
					break
				}
				i++
			}
			b.WriteString(s[start:i])
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '‘', '’', '‚', '‛':
			b.WriteByte('\'')
		case '“', '”', '„', '‟':
			b.WriteByte('"')
		case '‐', '‑', '‒', '–', '—', '−':
			b.WriteByte('-')
		case ' ', ' ', ' ':
			b.WriteByte(' ')
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

func looseNormalize(s string) (out string, pos []int) {
	var b strings.Builder
	b.Grow(len(s))
	pos = make([]int, 0, len(s)+1)
	put := func(c byte, at int) {
		b.WriteByte(c)
		pos = append(pos, at)
	}
	lineStart := true
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\n' {
			put(c, i)
			i++
			lineStart = true
			continue
		}
		if c == ' ' || c == '\t' {
			j := i
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			switch {
			case j == len(s) || s[j] == '\n':
				// Trailing whitespace: dropped.
			case lineStart:
				for k := i; k < j; k++ {
					put(s[k], k)
				}
			default:
				put(' ', i)
			}
			i = j
			continue
		}
		lineStart = false
		if c < utf8.RuneSelf {
			start := i
			i++
			for i < len(s) {
				b2 := s[i]
				if b2 >= utf8.RuneSelf || b2 == '\n' || b2 == ' ' || b2 == '\t' {
					break
				}
				i++
			}
			b.WriteString(s[start:i])
			for k := start; k < i; k++ {
				pos = append(pos, k)
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '‘', '’', '‚', '‛':
			put('\'', i)
		case '“', '”', '„', '‟':
			put('"', i)
		case '‐', '‑', '‒', '–', '—', '−':
			put('-', i)
		case ' ', ' ', ' ':
			put(' ', i)
		default:
			for k := range size {
				put(s[i+k], i+k)
			}
		}
		i += size
	}
	pos = append(pos, len(s))
	return b.String(), pos
}

// looseIndex finds old in content after normalizing both with
// looseNormalize. It returns the span of the first match in content, how
// many non-overlapping matches there are, and the byte offset of each match.
func looseIndex(content, old string) (start, end, count int, offsets []int) {
	no := looseNormalizeText(old)
	if no == "" {
		return 0, 0, 0, nil
	}
	nc := looseNormalizeText(content)
	if no == old && nc == content {
		return 0, 0, 0, nil // nothing differs, so the exact search already answered
	}
	first := strings.Index(nc, no)
	if first < 0 {
		return 0, 0, 0, nil
	}
	// Match found: compute the exact source byte positions.
	_, pos := looseNormalize(content)
	for at := first; ; {
		offsets = append(offsets, pos[at])
		count++
		at += len(no)
		k := strings.Index(nc[at:], no)
		if k < 0 {
			break
		}
		at += k
	}
	return pos[first], pos[first+len(no)], count, offsets
}

func leadingIndent(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return s[:i]
}

func isUniformIndent(pad string) bool {
	if pad == "" {
		return false
	}
	c := pad[0]
	if c != ' ' && c != '\t' {
		return false
	}
	for i := 1; i < len(pad); i++ {
		if pad[i] != c {
			return false
		}
	}
	return true
}

// indentIndex finds line-aligned occurrences of old in content where every
// non-blank line has the same content after trimming leading/trailing spaces
// and tabs, and every non-blank line differs in leading indentation by the
// exact same homogeneous prefix (all spaces or all tabs). Mixed indentation
// changes (such as tabs vs spaces) and non-uniform shifts are rejected.
func indentIndex(content, old string) (start, end, count int, add bool, pad string, offsets []int) {
	trailingNL := strings.HasSuffix(old, "\n")
	trimmed := strings.TrimSuffix(old, "\n")
	oldLines := strings.Split(trimmed, "\n")
	k := len(oldLines)
	if k == 0 {
		return 0, 0, 0, false, "", nil
	}
	oLead := make([]string, k)
	oCore := make([]string, k)
	nonBlank := 0
	anchorIdx := -1
	for j, l := range oldLines {
		oLead[j] = leadingIndent(l)
		oCore[j] = strings.TrimRight(l[len(oLead[j]):], " \t")
		if oCore[j] != "" {
			nonBlank++
			if anchorIdx < 0 || len(oCore[j]) > len(oCore[anchorIdx]) {
				anchorIdx = j
			}
		}
	}
	if nonBlank == 0 {
		return 0, 0, 0, false, "", nil
	}
	// Fast pre-check: every match must contain the longest non-blank core line
	// verbatim inside content. If it is absent, no line-by-line scan is needed.
	anchor := oCore[anchorIdx]
	if strings.Index(content, anchor) < 0 {
		return 0, 0, 0, false, "", nil
	}
	// Scan candidate occurrences of anchor directly in content without
	// splitting the entire file into lineSpans.
	lastLineStart := -1
	for searchFrom := 0; searchFrom < len(content); {
		rel := strings.Index(content[searchFrom:], anchor)
		if rel < 0 {
			break
		}
		at := searchFrom + rel
		searchFrom = at + 1
		// Find the line containing at.
		ls := strings.LastIndexByte(content[:at], '\n') + 1
		if ls == lastLineStart {
			continue
		}
		lastLineStart = ls
		le := strings.IndexByte(content[ls:], '\n')
		if le < 0 {
			le = len(content)
		} else {
			le += ls
		}
		// Verify that anchor is the full trimmed core of this line.
		ct := content[ls:le]
		cl := leadingIndent(ct)
		if strings.TrimRight(ct[len(cl):], " \t") != anchor {
			continue
		}
		// Walk backward anchorIdx lines to locate the candidate block's line 0.
		blockStart := ls
		okBack := true
		for b := 0; b < anchorIdx; b++ {
			if blockStart == 0 {
				okBack = false
				break
			}
			blockStart = strings.LastIndexByte(content[:blockStart-1], '\n') + 1
		}
		if !okBack {
			continue
		}
		// Check all k lines starting from blockStart.
		matched := true
		haveDelta := false
		var curAdd bool
		var curPad string
		pos := blockStart
		blockEnd := blockStart
		lastHasNL := false
		for j := range k {
			if pos > len(content) || (pos == len(content) && j > 0) {
				matched = false
				break
			}
			nl := strings.IndexByte(content[pos:], '\n')
			var lineEnd int
			var hasNL bool
			if nl < 0 {
				lineEnd = len(content)
				hasNL = false
			} else {
				lineEnd = pos + nl
				hasNL = true
			}
			ct := content[pos:lineEnd]
			blockEnd = lineEnd
			lastHasNL = hasNL
			if hasNL {
				pos = lineEnd + 1
			} else {
				pos = len(content) + 1
			}
			cl := leadingIndent(ct)
			cc := strings.TrimRight(ct[len(cl):], " \t")
			if oCore[j] == "" {
				if cc != "" {
					matched = false
					break
				}
				continue
			}
			if cc != oCore[j] {
				matched = false
				break
			}
			var lineAdd bool
			var linePad string
			switch {
			case strings.HasSuffix(cl, oLead[j]) && len(cl) > len(oLead[j]):
				lineAdd = true
				linePad = cl[:len(cl)-len(oLead[j])]
			case strings.HasSuffix(oLead[j], cl) && len(oLead[j]) > len(cl):
				lineAdd = false
				linePad = oLead[j][:len(oLead[j])-len(cl)]
			default:
				matched = false
			}
			if !matched || !isUniformIndent(linePad) {
				matched = false
				break
			}
			if !haveDelta {
				curAdd, curPad, haveDelta = lineAdd, linePad, true
			} else if lineAdd != curAdd || linePad != curPad {
				matched = false
				break
			}
		}
		if !matched || !haveDelta || (trailingNL && !lastHasNL) {
			continue
		}
		e := blockEnd
		if trailingNL {
			e++
		}
		if count == 0 {
			start, end, add, pad = blockStart, e, curAdd, curPad
		}
		offsets = append(offsets, blockStart)
		count++
	}
	return start, end, count, add, pad, offsets
}

// shiftIndent applies the uniform indentation delta returned by indentIndex to
// every non-blank line of text. When removing pad, it returns false if any
// non-blank line does not begin with pad so callers never corrupt indentation.
func shiftIndent(text string, add bool, pad string) (string, bool) {
	if text == "" {
		return "", true
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.Trim(l, " \t") == "" {
			continue
		}
		if add {
			lines[i] = pad + l
		} else {
			if !strings.HasPrefix(l, pad) {
				return "", false
			}
			lines[i] = l[len(pad):]
		}
	}
	return strings.Join(lines, "\n"), true
}

func describeIndentShift(add bool, pad string) string {
	verb := "removed"
	if add {
		verb = "added"
	}
	unit := "space"
	if pad[0] == '\t' {
		unit = "tab"
	}
	if len(pad) != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%s %d leading %s", verb, len(pad), unit)
}

const (
	maxAmbiguousLines    = 20
	maxAmbiguousSnippets = 5
)

// formatMatches formats 1-based line numbers and compact surrounding snippets
// for a set of match byte offsets in content.
func formatMatches(content string, offsets []int) (lineList, snippets string) {
	lines := strings.Split(content, "\n")
	var nums []string
	for i, off := range offsets {
		if i >= maxAmbiguousLines {
			nums = append(nums, fmt.Sprintf("and %d more", len(offsets)-i))
			break
		}
		nums = append(nums, fmt.Sprintf("%d", lineOf(content, off)))
	}
	lineList = "lines " + strings.Join(nums, ", ")

	var b strings.Builder
	shown := 0
	lastIdx := -1
	for _, off := range offsets {
		if shown >= maxAmbiguousSnippets {
			break
		}
		idx := lineOf(content, off) - 1
		if idx == lastIdx {
			continue
		}
		lastIdx = idx
		if shown > 0 {
			b.WriteString("   ...\n")
		}
		shown++
		first := max(idx-1, 0)
		last := min(idx+2, len(lines))
		for j := first; j < last; j++ {
			fmt.Fprintf(&b, "%6d\t%s\n", j+1, clipLine(lines[j], MaxGrepLineWidth))
		}
	}
	return lineList, strings.TrimRight(b.String(), "\n")
}

// Limits on the closest-text hint, which runs only on a failed edit.
const (
	nearestMaxLines     = 12  // lines of file shown
	nearestCompareBytes = 200 // bytes of each line compared
	nearestScanLines    = 20_000
	nearestMaxSamples   = 16
	nearestMaxCands     = 256
)

type lineAnchor struct {
	offset int
	text   string
}

// nearestText finds where old most likely was meant to match, for an edit
// that matched nowhere. It anchors on up to three non-blank lines of old
// (first, middle, last) and scores candidate windows across up to 16 sampled
// lines so repeated first lines do not shadow the right call site. When old is
// longer than nearestMaxLines, the returned window centers on the first line
// that differs. Returns ("", "") when nothing is similar enough.
func nearestText(content, old string) (note, snippet string) {
	oldLines := strings.Split(strings.TrimSuffix(old, "\n"), "\n")
	var nonBlank []lineAnchor
	for i, l := range oldLines {
		if t := strings.TrimSpace(l); t != "" {
			nonBlank = append(nonBlank, lineAnchor{offset: i, text: t})
		}
	}
	if len(nonBlank) == 0 {
		return "", ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > nearestScanLines {
		return "", ""
	}
	// Prefer longer lines as anchors so short boilerplate like "}" or ")" does
	// not flood the candidate set.
	pool := make([]lineAnchor, 0, len(nonBlank))
	for _, a := range nonBlank {
		if len(a.text) >= 6 {
			pool = append(pool, a)
		}
	}
	if len(pool) == 0 {
		pool = nonBlank
	}
	var anchors []lineAnchor
	switch len(pool) {
	case 1, 2:
		anchors = pool
	default:
		anchors = []lineAnchor{pool[0], pool[len(pool)/2], pool[len(pool)-1]}
	}
	seen := make(map[int]struct{})
	var cands []int
	anchorHits := make([]int, len(anchors))
	active := len(anchors)
	type anchorMeta struct {
		anchor  lineAnchor
		clipped string
		hist    [128]uint8
		ascii   bool
	}
	metas := make([]anchorMeta, len(anchors))
	for ai, a := range anchors {
		s := a.text[:min(len(a.text), nearestCompareBytes)]
		m := anchorMeta{anchor: a, clipped: s, ascii: true}
		for i := 0; i < len(s); i++ {
			if s[i] >= 128 {
				m.ascii = false
				break
			}
			m.hist[s[i]]++
		}
		metas[ai] = m
	}
	var dpBuf [2 * (nearestCompareBytes + 1)]int
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		for ai := range metas {
			if anchorHits[ai] >= nearestMaxCands {
				continue
			}
			m := &metas[ai]
			if similarityAtLeast(m.clipped, t, 0.6, &m.hist, m.ascii, &dpBuf) {
				anchorHits[ai]++
				if anchorHits[ai] >= nearestMaxCands {
					active--
				}
				start := max(i-m.anchor.offset, 0)
				if _, ok := seen[start]; !ok {
					seen[start] = struct{}{}
					cands = append(cands, start)
				}
			}
		}
		if active == 0 {
			break
		}
	}
	if len(cands) == 0 {
		return "", ""
	}
	samples := nonBlank
	if len(samples) > nearestMaxSamples {
		samples = make([]lineAnchor, nearestMaxSamples)
		for i := range nearestMaxSamples {
			samples[i] = nonBlank[i*(len(nonBlank)-1)/(nearestMaxSamples-1)]
		}
	}
	best, bestScore := -1, 0.0
	for _, start := range cands {
		sum := 0.0
		for _, s := range samples {
			idx := start + s.offset
			if idx >= len(lines) {
				continue
			}
			sum += similarityWithBuf(s.text, strings.TrimSpace(lines[idx]), &dpBuf)
		}
		score := sum / float64(len(samples))
		if score > bestScore {
			best, bestScore = start, score
		}
	}
	// Below this the "closest" region is a guess that would mislead.
	if best < 0 || bestScore < 0.6 {
		return "", ""
	}
	firstDiff := -1
	for j, ol := range oldLines {
		idx := best + j
		if idx >= len(lines) || lines[idx] != ol {
			firstDiff = j
			break
		}
	}
	if firstDiff >= 0 {
		if best+firstDiff < len(lines) {
			note = fmt.Sprintf("first difference at line %d", best+firstDiff+1)
			if strings.TrimSpace(lines[best+firstDiff]) == strings.TrimSpace(oldLines[firstDiff]) {
				note += ", indentation/whitespace only"
			}
		} else {
			note = fmt.Sprintf("file ends at line %d before oldText finishes", len(lines))
		}
	}
	first := best
	last := min(best+len(oldLines), len(lines))
	if last-first > nearestMaxLines && firstDiff >= 0 {
		diffLine := best + firstDiff
		first = max(best, diffLine-3)
		last = min(first+nearestMaxLines, len(lines))
		if last-first < nearestMaxLines {
			first = max(best, last-nearestMaxLines)
		}
	} else if last-first > nearestMaxLines {
		last = first + nearestMaxLines
	}
	var b strings.Builder
	for i := first; i < last; i++ {
		fmt.Fprintf(&b, "%6d\t%s\n", i+1, clipLine(lines[i], MaxGrepLineWidth))
	}
	return note, strings.TrimRight(b.String(), "\n")
}

// similarity is 1 minus the edit distance between a and b over the longer
// length, comparing at most nearestCompareBytes of each.
func similarity(a, b string) float64 {
	var dpBuf [2 * (nearestCompareBytes + 1)]int
	return similarityWithBuf(a, b, &dpBuf)
}

func similarityWithBuf(a, b string, dpBuf *[2 * (nearestCompareBytes + 1)]int) float64 {
	a, b = a[:min(len(a), nearestCompareBytes)], b[:min(len(b), nearestCompareBytes)]
	longest := max(len(a), len(b))
	if longest == 0 {
		return 1
	}
	if a == b {
		return 1
	}
	// Lengths far apart cannot be similar; skip the quadratic work.
	if float64(min(len(a), len(b)))/float64(longest) < 0.5 {
		return 0
	}
	n := len(b) + 1
	prev := dpBuf[:n]
	cur := dpBuf[n : 2*n]
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		ai := a[i-1]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if ai == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return 1 - float64(prev[len(b)])/float64(longest)
}

// similarityAtLeast reports whether similarity(a, b) >= threshold, using a
// byte-frequency lower bound and early-exit banded Levenshtein DP.
func similarityAtLeast(a, b string, threshold float64, histA *[128]uint8, asciiA bool, dpBuf *[2 * (nearestCompareBytes + 1)]int) bool {
	b = b[:min(len(b), nearestCompareBytes)]
	longest := max(len(a), len(b))
	if longest == 0 {
		return true
	}
	if a == b {
		return true
	}
	// Maximum integer edit distance for 1 - dist/longest >= threshold.
	maxDist := int(float64(longest)*(1-threshold) + 1e-9)
	diff := len(a) - len(b)
	if diff < 0 {
		diff = -diff
	}
	if diff > maxDist {
		return false
	}
	// Exact lower bound on Levenshtein distance for ASCII strings:
	// the count of characters in b exceeding a's multiset cannot exceed maxDist.
	if asciiA {
		rem := *histA
		excessB := 0
		allASCII := true
		for i := 0; i < len(b); i++ {
			c := b[i]
			if c >= 128 {
				allASCII = false
				break
			}
			if rem[c] > 0 {
				rem[c]--
			} else {
				excessB++
				if excessB > maxDist {
					return false
				}
			}
		}
		if allASCII {
			// Also check excess of a over b: len(a) - matched = len(a) - (len(b) - excessB).
			excessA := len(a) - (len(b) - excessB)
			if excessA > maxDist {
				return false
			}
		}
	}
	// Banded Levenshtein DP with early row-minimum exit.
	n := len(b) + 1
	prev := dpBuf[:n]
	cur := dpBuf[n : 2*n]
	const inf = nearestCompareBytes + 10
	for j := range prev {
		if j <= maxDist {
			prev[j] = j
		} else {
			prev[j] = inf
		}
	}
	for i := 1; i <= len(a); i++ {
		lo := max(1, i-maxDist)
		hi := min(len(b), i+maxDist)
		if lo == 1 {
			cur[0] = i
		} else {
			cur[lo-1] = inf
		}
		if hi < len(b) {
			cur[hi+1] = inf
		}
		ai := a[i-1]
		rowMin := inf
		for j := lo; j <= hi; j++ {
			cost := 1
			if ai == b[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			cur[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > maxDist {
			return false
		}
		prev, cur = cur, prev
	}
	return 1-float64(prev[len(b)])/float64(longest) >= threshold
}
