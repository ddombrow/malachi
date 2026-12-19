package coding

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Commits travel between the clone and the project as well as files. The
// clone has its own .git, where the session commits as it likes; when a
// run settles, commits on the project's branch come back to it, and the
// project's own commits go to the clone when a run starts.
//
// git never runs in the clone on the host: the model writes the clone's
// configuration and hooks, and git would run them, outside the VM. git runs
// only in the project, reading the clone's objects as data
// (GIT_ALTERNATE_OBJECT_DIRECTORIES), and the clone's refs are read and
// written as files.
//
// Commits come back by fast-forward, only: the project on the same branch,
// at an ancestor of the clone's head, with nothing staged, and none of the
// commits touching a path that is held (DefaultHeldPaths, or a file whose
// change is held). Otherwise they wait, as held files do, under
// refs/malachi/vm/<branch> in the project, so they are never lost.

// HeldCommits are commits in the clone that wait for the user.
type HeldCommits struct {
	Branch string `json:"branch"` // the clone's branch, or "" when its HEAD is detached
	Ref    string `json:"ref"`    // where the project keeps them meanwhile
	Count  int    `json:"count"`
	// Reason is review, held (they change paths that are held; Detail
	// names them), branch (the clone is on another branch, or detached),
	// diverged (the project has commits the clone has not), staged (you
	// have staged changes, or the VM has, which bringing commits either
	// way would lose) or error.
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// gitHead is a HEAD: the branch it is on (refs/heads/...), "" when
// detached, and its commit, "" on an unborn branch.
type gitHead struct{ ref, sha string }

var (
	shaPattern     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	branchPattern  = regexp.MustCompile(`^refs/heads/[A-Za-z0-9._/+-]+$`)
	errNoCloneHEAD = errors.New("the VM's repository has no readable HEAD")
)

// gitOK reports whether commits can travel: the project is a work tree
// whose .git is a directory, cloned with it.
func (w *workspace) gitOK() bool {
	info, err := os.Lstat(filepath.Join(w.clone, ".git"))
	return w.git && err == nil && info.IsDir()
}

// runGit runs git in the project with extra environment, giving its
// standard output.
func (w *workspace) runGit(env []string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", w.real}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("git %s: %s", args[0], msg)
		}
	}
	return out, err
}

// withClone is the environment that lets git in the project read the
// clone's objects. Those are the VM's to write, so they are refused when
// they lead elsewhere: through a link, or alternates of their own, git
// would read other repositories on the computer into the project's.
func (w *workspace) withClone() ([]string, error) {
	objects := filepath.Join(w.clone, ".git", "objects")
	for _, d := range []string{filepath.Dir(objects), objects} {
		if info, err := os.Lstat(d); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("the VM's %s is not a directory", d)
		}
	}
	if _, err := os.Lstat(filepath.Join(objects, "info", "alternates")); !errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("the VM's repository borrows objects from elsewhere (objects/info/alternates)")
	}
	return []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects}, nil
}

func (w *workspace) realHead() (gitHead, error) {
	var h gitHead
	if out, err := w.runGit(nil, nil, "symbolic-ref", "-q", "HEAD"); err == nil {
		h.ref = strings.TrimSpace(string(out))
	}
	if out, err := w.runGit(nil, nil, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err == nil {
		h.sha = strings.TrimSpace(string(out))
	}
	return h, nil
}

// cloneHead reads the clone's HEAD from its files.
func (w *workspace) cloneHead() (gitHead, error) {
	head, err := readSmall(w.clone, filepath.Join(".git", "HEAD"))
	if err != nil {
		return gitHead{}, errNoCloneHEAD
	}
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		if !branchPattern.MatchString(ref) || strings.Contains(ref, "..") {
			return gitHead{}, fmt.Errorf("the VM's HEAD names %q", ref)
		}
		sha, err := w.cloneRef(ref)
		return gitHead{ref: ref, sha: sha}, err
	}
	if !shaPattern.MatchString(head) {
		return gitHead{}, errNoCloneHEAD
	}
	return gitHead{sha: head}, nil
}

