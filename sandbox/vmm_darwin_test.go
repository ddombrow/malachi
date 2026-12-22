package sandbox

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
