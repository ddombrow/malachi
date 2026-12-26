package coding

import (
	"bytes"
	"io/fs"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"runtime"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/ddombrow/malachi/sandbox"
)

// A search is two jobs of very different shape. Finding which lines of which
// files match is most of the work and is the same whatever the output: it
// is done here, on every core. Turning matches into results (the limit, the
// context around a match, the order files come in) is cheap and depends on
// everything before it: executeGrep does that, one file at a time in the
// order the walk found them, from what this hands it.

// grepSkip is why a file was not searched.
type grepSkip int

const (
	grepSearched   grepSkip = iota
	grepTooBig              // over MaxGrepFileBytes
	grepUnreadable          // gone, unreadable, or swapped for a link to a hidden file
	grepBinary
)

// grepFile is what was found in one file.
type grepFile struct {
	rel  string
	skip grepSkip
	// matches are the numbers of the lines that match, in order, up to the
	// scanner's cap. When countOnly is set, count holds the number of matching
	// lines instead of allocating matches. data is the file's text, kept only
	// when there are any and the caller needs the line text.
	matches []int
	count   int
	data    []byte
	buf     *[]byte // data's buffer, to give back with release
}

// grepScanner finds a pattern's matches in files.
type grepScanner struct {
	re   *regexp.Regexp
	lit  literal
	pol  sandbox.Policy
	root string
	// cap is the most matching lines wanted from one file; 0 is all of them.
	cap       int
	noData    bool // caller only needs match counts, not file bytes
	countOnly bool // caller only needs match count, not line numbers
	pool      sync.Pool
}

func (s *grepScanner) release(f *grepFile) {
	if f.buf != nil {
		s.pool.Put(f.buf)
		f.buf, f.data = nil, nil
	}
}

// scan reads rel and finds its matching lines.
func (s *grepScanner) scan(rel string, _ fs.DirEntry, ioSem chan struct{}) *grepFile {
	out := &grepFile{rel: rel}
	if ioSem != nil {
		ioSem <- struct{}{}
	}
	f, err := s.pol.OpenRead(filepath.Join(s.root, rel))
	if err != nil {
		if ioSem != nil {
			<-ioSem
		}
		out.skip = grepUnreadable
		return out
	}
	buf, _ := s.pool.Get().(*[]byte)
	if buf == nil {
		buf = new([]byte)
	}
	data, err := readInto(buf, f, MaxGrepFileBytes+1)
	f.Close()
	if ioSem != nil {
		<-ioSem
	}
	switch {
	case err != nil:
		out.skip = grepUnreadable
	case len(data) > MaxGrepFileBytes:
		out.skip = grepTooBig
	case bytes.IndexByte(data[:min(len(data), binarySniffBytes)], 0) >= 0:
		out.skip = grepBinary
	default:
		if s.countOnly {
			out.count = s.countMatches(data)
		} else {
			out.matches = s.matchingLines(data)
			out.count = len(out.matches)
		}
	}
	if out.count == 0 || s.noData {
		s.pool.Put(buf)
		return out
	}
	out.data, out.buf = data, buf
	return out
}

// countMatches counts matching lines in data up to s.cap without allocating a
// slice of line numbers or computing line indices.
func (s *grepScanner) countMatches(data []byte) int {
	count := 0
	if !s.lit.usable(data) {
		if s.lit.noAnchor && !s.re.Match(data) {
			return 0
		}
		for len(data) > 0 {
			var line []byte
			if line, data = nextLine(data); s.re.Match(line) {
				count++
				if count == s.cap {
					break
				}
			}
		}
		return count
	}
	if s.lit.exact {
		litLen := len(s.lit.text)
		for start := 0; start < len(data); {
			at := s.lit.index(data[start:])
			if at < 0 {
				break
			}
			count++
			if count == s.cap {
				break
			}
			after := start + at + litLen
			nl := bytes.IndexByte(data[after:], '\n')
			if nl < 0 {
				break
			}
			start = after + nl + 1
		}
		return count
	}
	for start := 0; start < len(data); {
		at := s.lit.index(data[start:])
		if at < 0 {
			break
		}
		at += start
		if nl := bytes.LastIndexByte(data[start:at], '\n'); nl >= 0 {
			start += nl + 1
		}
		line, rest := nextLine(data[start:])
		if s.re.Match(line) {
			count++
			if count == s.cap {
				break
			}
		}
		start = len(data) - len(rest)
	}
	return count
}

