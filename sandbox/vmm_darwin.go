package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
)

// confineVMM confines this process, about to become the VM cfg describes,
// to what the VM is: its root, shares and disks, its sockets and console,
// and the libraries it still loads. libkrun serves the VM's devices (the
// shares' file server, the disks, vsock) from this process: a guest that
// broke one would have only what the VM has, not the user's files.
// Without the network, it gets no sockets but Unix ones either.
func confineVMM(cfg krunConfig) error {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW)
	if err != nil {
		return err
	}
	var sandboxInit func(string, uint64, **byte) int32
	var sandboxFreeError func(*byte)
	purego.RegisterLibFunc(&sandboxInit, lib, "sandbox_init")
	purego.RegisterLibFunc(&sandboxFreeError, lib, "sandbox_free_error")
	var cerr *byte
	if sandboxInit(vmmProfile(cfg, libkrunPath), 0, &cerr) != 0 {
		msg := "sandbox_init failed"
		if cerr != nil {
			msg = goString(cerr)
			sandboxFreeError(cerr)
		}
		return errors.New(msg)
	}
	return nil
}

// vmmProfile is the Seatbelt profile confineVMM puts the VM's process
// under, libkrun having been loaded from lib.
func vmmProfile(cfg krunConfig, lib string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n")
	// Looking paths up (realpath, as libkrun does with the console's).
	b.WriteString("(allow file-read-metadata)\n(allow sysctl-read)\n")
	read := []string{"/System", "/usr/lib", "/private/var/db/dyld", "/System/Volumes/Preboot/Cryptexes", cfg.Root}
	// libkrun loads libkrunfw as the VM starts, from beside it, by way of
	// links into the package manager's prefix (Homebrew's Cellar).
	if filepath.IsAbs(lib) {
		read = append(read, filepath.Dir(filepath.Dir(lib)))
		if real, err := filepath.EvalSymlinks(lib); err == nil {
			read = append(read, filepath.Dir(filepath.Dir(real)))
		}
	}
	write := []string{filepath.Dir(cfg.Console), filepath.Dir(cfg.CmdSock), filepath.Dir(cfg.NetSock)}
	var readFiles, writeFiles []string
	for _, s := range cfg.Shares {
		if s.ReadOnly {
			read = append(read, s.Path)
		} else {
			write = append(write, s.Path)
		}
	}
	for _, d := range cfg.Disks {
		if d.ReadOnly {
			readFiles = append(readFiles, d.Path)
		} else {
			writeFiles = append(writeFiles, d.Path)
		}
	}
	rule := func(allow, kind string, paths []string) {
		if len(paths) == 0 {
			return
		}
		b.WriteString("(allow " + allow)
		for _, p := range paths {
			b.WriteString(" (" + kind + " " + sbplString(Canonical(p)) + ")")
		}
		b.WriteString(")\n")
	}
	rule("file-read*", "subpath", read)
	rule("file-read*", "literal", append(readFiles, "/dev/null", "/dev/random", "/dev/urandom"))
	rule("file-read* file-write*", "subpath", write)
	rule("file-read* file-write*", "literal", writeFiles)
	// vsock's ports are Unix sockets on the host: the agent's, which
	// malachi listens on, and the commands', which this process does.
	fmt.Fprintf(&b, "(allow network-outbound (remote unix-socket (path-literal %s)))\n", sbplString(Canonical(cfg.NetSock)))
	fmt.Fprintf(&b, "(allow network-bind network-inbound (local unix-socket (path-literal %s)))\n", sbplString(Canonical(cfg.CmdSock)))
	b.WriteString("(allow system-socket)\n")
	if cfg.Network {
		// The VM's sockets are the host's (TSI), to make an image.
		b.WriteString("(allow network*)\n")
	}
	return b.String()
}

// goString copies the C string at p.
func goString(p *byte) string {
	var s []byte
	for q := unsafe.Pointer(p); *(*byte)(q) != 0; q = unsafe.Add(q, 1) {
		s = append(s, *(*byte)(q))
	}
	return string(s)
}
