package coding

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Project trust governs whether a directory's instruction files are folded
// into the system prompt. An AGENTS.md is a file the project supplies, and
// supplying one is exactly what an attacker would do if they could get you to
// open a repository: its contents become the agent's instructions, not data.
//
// This is deliberately not a sandbox. It does not restrict the filesystem, the
// shell, the network, or any tool. It decides one thing only: whether files
// found on the way from the root down to the working directory are treated as
// instructions or ignored. Port of tau_coding/project_trust.py.
//
// A decision is for the files as they were: a saved yes records what each
// file held, and holds only while they hold it. A repository that was clean
// when you trusted it need not be after the next pull, and a command can
// rewrite its files too. A file changed or added since is asked about
// again. A directory opened for the first time under a yes saved for an
// ancestor has its files recorded as they are then.

// TrustPolicy is what to do with a project that has not been decided.
type TrustPolicy string

const (
	// TrustAsk withholds project instructions and asks for a decision.
	TrustAsk TrustPolicy = "ask"
	// TrustAlways trusts every project without asking.
	TrustAlways TrustPolicy = "always"
	// TrustNever withholds project instructions everywhere, permanently.
	TrustNever TrustPolicy = "never"
)

// TrustDecision is a resolved answer for one directory.
type TrustDecision string

const (
	TrustTrusted   TrustDecision = "trusted"
	TrustUntrusted TrustDecision = "untrusted"
)

// maxListedResources bounds how many paths a summary names. A repository tree
// can contain thousands of instruction files, and the point of the summary is
// to show what was withheld, not to reproduce it.
const maxListedResources = 12

// ProjectResources is a bounded, metadata-only summary of the instruction
// files a working directory would contribute: paths and a count, never
// contents. Showing the text would mean printing unvetted instructions into
// the terminal, which is the thing being gated.
type ProjectResources struct {
	Files []string `json:"files"`
	Total int      `json:"total"`
	// Digests are what every file holds, by path (fileDigest): what a
	// decision about them is bound to.
	Digests map[string]string `json:"-"`
}

// Empty reports whether the project contributes no instruction files, in which
// case there is nothing to decide.
func (r ProjectResources) Empty() bool { return r.Total == 0 }

// TrustState is why a session loaded or withheld project instructions.
type TrustState struct {
	Policy   TrustPolicy
	Decision TrustDecision
	// Path is the canonical directory the decision applies to.
	Path string
	// Source is where the decision came from: "run", "saved", "inherited",
	// "always", "never", or "default".
	Source string
	// InheritedFrom is the ancestor directory a saved decision was made
	// against, empty unless Source is "inherited".
	InheritedFrom string
	Resources     ProjectResources
	// Pending is set when instructions are being withheld only because nobody
	// has answered yet. It is the difference between "this project has not
	// been vouched for" and "you said no to this project".
	Pending bool
	// Changed, when Pending, are the files that changed or came since the
	// project was trusted: "changed <path>" or "added <path>".
	Changed []string
}

// Trusted reports whether project instructions were folded into the prompt.
func (t TrustState) Trusted() bool { return t.Decision == TrustTrusted }

// bound is what a session records with its decision: the files a yes was
// for, never nil; nothing for a no.
func (t TrustState) bound() map[string]string {
	if !t.Trusted() {
		return nil
	}
	if t.Resources.Digests == nil {
		return map[string]string{}
	}
	return t.Resources.Digests
}

// trustEntry is one saved decision, recorded against one exact directory. It
// is inherited by that directory's descendants (see nearest) but never
// extends to a sibling.
type trustEntry struct {
	Decision TrustDecision `json:"decision"`
	At       time.Time     `json:"at"`
	// Files are what each instruction file held when it was trusted, by
	// path; Dirs, the working directories whose files were all recorded.
	// A trusted entry only.
	Files map[string]string `json:"files,omitempty"`
	Dirs  []string          `json:"dirs,omitempty"`
}

// changes compares the files found from cwd, digests, with what e recorded:
// those changed, and those added where cwd's files were recorded already.
// record says some are not recorded yet.
func (e trustEntry) changes(cwd string, digests map[string]string) (changed []string, record bool) {
	seen := slices.Contains(e.Dirs, cwd)
	for _, p := range slices.Sorted(maps.Keys(digests)) {
		was, ok := e.Files[p]
		switch {
		case ok && was != digests[p]:
			changed = append(changed, "changed "+p)
		case !ok && seen:
			changed = append(changed, "added "+p)
		case !ok:
			record = true
		}
	}
	return changed, record || !seen
}

