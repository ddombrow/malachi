package coding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/sandbox"
)

// In VM mode the session works on a clone of the project, not the project:
// the VM sees the clone where the project is, and the file tools read and
// write the clone, mapping paths so the model sees the project's. What
// changes on either side is synced to the other when a run starts and
// settles, and when a background job ends. Your edits always reach the
// clone. The clone's reach the project unless they would overwrite an
// edit of yours (a conflict), touch a path that runs things outside the
// VM (heldPaths), or review is on: those are held until you apply or
// discard them.
//
// .git is never synced: commits the session makes stay in the clone, and
// what they change arrives in the project as uncommitted changes. Paths
// git ignores are not synced either (build output made in the VM is the
// VM's), nor are hidden paths, which are not cloned.

// DefaultHeldPaths are paths whose changes from the clone always wait for
// the user: they run things on the host without anyone choosing to run
// them (direnv, editors, agents, git hooks managers, CI), or habitually.
// A pattern ending in / covers a directory: one with no other / anywhere
// in the project (an editor or agent opened in a package reads its own),
// one with more only at the top. One without / matches the name at any
// depth. package.json is held only when its scripts change.
var DefaultHeldPaths = []string{
	".envrc", ".env",
	"Makefile", "makefile", "GNUmakefile", "*.mk", "justfile", "Justfile", "Taskfile.yml", "Taskfile.yaml",
	".vscode/", ".zed/", ".idea/", ".devcontainer/", ".fleet/",
	".mcp.json", ".claude/", ".cursor/", ".codex/", ".malachi/", "AGENTS.md", "CLAUDE.md",
	"AGENTS.override.md", "CLAUDE.local.md", "*.code-workspace",
	".agents/", "SKILL.md", ".gemini/", "GEMINI.md", ".windsurf/", ".windsurfrules", ".cursorrules",
	".clinerules", ".clinerules/", ".roo/", ".aider.conf.yml", ".opencode/", "opencode.json", "opencode.jsonc",
	".github/copilot-instructions.md", ".github/instructions/",
	".github/workflows/", ".github/actions/", ".github/hooks/", ".gitlab-ci.yml", ".circleci/", ".buildkite/",
	".pre-commit-config.yaml", ".husky/", ".lefthook.yml", "lefthook.yml",
	".gitattributes", ".gitmodules", ".npmrc", ".yarnrc", ".yarnrc.yml", "package.json",
	".cargo/", "rust-toolchain", "rust-toolchain.toml", "mise.toml", ".mise.toml", ".mise/", "Rakefile",
}

// HeldChange is a change in the clone that waits for the user.
type HeldChange struct {
	Path   string `json:"path"`   // in the project
	Change string `json:"change"` // added, modified or deleted (in the clone)
	// Reason is conflict (you changed it too), held (a path in heldPaths,
	// or a link out of the project), review (review is on) or error (it
	// could not be applied; Detail says why).
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// WorkspaceState is the clone a VM-mode session works on.
type WorkspaceState struct {
	Project string       `json:"project"`
	Clone   string       `json:"clone"`
	Review  bool         `json:"review"`
	Held    []HeldChange `json:"held"`
	Commits *HeldCommits `json:"commits,omitempty"` // commits held, if any
}

// WorkspaceSyncedEvent reports a sync between the project and the clone
// that brought changes back or changed what is held. It is a malachi
// addition.
type WorkspaceSyncedEvent struct {
	Applied []string     `json:"applied"` // project paths the clone's changes reached
	Held    []HeldChange `json:"held"`    // all that is held now
	// Commits is how many commits reached the project; HeldCommits, the
	// commits held now, if any.
	Commits     int          `json:"commits,omitempty"`
	HeldCommits *HeldCommits `json:"heldCommits,omitempty"`
	// Kept, as the session closes, is where its clone is kept because
	// changes are held in it.
	Kept string `json:"kept,omitempty"`
}

// Notice is the event as text, for frontends that show text.
func (e WorkspaceSyncedEvent) Notice() string {
	var b strings.Builder
	if n := len(e.Applied); n > 0 {
		fmt.Fprintf(&b, "%s from the VM reached the project.", plural(n, "change"))
	}
	if e.Commits > 0 {
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "%s from the VM reached the project.", plural(e.Commits, "commit"))
	}
	if len(e.Held) > 0 || e.HeldCommits != nil {
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		b.WriteString("Held from the VM:")
		for _, h := range e.Held {
			fmt.Fprintf(&b, "\n  • %s %s (%s)", h.Change, h.Path, heldReason(h))
		}
		if c := e.HeldCommits; c != nil {
			fmt.Fprintf(&b, "\n  • %s", commitsLine(c))
		}
		if e.Kept != "" {
			fmt.Fprintf(&b, "\nThe clone, with these changes, is kept at %s.", e.Kept)
		} else {
			b.WriteString("\n/apply brings them into the project, /discard puts the project's version back in the VM; both take paths, or all.")
		}
	}
	return b.String()
}

