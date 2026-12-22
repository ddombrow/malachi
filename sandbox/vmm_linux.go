package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ebitengine/purego"
	"github.com/landlock-lsm/go-landlock/landlock"
)

// denyListenAfter waits for libkrun to listen at sock, as it does once,
// before the guest runs anything, and then has listen(2) fail in this
// process. Failing with EPERM, it leaves a server in the VM to the VM; as
// Landlock would refuse it a port (EACCES), the server fails. sockets is
// /proc/self/net/unix.
func denyListenAfter(sockets *os.File, sock string) error {
	defer sockets.Close()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if _, err := sockets.Seek(0, io.SeekStart); err != nil {
			return err
		}
		b, err := io.ReadAll(sockets)
		if err != nil {
			return err
		}
		if listening(string(b), sock) {
			return denyListen()
		}
	}
	return errors.New("libkrun did not listen for commands")
}

// listening reports whether table, /proc/net/unix's text, has a socket
// listening at path.
func listening(table, path string) bool {
	const acceptsConnections = "00010000" // __SO_ACCEPTCON
	for line := range strings.Lines(table) {
		// Num RefCount Protocol Flags Type St Inode Path
		f := strings.Fields(line)
		if len(f) >= 8 && f[3] == acceptsConnections && strings.HasSuffix(strings.TrimRight(line, "\n"), " "+path) {
			return true
		}
	}
	return false
}

// libkrunfwName is the name the loaded libkrun loads libkrunfw by, which
// changes with its version: the one written in libkrun's file.
func libkrunfwName() string {
	maps, _ := os.ReadFile("/proc/self/maps")
	for line := range strings.Lines(string(maps)) {
		i := strings.IndexByte(line, '/')
		if i < 0 || !strings.HasPrefix(filepath.Base(line[i:]), "libkrun.so") {
			continue
		}
		b, _ := os.ReadFile(strings.TrimSpace(line[i:]))
		if name := libkrunfwSoname.Find(b); name != nil {
			return string(name)
		}
	}
	return "libkrunfw.so.5"
}

var libkrunfwSoname = regexp.MustCompile(`libkrunfw\.so\.[0-9]+`)

// confineVMM confines this process, about to become the VM cfg describes,
// to what the VM is: its root, shares and disks, its sockets and console,
// and KVM. libkrun serves the VM's devices (the shares' file server, the
// disks, vsock) from this process: a guest that broke one would have only
// what the VM has, not the user's files. Without the network, it gets no
// sockets but Unix ones either.
//
// Landlock only adds rights: a share read-only inside one that may be
// written (.git, in vm-in-place) is kept so by libkrun's file server and
// the guest's kernel, not here.
func confineVMM(cfg krunConfig) error {
	if landlockABI() < 1 {
		return errors.New("the kernel has no Landlock support (needs Linux 5.13 or later with Landlock enabled)")
	}
	// libkrun loads the kernel's library as the VM starts, by a name the
	// loader would look up in files this process may no longer read.
	// Loaded now, under the same name, it is found loaded.
	if _, err := purego.Dlopen(libkrunfwName(), purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
		return fmt.Errorf("libkrunfw: %w", err)
	}
	var sockets *os.File // for denyListenAfter, which closes it
	if cfg.Network {
		// Opened now: this process may not after.
		var err error
		if sockets, err = os.Open("/proc/self/net/unix"); err != nil {
			return err
		}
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
		_ = sockets.Close() // fine when nil
		return fmt.Errorf("landlock: %w", err)
	}
	if cfg.Network {
		// To connect with, not to open on the host the ports commands
		// listen on (libkrun would, krun_set_port_map or not).
		go func() {
			if err := denyListenAfter(sockets, cfg.CmdSock); err != nil {
				fmt.Fprintf(os.Stderr, "malachi VM: cannot confine the VM's process: %v\n", err)
				os.Exit(125)
			}
		}()
	} else {
		if err := denySockets(Policy{UnixSockets: true}); err != nil {
			return fmt.Errorf("socket filter: %w", err)
		}
	}
	return nil
}
