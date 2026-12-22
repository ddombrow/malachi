package coding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// maxHeldFileBytes is the largest side of a held change shown line by
// line; a larger one is shown as differing, like a binary file.
const maxHeldFileBytes = 512 << 10

// HeldDiff shows what the changes from the VM held for the user would do
// to the project. It is a malachi addition.
type HeldDiff struct {
	// Patch is a unified patch from the project to the clone, one file per
	// held change, with git-style headers (a/ is the project, b/ the
	// clone). It is made by malachi, not git: nothing the VM wrote runs.
	Patch string `json:"patch"`
	// Truncated says files were left out to stay within
	// MaxWorkingDiffBytes.
	Truncated bool `json:"truncated,omitempty"`
	// Unreadable are held changes that cannot be shown, each as "path:
	// why" (a link on the way out of the clone, say).
	Unreadable []string `json:"unreadable,omitempty"`
	// Commits is the log of the held commits with the files each changed,
	// from the project's repository, which keeps them at HeldCommits.Ref.
	Commits string `json:"commits,omitempty"`
}

// HeldDiff shows the held changes at paths (in the project), or all of
// them without paths, and the held commits when showing all.
func (s *Session) HeldDiff(paths []string) (HeldDiff, error) {
	if s.work == nil {
		return HeldDiff{}, errNoWorkspace
	}
	return s.work.heldDiff(paths)
}

func (w *workspace) heldDiff(paths []string) (HeldDiff, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rels, err := w.heldRelsLocked(paths)
	if err != nil {
		return HeldDiff{}, err
	}
	var d HeldDiff
	var b strings.Builder
	for _, rel := range rels {
		p, err := w.filePatch(rel)
		if err != nil {
			d.Unreadable = append(d.Unreadable, rel+": "+err.Error())
			continue
		}
		if b.Len()+len(p) > MaxWorkingDiffBytes {
			d.Truncated = true
			break
		}
		b.WriteString(p)
	}
	d.Patch = b.String()
	if len(paths) == 0 && w.heldCommits != nil && w.heldCommits.Ref != "" {
		// The project's own repository, where the commits wait: its
		// configuration is the user's, and the diff programs it could
		// name are not run.
		// A project with no commits yet has no HEAD to start from: every
		// held commit is new.
		since := w.heldCommits.Ref
		if head, _ := w.realHead(); head.sha != "" {
			since = "HEAD.." + since
		}
		out, err := w.runGit(nil, nil, "log", "--no-color", "--no-ext-diff", "--no-textconv",
			"--format=%h %s", "--stat=100", since, "--")
		if err != nil {
			return d, err
		}
		d.Commits = strings.TrimSpace(string(out))
	}
	return d, nil
}

// heldRelsLocked are the held changes at paths, relative to the project's
// top, or all of them without paths. w.mu must be held.
func (w *workspace) heldRelsLocked(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return slices.Sorted(maps.Keys(w.held)), nil
	}
	var rels []string
	for _, p := range paths {
		p = w.toReal(w.argToClone(resolvePath(w.real, p)))
		rel, err := filepath.Rel(w.real, p)
		if err != nil || !withinPath(p, w.real) {
			return nil, fmt.Errorf("%s is not in the project", p)
		}
		rel = filepath.ToSlash(rel)
		if _, ok := w.held[rel]; !ok {
			return nil, fmt.Errorf("no change is held at %s", p)
		}
		rels = append(rels, rel)
	}
	return rels, nil
}

// side is one side of a held change: absent, a link, or a file.
type side struct {
	present bool
	mode    string // git's: 100644, 100755 or 120000
	text    string // the file's content, or the link's target
	binary  bool   // not text, or too large to show
	err     error
}

// readSide reads rel in top through top's root, so a link the VM put on
// the way leads nowhere.
func readSide(top, rel string) side {
	root, err := os.OpenRoot(top)
	if err != nil {
		return side{err: err}
	}
	defer root.Close()
	name := filepath.FromSlash(rel)
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return side{}
	case err != nil:
		return side{err: err}
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := root.Readlink(name)
		return side{present: true, mode: "120000", text: target, err: err}
	case !info.Mode().IsRegular():
		return side{present: true, mode: "100644", binary: true}
	}
	s := side{present: true, mode: "100644"}
	if info.Mode()&0o111 != 0 {
		s.mode = "100755"
	}
	data, err := readIn(top, name, maxHeldFileBytes)
	switch {
	case errors.Is(err, errTooBig):
		s.binary = true
	case err != nil:
		s.err = err
	case bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 || !utf8.Valid(data):
		s.binary = true
	default:
		s.text = string(data)
	}
	return s
}