func commitsLine(c *HeldCommits) string {
	what := "commits"
	if c.Count > 0 {
		what = plural(c.Count, "commit")
	}
	if c.Branch != "" {
		what += " on " + c.Branch
	}
	if c.Ref != "" {
		what += ", kept as " + c.Ref
	}
	why := map[string]string{
		"review": "review is on", "held": "they change paths that can run things outside the VM: " + c.Detail,
	}[c.Reason]
	if why == "" {
		why = c.Detail
	}
	return what + " (" + why + ")"
}

func heldReason(h HeldChange) string {
	switch h.Reason {
	case "conflict":
		return "you changed it too"
	case "held":
		if h.Detail != "" {
			return h.Detail
		}
		return "it can run things outside the VM"
	case "review":
		return "review is on"
	}
	return h.Detail
}

// entry is what sync knows of a file or link: enough to tell that it
// changed.
type entry struct {
	mode  fs.FileMode
	size  int64
	mtime int64
	ino   uint64
	link  string
}

// workspace is the clone a VM-mode session works on.
type workspace struct {
	real, clone string // tops, canonical
	dir         string // holds the clone
	hidden      []string
	heldPaths   []string
	git         bool // real is a git work tree, whose ignore rules apply

	mu        sync.Mutex
	lastReal  map[string]entry
	lastClone map[string]entry
	skip      map[string]bool // relative paths not synced (ignored)
	held      map[string]HeldChange
	review    bool
	// The HEADs commits are counted from, and the commits held; see
	// workspace_git.go.
	lastRealHead, lastCloneHead gitHead
	heldCommits                 *HeldCommits
}

// newWorkspace clones real (a directory, canonical) into a new directory,
// without the hidden paths, and records both sides. volumes are the
// folders the settings make volumes of the VM, besides the build folders
// (vmVolumes): where copying is not free, the clone is made without those
// volumes hide.
func newWorkspace(real string, hidden, heldPaths []string, review bool, volumes []string) (*workspace, error) {
	// A linked worktree's .git, or a submodule's, is a file naming a
	// repository outside the project: the clone would name it too, and the
	// VM would write the real repository, its hooks and configuration.
	if info, err := os.Lstat(filepath.Join(real, ".git")); err == nil && !info.IsDir() {
		return nil, fmt.Errorf("VM mode cannot work on %s: its .git is not a directory (a linked worktree or a submodule) but leads to a repository outside it; open the main working tree, or use -sandbox vm-in-place or -sandbox on", real)
	}
	dir, err := os.MkdirTemp("", "malachi-work-")
	if err != nil {
		return nil, err
	}
	dir = sandbox.Canonical(dir)
	w := &workspace{
		real: real, clone: filepath.Join(dir, filepath.Base(real)), dir: dir,
		hidden: hidden, heldPaths: heldPaths, review: review,
		skip: map[string]bool{}, held: map[string]HeldChange{},
	}
	w.git = isGitWorkTree(real)
	w.learnIgnored()
	if err := cloneTree(real, w.clone, w.uncopiedFolders(volumes)); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("cannot clone %s for the VM: %w", real, err)
	}
	for _, h := range hidden {
		if withinPath(h, real) && h != real {
			rel, _ := filepath.Rel(real, h)
			_ = os.RemoveAll(filepath.Join(w.clone, rel))
		}
	}
	w.lastReal, w.lastClone = w.walk(real), w.walk(w.clone)
	w.recordGit()
	return w, nil
}

