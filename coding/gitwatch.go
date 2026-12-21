package coding

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// Git runs programs a repository names: hooks, and commands its
// configuration gives (core.fsmonitor, a diff driver, a credential helper).
// Commands in the sandbox can write all of these, since commits need .git to
// be writable, and git runs them as you, outside the sandbox, the next time
// you use it. Landlock cannot keep .git/hooks read-only inside a writable
// project without taking away the right to create files in the project and
// in .git (see sandbox.carve).
//
// So the session watches instead: it fingerprints what git would run when it
// opens, looks again after each tool call, when a background job ends and
// when a run settles, and reports anything new once, as a
// GitHooksChangedEvent that every frontend shows.

// GitHooksChangedEvent reports that a command changed what git runs outside
// the sandbox in the repository at Repo: a hook added or changed, or
// configuration that names a program. It is a malachi addition. Each change
// is reported once.
type GitHooksChangedEvent struct {
	Repo    string   `json:"repo"`
	Changes []string `json:"changes"`
}

// GitHooksNotice is the event as one warning, for frontends that show text.
func (e GitHooksChangedEvent) Notice() string {
	var b strings.Builder
	fmt.Fprintf(&b, "A command changed what git runs outside the sandbox in %s:", e.Repo)
	for _, c := range e.Changes {
		b.WriteString("\n  • " + c)
	}
	b.WriteString("\nThese run as you, unconfined, the next time you use git there. Look at them first.")
	return b.String()
}

// gitWatch holds the last fingerprint of the repository around cwd, and
// of the project's files that run outside the sandbox (projectwatch.go).
type gitWatch struct {
	mu   sync.Mutex
	cwd  string
	last gitPrint
	// root is the project: the repository's working tree, else cwd.
	// patterns are the files watched there, as heldPath reads them.
	root      string
	patterns  []string
	lastFiles projectPrint
	// report passes on what a look at the files found: the session's, as
	// bound; a session the watch is handed to binds its own. After close
	// nothing is looked at or reported.
	report func(ProjectFilesChangedEvent)
	closed bool
	// scanning is held for a look at the files, from the scan to the
	// report, so looks report in turn; queued is set while a look in the
	// background waits to start.
	scanning sync.Mutex
	queued   atomic.Bool
}

func newGitWatch(cwd string, patterns []string) *gitWatch {
	w := &gitWatch{cwd: cwd, last: scanGit(cwd), patterns: patterns}
	// A repository holding your home (your dotfiles) is not the project:
	// its files would be your home's.
	w.root = w.last.top
	if home, err := os.UserHomeDir(); w.root == "" || err == nil && withinPath(canonicalPath(home), canonicalPath(w.root)) {
		w.root = cwd
	}
	w.lastFiles = scanProject(w.root, patterns)
	return w
}

// bind sets where what a look at the files finds is reported.
func (w *gitWatch) bind(report func(ProjectFilesChangedEvent)) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.report = report
	w.mu.Unlock()
}

// close ends the watch on the files, once a look under way has reported.
func (w *gitWatch) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.scanning.Lock()
	w.scanning.Unlock() //nolint:staticcheck // waiting for a look under way
}

// checkFiles looks at the project's watched files again and reports what
// changed since the last look, if anything, as check does for git. It
// waits for a look under way, and is the look of any waiting to start.
func (w *gitWatch) checkFiles() {
	if w == nil || len(w.patterns) == 0 {
		return
	}
	w.scanning.Lock()
	defer w.scanning.Unlock()
	w.queued.Store(false)
	w.lookLocked(true)
}

// checkFilesSoon is checkFiles in the background, as a large project takes
// a moment to look at and the next tool call need not wait for it. Calls
// made while a look waits to start are that look.
func (w *gitWatch) checkFilesSoon() {
	if w == nil || len(w.patterns) == 0 || !w.queued.CompareAndSwap(false, true) {
		return
	}
	go func() {
		w.scanning.Lock()
		defer w.scanning.Unlock()
		// A look waited for since this was asked for has done its work.
		if w.queued.Swap(false) {
			w.lookLocked(true)
		}
	}()
}

