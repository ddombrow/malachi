package coding

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ddombrow/malachi/sandbox"
)

// errStopWalk aborts a walkSearch early without reporting an error, so tools
// that stop at a match limit don't pay to scan the rest of a repository.
var errStopWalk = errors.New("stop walk")

// skipDirs are never searched. They hold dependency trees, build output, and
// version-control data: large, generated, and never where the answer is.
var skipDirs = map[string]bool{
	".git":          true,
	"node_modules":  true,
	"vendor":        true,
	"dist":          true,
	"build":         true,
	"out":           true,
	"target":        true,
	"__pycache__":   true,
	".venv":         true,
	"venv":          true,
	".mypy_cache":   true,
	".pytest_cache": true,
	".next":         true,
	".gradle":       true,
}

// walkSearch visits every searchable file under root in lexical order,
// skipping ignored directories and paths the sandbox hides. fn receives the
// slash-separated path relative to root. Returning errStopWalk from fn ends
// the walk successfully. It reports what it left out.
//
// Symlinks are not followed: a link pointing at an ancestor would otherwise
// make the walk unbounded.
func walkSearch(root string, pol sandbox.Policy, fn func(rel string, d fs.DirEntry) error) (st walkStats, err error) {
	ign := loadIgnores(root)
	// The walk follows no symlinks, so below the canonical root every
	// entry's canonical path is just root/rel: no per-file resolving.
	canonRoot := ""
	if pol.Enabled {
		canonRoot = sandbox.Canonical(root)
	}
	cleanRoot := filepath.Clean(root)
	prefix := cleanRoot
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	hasIgnores := len(ign.rules) > 0
	err = filepath.WalkDir(cleanRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if p == cleanRoot {
			return nil
		}
		var rel string
		if strings.HasPrefix(p, prefix) {
			rel = p[len(prefix):]
		} else {
			var rerr error
			rel, rerr = filepath.Rel(cleanRoot, p)
			if rerr != nil || rel == "." {
				return nil
			}
		}
		if canonRoot != "" && !pol.ReadableCanonical(filepath.Join(canonRoot, rel)) {
			st.hidden++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Separator != '/' {
			rel = filepath.ToSlash(rel)
		}
		if d.IsDir() {
			if skipDirs[d.Name()] || (hasIgnores && ign.matchWithBase(rel, d.Name(), true)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || (hasIgnores && ign.matchWithBase(rel, d.Name(), false)) {
			return nil
		}
		return fn(rel, d)
	})
	if errors.Is(err, errStopWalk) {
		err = nil
	}
	st.skippedRules = ign.skipped
	return st, err
}

// walkStats are what a search left out, for its footer.
type walkStats struct {
	skippedRules int // .gitignore rules beyond the limits
	hidden       int // files and directories the sandbox keeps from being read
}

// note is the footer remark for what was left out, or "".
func (st walkStats) note() string {
	out := skippedRulesNote(st.skippedRules)
	if st.hidden > 0 {
		out += fmt.Sprintf(" (%d path(s) hidden by the sandbox were not searched)", st.hidden)
	}
	return out
}

// skippedRulesNote is the footer remark for ignore rules that were not
// applied, or "".
func skippedRulesNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (%d .gitignore rule(s) beyond the first %d, or over %d bytes, were not applied)", n, maxIgnoreRules, maxPatternBytes)
}

// Limits on patterns, which come from the model (glob, grep's glob) and from
// a repository's own .gitignore. Matching is polynomial, but unbounded input
// would still let a hostile repository make every search slow.
const (
	maxPatternBytes    = 1024
	maxPatternSegments = 64
	maxIgnoreRules     = 1000
)

// checkPattern rejects a glob too large to be a reasonable path pattern.
func checkPattern(pattern string) error {
	if len(pattern) > maxPatternBytes {
		return fmt.Errorf("pattern is %d bytes; the limit is %d", len(pattern), maxPatternBytes)
	}
	if n := strings.Count(pattern, "/") + 1; n > maxPatternSegments {
		return fmt.Errorf("pattern has %d path segments; the limit is %d", n, maxPatternSegments)
	}
	return nil
}

// compiledGlob is a pre-parsed glob pattern for fast repeated matching with
// zero per-file allocations on common shapes.
type compiledGlob struct {
	raw       string
	pat       []string
	hasSlash  bool
	matchAny  bool   // empty pattern
	baseOnly  bool   // no slash, or "**/singleSegment": match base name only
	basePat   string // segment pattern when baseOnly is true
	baseExact bool   // basePat has no glob metacharacters
	baseExt   string // when basePat is "*.ext" (no other metachars)
	prefixDir string // when pattern is "literal/**" (no metachars in literal)
	exactPath bool   // no glob metachars at all (and no "**")
	fixedSegs bool   // no "**" segments, fixed segment count
}

func compileFilter(pattern string) compiledGlob {
	if pattern == "" {
		return compiledGlob{matchAny: true}
	}
	g := compileGlob(pattern)
	if !g.hasSlash {
		g.baseOnly = true
		g.basePat = pattern
		g.initBaseFastPath()
	}
	return g
}

func compileGlob(pattern string) compiledGlob {
	g := compiledGlob{
		raw:      pattern,
		hasSlash: strings.IndexByte(pattern, '/') >= 0,
	}
	if !g.hasSlash {
		g.pat = []string{pattern}
		g.fixedSegs = pattern != "**"
		g.exactPath = !hasGlobMeta(pattern)
		return g
	}
	g.pat = strings.Split(pattern, "/")
	// Shape "**/seg": matches any path whose base name matches seg.
	if len(g.pat) == 2 && g.pat[0] == "**" && g.pat[1] != "**" {
		g.baseOnly = true
		g.basePat = g.pat[1]
		g.initBaseFastPath()
		return g
	}
	// Shape "dir/**" where dir has no metachars: matches "dir" or "dir/...".
	if len(g.pat) == 2 && g.pat[1] == "**" && !hasGlobMeta(g.pat[0]) {
		g.prefixDir = g.pat[0]
		return g
	}
	hasDouble := false
	hasMeta := false
	for _, s := range g.pat {
		if s == "**" {
			hasDouble = true
		} else if hasGlobMeta(s) {
			hasMeta = true
		}
	}
	if !hasDouble {
		g.fixedSegs = true
		g.exactPath = !hasMeta
	}
	return g
}

func (g *compiledGlob) initBaseFastPath() {
	p := g.basePat
	if !hasGlobMeta(p) {
		g.baseExact = true
		return
	}
	if len(p) > 1 && p[0] == '*' && !hasGlobMeta(p[1:]) {
		g.baseExt = p[1:]
	}
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[\\")
}

func baseName(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[i+1:]
	}
	return rel
}

func (g *compiledGlob) matchBase(base string) bool {
	switch {
	case g.baseExact:
		return base == g.basePat
	case g.baseExt != "":
		return strings.HasSuffix(base, g.baseExt)
	default:
		ok, err := path.Match(g.basePat, base)
		return err == nil && ok
	}
}

func (g *compiledGlob) match(rel, base string) bool {
	if g.matchAny {
		return true
	}
	if g.baseOnly {
		return g.matchBase(base)
	}
	if g.prefixDir != "" {
		if len(rel) < len(g.prefixDir) || !strings.HasPrefix(rel, g.prefixDir) {
			return false
		}
		return len(rel) == len(g.prefixDir) || rel[len(g.prefixDir)] == '/'
	}
	if g.exactPath {
		return rel == g.raw
	}
	if g.fixedSegs {
		return matchFixedSegments(g.pat, rel)
	}
	return matchGlobSegments(g.pat, rel)
}

func matchFixedSegments(pat []string, name string) bool {
	rest := name
	for i, p := range pat {
		slash := strings.IndexByte(rest, '/')
		if i == len(pat)-1 {
			if slash >= 0 {
				return false
			}
			ok, err := path.Match(p, rest)
			return err == nil && ok
		}
		if slash < 0 {
			return false
		}
		ok, err := path.Match(p, rest[:slash])
		if err != nil || !ok {
			return false
		}
		rest = rest[slash+1:]
	}
	return false
}

// matchGlob matches a slash-separated path against a glob supporting "**",
// which matches any number of path segments including none. Every other
// segment follows path.Match, so "*.go" does not cross a "/".
//
// Matching is memoized over (pattern segment, path segment), so it costs at
// most their product. Without that, each "**" retried every split and a
// pattern like "**/**/**/…/x" took exponential time against a deep path.
func matchGlob(pattern, name string) bool {
	g := compileGlob(pattern)
	return g.match(name, baseName(name))
}

func matchGlobSegments(pat []string, name string) bool {
	// Split name into a stack-backed slice for typical path depths.
	var segBuf [16]string
	segs := segBuf[:0]
	for rest := name; ; {
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			segs = append(segs, rest)
			break
		}
		segs = append(segs, rest[:slash])
		rest = rest[slash+1:]
	}
	width := len(segs) + 1
	need := (len(pat) + 1) * width
	var memoBuf [256]int8
	var memo []int8
	if need <= len(memoBuf) {
		memo = memoBuf[:need]
	} else {
		memo = make([]int8, need)
	}
	var match func(i, j int) bool
	match = func(i, j int) bool {
		k := i*width + j
		if memo[k] != 0 {
			return memo[k] == 1
		}
		var ok bool
		switch {
		case i == len(pat):
			ok = j == len(segs)
		case pat[i] == "**":
			// Consume no segment, or one and stay on "**".
			ok = match(i+1, j) || (j < len(segs) && match(i, j+1))
		case j == len(segs):
			ok = false
		default:
			m, err := path.Match(pat[i], segs[j])
			ok = err == nil && m && match(i+1, j+1)
		}
		memo[k] = 2
		if ok {
			memo[k] = 1
		}
		return ok
	}
	return match(0, 0)
}

