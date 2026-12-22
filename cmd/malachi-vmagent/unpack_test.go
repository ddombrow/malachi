//go:build linux

package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ddombrow/malachi/sandbox/vmproto"
)

func tarOf(t *testing.T, entries ...struct {
	h    *tar.Header
	body string
}) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		e.h.Size = int64(len(e.body))
		if e.h.Mode == 0 {
			e.h.Mode = 0o644
		}
		e.h.Uid, e.h.Gid = os.Getuid(), os.Getgid() // all a test may give
		if err := tw.WriteHeader(e.h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(e.body))
	}
	_ = tw.Close()
	return &buf
}

type entry = struct {
	h    *tar.Header
	body string
}

func TestUnpackStaysInItsDirectory(t *testing.T) {
	outside := t.TempDir()
	buf := tarOf(t,
		entry{&tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o555}, ""},
		entry{&tar.Header{Name: "etc/passwd", Typeflag: tar.TypeReg}, "root:x:0:0"},
		entry{&tar.Header{Name: "../escape", Typeflag: tar.TypeReg}, "up"},
		entry{&tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: outside}, ""},
		entry{&tar.Header{Name: "out/planted", Typeflag: tar.TypeReg}, "through the link"},
	)
	dir := filepath.Join(t.TempDir(), "rootfs")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	err := unpack(buf, dir)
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

func TestUnpackKeepsFilesModesAndTimes(t *testing.T) {
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	buf := tarOf(t,
		entry{&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o555, ModTime: when}, ""},
		entry{&tar.Header{Name: "bin/sh", Typeflag: tar.TypeReg, Mode: 0o4755, ModTime: when}, "ok"},
		entry{&tar.Header{Name: "bin/ash", Typeflag: tar.TypeSymlink, Linkname: "sh"}, ""},
		entry{&tar.Header{Name: "bin/sh2", Typeflag: tar.TypeLink, Linkname: "bin/sh"}, ""},
		entry{&tar.Header{Name: "tmp/", Typeflag: tar.TypeDir, Mode: 0o1777}, ""},
		entry{&tar.Header{Name: "dev/null", Typeflag: tar.TypeChar}, ""},
		entry{&tar.Header{Name: "proc/self", Typeflag: tar.TypeReg}, "a mount's"},
		// Names that differ only in case: macOS's file system takes them
		// for one name, and the disk keeps both.
		entry{&tar.Header{Name: "inc/ipt_ECN.h", Typeflag: tar.TypeReg}, "upper"},
		entry{&tar.Header{Name: "inc/ipt_ecn.h", Typeflag: tar.TypeReg}, "lower"},
	)
	dir := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "bin"), 0o755) }) // for TempDir's removal
	if err := unpack(buf, dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "bin/sh"))
	if err != nil || info.Mode()&os.ModeSetuid == 0 || info.Mode().Perm() != 0o755 || !info.ModTime().Equal(when) {
		t.Fatalf("bin/sh: %v %v %v", info.Mode(), info.ModTime(), err)
	}
	if info, err := os.Stat(filepath.Join(dir, "bin")); err != nil || info.Mode().Perm() != 0o555 || !info.ModTime().Equal(when) {
		t.Fatalf("bin: %v %v", info, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "tmp")); err != nil || info.Mode()&os.ModeSticky == 0 {
		t.Fatalf("tmp: %v %v", info, err)
	}
	if l, _ := os.Readlink(filepath.Join(dir, "bin/ash")); l != "sh" {
		t.Fatalf("link %q", l)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "bin/sh2")); string(b) != "ok" {
		t.Fatal("hard link")
	}
	for _, p := range []string{"dev/null", "proc/self"} {
		if _, err := os.Lstat(filepath.Join(dir, p)); err == nil {
			t.Errorf("%s was written", p)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "inc/ipt_ecn.h")); string(b) != "lower" {
		t.Errorf("ipt_ecn.h: %q", b)
	}
}

// The stream is read to its end, past the archive's: the host is still
// sending, and fails if the connection closes on it.
func TestUnpackReadsTheStreamToItsEnd(t *testing.T) {
	dir := t.TempDir()
	archive := tarOf(t, entry{&tar.Header{Name: "a"}, "x"}).Bytes()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- unpackStream(bufio.NewReader(pr), dir) }()
	if err := vmproto.WriteFrame(pw, vmproto.Stdout, archive); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("it ended before the stream did: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := vmproto.WriteFrame(pw, vmproto.Stdout, make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	if err := vmproto.WriteFrame(pw, vmproto.Exit, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a")); string(b) != "x" {
		t.Fatalf("%q", b)
	}
}
