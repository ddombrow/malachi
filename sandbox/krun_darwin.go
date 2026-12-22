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
// Homebrew's, on Apple silicon and then Intel's prefix. Only whole paths:
// dyld looks a bare name up in the working directory too, which is the
// project's, and what is loaded runs before the process is confined.
var libkrunNames = []string{"/opt/homebrew/lib/libkrun.1.dylib", "/usr/local/lib/libkrun.1.dylib"}

const libkrunHint = "install it with Homebrew: brew install libkrun"

// mkfsPaths are where mkfs.ext4 is looked for, after PATH: Homebrew keeps
// e2fsprogs off it.
var mkfsPaths = []string{"/opt/homebrew/opt/e2fsprogs/sbin/mkfs.ext4", "/usr/local/opt/e2fsprogs/sbin/mkfs.ext4"}

const mkfsHint = "VMs need mkfs.ext4: brew install e2fsprogs"

const codesign = "/usr/bin/codesign"

// krunInstalled reports that libkrun is missing, or nil. Only the VM's
// process loads it (vmmProgram): malachi may be a program that cannot,
// one under the hardened runtime, whose library validation refuses a
// library signed by someone else, as Homebrew's is.
func krunInstalled() error {
	if libkrunFile() == "" {
		return fmt.Errorf("libkrun is not installed (not in %s); %s", strings.Join(libkrunNames, " or "), libkrunHint)
	}
	return nil
}

// libkrunFile is the first of libkrunNames that is a file, or "".
func libkrunFile() string {
	for _, name := range libkrunNames {
		if _, err := os.Stat(name); err == nil {
			return name
		}
	}
	return ""
}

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
// fallback path, so that is libkrun's directory.
func vmmEnviron() []string {
	return []string{"DYLD_FALLBACK_LIBRARY_PATH=" + filepath.Dir(libkrunFile())}
}

// cpProgram is macOS's own cp: another on PATH (GNU's, from Homebrew) has
// no -c.
const cpProgram = "/bin/cp"

// copyDiskArgs are cp's arguments to copy the disk at from to to: a clone
// (APFS), which shares the blocks until either is written.
func copyDiskArgs(from, to string) []string { return []string{"-c", "--", from, to} }

// hypervisorEntitlements let a program use Hypervisor.framework.
const hypervisorEntitlements = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>com.apple.security.hypervisor</key><true/></dict></plist>
`

// vmmSelf is what vmmProgram learned of malachi's own program: whether it
// can run VMs, or else the name of its signed copy.
var vmmSelf struct {
	sync.Mutex
	runsVMs bool
	copy    string
}

// vmmProgram is the program a VM's process runs: malachi, which macOS
// lets use the hypervisor only when signed for it. A malachi that is not
// (built with go, say), or is under the hardened runtime too (see
// canRunVMs), runs a copy of itself it signs (ad hoc, with only that
// entitlement), kept in store's bin, out of the sandbox's reach as the
// images are.
func vmmProgram(store string) (string, error) {
	vmmSelf.Lock()
	defer vmmSelf.Unlock()
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if vmmSelf.runsVMs {
		return self, nil
	}
	dir := filepath.Join(store, "bin")
	if vmmSelf.copy != "" {
		if path := filepath.Join(dir, vmmSelf.copy); useVMM(path) {
			return path, nil
		}
	} else if canRunVMs(self) {
		vmmSelf.runsVMs = true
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := "malachi-vmm-" + hex.EncodeToString(h.Sum(nil)[:8])
	path := filepath.Join(dir, name)
	if !useVMM(path) {
		if err := signCopy(f, path); err != nil {
			return "", fmt.Errorf("cannot sign malachi to run VMs: %w", err)
		}
		removeOldVMMs(dir, path)
	}
	vmmSelf.copy = name
	return path, nil
}

// useVMM reports whether the signed copy at path is there, and marks it
// used now, for removeOldVMMs.
func useVMM(path string) bool {
	now := time.Now()
	return os.Chtimes(path, now, now) == nil
}

// canRunVMs reports whether the program at path can be a VM's process:
// signed to use the hypervisor, and not under the hardened runtime (an
// app's, notarized), which would refuse Homebrew's libkrun (library
// validation) and the environment that finds libkrunfw.
func canRunVMs(path string) bool {
	var info bytes.Buffer
	cmd := exec.Command(codesign, "-d", "-v", "--entitlements", "-", "--xml", path)
	cmd.Stderr = &info
	out, err := cmd.Output()
	if err != nil || !bytes.Contains(out, []byte("com.apple.security.hypervisor")) {
		return false
	}
	for _, line := range strings.Split(info.String(), "\n") {
		if strings.Contains(line, "flags=") && strings.Contains(line, "runtime") {
			return false
		}
	}
	return true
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

// removeOldVMMs removes the copies in dir, but keep, last used over a week ago:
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