// isGitWorkTree reports whether dir is the top of a git working tree.
func isGitWorkTree(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run() == nil
}

// toClone maps a path in the project to the clone, leaving others as they
// are; toReal does the reverse.
func (w *workspace) toClone(p string) string { return movePath(p, w.real, w.clone) }
func (w *workspace) toReal(p string) string  { return movePath(p, w.clone, w.real) }

func movePath(p, from, to string) string {
	if !withinPath(p, from) {
		return p
	}
	rel, _ := filepath.Rel(from, p)
	return filepath.Join(to, rel)
}

// learnIgnored records the paths git ignores in the project, which are not
// walked.
func (w *workspace) learnIgnored() {
	if !w.git {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", w.real, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory").Output()
	if err != nil {
		return
	}
	for _, p := range strings.Split(string(out), "\x00") {
		if p = strings.TrimSuffix(p, "/"); p != "" {
			w.skip[p] = true
		}
	}
}

// ignored returns which of rels git ignores in the project, by its rules,
// whether or not they exist there. A directory found ignored is skipped
// from then on.
func (w *workspace) ignored(rels []string) map[string]bool {
	return w.ignoredCtx(context.Background(), rels)
}

func (w *workspace) ignoredCtx(ctx context.Context, rels []string) map[string]bool {
	out := map[string]bool{}
	if !w.git || len(rels) == 0 || ctx.Err() != nil {
		return out
	}
	// Ask about each path and the directories holding it, so a directory
	// made in the VM (target/, dist/) is learned and not walked again.
	ask := map[string]bool{}
	for _, r := range rels {
		ask[r] = true
		for d := path.Dir(r); d != "."; d = path.Dir(d) {
			ask[d+"/"] = true
		}
	}
	var in bytes.Buffer
	for _, a := range slices.Sorted(maps.Keys(ask)) {
		in.WriteString(a + "\x00")
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", "-C", w.real, "check-ignore", "--no-index", "-z", "--stdin")
	cmd.Stdin = &in
	res, _ := cmd.Output() // exit 1: none ignored
	if ctx.Err() != nil {
		return out
	}
	for _, p := range strings.Split(string(res), "\x00") {
		if p == "" {
			continue
		}
		if d, ok := strings.CutSuffix(p, "/"); ok {
			w.skip[d] = true
		} else {
			out[p] = true
		}
	}
	for _, r := range rels {
		if w.skipped(r) {
			out[r] = true
		}
	}
	return out
}

// skipped reports whether rel is, or is inside, a path not synced.
func (w *workspace) skipped(rel string) bool {
	for p := rel; p != "."; p = path.Dir(p) {
		if w.skip[p] {
			return true
		}
	}
	return false
}

// walk records the files and links under root, but for .git directories,
// skipped paths and hidden ones.
func (w *workspace) walk(root string) map[string]entry {
	out, _ := w.walkCtx(context.Background(), root)
	return out
}

func (w *workspace) walkCtx(ctx context.Context, root string) (map[string]entry, []string) {
	out := map[string]entry{}
	var unreadable []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if err != nil {
			if p == root {
				unreadable = append(unreadable, ".: "+err.Error())
			} else if !w.skipped(rel) && !w.hiddenRel(rel) {
				unreadable = append(unreadable, rel+": "+err.Error())
			}
			return nil
		}
		if p == root {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || w.skip[rel] || w.hiddenRel(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" || w.skip[rel] || w.hiddenRel(rel) {
			return nil
		}
		if e, ok := stat(p); ok {
			out[rel] = e
		}
		return nil
	})
	return out, unreadable
}

func (w *workspace) hiddenRel(rel string) bool {
	real := filepath.Join(w.real, filepath.FromSlash(rel))
	return slices.ContainsFunc(w.hidden, func(h string) bool { return withinPath(real, h) })
}

