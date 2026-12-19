package coding

import (
	"fmt"
	"io"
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

// cloneFile copies the file src to dst, which must not exist, sharing the
// data where the file system can.
func cloneFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if unix.IoctlFileClone(int(out.Fd()), int(in.Fd())) != nil {
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
	}
	return out.Close()
}
