//go:build !darwin && !linux

package coding

import (
	"errors"
	"io"
	"os"
)

func cloneTree(string, string) error {
	return errors.New("cloning the project needs macOS")
}

// cloneFile copies the file src to dst, which must not exist.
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
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
