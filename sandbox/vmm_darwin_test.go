package sandbox

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A program runs VMs itself only when signed for the hypervisor and not
// under the hardened runtime, as a notarized app is: that one refuses
// Homebrew's libkrun, and malachi runs a signed copy instead.
func TestOnlyAProgramThatCanLoadLibkrunRunsVMs(t *testing.T) {
	if _, err := os.Stat(codesign); err != nil {
		t.Skip("no codesign")
	}
	dir := t.TempDir()
	plist := filepath.Join(dir, "e.plist")
	if err := os.WriteFile(plist, []byte(hypervisorEntitlements), 0o600); err != nil {
		t.Fatal(err)
	}
	signed := func(name string, args ...string) string {
		self, err := os.Open(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		defer self.Close()
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o700)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(f, self)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(codesign, append(append([]string{"-s", "-", "-f"}, args...), path)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		return path
	}
	for _, c := range []struct {
		name string
		args []string
		want bool
	}{
		{"plain", nil, false},
		{"entitled", []string{"--entitlements", plist}, true},
		{"hardened", []string{"-o", "runtime", "--entitlements", plist}, false},
	} {
		if got := canRunVMs(signed(c.name, c.args...)); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A share read-only inside one that may be written stays so for the VM's
// process, also by way of moving what it is in.
func TestVMProcessKeepsANestedShareReadOnly(t *testing.T) {
	dir := Canonical(t.TempDir())
	repo := filepath.Join(dir, "repo")
	git, deep, inner := filepath.Join(repo, ".git"), filepath.Join(repo, "sub", "deep", ".git"), filepath.Join(repo, ".git", "rw")
	for _, d := range []string{git, deep, inner, filepath.Join(repo, "other"), filepath.Join(dir, "vm"), filepath.Join(dir, "boot")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	vm := filepath.Join(dir, "vm")
	b, _ := json.Marshal(confineProbe{
		Config: krunConfig{
			Root: filepath.Join(dir, "boot"),
			Shares: []krunShare{{Tag: "a", Path: repo}, {Tag: "b", Path: git, ReadOnly: true},
				{Tag: "c", Path: inner}, {Tag: "d", Path: deep, ReadOnly: true}},
			CmdSock: filepath.Join(vm, "cmd.sock"), NetSock: filepath.Join(vm, "net.sock"), Console: filepath.Join(vm, "console.log"),
		},
		Write: []string{filepath.Join(repo, "new"), filepath.Join(git, "config"), filepath.Join(inner, "new"), filepath.Join(deep, "config")},
		Move:  []string{git, deep, filepath.Join(repo, "sub", "deep"), filepath.Join(repo, "sub"), filepath.Join(repo, "other")},
	})
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), confineEnv+"="+string(b))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		got = append(got, l[strings.LastIndex(l, " ")+1:])
	}
	if want := "true false true false false false false false true"; strings.Join(got, " ") != want {
		t.Fatalf("want %s:\n%s", want, out)
	}
}

// A library the project holds is not libkrun.
func TestLibkrunIsNotLookedUpInTheWorkingDirectory(t *testing.T) {
	for _, n := range libkrunNames {
		if !filepath.IsAbs(n) {
			t.Errorf("%s is looked up in the working directory", n)
		}
	}
}

// The signed copy is made in the store asked for, again when it went, and
// marked used each time, so that another malachi does not remove it.
func TestVMMProgramIsThereWhenUsed(t *testing.T) {
	if vmHostReady() != nil {
		t.Skip("no VMs here")
	}
	one, two := t.TempDir(), t.TempDir()
	path, err := vmmProgram(one)
	if err != nil {
		t.Fatal(err)
	}
	if !within(path, one) {
		t.Skip("the test binary runs VMs itself")
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	_ = os.Chtimes(path, old, old)
	if _, err := vmmProgram(one); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || time.Since(info.ModTime()) > time.Hour {
		t.Errorf("not marked used: %v", err)
	}
	if other, err := vmmProgram(two); err != nil || !within(other, two) {
		t.Errorf("for another store: %s, %v", other, err)
	}
	_ = os.Remove(path)
	if again, err := vmmProgram(one); err != nil || !canRunVMs(again) {
		t.Errorf("after it went: %s, %v", again, err)
	}
}
