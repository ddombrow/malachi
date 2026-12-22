//go:build darwin || linux

package sandbox

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// testStore keeps images between test runs, so each run does not pull
// them again: MALACHI_TEST_VM_STORE, or a directory in the user's cache.
func testStore(t *testing.T) string {
	if s := os.Getenv("MALACHI_TEST_VM_STORE"); s != "" {
		return s
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache directory for VM images")
	}
	return filepath.Join(dir, "malachi-test-vm")
}

func testVMOptions(t *testing.T) VMOptions { return VMOptions{Store: testStore(t)} }

// testVolume is a volume name the test removes after.
func testVolume(t *testing.T, name string) string {
	t.Helper()
	name = VMVolumeName(t.Name(), name, strconv.Itoa(os.Getpid()))
	t.Cleanup(func() {
		for _, ext := range []string{".img", ".json"} {
			_ = os.Remove(filepath.Join(testStore(t), "volumes", name+ext))
		}
	})
	return name
}

// forgetSetupImage removes, before and after the test, the image made
// from base with setup.
func forgetSetupImage(t *testing.T, base string, setup []string) {
	dir := imageDir(testStore(t), "setup\x00"+base+"\x00"+runtime.GOARCH+"\x00"+strings.Join(setup, "\x00"))
	_ = os.RemoveAll(dir)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
}

// TestVMSetupUsesTheNetwork installs a package from the internet, so it
// runs only with MALACHI_LIVE set.
func TestVMSetupUsesTheNetwork(t *testing.T) {
	if os.Getenv("MALACHI_LIVE") == "" {
		t.Skip("reaches the internet: set MALACHI_LIVE")
	}
	requireVM(t)
	project := Canonical(t.TempDir())
	const port = 47813 // the same each time, as setup names the image
	// What a command listens on is for the VM, not the host.
	opened := make(chan bool, 1)
	go func() {
		for t.Context().Err() == nil {
			if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
				c.Close()
				opened <- true
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	setup := []string{"apk add --no-cache jq", fmt.Sprintf("(echo hi | nc -l -p %d >/dev/null &) ; sleep 2; nc -w 2 127.0.0.1 %d </dev/null | grep hi", port, port)}
	forgetSetupImage(t, vmTestImage, setup)
	spec := VMSpec{Image: vmTestImage, Mounts: []VMMount{{Path: project}}, Setup: setup, UID: os.Getuid(), GID: os.Getgid()}
	vm, err := StartVM(t.Context(), spec, filepath.Join(t.TempDir(), "vm"), testVMOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	select {
	case <-opened:
		t.Error("the host could connect to a port a setup command listened on")
	default:
	}
	if out, code := vmRun(t, vm, project, nil, "jq --version && wget -T2 -qO- http://example.com 2>&1"); code == 0 || !strings.HasPrefix(out, "jq-") {
		t.Fatalf("%q exit %d: want jq from the setup, and no network in the VM", out, code)
	}
}

func TestImageEnvKeepsTheImagesPath(t *testing.T) {
	dir := t.TempDir()
	if got := imageEnv(dir); !slices.Equal(got, []string{defaultPath}) {
		t.Fatalf("no env.json: %q", got)
	}
	if err := writeImageEnv(dir, []string{"PATH=/usr/local/go/bin:/usr/bin", "GOLANG_VERSION=1.27"}); err != nil {
		t.Fatal(err)
	}
	env := overEnv(imageEnv(dir), []string{"HOME=/home/malachi", "GOLANG_VERSION=mine"})
	want := []string{"PATH=/usr/local/go/bin:/usr/bin", "HOME=/home/malachi", "GOLANG_VERSION=mine"}
	if !slices.Equal(env, want) {
		t.Fatalf("env %q, want %q", env, want)
	}
}

// A volume's file takes on the host what the files in it take, not more:
// the journal is not written out when it is made, and what the VM deleted
// is given back as it stops.
func TestVMVolumesTakeOnlyWhatTheyHold(t *testing.T) {
	requireVM(t)
	home := testVolume(t, "home")
	spec := VMSpec{Volumes: []VMVolume{{Name: home, Path: VMHome}}}
	img := filepath.Join(testStore(t), "volumes", home+".img")
	taken := func() int64 {
		var st syscall.Stat_t
		if err := syscall.Stat(img, &st); err != nil {
			t.Fatal(err)
		}
		return st.Blocks * 512
	}
	vm := startTestVM(t, spec)
	if _, code := vmRun(t, vm, "/", nil, "true"); code != 0 {
		t.Fatal("the VM did not run")
	}
	_ = vm.Close()
	if n := taken(); n > 64<<20 {
		t.Fatalf("an empty volume takes %d MiB", n>>20)
	}
	vm = startTestVM(t, spec)
	if _, code := vmRun(t, vm, "/", nil, "dd if=/dev/urandom of=$HOME/big bs=1M count=128 2>/dev/null"); code != 0 {
		t.Fatal("writing to the volume failed")
	}
	_ = vm.Close()
	full := taken()
	vm = startTestVM(t, spec)
	if _, code := vmRun(t, vm, "/", nil, "rm $HOME/big"); code != 0 {
		t.Fatal("deleting from the volume failed")
	}
	_ = vm.Close()
	if n := taken(); full-n < 100<<20 {
		t.Fatalf("deleting 128 MiB gave back %d MiB (from %d MiB)", (full-n)>>20, full>>20)
	}
}

// Making an image clears what a malachi killed at it left, but not what
// another is at now, however long ago it began.
func TestAbandonedImagesAreRemoved(t *testing.T) {
	images := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	mk := func(name string, dirTime, diskTime time.Time) string {
		d := filepath.Join(images, name)
		disk := filepath.Join(d, imageDisk)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(disk, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.Chtimes(disk, diskTime, diskTime), os.Chtimes(d, dirTime, dirTime)); err != nil {
			t.Fatal(err)
		}
		return d
	}
	now := time.Now()
	abandoned, writing, begun, image := mk(".making-1", old, old), mk(".making-2", old, now), mk(".making-3", now, old), mk("0123", old, old)
	if err := keep(filepath.Join(images, "new"), func(tmp string) error {
		return os.WriteFile(filepath.Join(tmp, imageDisk), nil, 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abandoned); err == nil {
		t.Error("the abandoned one stayed")
	}
	for _, d := range []string{writing, begun, image, filepath.Join(images, "new")} {
		if _, err := os.Stat(d); err != nil {
			t.Error(err)
		}
	}
}