// cloneRef resolves a branch in the clone: its loose ref, else its line in
// packed-refs, else "" (unborn).
func (w *workspace) cloneRef(ref string) (string, error) {
	if sha, err := readSmall(w.clone, filepath.Join(".git", filepath.FromSlash(ref))); err == nil {
		if !shaPattern.MatchString(sha) {
			return "", fmt.Errorf("the VM's %s holds %q", ref, sha)
		}
		return sha, nil
	}
	f, err := openNoLinks(w.clone, filepath.Join(".git", "packed-refs"))
	if err != nil {
		return "", nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if sha, name, ok := strings.Cut(sc.Text(), " "); ok && name == ref && shaPattern.MatchString(sha) {
			return sha, nil
		}
	}
	return "", nil
}

// readSmall reads a short file under dir, refusing links on the way, and
// trims it.
func readSmall(dir, rel string) (string, error) {
	f, err := openNoLinks(dir, rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var buf [256]byte
	n, _ := f.Read(buf[:])
	return strings.TrimSpace(string(buf[:n])), nil
}

// maxIndex bounds the clone's index malachi copies to read.
const maxIndex = 1 << 30

// copyCloneIndex copies the clone's index into a file of malachi's own and
// returns its path; with no index, the path of none.
func (w *workspace) copyCloneIndex() (string, error) {
	dst := filepath.Join(w.dir, "vm-index")
	_ = os.Remove(dst)
	src, err := openIn(w.clone, filepath.Join(".git", "index"))
	if errors.Is(err, fs.ErrNotExist) {
		return dst, nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read the VM's git index: %w", err)
	}
	defer src.Close()
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(src, maxIndex+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxIndex {
		err = errors.New("the VM's git index is too large")
	}
	if err != nil {
		_ = os.Remove(dst)
		return "", err
	}
	return dst, nil
}

func openNoLinks(dir, rel string) (*os.File, error) { return openIn(dir, rel) }

// recordGit notes both HEADs as they are, as the point commits are
// counted from.
func (w *workspace) recordGit() {
	if !w.gitOK() {
		return
	}
	w.lastRealHead, _ = w.realHead()
	w.lastCloneHead, _ = w.cloneHead()
}

// syncGit brings commits each way since the last sync, after the files
// have been. force applies commits that are held for review or for the
// paths they change. It returns how many commits reached the project.
func (w *workspace) syncGit(force bool) (applied int) {
	w.heldCommits = nil
	if !w.gitOK() {
		return 0
	}
	cloneNow, err := w.cloneHead()
	if err != nil {
		w.heldCommits = &HeldCommits{Reason: "error", Detail: err.Error()}
		return 0
	}
	realNow, _ := w.realHead()
	cloneMoved := cloneNow != w.lastCloneHead
	realMoved := realNow != w.lastRealHead
	switch {
	case cloneMoved:
		n, err := w.commitsToProject(realNow, cloneNow, force)
		if err != nil {
			w.heldCommits = &HeldCommits{Branch: shortBranch(cloneNow.ref), Reason: "error", Detail: err.Error()}
		}
		return n
	case realMoved:
		if err := w.commitsToClone(realNow, cloneNow); err != nil {
			w.heldCommits = &HeldCommits{Branch: shortBranch(cloneNow.ref), Reason: "error", Detail: "your commits could not reach the VM: " + err.Error()}
		}
	}
	return 0
}

func shortBranch(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }

// commitsToProject brings the clone's commits into the project, or holds
// them there under refs/malachi/vm/.
func (w *workspace) commitsToProject(realNow, cloneNow gitHead, force bool) (int, error) {
	if cloneNow.sha == "" {
		w.recordGit()
		return 0, nil // an unborn branch: nothing to bring
	}
	if err := w.importCommits(cloneNow.sha); err != nil {
		return 0, err
	}
	keep := "refs/malachi/vm/HEAD"
	if cloneNow.ref != "" {
		keep = "refs/malachi/vm/" + shortBranch(cloneNow.ref)
	}
	if _, err := w.runGit(nil, nil, "update-ref", keep, cloneNow.sha); err != nil {
		return 0, err
	}
	count := w.countCommits(realNow.sha, cloneNow.sha)
	hold := func(reason, detail string) (int, error) {
		w.heldCommits = &HeldCommits{Branch: shortBranch(cloneNow.ref), Ref: keep, Count: count, Reason: reason, Detail: detail}
		return 0, nil
	}
	switch {
	case cloneNow.ref == "":
		return hold("branch", "the VM's HEAD is detached")
	case cloneNow.ref != realNow.ref:
		return hold("branch", fmt.Sprintf("the VM is on %s, the project on %s", shortBranch(cloneNow.ref), orDetached(realNow.ref)))
	case realNow.sha != "" && !w.isAncestor(realNow.sha, cloneNow.sha):
		return hold("diverged", "merge "+keep+" yourself, or discard them")
	case w.review && !force:
		return hold("review", "")
	}
	if paths := w.heldPathsIn(realNow.sha, cloneNow.sha); len(paths) > 0 && !force {
		return hold("held", strings.Join(paths, ", "))
	}
	if _, err := w.runGit(nil, nil, "diff", "--cached", "--quiet"); err != nil {
		return hold("staged", "you have staged changes in the project")
	}
	old := realNow.sha
	if old == "" {
		old = strings.Repeat("0", len(cloneNow.sha)) // must not exist yet
	}
	if _, err := w.runGit(nil, nil, "update-ref", "-m", "malachi: commits from the VM", cloneNow.ref, cloneNow.sha, old); err != nil {
		return 0, err
	}
	// The files are in place already; the index follows the new HEAD.
	if _, err := w.runGit(nil, nil, "reset", "-q"); err != nil {
		return 0, err
	}
	w.recordGit()
	return count, nil
}

func orDetached(ref string) string {
	if ref == "" {
		return "a detached HEAD"
	}
	return shortBranch(ref)
}

// importCommits copies what the project lacks of sha's history from the
// clone's objects into the project's.
func (w *workspace) importCommits(sha string) error {
	if _, err := w.runGit(nil, nil, "cat-file", "-e", sha+"^{commit}"); err == nil {
		return nil
	}
	env, err := w.withClone()
	if err != nil {
		return err
	}
	list, err := w.runGit(env, nil, "rev-list", "--objects", sha, "--not", "--all")
	if err != nil {
		return err
	}
	pack, err := w.runGit(env, list, "pack-objects", "--stdout")
	if err != nil {
		return err
	}
	if _, err := w.runGit(nil, pack, "index-pack", "--stdin"); err != nil {
		return err
	}
	_, err = w.runGit(nil, nil, "cat-file", "-e", sha+"^{commit}")
	return err
}

func (w *workspace) isAncestor(a, b string) bool {
	_, err := w.runGit(nil, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

func (w *workspace) countCommits(from, to string) int {
	args := []string{"rev-list", "--count", to}
	if from != "" {
		args = append(args, "--not", from)
	}
	out, err := w.runGit(nil, nil, args...)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

// heldPathsIn lists the paths changed between from and to that are held:
// by pattern, or because their file change is.
func (w *workspace) heldPathsIn(from, to string) []string {
	args := []string{"diff", "--name-only", "-z", "--no-renames", from, to}
	if from == "" {
		args = []string{"ls-tree", "-r", "-z", "--name-only", to}
	}
	out, err := w.runGit(nil, nil, args...)
	if err != nil {
		return []string{"(the changes could not be listed: " + err.Error() + ")"}
	}
	var held []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		if _, isHeld := w.held[p]; isHeld {
			held = append(held, p)
		} else if heldPath(w.heldPaths, p) && (!isPackageJSON(p) || w.blobRunsDiffer(from, to, p)) {
			held = append(held, p)
		}
	}
	return held
}

// blobRunsDiffer reports whether the package.json at p differs in what
// runs things between commits from ("" for none) and to.
func (w *workspace) blobRunsDiffer(from, to, p string) bool {
	blob := func(rev string) []byte {
		if rev == "" {
			return nil
		}
		out, err := w.runGit(nil, nil, "cat-file", "blob", rev+":"+p)
		if err != nil {
			return nil // not there
		}
		return out
	}
	return packageRunsDiffer(blob(from), blob(to))
}

// commitsToClone brings the project's new commits into the clone: its
// objects, its HEAD, and an index matching it, so git in the VM sees what
// you committed as committed.
func (w *workspace) commitsToClone(realNow, cloneNow gitHead) error {
	if realNow.sha == "" {
		w.recordGit()
		return nil
	}
	if cloneNow.sha != "" {
		// What the VM staged would be lost with its index.
		env, err := w.withClone()
		if err != nil {
			return err
		}
		// A copy of the VM's index, made through the clone's root: git
		// opens GIT_INDEX_FILE as a path, which a link there would take
		// anywhere.
		index, err := w.copyCloneIndex()
		if err != nil {
			return err
		}
		defer os.Remove(index)
		env = append(env, "GIT_INDEX_FILE="+index)
		if _, err := w.runGit(env, nil, "diff-index", "--cached", "--quiet", cloneNow.sha); err != nil {
			w.heldCommits = &HeldCommits{Branch: shortBranch(cloneNow.ref), Reason: "staged", Detail: "the VM has staged changes, so your commits wait to reach it"}
			return nil
		}
	}
	gitDir := filepath.Join(w.clone, ".git")
	if err := w.exportCommits(realNow.sha, cloneNow.sha, gitDir); err != nil {
		return err
	}
	tmp := filepath.Join(w.dir, "index")
	if _, err := w.runGit([]string{"GIT_INDEX_FILE=" + tmp}, nil, "read-tree", realNow.sha); err != nil {
		return err
	}
	head := realNow.sha + "\n"
	if realNow.ref != "" {
		if err := writeNoLinks(w.clone, filepath.Join(".git", filepath.FromSlash(realNow.ref)), []byte(realNow.sha+"\n")); err != nil {
			return err
		}
		head = "ref: " + realNow.ref + "\n"
	}
	if err := writeNoLinks(w.clone, filepath.Join(".git", "HEAD"), []byte(head)); err != nil {
		return err
	}
	data, err := os.ReadFile(tmp)
	_ = os.Remove(tmp)
	if err != nil {
		return err
	}
	if err := writeNoLinks(w.clone, filepath.Join(".git", "index"), data); err != nil {
		return err
	}
	w.recordGit()
	return nil
}

// exportCommits packs what the clone lacks of sha's history (it has have)
// and puts the pack in the clone's objects.
func (w *workspace) exportCommits(sha, have, gitDir string) error {
	args := []string{"rev-list", "--objects", sha}
	if have != "" {
		args = append(args, "--not", have)
	}
	env, err := w.withClone()
	if err != nil {
		return err
	}
	list, err := w.runGit(env, nil, args...)
	if err != nil {
		return err
	}
	pack, err := w.runGit(nil, list, "pack-objects", "--stdout")
	if err != nil {
		return err
	}
	// The pack is indexed where only malachi writes, then put in the
	// clone through no link (writeUnder): git writing in the clone itself
	// would follow what the VM left there.
	tmp, err := os.MkdirTemp("", "malachi-pack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	tmpPack, tmpIdx := filepath.Join(tmp, "p.pack"), filepath.Join(tmp, "p.idx")
	if err := os.WriteFile(tmpPack, pack, 0o444); err != nil {
		return err
	}
	out, err := w.runGit(nil, nil, "index-pack", "-o", tmpIdx, tmpPack)
	if err != nil {
		return err
	}
	idx, err := os.ReadFile(tmpIdx)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(w.clone, filepath.Join(gitDir, "objects", "pack"))
	if err != nil {
		return err
	}
	name := filepath.Join(rel, "pack-"+strings.TrimSpace(strings.TrimPrefix(string(out), "pack\t")))
	// The index last: git looks for packs by their indexes.
	if err := writeUnder(w.clone, name+".pack", pack, 0o444); err != nil {
		return err
	}
	return writeUnder(w.clone, name+".idx", idx, 0o444)
}

// writeNoLinks writes a file under dir, through no link out of it,
// replacing it.
func writeNoLinks(dir, rel string, data []byte) error { return writeUnder(dir, rel, data, 0o644) }
