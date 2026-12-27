package coding

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ddombrow/malachi/sandbox"
)

// MaxProjectFiles caps the paths ProjectFiles returns.
const MaxProjectFiles = 50_000

// ProjectFiles lists the files under the session's working directory that a
// user may want to name in a prompt, relative to it, with forward slashes and
// sorted: in a git repository those git does not ignore, elsewhere those the
// glob tool would find. What the sandbox keeps from being read is left out,
// since the model could not open it.
//
// Names with control characters are left out as well: they are for a
// frontend to show, and could be anything a repository's author chose.
func (s *Session) ProjectFiles(ctx context.Context) ([]string, error) {
	g := s.hostGit()
	files, ok := g.projectFiles(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok {
		_, err := walkSearch(s.cwd, g.opts.policy(), func(rel string, _ fs.DirEntry) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if printable(rel) {
				files = append(files, rel)
			}
			if len(files) >= MaxProjectFiles {
				return errStopWalk
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

// projectFiles is what git lists: tracked files that still exist, and new
// ones that are not ignored. ok is false when git cannot say: there is no
// repository or no git, or the list is too long.
func (g *gitTool) projectFiles(ctx context.Context) (files []string, ok bool) {
	if _, ok := findRepo(g.cwd); !ok {
		return nil, false
	}
	list, err := g.list(ctx, "", "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, false
	}
	return g.readableFiles(ctx, list), true
}

// readableFiles is the files in list, paths ending in NUL, that are there and
// that the sandbox lets the model read.
func (g *gitTool) readableFiles(ctx context.Context, list string) []string {
	pol := g.opts.policy()
	var files []string
	dirs := map[string]string{} // canonical, by path
	for rel := range strings.SplitSeq(list, "\x00") {
		if len(files) >= MaxProjectFiles || ctx.Err() != nil {
			break
		}
		// A repository inside this one is listed as a directory.
		if rel == "" || strings.HasSuffix(rel, "/") || !printable(rel) {
			continue
		}
		path := filepath.Join(g.cwd, filepath.FromSlash(rel))
		info, err := os.Lstat(path)
		if err != nil || info.IsDir() {
			continue // deleted, or a submodule
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if pol.CheckRead(path) != nil {
				continue
			}
		} else if pol.Enabled {
			// A directory git tracks may have become a link since.
			dir, name := filepath.Split(path)
			real, ok := dirs[dir]
			if !ok {
				real = sandbox.Canonical(dir)
				dirs[dir] = real
			}
			if !pol.ReadableCanonical(filepath.Join(real, name)) {
				continue
			}
		}
		files = append(files, rel)
	}
	return files
}

func printable(name string) bool {
	return utf8.ValidString(name) && !strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
}

// hostGit runs git on the project for the user, not the model, on the host:
// as the git tool runs it, in the sandbox, without the programs a
// repository's configuration can name.
func (s *Session) hostGit() *gitTool {
	opts := s.toolOpts
	if pol := s.sandboxPolicy(); pol.VM {
		// In VM mode git reads the project on the host, as without VM
		// mode, with nothing to write and no network, and booting no VM:
		// working on a clone, the project is the user's, which the VM
		// never writes, and its changes reach it as the session goes; in
		// place, the VM's image need not have git.
		host := hostReadPolicy(pol, s.toReal)
		opts.Sandbox = func() sandbox.Policy { return host }
		opts.jobs = nil
	}
	return &gitTool{cwd: sandbox.Canonical(s.cwd), opts: opts}
}