// stat records the file or link at p; ok is false for anything else.
func stat(p string) (entry, bool) {
	info, err := os.Lstat(p)
	if err != nil {
		return entry{}, false
	}
	e := entry{mode: info.Mode(), size: info.Size(), mtime: info.ModTime().UnixNano()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		e.ino = uint64(st.Ino)
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		e.link, _ = os.Readlink(p)
	case !info.Mode().IsRegular():
		return entry{}, false
	}
	return e, true
}

// sync brings each side's changes since the last sync to the other, files
// and then commits, but for what is held, and reports what reached the
// project and whether what is held is not what it was.
func (w *workspace) sync() (applied []string, commits int, heldChanged bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	beforeCommits := w.heldCommits
	nowReal, nowClone := w.walk(w.real), w.walk(w.clone)
	var changed []string
	for rel := range union(w.lastReal, nowReal, w.lastClone, nowClone) {
		if !sameEntry(w.lastReal, nowReal, rel) || !sameEntry(w.lastClone, nowClone, rel) {
			changed = append(changed, rel)
		}
	}
	ignored := w.ignored(changed)
	before := maps.Clone(w.held)
	clear(w.held)
	slices.Sort(changed)
	for _, rel := range changed {
		if ignored[rel] {
			delete(w.lastReal, rel)
			delete(w.lastClone, rel)
			continue
		}
		realChanged := !sameEntry(w.lastReal, nowReal, rel)
		cloneChanged := !sameEntry(w.lastClone, nowClone, rel)
		switch {
		case realChanged && !cloneChanged:
			w.copyLocked(rel, w.real, w.clone)
		case cloneChanged && !realChanged:
			if reason, detail := w.holdReason(rel); reason != "" {
				w.held[rel] = w.heldChange(rel, nowClone, reason, detail)
			} else if err := w.copyLocked(rel, w.clone, w.real); err != nil {
				w.held[rel] = w.heldChange(rel, nowClone, "error", err.Error())
			} else {
				applied = append(applied, filepath.Join(w.real, filepath.FromSlash(rel)))
			}
		default: // both
			if w.sameContent(rel) {
				w.record(rel)
			} else {
				w.held[rel] = w.heldChange(rel, nowClone, "conflict", "")
			}
		}
	}
	commits = w.syncGit(false)
	return applied, commits, !maps.Equal(before, w.held) || !sameHeldCommits(beforeCommits, w.heldCommits)
}

func sameHeldCommits(a, b *HeldCommits) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// holdReason is why the clone's change to rel waits for the user, or "",
// with a detail where the reason alone does not say it.
func (w *workspace) holdReason(rel string) (reason, detail string) {
	if w.review {
		return "review", ""
	}
	if heldPath(w.heldPaths, rel) {
		if isPackageJSON(rel) && !w.scriptsChanged(rel) {
			return "", ""
		}
		return "held", ""
	}
	if e, ok := stat(filepath.Join(w.clone, rel)); ok && e.link != "" && linkLeaves(rel, e.link) {
		return "held", "a link out of the project, to " + e.link
	}
	return "", ""
}

func (w *workspace) heldChange(rel string, nowClone map[string]entry, reason, detail string) HeldChange {
	change := "modified"
	_, inClone := nowClone[rel]
	_, wasInReal := w.lastReal[rel]
	switch {
	case !inClone:
		change = "deleted"
	case !wasInReal:
		change = "added"
	}
	return HeldChange{Path: filepath.Join(w.real, filepath.FromSlash(rel)), Change: change, Reason: reason, Detail: detail}
}

// heldPath reports whether rel matches one of patterns (see
// DefaultHeldPaths). Case is ignored: on macOS's file systems .ENVRC is
// .envrc, and a pattern must not miss it.
func heldPath(patterns []string, rel string) bool {
	rel = strings.ToLower(rel)
	for _, p := range patterns {
		p = strings.ToLower(p)
		if dir, ok := strings.CutSuffix(p, "/"); ok {
			if rel == dir || strings.HasPrefix(rel, dir+"/") {
				return true
			}
			if !strings.Contains(dir, "/") && (strings.HasSuffix(rel, "/"+dir) || strings.Contains(rel, "/"+dir+"/")) {
				return true
			}
			continue
		}
		if strings.Contains(p, "/") {
			if ok, _ := path.Match(p, rel); ok {
				return true
			}
			continue
		}
		if ok, _ := path.Match(p, path.Base(rel)); ok {
			return true
		}
	}
	return false
}

