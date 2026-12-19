package coding

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/sandbox"
)

// runningVMs names the VMs the container tool has running.
func runningVMs(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("container", "ls", "--quiet").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

// waitVM waits for the VM name to be running or not.
func waitVM(t *testing.T, name string, running bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for slices.Contains(runningVMs(t), name) != running {
		if time.Now().After(deadline) {
			t.Fatalf("VM %s running = %v, want %v", name, !running, running)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestVMModeRunsCommandsAndReplacesTheVM(t *testing.T) {
	if err := sandbox.VMAvailable(); err != nil {
		if os.Getenv("MALACHI_REQUIRE_VM") != "" {
			t.Fatal(err)
		}
		t.Skipf("no VM here: %v", err)
	}
	cwd := sandbox.Canonical(t.TempDir())
	pol := sandbox.Build(sandbox.Config{Cwd: cwd, Home: t.TempDir(), VM: true, VMImage: "alpine:3.22", NoNet: true})
	m := newJobManager(t.TempDir())
	closed := false
	t.Cleanup(func() {
		if !closed {
			m.Close()
		}
	})
	opts := ToolOptions{jobs: m, Sandbox: func() sandbox.Policy { return pol }}
	bash := NewBashTool(cwd, opts)

	r, err := run(t, bash, map[string]any{"command": "uname -s; pwd; echo hi > made"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Text(); !strings.Contains(got, "Linux") || !strings.Contains(got, cwd) {
		t.Fatalf("output %q, want Linux and the project's path", got)
	}
	if b, err := os.ReadFile(cwd + "/made"); err != nil || string(b) != "hi\n" {
		t.Fatalf("the command's file is not in the project: %q %v", b, err)
	}
	first := m.vms.current.vm.Name()

	// A job keeps the first VM running after the policy moves on.
	if _, err := run(t, bash, map[string]any{"command": "sleep 300", "description": "Waiting", "background": true}); err != nil {
		t.Fatal(err)
	}
	pol.Network = true
	if _, err := run(t, bash, map[string]any{"command": "true"}); err != nil {
		t.Fatal(err)
	}
	second := m.vms.current.vm.Name()
	if second == first {
		t.Fatal("turning the network on kept the VM, which was started without it")
	}
	waitVM(t, first, true)
	m.stopRunning()
	waitVM(t, first, false)

	m.Close()
	closed = true
	waitVM(t, second, false)
}