// filePatch is the patch of the held change at rel, from the project to
// the clone, or why it cannot be read.
func (w *workspace) filePatch(rel string) (string, error) {
	a, b := readSide(w.real, rel), readSide(w.clone, rel)
	if err := errors.Join(a.err, b.err); err != nil {
		return "", err
	}
	var h strings.Builder
	fmt.Fprintf(&h, "diff --git a/%s b/%s\n", rel, rel)
	from, to := "a/"+rel, "b/"+rel
	switch {
	case !a.present && !b.present:
		return h.String(), nil
	case !a.present:
		fmt.Fprintf(&h, "new file mode %s\n", b.mode)
		from = "/dev/null"
	case !b.present:
		fmt.Fprintf(&h, "deleted file mode %s\n", a.mode)
		to = "/dev/null"
	case a.mode != b.mode:
		fmt.Fprintf(&h, "old mode %s\nnew mode %s\n", a.mode, b.mode)
	}
	if a.binary || b.binary {
		fmt.Fprintf(&h, "Binary files %s and %s differ\n", from, to)
		return h.String(), nil
	}
	patch, changed := UnifiedDiff(rel, a.text, b.text)
	if changed == 0 {
		return h.String(), nil
	}
	// UnifiedDiff names the file the same on both sides; the hunks follow
	// its first two lines.
	_, hunks, _ := strings.Cut(patch, "\n")
	_, hunks, _ = strings.Cut(hunks, "\n")
	fmt.Fprintf(&h, "--- %s\n+++ %s\n%s", from, to, hunks)
	return h.String(), nil
}

// cloneDiffResult is the read-only diff of the VM clone relative to the
// project, including whether output was truncated and any paths that could not
// be walked or read.
type cloneDiffResult struct {
	Patch      string
	Truncated  bool
	Unreadable []string
}

// cloneDiff returns a bounded unified patch of files changed in the VM clone
// relative to the project (both unsynced edits from the active run and held
// changes), computed purely in Go without syncing or running git on the clone.
// Walk or read errors are reported in Unreadable instead of silently dropped.
// It stops early and returns an empty result if ctx is cancelled or expires.
func (w *workspace) cloneDiff(ctx context.Context, maxBytes int) cloneDiffResult {
	if maxBytes <= 0 || ctx.Err() != nil {
		return cloneDiffResult{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx.Err() != nil {
		return cloneDiffResult{}
	}
	nowClone, unreadable := w.walkCtx(ctx, w.clone)
	if ctx.Err() != nil {
		return cloneDiffResult{}
	}
	var changed []string
	for rel := range union(w.lastClone, nowClone) {
		if !sameEntry(w.lastClone, nowClone, rel) {
			changed = append(changed, rel)
		}
	}
	for rel := range w.held {
		if !slices.Contains(changed, rel) {
			changed = append(changed, rel)
		}
	}
	if ctx.Err() != nil {
		return cloneDiffResult{}
	}
	if len(changed) == 0 {
		return cloneDiffResult{Unreadable: unreadable}
	}
	ignored := w.ignoredCtx(ctx, changed)
	if ctx.Err() != nil {
		return cloneDiffResult{}
	}
	slices.Sort(changed)
	var b strings.Builder
	truncated := false
	for _, rel := range changed {
		if ctx.Err() != nil {
			return cloneDiffResult{}
		}
		if ignored[rel] {
			continue
		}
		p, err := w.filePatch(rel)
		if err != nil {
			unreadable = append(unreadable, rel+": "+err.Error())
			continue
		}
		if p == "" {
			continue
		}
		if b.Len()+len(p) > maxBytes {
			truncated = true
			rem := maxBytes - b.Len()
			if rem > 0 {
				b.WriteString(reviewToolExcerpt(p, rem))
			}
			break
		}
		b.WriteString(p)
	}
	return cloneDiffResult{
		Patch:      strings.TrimSpace(b.String()),
		Truncated:  truncated,
		Unreadable: unreadable,
	}
}
