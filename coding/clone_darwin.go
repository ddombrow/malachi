package coding

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// cloneTree clones the directory src to dst, which must not exist, as an
// APFS copy-on-write clone: no data is copied until a side changes. The
// folders it could skip cost nothing, so it does not.
func cloneTree(src, dst string, _ []string) error {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
}

// cloneInto makes name under root, which must not exist, a copy of src
// with mode perm: an APFS clone where it can be, a copy otherwise (across
// volumes).
func cloneInto(src *os.File, root *os.Root, name string, perm os.FileMode) error {
	dir, err := root.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer dir.Close()
	if unix.Fclonefileat(int(src.Fd()), int(dir.Fd()), filepath.Base(name), unix.CLONE_NOFOLLOW) == nil {
		err := root.Chmod(name, perm)
		if err != nil {
			_ = root.Remove(name)
		}
		return err
	}
	return copyInto(src, root, name, perm, nil)
}
