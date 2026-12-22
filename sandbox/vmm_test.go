//go:build darwin || linux

package sandbox

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// confineEnv set to a krunConfig, as JSON, makes the test binary confine
// itself as a VM's process would, and try what the config names in
// confineProbes: what it could reach, one line each.
const confineEnv = "MALACHI_SANDBOX_TEST_CONFINE"

type confineProbe struct {
	Config krunConfig `json:"config"`
	Read   []string   `json:"read"`
	Write  []string   `json:"write"`
	Move   []string   `json:"move"`
	Dial   string     `json:"dial"`
}

func init() {
	roles = append(roles, func() {
		if spec := os.Getenv(confineEnv); spec != "" {
			os.Exit(confineAndProbe(spec))
		}
	})
}

func confineAndProbe(spec string) int {
	var p confineProbe
	if err := json.Unmarshal([]byte(spec), &p); err != nil {
		fmt.Println(err)
		return 2
	}
	if err := confineVMM(p.Config); err != nil {
		fmt.Println("confine:", err)
		return 2
	}
	for _, r := range p.Read {
		_, err := os.ReadFile(r)
		fmt.Printf("read %s: %v\n", r, err == nil)
	}
	for _, w := range p.Write {
		err := os.WriteFile(w, []byte("x"), 0o600)
		fmt.Printf("write %s: %v\n", w, err == nil)
	}
	for _, m := range p.Move {
		fmt.Printf("move %s: %v\n", m, os.Rename(m, m+"-moved") == nil)
	}
	if p.Dial != "" {
		c, err := net.Dial("tcp", p.Dial)
		if err == nil {
			c.Close()
		}
		fmt.Printf("dial: %v\n", err == nil)
	}
	return 0
}

// The VM's process, confined, reaches its shares, as each is shared, and
// its disks, but not the user's other files, nor the network.
func TestVMProcessIsConfined(t *testing.T) {
	requireVM(t)
	dir := Canonical(t.TempDir())
	mk := func(p string) string {
		p = filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	secret, share, roShare, disk := mk("home/.ssh/id"), mk("clone/a"), mk("granted/b"), mk("store/vol.img")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	vm := filepath.Join(dir, "vm")
	_ = os.Mkdir(vm, 0o700)
	_ = os.Mkdir(filepath.Join(dir, "boot"), 0o700)
	probe := confineProbe{
		Config: krunConfig{
			Root:    filepath.Join(dir, "boot"),
			Shares:  []krunShare{{Tag: "m0", Path: filepath.Dir(share)}, {Tag: "m1", Path: filepath.Dir(roShare), ReadOnly: true}},
			Disks:   []krunDisk{{ID: "d", Path: disk}},
			CmdSock: filepath.Join(vm, "cmd.sock"), NetSock: filepath.Join(vm, "net.sock"), Console: filepath.Join(vm, "console.log"),
		},
		Read:  []string{secret, share, roShare, disk},
		Write: []string{filepath.Join(filepath.Dir(share), "new"), filepath.Join(filepath.Dir(roShare), "new"), disk, filepath.Join(dir, "home", "new")},
		Dial:  ln.Addr().String(),
	}
	b, _ := json.Marshal(probe)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), confineEnv+"="+string(b))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := []string{
		"read " + secret + ": false",
		"read " + share + ": true",
		"read " + roShare + ": true",
		"read " + disk + ": true",
		"write " + filepath.Join(filepath.Dir(share), "new") + ": true",
		"write " + filepath.Join(filepath.Dir(roShare), "new") + ": false",
		"write " + disk + ": true",
		"write " + filepath.Join(dir, "home", "new") + ": false",
		"dial: false",
	}
	if got := strings.Split(strings.TrimSpace(string(out)), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("confined, the VM's process:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}
}

func TestShortTempDirLeavesRoomForASocket(t *testing.T) {
	t.Setenv("TMPDIR", "/"+strings.Repeat("d", 90))
	if got := shortTempDir(); got != "/tmp" {
		t.Errorf("a long TMPDIR: %s", got)
	}
	t.Setenv("TMPDIR", "/short")
	if got := shortTempDir(); got != "/short" {
		t.Errorf("a short TMPDIR: %s", got)
	}
}

// An image whose VM went before its disk was written out is not kept.
func TestCloseSaysTheDisksWereNotWrittenOut(t *testing.T) {
	requireVM(t)
	project := Canonical(t.TempDir())
	vm, err := StartVM(t.Context(), VMSpec{Image: vmTestImage, Mounts: []VMMount{{Path: project}}, UID: os.Getuid(), GID: os.Getgid()},
		filepath.Join(t.TempDir(), "vm"), testVMOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	_ = vm.proc.Process.Kill()
	<-vm.exited
	if err := vm.Close(); err == nil {
		t.Fatal("no error")
	}
	if err := vm.Close(); err != nil {
		t.Fatalf("closed again: %v", err)
	}
}