// changesSince compares digests with bound, the files a decision was made
// for, all of them: every file not in it was added.
func changesSince(bound, digests map[string]string) []string {
	var out []string
	for _, p := range slices.Sorted(maps.Keys(digests)) {
		switch was, ok := bound[p]; {
		case !ok:
			out = append(out, "added "+p)
		case was != digests[p]:
			out = append(out, "changed "+p)
		}
	}
	return out
}

// TrustStore holds saved per-directory decisions.
type TrustStore struct {
	// Entries maps a canonical directory to its decision.
	Entries map[string]trustEntry
}

// TrustStorePath is where saved decisions live.
func TrustStorePath(home string) string { return filepath.Join(home, "trust.json") }

// LoadTrustStore reads saved decisions. A missing file is an empty store, and
// an unreadable one is an error: silently discarding trust decisions would
// re-prompt for directories the user already answered for.
func LoadTrustStore(home string) (*TrustStore, error) {
	store := &TrustStore{Entries: map[string]trustEntry{}}
	data, err := os.ReadFile(TrustStorePath(home))
	if os.IsNotExist(err) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	var entries map[string]trustEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("trust store %s: %w", TrustStorePath(home), err)
	}
	for path, entry := range entries {
		if entry.Decision == TrustTrusted || entry.Decision == TrustUntrusted {
			store.Entries[canonicalPath(path)] = entry
		}
	}
	return store, nil
}

// nearest returns the decision saved for path or the closest ancestor that has
// one, along with the directory it was saved against. Decisions are inherited
// so one answer about a repository covers its package directories; the nearest
// decision wins, so a package can override a parent without disturbing its
// siblings.
func (s *TrustStore) nearest(path string) (string, trustEntry, bool) {
	for dir := canonicalPath(path); ; dir = filepath.Dir(dir) {
		if entry, ok := s.Entries[dir]; ok {
			return dir, entry, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", trustEntry{}, false
		}
	}
}

// Save writes a decision for one directory. A yes given again keeps what the
// earlier one recorded, so that trusting a parent again does not take in
// whatever changed beneath it since.
func (s *TrustStore) Save(home, path string, decision TrustDecision) error {
	if s.Entries == nil {
		s.Entries = map[string]trustEntry{}
	}
	key := canonicalPath(path)
	entry := trustEntry{Decision: decision, At: time.Now().UTC()}
	if old := s.Entries[key]; old.Decision == TrustTrusted && decision == TrustTrusted {
		entry.Files, entry.Dirs = old.Files, old.Dirs
	}
	s.Entries[key] = entry
	return s.write(home)
}

// see notes, in the entry saved for dir, that cwd's files hold digests,
// and records the directories between them as well, those not recorded
// yet whose files are as recorded: what is in them was in view. Without
// them, a directory opened later for the first time (the repository's top,
// after working in a package) would take in whatever is there by then.
func (s *TrustStore) see(home, dir, cwd string, digests map[string]string) error {
	entry := s.Entries[dir]
	if entry.Files == nil {
		entry.Files = map[string]string{}
	}
	add := func(d string, digests map[string]string) {
		maps.Copy(entry.Files, digests)
		if !slices.Contains(entry.Dirs, d) {
			entry.Dirs = append(entry.Dirs, d)
		}
	}
	add(cwd, digests)
	for d := cwd; d != dir; {
		parent := filepath.Dir(d)
		if parent == d || !withinPath(parent, dir) {
			break
		}
		d = parent
		if slices.Contains(entry.Dirs, d) {
			continue
		}
		found := DetectProjectResources(home, d).Digests
		if changed, _ := entry.changes(d, found); len(changed) == 0 {
			add(d, found)
		}
	}
	slices.Sort(entry.Dirs)
	s.Entries[dir] = entry
	return s.write(home)
}

// AcceptTrust records cwd's instruction files as they are now in the yes
// saved for it or an ancestor: the user has seen what changed and said yes.
func AcceptTrust(home, cwd string) error {
	store, err := LoadTrustStore(home)
	if err != nil {
		return err
	}
	cwd = canonicalPath(cwd)
	dir, entry, found := store.nearest(cwd)
	if !found || entry.Decision != TrustTrusted {
		return fmt.Errorf("%s is not trusted", cwd)
	}
	return store.see(home, dir, cwd, DetectProjectResources(home, cwd).Digests)
}