// linkLeaves reports whether a link at rel to target points out of the
// project.
func linkLeaves(rel, target string) bool {
	if path.IsAbs(target) {
		return true
	}
	j := path.Join(path.Dir(rel), target)
	return j == ".." || strings.HasPrefix(j, "../")
}

func isPackageJSON(rel string) bool { return strings.EqualFold(path.Base(rel), "package.json") }

// maxPackageJSON is the largest package.json compared: past it, the two
// sides cannot be told the same.
const maxPackageJSON = 16 << 20

// scriptsChanged reports whether the package.json at rel differs, between
// the project and the clone, in what runs things (runningKeys), or cannot
// be compared.
func (w *workspace) scriptsChanged(rel string) bool {
	read := func(dir string) ([]byte, bool) {
		data, err := readIn(dir, filepath.FromSlash(rel), maxPackageJSON)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, true
		}
		return data, err == nil
	}
	da, okA := read(w.real)
	db, okB := read(w.clone)
	return !okA || !okB || packageRunsDiffer(da, db)
}

// runningKeys are the keys of package.json that make npm and its kin run
// things: scripts, the package manager Corepack fetches and runs, and a
// native build.
var runningKeys = []string{"scripts", "packagemanager", "gypfile"}

// packageRunsDiffer reports whether two package.json files (nil: none)
// differ in runningKeys, or cannot be compared. The keys are read as they
// stand, in order, in any case and however often: Go's decoding takes a
// key in any case and the last of several, where Node takes it as
// written, so one file could read as unchanged here and run something
// new there.
func packageRunsDiffer(a, b []byte) bool {
	ka, okA := packageRunning(a)
	kb, okB := packageRunning(b)
	return !okA || !okB || !slices.Equal(ka, kb)
}

// packageRunning is what in a package.json (nil: none) makes npm and its
// kin run things: each of runningKeys present, as written, with its value,
// in order. It is false when the file cannot be read as an object.
func packageRunning(data []byte) ([]string, bool) {
	if data == nil {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}
		k, _ := t.(string)
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		if slices.Contains(runningKeys, strings.ToLower(k)) {
			canon, _ := json.Marshal(v)
			out = append(out, k+"\x00"+string(canon))
		}
	}
	return out, true
}

// copyLocked makes rel under to what it is under from: a copy, or gone.
// Nothing under to that is a link is followed, so a write cannot land
// outside it.
func (w *workspace) copyLocked(rel, from, to string) error {
	err := copyEntry(rel, from, to)
	if err == nil {
		w.record(rel)
	}
	return err
}

// record notes rel as both sides have it now.
func (w *workspace) record(rel string) {
	for _, side := range []struct {
		root string
		last map[string]entry
	}{{w.real, w.lastReal}, {w.clone, w.lastClone}} {
		if e, ok := stat(filepath.Join(side.root, filepath.FromSlash(rel))); ok {
			side.last[rel] = e
		} else {
			delete(side.last, rel)
		}
	}
}

