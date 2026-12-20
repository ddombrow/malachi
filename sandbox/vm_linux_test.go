package sandbox

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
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

func TestUnpackStaysInItsDirectory(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(h *tar.Header, body string) {
		h.Size = int64(len(body))
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	outside := t.TempDir()
	add(&tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o555}, "")
	add(&tar.Header{Name: "etc/passwd", Typeflag: tar.TypeReg, Mode: 0o4755}, "root:x:0:0")
	add(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg}, "up")
	add(&tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: outside}, "")
	add(&tar.Header{Name: "out/planted", Typeflag: tar.TypeReg}, "through the link")
	add(&tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "etc/passwd"}, "")
	add(&tar.Header{Name: "dev/null", Typeflag: tar.TypeChar}, "")
	_ = tw.Close()
	dir := filepath.Join(t.TempDir(), "rootfs")
	err := unpack(&buf, dir)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("unpack wrote outside its directory (err %v)", err)
	}
	if _, serr := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); serr == nil {
		t.Fatal("a name with .. left the directory")
	}
	if err == nil {
		t.Fatal("writing through a link out of the directory did not fail")
	}
}

func TestUnpackKeepsFilesAndDropsSetID(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o555},
		{Name: "bin/sh", Typeflag: tar.TypeReg, Mode: 0o4755, Size: 2},
		{Name: "bin/ash", Typeflag: tar.TypeSymlink, Linkname: "sh"},
		{Name: "bin/sh2", Typeflag: tar.TypeLink, Linkname: "bin/sh"},
	} {
		_ = tw.WriteHeader(h)
		if h.Size > 0 {
			_, _ = tw.Write([]byte("ok"))
		}
	}
	_ = tw.Close()
	dir := filepath.Join(t.TempDir(), "rootfs")
	if err := unpack(&buf, dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "bin/sh"))
	if err != nil || info.Mode()&os.ModeSetuid != 0 || info.Mode().Perm() != 0o755 {
		t.Fatalf("bin/sh: %v %v", info.Mode(), err)
	}
	if l, _ := os.Readlink(filepath.Join(dir, "bin/ash")); l != "sh" {
		t.Fatalf("link %q", l)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "bin/sh2")); string(b) != "ok" {
		t.Fatal("hard link")
	}
}

// TestVMSetupUsesTheNetwork installs a package from the internet, so it
// runs only with MALACHI_LIVE set.
func TestVMSetupUsesTheNetwork(t *testing.T) {
	if os.Getenv("MALACHI_LIVE") == "" {
		t.Skip("reaches the internet: set MALACHI_LIVE")
	}
	requireVM(t)
	project := Canonical(t.TempDir())
	setup := []string{"apk add --no-cache jq"}
	forgetSetupImage(t, vmTestImage, setup)
	spec := VMSpec{Image: vmTestImage, Mounts: []VMMount{{Path: project}}, Setup: setup, UID: os.Getuid(), GID: os.Getgid()}
	vm, err := StartVM(t.Context(), spec, filepath.Join(t.TempDir(), "vm"), testVMOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if out, code := vmRun(t, vm, project, nil, "jq --version && wget -T2 -qO- http://example.com 2>&1"); code == 0 || !strings.HasPrefix(out, "jq-") {
		t.Fatalf("%q exit %d: want jq from the setup, and no network in the VM", out, code)
	}
}

func TestImageEnvKeepsTheImagesPath(t *testing.T) {
	dir := t.TempDir()
	rootfs := filepath.Join(dir, "rootfs")
	if got := imageEnv(rootfs); !slices.Equal(got, []string{defaultPath}) {
		t.Fatalf("no env.json: %q", got)
	}
	if err := writeImageEnv(dir, []string{"PATH=/usr/local/go/bin:/usr/bin", "GOLANG_VERSION=1.27"}); err != nil {
		t.Fatal(err)
	}
	env := overEnv(imageEnv(rootfs), []string{"HOME=/home/malachi", "GOLANG_VERSION=mine"})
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
