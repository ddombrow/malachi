//go:build linux

package sandbox

import (
	"fmt"
	"os"
)

// libkrunNames are the names libkrun is loaded by, tried in order.
var libkrunNames = []string{"libkrun.so.1"}

const libkrunHint = "install libkrun and libkrunfw from your distribution"

// mkfsPaths are where mkfs.ext4 is looked for, after PATH.
var mkfsPaths = []string{"/usr/sbin/mkfs.ext4", "/sbin/mkfs.ext4"}

const mkfsHint = "VMs need mkfs.ext4 (e2fsprogs)"

// vmHostReady reports why this computer cannot run VMs, or nil.
func vmHostReady() error {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("cannot use /dev/kvm (%v): KVM must be enabled and yours to use (the kvm group, on most systems)", err)
	}
	return f.Close()
}

// vmmEnviron is what a VM's process takes of malachi's environment, to
// find libkrunfw as malachi found libkrun (at lib).
func vmmEnviron(string) []string {
	if lp := os.Getenv("LD_LIBRARY_PATH"); lp != "" {
		return []string{"LD_LIBRARY_PATH=" + lp}
	}
	return nil
}

// vmmProgram is the program a VM's process runs: malachi itself.
func vmmProgram(string) (string, error) { return os.Executable() }

// copyDiskArgs are cp's arguments to copy the disk at from to to, sharing
// its blocks where the file system can (btrfs, XFS).
func copyDiskArgs(from, to string) []string {
	return []string{"--reflink=auto", "--sparse=always", "--", from, to}
}