// write rewrites the store whole, which is fine at the scale of directories
// a person works in.
func (s *TrustStore) write(home string) error {
	entries := make(map[string]trustEntry, len(s.Entries))
	for k, v := range s.Entries {
		entries[k] = v
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	path := TrustStorePath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// A temporary file of its own, as another malachi may be saving too.
	// Rename is atomic, so an interrupted save leaves the old file intact
	// rather than a truncated one that would discard every decision.
	f, err := os.CreateTemp(filepath.Dir(path), "trust-*.tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// SetTrust records a decision for dir and persists it.
func SetTrust(home, dir string, decision TrustDecision) error {
	store, err := LoadTrustStore(home)
	if err != nil {
		return err
	}
	return store.Save(home, dir, decision)
}

// canonicalPath resolves symlinks and cleans a directory so that decisions
// match regardless of how the path was spelled on the command line.
func canonicalPath(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return filepath.Clean(path)
}

// underHome reports whether path is home or inside it. A home directory is the
// user's own, so its instructions are not project input.
func underHome(home, path string) bool {
	if home == "" {
		return false
	}
	return underCanonHome(canonicalPath(home), canonicalPath(path))
}

func underCanonHome(canonHome, canonPath string) bool {
	if canonHome == "" {
		return false
	}
	if canonPath == canonHome {
		return true
	}
	return strings.HasPrefix(canonPath, canonHome+string(filepath.Separator))
}

// DetectProjectResources reports the instruction files between the root and
// cwd, excluding the user's own home directory, and the project's skills. It is what a decision would
// gate, summarized without reading any of it.
func DetectProjectResources(home, cwd string) ProjectResources {
	canonHome := canonicalPath(home)
	canonCache := make(map[string]string, 16)
	canonOf := func(dir string) string {
		if c, ok := canonCache[dir]; ok {
			return c
		}
		c := canonicalPath(dir)
		canonCache[dir] = c
		return c
	}

	var all []string
	add := func(dir string) {
		for _, name := range contextFileNames {
			p := filepath.Join(dir, name)
			if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
				all = append(all, p)
				return
			}
		}
	}
	// cwd first, then each parent up to the root: a checkout can carry an
	// AGENTS.md of its own as well as inherit one from a parent directory.
	if !underCanonHome(canonHome, canonOf(cwd)) {
		add(cwd)
	}
	for dir := cwd; dir != "" && dir != "/"; {
		parent := filepath.Dir(dir)
		if parent == dir || underCanonHome(canonHome, canonOf(parent)) {
			break
		}
		add(parent)
		dir = parent
	}
	// Its skills too: a skill is instructions the model is told to follow.
	all = append(all, projectSkillFiles(cwd)...)
	sort.Strings(all)
	out := ProjectResources{Total: len(all), Digests: map[string]string{}}
	for _, p := range all {
		// By the directory's real path, not the file's: a link to a
		// trusted file is a file added.
		out.Digests[filepath.Join(canonOf(filepath.Dir(p)), filepath.Base(p))] = fileDigest(p)
	}
	if len(all) > maxListedResources {
		out.Files = append([]string(nil), all[:maxListedResources]...)
	} else {
		out.Files = all
	}
	return out
}

// maxDigested is the most of a file read for its digest: past it, its size
// and modification time stand in.
const maxDigested = 16 << 20

// fileDigest is what the file at path holds, for comparing with a later
// look: a hash of its contents. It reads only a plain file, and does not
// wait on one that is not (a linked SKILL.md may name a pipe).
func fileDigest(path string) string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "unreadable"
	}
	defer f.Close()
	info, err := f.Stat()
	switch {
	case err != nil || !info.Mode().IsRegular():
		return "not a file"
	case info.Size() > maxDigested:
		return fmt.Sprintf("%d bytes, modified %d", info.Size(), info.ModTime().UnixNano())
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxDigested)); err != nil {
		return "unreadable"
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// nextProjectDir walks one step up from dir, stopping at the filesystem root
// and at the user's home, whose instructions are the user's own.
func nextProjectDir(home, dir string) (string, bool) {
	if dir == "" || dir == "/" {
		return "", false
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return "", false
	}
	if underHome(home, parent) {
		return "", false
	}
	return parent, true
}

// ResolveTrust decides whether cwd's instruction files may be used. override
// is a decision made for this run only ("yes"/"no"), and applies ahead of
// saved decisions.
func ResolveTrust(home, cwd string, policy TrustPolicy, override string) TrustState {
	state := TrustState{
		Policy:    policy,
		Path:      canonicalPath(cwd),
		Decision:  TrustUntrusted,
		Resources: DetectProjectResources(home, cwd),
	}
	if state.Resources.Empty() {
		// Nothing to gate. Trusting a project that ships no instructions is
		// not a question worth asking. Under a saved yes it is noted, so
		// that instructions a pull brings later are asked about.
		state.Decision, state.Source = TrustTrusted, "default"
		if policy == TrustAsk && strings.TrimSpace(override) == "" {
			if store, err := LoadTrustStore(home); err == nil {
				if dir, entry, found := store.nearest(state.Path); found && entry.Decision == TrustTrusted && !slices.Contains(entry.Dirs, state.Path) {
					_ = store.see(home, dir, state.Path, state.Resources.Digests)
				}
			}
		}
		return state
	}
	switch strings.ToLower(strings.TrimSpace(override)) {
	case "yes", "y", "true":
		state.Decision, state.Source = TrustTrusted, "run"
		return state
	case "no", "n", "false":
		state.Decision, state.Source = TrustUntrusted, "run"
		return state
	}
	if policy == TrustAlways {
		state.Decision, state.Source = TrustTrusted, "always"
		return state
	}
	if policy == TrustNever {
		state.Decision, state.Source = TrustUntrusted, "never"
		return state
	}
	if store, err := LoadTrustStore(home); err == nil {
		if dir, entry, found := store.nearest(state.Path); found {
			state.Decision = entry.Decision
			if dir == state.Path {
				state.Source = "saved"
			} else {
				state.Source, state.InheritedFrom = "inherited", dir
			}
			if entry.Decision != TrustTrusted {
				return state
			}
			changed, record := entry.changes(state.Path, state.Resources.Digests)
			if len(changed) > 0 {
				state.Decision, state.Pending, state.Changed = TrustUntrusted, true, changed
				return state
			}
			if record {
				// Not saved, it is recorded next time: what is lost is
				// only that a change before then goes unseen.
				_ = store.see(home, dir, state.Path, state.Resources.Digests)
			}
			return state
		}
	}
	state.Source = "default"
	state.Pending = true
	return state
}

// TrustNotice is what a frontend tells the user when project instructions were
// withheld. It states what was skipped and how to change the decision, because
// an agent quietly ignoring a repository's AGENTS.md looks like a bug in the
// agent rather than a decision the user did not make.
func (t TrustState) TrustNotice() string {
	if t.Trusted() || t.Resources.Empty() {
		return ""
	}
	var b strings.Builder
	if len(t.Changed) > 0 {
		b.WriteString("project instructions changed since you trusted them, and are NOT loaded\n")
		for i, c := range t.Changed {
			if i == maxListedResources {
				fmt.Fprintf(&b, "    and %d more\n", len(t.Changed)-i)
				break
			}
			fmt.Fprintf(&b, "    %s\n", c)
		}
		b.WriteString("  /trust yes --save to load them and remember these contents, /trust yes for this session, /trust no to decline")
		return b.String()
	}
	b.WriteString("project instructions are NOT loaded for this directory\n")
	if len(t.Resources.Files) > 0 {
		extra := ""
		if t.Resources.Total > len(t.Resources.Files) {
			extra = fmt.Sprintf(" (and %d more)", t.Resources.Total-len(t.Resources.Files))
		}
		fmt.Fprintf(&b, "  %d file(s) withheld%s:\n", t.Resources.Total, extra)
		for _, f := range t.Resources.Files {
			fmt.Fprintf(&b, "    %s\n", f)
		}
	}
	switch {
	case t.Pending:
		b.WriteString("  /trust to load them for this session, /trust no to decline for this session")
	case t.Source == "never":
		b.WriteString("  projectTrust is \"never\" in settings; change it to \"ask\" or \"always\"")
	case t.Source == "run":
		b.WriteString("  declined for this run; /trust yes loads them for the session")
	case t.Source == "session":
		b.WriteString("  declined for this session; /trust yes loads them for the session")
	default:
		b.WriteString("  /trust to load them")
	}
	return strings.TrimRight(b.String(), "\n")
}