// matchFilter applies gitignore-style matching to one relative path: a pattern
// containing a slash is anchored to the search root, otherwise it matches the
// base name at any depth.
func matchFilter(pattern, rel string) bool {
	if pattern == "" {
		return true
	}
	g := compileFilter(pattern)
	return g.match(rel, baseName(rel))
}

// ignoreRule is one parsed .gitignore line.
type ignoreRule struct {
	pattern  string
	glob     compiledGlob
	negate   bool // "!pattern": re-include a previously ignored path
	dirOnly  bool // "pattern/": match directories only
	anchored bool // matches from the search root, not by base name
}

// ignores holds the root .gitignore. Nested .gitignore files are not read;
// honoring them per-directory would change results depending on where the
// search started. skipped counts rules beyond the limits, which are ignored.
type ignores struct {
	rules   []ignoreRule
	skipped int
}

func loadIgnores(root string) *ignores {
	ig := &ignores{}
	data, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		return ig
	}
	for _, line := range strings.Split(string(data), "\n") {
		r, ok := parseIgnoreRule(line)
		if !ok {
			continue
		}
		if len(ig.rules) >= maxIgnoreRules || checkPattern(r.pattern) != nil {
			ig.skipped++
			continue
		}
		ig.rules = append(ig.rules, r)
	}
	return ig
}

