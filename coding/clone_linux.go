package coding

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// cloneTree copies the directory src to dst, which must not exist, sharing
// the data where the file system can (btrfs, XFS: copy on write), and
// copying it where it cannot. Links are copied as links. The folders at
// skip (relative to src) are made empty instead: copying a node_modules
// the VM never sees can take minutes on ext4.
func cloneTree(src, dst string, skip []string) error {
	if len(skip) == 0 {
		return runCp("--no-target-directory", src, dst)
	}
	tree := skipTree{}
	for _, rel := range skip {
		tree.add(strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/"))
	}
	return cloneDir(src, dst, tree)
}

// skipTree holds the paths cloneTree skips, a component a level: a name
// mapped to nil is skipped, one mapped to a tree holds what is.
type skipTree map[string]skipTree

func (t skipTree) add(parts []string) {
	name := parts[0]
	if name == "." || name == ".." || name == "" {
		return
	}
	if sub, ok := t[name]; ok && sub == nil {
		return // skipped whole already
	}
	if len(parts) == 1 {
		t[name] = nil
		return
	}
	if t[name] == nil {
		t[name] = skipTree{}
	}
	t[name].add(parts[1:])
}

// cloneDir makes dst a copy of the directory src but for what t skips:
// cp copies each entry not on the way to a skipped folder, so what cp
// keeps (shared data, hard links, extended attributes) is kept, and the
// folders on the way are made here.
func cloneDir(src, dst string, t skipTree) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	var plain []string
	for _, e := range entries {
		sub, ok := t[e.Name()]
		switch {
		case !ok || !e.IsDir(): // a link to a folder is copied as a link
			plain = append(plain, filepath.Join(src, e.Name()))
		case sub == nil:
			// The volume's mount point, empty, as the folder was.
			if err := emptyLike(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		default:
			if err := cloneDir(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), sub); err != nil {
				return err
			}
		}
	}
	for len(plain) > 0 {
		n := min(len(plain), 512) // well within the argument limit
		if err := runCp(append([]string{"-t", dst, "--"}, plain[:n]...)...); err != nil {
			return err
		}
		plain = plain[n:]
	}
	return sameAttrs(info, dst)
}

// runCp copies with cp as the project is: its links as links, its data
// shared where the file system can.
func runCp(args ...string) error {
	out, err := exec.Command("cp", append([]string{"-a", "--reflink=auto"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot copy the project: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// emptyLike makes dst an empty folder with src's mode and times.
func emptyLike(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	return sameAttrs(info, dst)
}

// sameAttrs gives the folder dst the mode and modification time info
// has, once what is in it is made.
func sameAttrs(info os.FileInfo, dst string) error {
	if err := os.Chmod(dst, info.Mode()&(os.ModePerm|os.ModeSticky|os.ModeSetgid)); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// cloneInto makes name under root, which must not exist, a copy of src
// with mode perm, sharing the data where the file system can.
func cloneInto(src *os.File, root *os.Root, name string, perm os.FileMode) error {
	return copyInto(src, root, name, perm, func(dst *os.File) bool {
		return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())) == nil
	})
}
