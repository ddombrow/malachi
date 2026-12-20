package coding

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Git is not the only thing that runs what a command leaves in the
// project. direnv runs .envrc when you cd in, editors run their tasks and
// settings, make and npm run the Makefile and package scripts, and other
// agents load their configuration and MCP servers: all as you, outside
// the sandbox. The sandbox has to let commands write the project, so these
// cannot be kept read-only either.
//
// So the session watches them as it watches git (gitwatch.go): the files
// VM mode holds (DefaultHeldPaths and vmHeldPaths) are fingerprinted when
// the session opens and looked at again at the same moments, and anything
// new is reported once, as a ProjectFilesChangedEvent. In VM mode they are
// held instead, and nothing is watched.

// ProjectFilesChangedEvent reports that a command changed files in the
// project at Dir that run outside the sandbox: Changes are "added",
// "changed" or "removed", then the path relative to Dir. It is a malachi
// addition. Each change is reported once.
type ProjectFilesChangedEvent struct {
	Dir     string   `json:"dir"`
	Changes []string `json:"changes"`
}

// Notice is the event as one warning, for frontends that show text.
func (e ProjectFilesChangedEvent) Notice() string {
	var b strings.Builder
	fmt.Fprintf(&b, "A command changed files that run outside the sandbox in %s:", e.Dir)
	for _, c := range e.Changes {
		b.WriteString("\n  • " + c)
	}
	b.WriteString("\nThey run as you, unconfined, when you or another tool use the project (direnv, your editor, make, npm, other agents). Look at them first.")
	return b.String()
}

// A look at the project is bounded, as a session may be opened in a large
// tree (your home, say) and a command can fill a directory to hide another
// behind it. The directories the patterns name (.vscode, .github/workflows,
// .cargo, and those that hold them) are read first, on a budget of their
// own; a directory there too large to read is reported as such, since
// what changes in it cannot be. The rest of the project is read after, a
// level at a time, until the second budget is spent, passing over any
// directory too large to read. Ignored folders are not known without
// running git, so the build folders below are passed by name. Variables
// for tests.
var (
	projectMaxEntries    = 50_000 // for each of the two budgets
	projectMaxDirEntries = 10_000 // a directory with more is not read
)

const projectMaxBytes = 1 << 20 // read whole for the digest; past it size and time stand in

// projectSkipped are directories that are not looked into: build output
// and dependencies, whose own Makefiles and package scripts nobody runs
// by opening the project. A directory the patterns name is read anyway.
var projectSkipped = []string{
	".git", "node_modules", ".venv", "venv", "target", "__pycache__", ".tox",
	".mypy_cache", ".pytest_cache", ".next", ".gradle", ".terraform",
}

// projectPrint is what the watched files in a project were, as of one
// moment.
type projectPrint struct {
	// files are the watched files and links, by path relative to the root:
	// a digest of what runs (for package.json, its scripts and kin).
	files map[string]string
	// read are the directories read whole, by path relative to the root
	// ("." for the root): a change is reported only where both looks
	// read the directory.
	read map[string]bool
	// dirs are the directories found, read or not.
	dirs map[string]bool
	// tooLarge are the named directories, and the top, that were too
	// large to read.
	tooLarge map[string]bool
}

// covered reports whether the look saw all of dir: it read it, or dir did
// not exist where the look read its parent.
func (p projectPrint) covered(dir string) bool {
	for ; !p.read[dir]; dir = path.Dir(dir) {
		if dir == "." || p.dirs[dir] {
			return false
		}
	}
	return true
}

// namedDirs are the directories patterns name, as heldPath reads them
// (lowercase): those a pattern with a slash starts with, up to its first
// wildcard, and the directories holding them.
func namedDirs(patterns []string) map[string]bool {
	out := map[string]bool{}
	for _, p := range patterns {
		p = strings.ToLower(p)
		dir, isDir := strings.CutSuffix(p, "/")
		if !isDir && !strings.Contains(p, "/") {
			continue // a name matched anywhere
		}
		parts := strings.Split(dir, "/")
		if !isDir {
			parts = parts[:len(parts)-1] // the last part names files
		}
		for i := range parts {
			if strings.ContainsAny(parts[i], "*?[\\") || parts[i] == "" || parts[i] == "." || parts[i] == ".." {
				break
			}
			out[strings.Join(parts[:i+1], "/")] = true
		}
	}
	return out
}