func parseIgnoreRule(line string) (ignoreRule, bool) {
	line = strings.TrimSpace(strings.TrimRight(line, "\r"))
	if line == "" || strings.HasPrefix(line, "#") {
		return ignoreRule{}, false
	}
	var r ignoreRule
	if rest, ok := strings.CutPrefix(line, "!"); ok {
		r.negate, line = true, rest
	}
	if rest, ok := strings.CutSuffix(line, "/"); ok {
		r.dirOnly, line = true, rest
	}
	// A leading slash is stripped, but still marks the rule as anchored.
	if rest, ok := strings.CutPrefix(line, "/"); ok {
		r.anchored, line = true, rest
	}
	if line == "" {
		return ignoreRule{}, false
	}
	if strings.Contains(line, "/") {
		r.anchored = true
	}
	r.pattern = line
	if r.anchored {
		r.glob = compileGlob(r.pattern)
	} else {
		r.glob = compileFilter(r.pattern)
	}
	return r, true
}

// match reports whether rel is ignored. Later rules win, so a negation can
// re-include something an earlier rule excluded.
func (ig *ignores) match(rel string, isDir bool) bool {
	return ig.matchWithBase(rel, baseName(rel), isDir)
}

func (ig *ignores) matchWithBase(rel, base string, isDir bool) bool {
	if ig == nil {
		return false
	}
	ignored := false
	for i := range ig.rules {
		r := &ig.rules[i]
		if r.dirOnly && !isDir {
			continue
		}
		if r.glob.match(rel, base) {
			ignored = !r.negate
		}
	}
	return ignored
}