// matchingLines returns the numbers of data's lines that match, split as
// nextLine splits them.
//
// A pattern that cannot match without some literal text (most can't) is only
// tried on the lines where that text occurs: the regexp engine is far slower
// than a search for a string, and nearly every line of nearly every file has
// nothing to try.
func (s *grepScanner) matchingLines(data []byte) []int {
	var matches []int
	if !s.lit.usable(data) {
		// When the pattern has no line/text anchors, a single whole-buffer
		// match returning false proves no line in data can match.
		if s.lit.noAnchor && !s.re.Match(data) {
			return nil
		}
		for n := 1; len(data) > 0; n++ {
			var line []byte
			if line, data = nextLine(data); s.re.Match(line) {
				if matches = append(matches, n); len(matches) == s.cap {
					break
				}
			}
		}
		return matches
	}
	// start is where the line being looked at begins, and n its number.
	for start, n := 0, 1; start < len(data); {
		at := s.lit.index(data[start:])
		if at < 0 {
			break
		}
		at += start
		// The line holding the occurrence.
		if nl := bytes.LastIndexByte(data[start:at], '\n'); nl >= 0 {
			n += bytes.Count(data[start:start+nl+1], []byte{'\n'})
			start += nl + 1
		}
		line, rest := nextLine(data[start:])
		if s.lit.exact || s.re.Match(line) {
			if matches = append(matches, n); len(matches) == s.cap {
				break
			}
		}
		start, n = len(data)-len(rest), n+1
	}
	return matches
}

// each scans the files walk reports, on several goroutines, and hands each
// file's result to consume in the order walk reported them. consume returning
// an error ends the search with it; walk's own callback contract (returning
// errStopWalk to stop) is kept by passing consume's error back to it.
//
// Results wait in a window a few files deep per worker, so the walk never
// runs far ahead of what has been consumed: a search that stops at its limit
// has read little it did not need.
func (s *grepScanner) each(walk func(visit func(rel string, d fs.DirEntry) error) error, consume func(*grepFile) error) error {
	workers := min(runtime.GOMAXPROCS(0), 16)
	var ioSem chan struct{}
	if runtime.GOOS == "darwin" {
		// On macOS, more than ~4 concurrent open/read/close syscalls contend on
		// Darwin's VFS/APFS locks. Cap concurrent I/O to 4 while allowing all
		// cores to run CPU-bound regex matching (e.g. patterns with no literal).
		if len(s.lit.text) > 0 {
			workers = min(workers, 4)
		} else if workers > 4 {
			ioSem = make(chan struct{}, 4)
		}
	}
	type job struct {
		rel  string
		d    fs.DirEntry
		done chan *grepFile
	}
	winCap := 4 * workers
	jobs := make(chan job, winCap)
	// Reuse a fixed ring of result channels so scanning a large tree does not
	// allocate a channel per file.
	ring := make([]chan *grepFile, winCap)
	for i := range ring {
		ring[i] = make(chan *grepFile, 1)
	}
	var stopped atomic.Bool
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := range jobs {
				if stopped.Load() {
					j.done <- &grepFile{rel: j.rel, skip: grepUnreadable}
					continue
				}
				j.done <- s.scan(j.rel, j.d, ioSem)
			}
		})
	}
	head, count := 0, 0
	take := func() error {
		f := <-ring[head]
		head = (head + 1) % winCap
		count--
		err := consume(f)
		s.release(f)
		return err
	}
	err := walk(func(rel string, d fs.DirEntry) error {
		slot := (head + count) % winCap
		count++
		jobs <- job{rel, d, ring[slot]}
		if count < winCap {
			return nil
		}
		return take()
	})
	for err == nil && count > 0 {
		err = take()
	}
	// Whatever is still in flight is finished and dropped.
	stopped.Store(true)
	close(jobs)
	wg.Wait()
	for count > 0 {
		s.release(<-ring[head])
		head = (head + 1) % winCap
		count--
	}
	return err
}

