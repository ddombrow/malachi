package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/ebitengine/purego"
	"github.com/landlock-lsm/go-landlock/landlock"
)

// confineVMM confines this process, about to become the VM cfg describes,
// to what the VM is: its root, shares and disks, its sockets and console,
// and KVM. libkrun serves the VM's devices (the shares' file server, the
// disks, vsock) from this process: a guest that broke one would have only
// what the VM has, not the user's files. Without the network, it gets no
// sockets but Unix ones either.
func confineVMM(cfg krunConfig) error {
	if landlockABI() < 1 {
		return errors.New("the kernel has no Landlock support (needs Linux 5.13 or later with Landlock enabled)")
	}
	// libkrun loads the kernel's library as the VM starts, by a name the
	// loader would look up in files this process may no longer read.
	// Loaded now, under the same name, it is found loaded.
	if _, err := purego.Dlopen("libkrunfw.so.5", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
		return fmt.Errorf("libkrunfw: %w", err)
	}
	var roDirs, rwDirs, roFiles, rwFiles []string
	roDirs = append(roDirs, cfg.Root)
	for _, s := range cfg.Shares {
		if s.ReadOnly {
			roDirs = append(roDirs, s.Path)
		} else {
			rwDirs = append(rwDirs, s.Path)
		}
	}
	for _, d := range cfg.Disks {
		if d.ReadOnly {
			roFiles = append(roFiles, d.Path)
		} else {
			rwFiles = append(rwFiles, d.Path)
		}
	}
	rwDirs = append(rwDirs, filepath.Dir(cfg.Console), filepath.Dir(cfg.CmdSock), filepath.Dir(cfg.NetSock))
	err := landlock.V5.BestEffort().RestrictPaths(
		landlock.RODirs(roDirs...),
		landlock.RWDirs(rwDirs...).WithRefer(),
		landlock.ROFiles(roFiles...),
		landlock.RWFiles(rwFiles...),
		landlock.RWFiles("/dev/kvm").WithIoctlDev(),
		landlock.RWFiles(devices...).IgnoreIfMissing(),
	)
	if err != nil {
		return fmt.Errorf("landlock: %w", err)
	}
	if !cfg.Network {
		if err := denySockets(Policy{UnixSockets: true}); err != nil {
			return fmt.Errorf("socket filter: %w", err)
		}
	}
	return nil
}
