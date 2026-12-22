package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A session's VM process holds no table of the host's Unix sockets, which
// it could read however confined.
func TestVMProcessHoldsNoSocketTable(t *testing.T) {
	requireVM(t)
	project := Canonical(t.TempDir())
	vm, err := StartVM(t.Context(), VMSpec{Image: vmTestImage, Mounts: []VMMount{{Path: project}}, UID: os.Getuid(), GID: os.Getgid()},
		filepath.Join(t.TempDir(), "vm"), testVMOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	dir := fmt.Sprintf("/proc/%d/fd", vm.proc.Process.Pid)
	fds, err := os.ReadDir(dir)
	if err != nil || len(fds) == 0 {
		t.Fatalf("%d files, %v", len(fds), err)
	}
	for _, fd := range fds {
		if to, _ := os.Readlink(filepath.Join(dir, fd.Name())); strings.HasSuffix(to, "/net/unix") {
			t.Errorf("it holds %s", to)
		}
	}
}