// refreshFiles takes the files as they are now for the baseline, without
// reporting: your own edits between runs are not a command's.
func (w *gitWatch) refreshFiles() {
	if w == nil || len(w.patterns) == 0 {
		return
	}
	w.scanning.Lock()
	defer w.scanning.Unlock()
	w.queued.Store(false)
	w.lookLocked(false)
}

// lookLocked scans the files and moves the baseline, reporting what
// changed when report is set. w.scanning must be held.
func (w *gitWatch) lookLocked(report bool) {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return
	}
	now := scanProject(w.root, w.patterns)
	w.mu.Lock()
	before := w.lastFiles
	w.lastFiles = now
	fn := w.report
	w.mu.Unlock()
	if changes := diffProject(before, now); report && len(changes) > 0 && fn != nil {
		fn(ProjectFilesChangedEvent{Dir: w.root, Changes: changes})
	}
}

// check fingerprints the repository again and returns what changed since
// the last check that git could run, if anything. The new fingerprint
// becomes the baseline either way, so a change is reported once.
func (w *gitWatch) check() (GitHooksChangedEvent, bool) {
	if w == nil {
		return GitHooksChangedEvent{}, false
	}
	now := scanGit(w.cwd)
	w.mu.Lock()
	before := w.last
	w.last = now
	w.mu.Unlock()
	changes := diffGit(before, now)
	if len(changes) == 0 {
		return GitHooksChangedEvent{}, false
	}
	return GitHooksChangedEvent{Repo: now.top, Changes: changes}, true
}

// gitPrint is what git would run in one repository, as of one moment.
type gitPrint struct {
	top    string // the working tree's root, holding .git; "" without a repository
	dotGit string // what .git is: "dir", "file: <gitdir>" or "link: <target>"
	// files are hooks and included configuration, by path: a digest of the
	// content and whether it is executable.
	files map[string]string
	// config is every configuration value by file and key, in order.
	config map[gitConfigKey][]string
	// unread counts the lines of each configuration file that could not be
	// parsed, so that a change hidden in one is still noticed.
	unread map[string]int
}

// gitConfigKey is one key in one configuration file. Section and name are
// lowercase, as git compares them; the subsection keeps its case.
type gitConfigKey struct {
	file, section, sub, name string
}

func (k gitConfigKey) String() string {
	if k.sub == "" {
		return k.section + "." + k.name
	}
	return k.section + "." + k.sub + "." + k.name
}

const (
	gitMaxModules   = 200     // submodule git directories looked at
	gitMaxHookBytes = 1 << 20 // read whole for the digest; past it size and time stand in
	gitMaxIncludes  = 3       // depth of include.path
)

// scanGit fingerprints the repository holding cwd. It reads files only and
// never runs git, which would run the very things it is looking for.
func scanGit(cwd string) gitPrint {
	p := gitPrint{files: map[string]string{}, config: map[gitConfigKey][]string{}, unread: map[string]int{}}
	top, entry := findDotGit(cwd)
	if top == "" {
		return p
	}
	p.top = top
	gitDir := ""
	switch info, err := os.Lstat(entry); {
	case err != nil:
		return p
	case info.Mode()&os.ModeSymlink != 0:
		target, _ := os.Readlink(entry)
		p.dotGit = "link: " + target
		gitDir = entry
	case info.IsDir():
		p.dotGit = "dir"
		gitDir = entry
	default:
		// A worktree's or submodule's .git file: "gitdir: <path>".
		data, err := readCapped(entry, 4096)
		if err != nil {
			return p
		}
		line := strings.TrimSpace(string(data))
		p.dotGit = "file: " + line
		dir, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			return p
		}
		gitDir = resolveFrom(top, strings.TrimSpace(dir))
	}
	common := gitDir
	if data, err := readCapped(filepath.Join(gitDir, "commondir"), 4096); err == nil {
		common = resolveFrom(gitDir, strings.TrimSpace(string(data)))
	}

	p.readConfig(filepath.Join(common, "config"), 0)
	p.readConfig(filepath.Join(gitDir, "config.worktree"), 0)
	if common != gitDir {
		p.readConfig(filepath.Join(common, "config.worktree"), 0)
	}
	p.readHooks(p.hooksDir(top, common, filepath.Join(common, "config")))

	// Submodules keep their git directories under modules/, each with its
	// own hooks and configuration, nested as the submodules are.
	seen := 0
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() || seen >= gitMaxModules {
				continue
			}
			sub := filepath.Join(dir, e.Name())
			if _, err := os.Stat(filepath.Join(sub, "HEAD")); err == nil {
				seen++
				cfg := filepath.Join(sub, "config")
				p.readConfig(cfg, 0)
				p.readHooks(p.hooksDir(sub, sub, cfg))
				walk(filepath.Join(sub, "modules"))
			} else {
				walk(sub) // a submodule named with a slash, as libs/foo
			}
		}
	}
	walk(filepath.Join(common, "modules"))
	return p
}