// Both sides are worked on through an os.Root (see rootfs.go): the clone
// is the VM's, which may swap a directory for a link while this runs, and
// nothing read or written may then be outside the side it belongs to.
func copyEntry(rel, from, to string) error {
	name := filepath.FromSlash(rel)
	dst := filepath.Join(to, name)
	if err := noLinksBelow(to, filepath.Dir(dst)); err != nil {
		return err
	}
	srcRoot, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer srcRoot.Close()
	dstRoot, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer dstRoot.Close()
	info, err := srcRoot.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		if err := dstRoot.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		pruneEmpty(to, filepath.Dir(dst))
		return nil
	}
	if err != nil {
		return err
	}
	if info, err := dstRoot.Lstat(name); err == nil && info.IsDir() {
		return fmt.Errorf("%s is a directory", dst)
	}
	if err := dstRoot.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	tmp := tempName(name)
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := srcRoot.Readlink(name)
		if err != nil {
			return err
		}
		if err := dstRoot.Symlink(target, tmp); err != nil {
			return err
		}
	case info.Mode().IsRegular():
		src, err := srcRoot.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		// No set-id bits reach the project.
		err = cloneInto(src, dstRoot, tmp, info.Mode().Perm())
		src.Close()
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("%s is not a file or a link", filepath.Join(from, name))
	}
	if err := dstRoot.Rename(tmp, name); err != nil {
		_ = dstRoot.Remove(tmp)
		return err
	}
	return nil
}

// noLinksBelow refuses dir when a directory between root and it is a link.
func noLinksBelow(root, dir string) error {
	for d := dir; withinPath(d, root) && d != root; d = filepath.Dir(d) {
		if info, err := os.Lstat(d); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a link", d)
		}
	}
	return nil
}

// pruneEmpty removes dir and its parents up to root while they are empty.
func pruneEmpty(root, dir string) {
	for d := dir; withinPath(d, root) && d != root; d = filepath.Dir(d) {
		if os.Remove(d) != nil {
			return
		}
	}
}

func sameEntry(a, b map[string]entry, rel string) bool {
	x, inA := a[rel]
	y, inB := b[rel]
	return inA == inB && x == y
}

// sameContent reports whether rel is the same file or link in the project
// and the clone.
func (w *workspace) sameContent(rel string) bool {
	rel = filepath.FromSlash(rel)
	ea, okA := stat(filepath.Join(w.real, rel))
	eb, okB := stat(filepath.Join(w.clone, rel))
	switch {
	case !okA || !okB:
		return okA == okB
	case ea.link != "" || eb.link != "":
		return ea.link == eb.link
	case ea.size != eb.size:
		return false
	}
	x, err1 := readIn(w.real, rel, ea.size)
	y, err2 := readIn(w.clone, rel, eb.size)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

func union(ms ...map[string]entry) map[string]bool {
	out := map[string]bool{}
	for _, m := range ms {
		for k := range m {
			out[k] = true
		}
	}
	return out
}

// resolve applies (toProject) or discards held changes at paths (in the
// project or the clone), or all of them when paths is empty, and returns
// the project paths it settled.
func (w *workspace) resolve(paths []string, toProject bool) ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rels, err := w.heldRelsLocked(paths)
	if err != nil {
		return nil, err
	}
	var done []string
	var errs []error
	settleCommits := func() {
		if len(paths) > 0 || w.heldCommits == nil {
			return
		}
		if toProject {
			if n := w.syncGit(true); n > 0 {
				done = append(done, fmt.Sprintf("%s on %s", plural(n, "commit"), shortBranch(w.lastRealHead.ref)))
			} else if w.heldCommits != nil {
				errs = append(errs, fmt.Errorf("the commits from the VM cannot be applied: %s", w.heldCommits.Detail))
			}
		} else {
			cloneNow, _ := w.cloneHead()
			realNow, _ := w.realHead()
			w.heldCommits = nil
			if err := w.commitsToClone(realNow, cloneNow); err != nil {
				errs = append(errs, err)
			} else if w.heldCommits == nil {
				done = append(done, "the VM's commits (kept in the project under refs/malachi/vm/)")
			}
		}
	}
	for _, rel := range rels {
		from, to := w.real, w.clone
		if toProject {
			from, to = w.clone, w.real
		}
		if err := w.copyLocked(rel, from, to); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(w.held, rel)
		done = append(done, filepath.Join(w.real, filepath.FromSlash(rel)))
	}
	settleCommits() // all of it: the commits too, once the files are settled
	return done, errors.Join(errs...)
}