// literal is text that every match of a pattern contains.
type literal struct {
	text    []byte // lower case when fold is set
	firstLo byte
	firstHi byte
	// fold says the text matches whatever its letters' case.
	fold bool
	// noAnchor says the parsed pattern has no line/text anchors (^, $, \A, \z),
	// so a whole-buffer negative regexp match rules out every line.
	noAnchor bool
	// exact says the entire pattern is this single-line literal (no '\n' or
	// '\r'), so finding it proves the line matches without running s.re.
	exact bool
}

// The two characters outside ASCII that match an ASCII letter when case is
// ignored: the Kelvin sign matches k, and the long s matches s. Text holding
// either may match a folded literal without containing it byte for byte.
var (
	kelvinSign = []byte("K")
	longS      = []byte("ſ")
)

// usable reports whether data can be searched for the literal in place of
// trying the pattern on every line.
func (l literal) usable(data []byte) bool {
	if len(l.text) == 0 {
		return false
	}
	if l.fold && bytes.ContainsAny(l.text, "ks") && (bytes.Contains(data, kelvinSign) || bytes.Contains(data, longS)) {
		return false
	}
	return true
}

// index returns where the literal first occurs in data, or -1.
func (l literal) index(data []byte) int {
	if !l.fold {
		return bytes.Index(data, l.text)
	}
	n := len(l.text)
	if n > len(data) {
		return -1
	}
	lo, hi := l.firstLo, l.firstHi
	if lo == hi {
		for off := 0; off+n <= len(data); {
			i := bytes.IndexByte(data[off:], lo)
			if i < 0 || off+i+n > len(data) {
				return -1
			}
			i += off
			if equalFoldASCII(data[i:i+n], l.text) {
				return i
			}
			off = i + 1
		}
		return -1
	}
	limit := len(data) - n + 1
	for i := 0; i < limit; i++ {
		b := data[i]
		if b == lo || b == hi {
			if equalFoldASCII(data[i:i+n], l.text) {
				return i
			}
		}
	}
	return -1
}

func upperASCII(b byte) byte {
	if 'a' <= b && b <= 'z' {
		return b - ('a' - 'A')
	}
	return b
}

// equalFoldASCII reports whether s is lower, which is lower case, but for
// the case of its ASCII letters.
func equalFoldASCII(s, lower []byte) bool {
	for i, b := range s {
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != lower[i] {
			return false
		}
	}
	return true
}

// requiredLiteral returns the longest text that every match of expr must
// contain, or none. It also records whether expr has no line/text anchors.
func requiredLiteral(expr string) literal {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return literal{}
	}
	var best literal
	var walk func(*syntax.Regexp)
	walk = func(re *syntax.Regexp) {
		switch re.Op {
		case syntax.OpLiteral:
			l := literal{text: []byte(string(re.Rune)), fold: re.Flags&syntax.FoldCase != 0}
			if l.fold {
				if len(l.text) != utf8.RuneCount(l.text) {
					return // not ASCII
				}
				l.text = bytes.ToLower(l.text)
			}
			if len(l.text) > len(best.text) {
				best = l
			}
		case syntax.OpConcat:
			for _, sub := range re.Sub {
				walk(sub)
			}
		case syntax.OpCapture, syntax.OpPlus:
			walk(re.Sub[0])
		case syntax.OpRepeat:
			if re.Min >= 1 {
				walk(re.Sub[0])
			}
		}
	}
	walk(re)
	if len(best.text) > 0 && best.fold {
		best.firstLo = best.text[0]
		best.firstHi = upperASCII(best.firstLo)
	}
	var hasAnchor func(*syntax.Regexp) bool
	hasAnchor = func(re *syntax.Regexp) bool {
		switch re.Op {
		case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText:
			return true
		}
		for _, sub := range re.Sub {
			if hasAnchor(sub) {
				return true
			}
		}
		return false
	}
	best.noAnchor = !hasAnchor(re)
	// Unwrap any outer capturing groups to check if the entire pattern is a
	// single-line literal.
	core := re
	for core.Op == syntax.OpCapture && len(core.Sub) == 1 {
		core = core.Sub[0]
	}
	if core.Op == syntax.OpLiteral && len(best.text) > 0 &&
		bytes.IndexByte(best.text, '\n') < 0 && bytes.IndexByte(best.text, '\r') < 0 {
		// Verify best.text is the whole literal (not skipped due to non-ASCII fold).
		if !best.fold || len([]byte(string(core.Rune))) == len(best.text) {
			best.exact = true
		}
	}
	return best
}