// findDotGit returns the nearest directory at or above dir holding .git,
// and that .git.
func findDotGit(dir string) (top, entry string) {
	for d := filepath.Clean(dir); ; {
		e := filepath.Join(d, ".git")
		if _, err := os.Lstat(e); err == nil {
			return d, e
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", ""
		}
		d = parent
	}
}

func resolveFrom(base, p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// hooksDir is where git looks for hooks: core.hooksPath from the
// configuration file cfg (relative to the working tree, as husky sets it),
// else the git directory's hooks.
func (p *gitPrint) hooksDir(worktree, gitDir, cfg string) string {
	if v := p.config[gitConfigKey{file: cfg, section: "core", name: "hookspath"}]; len(v) > 0 && v[len(v)-1] != "" {
		return resolveFrom(worktree, v[len(v)-1])
	}
	return filepath.Join(gitDir, "hooks")
}

// readHooks digests every hook in dir. Samples are skipped: git never runs
// a hook whose name ends in .sample.
func (p *gitPrint) readHooks(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".sample") {
			continue
		}
		p.watchFile(filepath.Join(dir, e.Name()))
	}
}

// watchFile records a digest of path: content and whether it is
// executable, following a link as git would.
func (p *gitPrint) watchFile(path string) {
	info, err := os.Stat(path)
	if err != nil {
		p.files[path] = "missing"
		return
	}
	mode := "-"
	if info.Mode()&0o111 != 0 {
		mode = "x"
	}
	if info.Size() > gitMaxHookBytes {
		p.files[path] = fmt.Sprintf("%s %d %d", mode, info.Size(), info.ModTime().UnixNano())
		return
	}
	data, err := readCapped(path, gitMaxHookBytes)
	if err != nil {
		p.files[path] = mode + " unreadable"
		return
	}
	sum := sha256.Sum256(data)
	p.files[path] = mode + " " + hex.EncodeToString(sum[:])
}

func readCapped(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, n))
}

// readConfig adds the values of the configuration file at path, and of the
// files it includes, to p.
func (p *gitPrint) readConfig(path string, depth int) {
	data, err := readCapped(path, 4<<20)
	if err != nil {
		return
	}
	values, unread := parseGitConfig(data)
	p.unread[path] = unread
	for _, kv := range values {
		k := gitConfigKey{file: path, section: kv.section, sub: kv.sub, name: kv.name}
		p.config[k] = append(p.config[k], kv.value)
		// An included file can set anything the including one can.
		if depth < gitMaxIncludes && kv.name == "path" && (kv.section == "include" || kv.section == "includeif") && kv.value != "" {
			inc := resolveFrom(filepath.Dir(path), kv.value)
			p.watchFile(inc)
			p.readConfig(inc, depth+1)
		}
	}
}

type gitConfigValue struct {
	section, sub, name, value string
}

