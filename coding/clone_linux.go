package coding

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/sys/unix"
)

// cloneTree copies the directory src to dst, which must not exist, sharing
// the data where the file system can (btrfs, XFS: copy on write), and
// copying it where it cannot. Links are copied as links.
func cloneTree(src, dst string) error {
	out, err := exec.Command("cp", "-a", "--reflink=auto", "--no-target-directory", src, dst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot copy the project: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// cloneInto makes name under root, which must not exist, a copy of src
// with mode perm, sharing the data where the file system can.
func cloneInto(src *os.File, root *os.Root, name string, perm os.FileMode) error {
	return copyInto(src, root, name, perm, func(dst *os.File) bool {
		return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())) == nil
	})
}
