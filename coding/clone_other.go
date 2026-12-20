//go:build !darwin && !linux

package coding

import (
	"errors"
	"os"
)

func cloneTree(string, string, []string) error {
	return errors.New("cloning the project needs macOS or Linux")
}

// cloneInto makes name under root, which must not exist, a copy of src
// with mode perm.
func cloneInto(src *os.File, root *os.Root, name string, perm os.FileMode) error {
	return copyInto(src, root, name, perm, nil)
}