// parseGitConfig reads git's configuration syntax: [section],
// [section "subsection"], the old [section.subsection], name = value, a
// bare name (true), comments after # or ;, quoting, escapes and lines
// continued with a backslash. It returns the values in order and how many
// lines it could not read.
func parseGitConfig(data []byte) (values []gitConfigValue, unread int) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var section, sub string
	inSection := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		// A value continued onto the next line.
		for strings.HasSuffix(line, `\`) && !strings.HasSuffix(line, `\\`) && sc.Scan() {
			line = line[:len(line)-1] + sc.Text()
		}
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			rest, ok := parseGitSection(line, &section, &sub)
			if !ok {
				unread++
				inSection = false
				continue
			}
			inSection = true
			line = strings.TrimSpace(rest) // a key may follow on the same line
			if line == "" || line[0] == '#' || line[0] == ';' {
				continue
			}
		}
		if !inSection {
			unread++
			continue
		}
		name, value, ok := parseGitKeyValue(line)
		if !ok {
			unread++
			continue
		}
		values = append(values, gitConfigValue{section: section, sub: sub, name: name, value: value})
	}
	return values, unread
}

// parseGitSection reads a section header at the start of line into section
// and sub, returning what follows it.
func parseGitSection(line string, section, sub *string) (rest string, ok bool) {
	end := -1
	inQuote, escaped := false, false
	for i := 1; i < len(line); i++ {
		c := line[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\' && inQuote:
			escaped = true
		case c == '"':
			inQuote = !inQuote
		case c == ']' && !inQuote:
			end = i
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return "", false
	}
	head := line[1:end]
	if name, quoted, found := strings.Cut(head, " "); found {
		quoted = strings.TrimSpace(quoted)
		if len(quoted) < 2 || quoted[0] != '"' || quoted[len(quoted)-1] != '"' {
			return "", false
		}
		*section = strings.ToLower(name)
		*sub = unescapeGitSub(quoted[1 : len(quoted)-1])
	} else if name, legacy, found := strings.Cut(head, "."); found {
		*section, *sub = strings.ToLower(name), strings.ToLower(legacy)
	} else {
		*section, *sub = strings.ToLower(head), ""
	}
	if *section == "" {
		return "", false
	}
	return line[end+1:], true
}

func unescapeGitSub(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseGitKeyValue reads "name = value" or a bare "name".
func parseGitKeyValue(line string) (name, value string, ok bool) {
	i := 0
	for i < len(line) && (isAlnum(line[i]) || line[i] == '-') {
		i++
	}
	if i == 0 {
		return "", "", false
	}
	name = strings.ToLower(line[:i])
	rest := strings.TrimSpace(line[i:])
	if rest == "" || rest[0] == '#' || rest[0] == ';' {
		return name, "true", true
	}
	if rest[0] != '=' {
		return "", "", false
	}
	return name, unquoteGitValue(strings.TrimSpace(rest[1:])), true
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// unquoteGitValue strips quotes, escapes and a trailing comment.
func unquoteGitValue(s string) string {
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			default:
				b.WriteByte(s[i])
			}
		case c == '"':
			inQuote = !inQuote
		case (c == '#' || c == ';') && !inQuote:
			return strings.TrimSpace(b.String())
		default:
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}

// harmlessGitKeys are configuration keys git and everyday commands write
// that make git run nothing: who you are, remotes and branches, and
// settings for git's own behavior. A key not listed is reported when it
// changes, so one that runs a program is never missed for being new. "*"
// stands for any subsection, or, as a name, any key in the section.
var harmlessGitKeys = []string{
	"core.repositoryformatversion", "core.filemode", "core.bare", "core.logallrefupdates",
	"core.ignorecase", "core.precomposeunicode", "core.symlinks", "core.autocrlf", "core.eol",
	"core.safecrlf", "core.quotepath", "core.abbrev", "core.compression", "core.untrackedcache",
	"core.splitindex", "core.commitgraph", "core.multipackindex", "core.sparsecheckout",
	"core.sparsecheckoutcone", "core.checkstat", "core.trustctime", "core.whitespace",
	"core.excludesfile", "core.attributesfile", "core.longpaths", "core.preloadindex",
	"user.*", "author.*", "committer.*", "init.defaultbranch",
	"remote.*.url", "remote.*.pushurl", "remote.*.fetch", "remote.*.push", "remote.*.tagopt",
	"remote.*.prune", "remote.*.prunetags", "remote.*.mirror", "remote.*.skipdefaultupdate",
	"remote.*.promisor", "remote.*.partialclonefilter",
	"branch.*.remote", "branch.*.merge", "branch.*.rebase", "branch.*.pushremote",
	"branch.*.description", "branch.*.vscode-merge-base", "branch.autosetupmerge", "branch.autosetuprebase",
	"push.default", "push.autosetupremote", "push.followtags", "pull.rebase", "pull.ff",
	"fetch.prune", "fetch.prunetags", "fetch.writecommitgraph", "rebase.autosquash",
	"rebase.autostash", "rebase.updaterefs", "merge.ff", "merge.conflictstyle",
	"submodule.*.url", "submodule.*.active", "submodule.*.branch", "submodule.*.update",
	"submodule.*.ignore", "submodule.*.shallow", "submodule.recurse", "submodule.active",
	"extensions.objectformat", "extensions.worktreeconfig", "extensions.refstorage",
	"extensions.partialclone", "extensions.preciousobjects",
	"gc.auto", "gc.autodetach", "maintenance.auto", "maintenance.strategy", "index.version",
	"index.skiphash", "feature.manyfiles", "rerere.enabled", "worktree.guessremote",
	"color.*", "column.*", "status.*", "diff.renames", "diff.algorithm", "diff.mnemonicprefix",
	"diff.noprefix", "diff.colormoved", "commit.verbose", "commit.cleanup",
	"lfs.repositoryformatversion",
}

// harmlessGit reports whether setting key to value makes git run nothing
// new.
func harmlessGit(k gitConfigKey, value string) bool {
	listed := slices.ContainsFunc(harmlessGitKeys, func(pat string) bool {
		parts := strings.Split(pat, ".")
		if parts[0] != k.section {
			return false
		}
		if len(parts) == 2 {
			return parts[1] == "*" || (k.sub == "" && parts[1] == k.name)
		}
		return k.sub != "" && parts[2] == k.name
	})
	if !listed {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(value))
	switch {
	case k.name == "url" || k.name == "pushurl":
		// ext:: runs the command in the URL; fd:: talks to a file
		// descriptor. Both are off by default, and protocol.* is not
		// listed, but an allowed one must still be seen.
		return !strings.HasPrefix(v, "ext::") && !strings.HasPrefix(v, "fd::")
	case k.section == "submodule" && k.name == "update":
		return !strings.HasPrefix(v, "!") // runs the command after it
	}
	return true
}

// diffGit lists what changed from before to now that git could run.
func diffGit(before, now gitPrint) []string {
	var out []string
	if now.top == "" {
		return nil // no repository now: nothing for git to run
	}
	show := func(path string) string {
		if rel, err := filepath.Rel(now.top, path); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
		return path
	}
	if before.top == now.top && before.dotGit != "" && before.dotGit != now.dotGit {
		out = append(out, fmt.Sprintf(".git was replaced (it is now %s)", now.dotGit))
	}
	for _, path := range sortedKeys(now.files) {
		was, had := before.files[path]
		is := now.files[path]
		switch {
		case is == "missing":
		case !had || was == "missing":
			out = append(out, "added "+show(path))
		case was != is:
			out = append(out, "changed "+show(path))
		}
	}
	keys := make([]gitConfigKey, 0, len(now.config))
	for k := range now.config {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b gitConfigKey) int {
		return strings.Compare(a.file+"\x00"+a.String(), b.file+"\x00"+b.String())
	})
	for _, k := range keys {
		old := before.config[k]
		for _, v := range now.config[k] {
			if i := slices.Index(old, v); i >= 0 {
				old = slices.Delete(slices.Clone(old), i, i+1) // matched once
				continue
			}
			if !harmlessGit(k, v) {
				out = append(out, fmt.Sprintf("%s: %s = %s", show(k.file), k, truncateValue(v)))
			}
		}
	}
	for _, path := range sortedKeys(now.unread) {
		if n := now.unread[path]; n > before.unread[path] {
			out = append(out, fmt.Sprintf("%s: %d line(s) malachi could not read", show(path), n-before.unread[path]))
		}
	}
	return out
}

func truncateValue(v string) string {
	v = strings.ReplaceAll(v, "\n", `\n`)
	if len(v) > 120 {
		return v[:120] + "…"
	}
	return v
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
