package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// The container tool keeps images and volumes itself.
func testVMOptions(*testing.T) VMOptions { return VMOptions{} }

// testVolume is a volume name the test removes after.
func testVolume(t *testing.T, name string) string {
	t.Helper()
	name = VMVolumeName(t.Name(), name, strconv.Itoa(os.Getpid()))
	t.Cleanup(func() { _ = exec.Command(vmTool, "volume", "rm", name).Run() })
	return name
}

// forgetSetupImage removes, before and after the test, the image made
// from base with setup.
func forgetSetupImage(t *testing.T, base string, setup []string) {
	sum := sha256.Sum256([]byte(base + "\x00" + strings.Join(setup, "\x00")))
	ref := "malachi-image:" + hex.EncodeToString(sum[:8])
	_ = exec.Command(vmTool, "image", "rm", ref).Run()
	t.Cleanup(func() { _ = exec.Command(vmTool, "image", "rm", ref).Run() })
}

func TestVMCommandsLeaveNoRecordsBehind(t *testing.T) {
	vm := startTestVM(t, VMSpec{})
	for range 3 {
		vmRun(t, vm, "/", nil, "true")
	}
	vmRun(t, vm, "/", nil, "kill -KILL $$")
	// What remains is the record of the command that looks.
	if out, _ := vmRun(t, vm, "/", nil, "ls /run/malachi"); strings.Count(out, "p-") != 1 || strings.Contains(out, "n-") {
		t.Fatalf("records in the VM: %q, want only the running command's", out)
	}
	// The record is written whole and the command's own output is its own:
	// no word from a wrapper on how it ended.
	if out, code := vmRun(t, vm, "/", nil, "kill -KILL $$"); out != "" || code != 137 {
		t.Fatalf("a killed command: %q exit %d, want no output and 137", out, code)
	}
}