// scanProject fingerprints the files under root that patterns match (as
// heldPath reads them), and anything but a directory where a directory
// they name would be. It never runs anything, follows no link and opens
// nothing but plain files.
func scanProject(root string, patterns []string) projectPrint {
	p := projectPrint{files: map[string]string{}, read: map[string]bool{}, dirs: map[string]bool{}, tooLarge: map[string]bool{}}
	if root == "" || len(patterns) == 0 {
		return p
	}
	named := namedDirs(patterns)
	// inNamed reports whether rel is, holds or is inside a named directory.
	inNamed := func(rel string) bool {
		l := strings.ToLower(rel)
		for d := l; d != "."; d = path.Dir(d) {
			if named[d] {
				return true
			}
		}
		return false
	}
	var first, rest []string
	read := func(dir string, budget *int, isNamed bool) {
		limit := min(projectMaxDirEntries, *budget)
		if dir == "." {
			limit = *budget // the top is read on a budget of its own
		}
		entries, err := readDirCapped(filepath.Join(root, filepath.FromSlash(dir)), limit)
		if err != nil {
			if (isNamed || dir == ".") && errors.Is(err, errTooMany) {
				p.tooLarge[dir] = true
			}
			return
		}
		*budget -= len(entries)
		p.read[dir] = true
		for _, e := range entries {
			rel := path.Join(dir, e.Name())
			if e.IsDir() {
				p.dirs[rel] = true
				switch {
				case inNamed(rel):
					first = append(first, rel)
				case !slices.Contains(projectSkipped, e.Name()):
					rest = append(rest, rel)
				}
				continue
			}
			if heldPath(patterns, rel) || named[strings.ToLower(rel)] {
				p.files[rel] = fingerprintFile(filepath.Join(root, filepath.FromSlash(rel)), e.Name())
			}
		}
	}
	// The top is read on a budget of its own, as large as both the others:
	// the files there matter most. A top too large to read (a command
	// flooding it) is reported, as a named directory is.
	top := max(projectMaxEntries, projectMaxDirEntries)
	read(".", &top, false)
	budget := projectMaxEntries
	for len(first) > 0 {
		dir := first[0]
		first = first[1:]
		read(dir, &budget, true)
	}
	budget = projectMaxEntries
	for len(rest) > 0 && budget > 0 {
		dir := rest[0]
		rest = rest[1:]
		read(dir, &budget, false) // named directories hang off the top: none is found here
	}
	return p
}

var errTooMany = errors.New("too many entries")

// readDirCapped reads the directory at dir, sorted, if it has at most max
// entries, and fails with errTooMany if it has more.
func readDirCapped(dir string, max int) ([]os.DirEntry, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(max + 1)
	switch {
	case err != nil && !errors.Is(err, io.EOF):
		return nil, err
	case len(entries) > max:
		return nil, errTooMany
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

// fingerprintFile digests the file or link at abs, without following a
// link: what it names is what would run. A file is opened only if it is
// plain, and without waiting, so a pipe put there cannot stall the look.
func fingerprintFile(abs, name string) string {
	info, err := os.Lstat(abs)
	switch {
	case err != nil:
		return "unreadable"
	case info.Mode()&os.ModeSymlink != 0:
		target, _ := os.Readlink(abs)
		return "link: " + target
	case !info.Mode().IsRegular():
		return "special: " + info.Mode().Type().String()
	}
	mode := "-"
	if info.Mode()&0o111 != 0 {
		mode = "x"
	}
	if info.Size() > projectMaxBytes {
		return fmt.Sprintf("%s %d %d", mode, info.Size(), info.ModTime().UnixNano())
	}
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return mode + " unreadable"
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, info) {
		return mode + " unreadable" // swapped since it was looked at
	}
	data, err := io.ReadAll(io.LimitReader(f, projectMaxBytes))
	if err != nil {
		return mode + " unreadable"
	}
	kind := "raw"
	if strings.EqualFold(name, "package.json") {
		// Only what makes npm and its kin run things counts: a new
		// dependency is not reported, a new script is.
		if keys, ok := packageRunning(data); ok {
			kind, data = "package", []byte(strings.Join(keys, "\x00"))
		}
	}
	sum := sha256.Sum256(append([]byte(kind+"\x00"), data...))
	return mode + " " + hex.EncodeToString(sum[:])
}

// diffProject lists what changed from before to now, in directories both
// looks read whole.
func diffProject(before, now projectPrint) []string {
	var out []string
	for _, rel := range slices.Sorted(func(yield func(string) bool) {
		for k := range before.files {
			if !yield(k) {
				return
			}
		}
		for k := range now.files {
			if _, ok := before.files[k]; !ok && !yield(k) {
				return
			}
		}
	}) {
		if d := path.Dir(rel); !before.covered(d) || !now.covered(d) {
			continue
		}
		a, inBefore := before.files[rel]
		b, inNow := now.files[rel]
		switch {
		case !inBefore:
			out = append(out, "added "+rel)
		case !inNow:
			out = append(out, "removed "+rel)
		case a != b:
			out = append(out, "changed "+rel)
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(now.tooLarge)) {
		switch {
		case before.tooLarge[dir]:
		case dir == ".":
			out = append(out, "too large to watch: the project's top folder")
		default:
			out = append(out, "too large to watch "+dir+"/")
		}
	}
	return out
}