func (w *workspace) state() WorkspaceState {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := WorkspaceState{Project: w.real, Clone: w.clone, Review: w.review, Held: []HeldChange{}, Commits: w.heldCommits}
	for _, rel := range slices.Sorted(maps.Keys(w.held)) {
		st.Held = append(st.Held, w.held[rel])
	}
	return st
}

func (w *workspace) setReview(on bool) {
	w.mu.Lock()
	w.review = on
	w.mu.Unlock()
}

// close removes the clone, unless changes are held in it, which it keeps
// and names.
func (w *workspace) close() (kept string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.held) > 0 || w.heldCommits != nil {
		return w.clone
	}
	_ = os.RemoveAll(w.dir)
	return ""
}

// wrap returns t working on the clone: paths in the project given in its
// arguments are moved to the clone, and the clone's paths in its results
// and errors are moved back, so the model sees only the project.
func (w *workspace) wrap(t *agent.Tool) *agent.Tool {
	wrapped := *t
	exec := t.Execute
	wrapped.Execute = func(ctx context.Context, id string, args map[string]any, onUpdate func(agent.ToolResult)) (agent.ToolResult, error) {
		moved := maps.Clone(args)
		if p, ok := moved["path"].(string); ok {
			moved["path"] = w.argToClone(p)
		}
		if ps, ok := moved["paths"].([]any); ok {
			out := make([]any, len(ps))
			for i, p := range ps {
				if s, ok := p.(string); ok {
					out[i] = w.argToClone(s)
				} else {
					out[i] = p
				}
			}
			moved["paths"] = out
		}
		update := onUpdate
		if onUpdate != nil {
			update = func(r agent.ToolResult) { onUpdate(w.resultToReal(r)) }
		}
		r, err := exec(ctx, id, moved, update)
		if err != nil {
			err = errors.New(strings.ReplaceAll(err.Error(), w.clone, w.real))
		}
		return w.resultToReal(r), err
	}
	return &wrapped
}

// argToClone moves a path the model gave into the clone when it names
// something in the project, by any path that leads there: /tmp/proj for a
// project at /private/tmp/proj, or a link to the project. Links inside the
// project are left for the tool to follow in the clone.
func (w *workspace) argToClone(p string) string {
	p = resolveIfAbs(p)
	if !filepath.IsAbs(p) || withinPath(p, w.real) {
		return w.toClone(p)
	}
	for dir := p; ; {
		if sandbox.Canonical(dir) == w.real {
			rel, _ := filepath.Rel(dir, p)
			return filepath.Join(w.clone, rel)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		dir = parent
	}
}

// resolveIfAbs expands ~ in p, which is otherwise left as given: a
// relative path is resolved by the tool, against the clone.
func resolveIfAbs(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || filepath.IsAbs(p) {
		return resolvePath("/", p)
	}
	return p
}

func (w *workspace) resultToReal(r agent.ToolResult) agent.ToolResult {
	content := make([]agent.Content, len(r.Content))
	for i, c := range r.Content {
		if t, ok := c.(*agent.TextContent); ok {
			moved := *t
			moved.Text = strings.ReplaceAll(t.Text, w.clone, w.real)
			c = &moved
		}
		content[i] = c
	}
	r.Content = content
	r.Details = w.valueToReal(r.Details)
	return r
}

// valueToReal moves the clone's paths in v back to the project. Maps and
// slices from JSON are walked; any other value goes through JSON and back
// into its own type, so frontends that look for it still find it.
func (w *workspace) valueToReal(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return strings.ReplaceAll(x, w.clone, w.real)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = w.valueToReal(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = w.valueToReal(e)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = strings.ReplaceAll(e, w.clone, w.real)
		}
		return out
	}
	data, err := json.Marshal(v)
	if err != nil || !bytes.Contains(data, []byte(jsonText(w.clone))) {
		return v
	}
	data = bytes.ReplaceAll(data, []byte(jsonText(w.clone)), []byte(jsonText(w.real)))
	t := reflect.TypeOf(v)
	ptr := reflect.New(t)
	if json.Unmarshal(data, ptr.Interface()) != nil {
		return v
	}
	return ptr.Elem().Interface()
}

// jsonText is s as it appears inside a JSON string.
func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}
