//go:build darwin

package sandbox

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// libkrunNames are the names libkrun is loaded by, tried in order:
// Homebrew's, on Apple silicon and then Intel's prefix, then dyld's own
// search.
var libkrunNames = []string{"/opt/homebrew/lib/libkrun.1.dylib", "/usr/local/lib/libkrun.1.dylib", "libkrun.1.dylib"}

const libkrunHint = "install it with Homebrew: brew install libkrun"

// mkfsPaths are where mkfs.ext4 is looked for, after PATH: Homebrew keeps
// e2fsprogs off it.
var mkfsPaths = []string{"/opt/homebrew/opt/e2fsprogs/sbin/mkfs.ext4", "/usr/local/opt/e2fsprogs/sbin/mkfs.ext4"}

const mkfsHint = "VMs need mkfs.ext4: brew install e2fsprogs"

const codesign = "/usr/bin/codesign"

// vmHostReady reports why this computer cannot run VMs, or nil.
func vmHostReady() error {
	if runtime.GOARCH != "arm64" {
		return errors.New("VMs need Apple silicon")
	}
	if _, err := os.Stat(codesign); err != nil {
		return fmt.Errorf("VMs need %s, to sign the program that runs them", codesign)
	}
	return nil
}

// vmmEnviron is what a VM's process takes of malachi's environment:
// libkrun loads libkrunfw by its name alone, which dyld finds only on its
// fallback path, so that is the directory malachi found libkrun (lib) in.
func vmmEnviron(lib string) []string {
	if !filepath.IsAbs(lib) {
		return nil
	}
	return []string{"DYLD_FALLBACK_LIBRARY_PATH=" + filepath.Dir(lib)}
}

// copyDiskArgs are cp's arguments to copy the disk at from to to: a clone
// (APFS), which shares the blocks until either is written.
func copyDiskArgs(from, to string) []string { return []string{"-c", "--", from, to} }

// hypervisorEntitlements let a program use Hypervisor.framework.
const hypervisorEntitlements = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>com.apple.security.hypervisor</key><true/></dict></plist>
`

var vmmSigned struct {
	sync.Mutex
	path string
}

// vmmProgram is the program a VM's process runs: malachi, which macOS
// lets use the hypervisor only when signed for it. A malachi that is not
// (built with go, say) runs a copy of itself it signs (ad hoc, with only
// that entitlement), kept in store's bin, out of the sandbox's reach as
// the images are.
func vmmProgram(store string) (string, error) {
	vmmSigned.Lock()
	defer vmmSigned.Unlock()
	if vmmSigned.path != "" {
		return vmmSigned.path, nil
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if canVirtualize(self) {
		vmmSigned.path = self
		return self, nil
	}
	f, err := os.Open(self)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	dir := filepath.Join(store, "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "malachi-vmm-"+hex.EncodeToString(h.Sum(nil)[:8]))
	if _, err := os.Stat(path); err != nil {
		if err := signCopy(f, path); err != nil {
			return "", fmt.Errorf("cannot sign malachi to run VMs: %w", err)
		}
		removeOldVMMs(dir, path)
	}
	vmmSigned.path = path
	return path, nil
}

// canVirtualize reports whether the program at path is signed to use the
// hypervisor.
func canVirtualize(path string) bool {
	out, err := exec.Command(codesign, "-d", "--entitlements", "-", "--xml", path).Output()
	return err == nil && bytes.Contains(out, []byte("com.apple.security.hypervisor"))
}

// signCopy copies the program f is to path, signed to use the hypervisor.
// Another malachi doing the same meanwhile is fine: both make the same.
func signCopy(f *os.File, path string) error {
	var tok [8]byte
	_, _ = rand.Read(tok[:])
	tmp := path + "." + hex.EncodeToString(tok[:]) + ".tmp"
	defer os.Remove(tmp)
	defer os.Remove(tmp + ".plist")
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmp+".plist", []byte(hypervisorEntitlements), 0o600); err != nil {
		return err
	}
	if b, err := exec.Command(codesign, "-s", "-", "-f", "--entitlements", tmp+".plist", tmp).CombinedOutput(); err != nil {
		return errors.New(lastLines(b, err, 5))
	}
	return os.Rename(tmp, path)
}

// removeOldVMMs removes the copies in dir, but keep, made over a week ago:
// other malachis' (an older version's, or a test's). One still in use
// runs on, and is made again when its malachi next starts a VM.
func removeOldVMMs(dir, keep string) {
	names, _ := filepath.Glob(filepath.Join(dir, "malachi-vmm-*"))
	for _, n := range names {
		if n == keep || strings.HasSuffix(n, ".tmp") {
			continue
		}
		if info, err := os.Stat(n); err == nil && time.Since(info.ModTime()) > 7*24*time.Hour {
			_ = os.Remove(n)
		}
	}
}
