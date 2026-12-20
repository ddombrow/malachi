package sandbox

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DefaultVMImage is the image a session's VM is made from when the user
// names none: Debian with bash, git, curl and ssh, and no compilers. A
// project that needs a toolchain names an image that has it.
const DefaultVMImage = "buildpack-deps:bookworm-scm"

// VMHome is the home directory commands get in the VM. It is the VM's own,
// so nothing written there reaches the host.
const VMHome = "/home/malachi"

// VMProxy is the address in a VM where commands find their way out, which
// HTTP_PROXY and HTTPS_PROXY name there.
const VMProxy = "127.0.0.1:3128"

// VMOptions are what starting a VM takes besides its spec: its way out,
// if any, and who hears of what takes a while or goes otherwise than
// asked (Notify may be nil).
type VMOptions struct {
	Egress *VMEgress
	Notify func(string)
	// Store is a directory of malachi's own where a backend that keeps
	// images and volumes itself keeps them (libkrun's; Apple's container
	// tool keeps its own).
	Store string
}

// VMEgress is a VM's way out. The VM has no network; a helper in it
// listens on VMProxy and carries each connection to Serve, on the host,
// which decides what it reaches. CACert, in PEM, is an authority the VM
// trusts besides its own, for a proxy that reads HTTPS requests.
type VMEgress struct {
	Serve  func(net.Conn)
	CACert []byte
}

// VMSpec is what a session's VM is made with. Two policies with the same
// spec can share a VM; a change in the spec (a root granted, plan mode)
// needs a new one, since mounts are fixed when a VM starts. The network is
// not in it: a VM has none of its own, only a way out through malachi
// (VMEgress), which follows the policy as it changes.
type VMSpec struct {
	Image string
	// Mounts are host directories the VM sees at the same paths, parents
	// before what they hold.
	Mounts []VMMount
	// Masked are hidden directories inside Mounts, covered in the VM by
	// an empty file system of the VM's own.
	Masked []string
	// Setup are commands run as root, with the network, on Image to make
	// the image the VM runs: the toolchains a project needs. The result is
	// kept, by Image and Setup, so they run once.
	Setup []string
	// Volumes are disks of the VM's own, at paths in the VM.
	Volumes []VMVolume
	// Env are variables every command gets, over its own (Policy.VMEnv).
	Env      []string
	UID, GID int
}

// VMVolume is a disk of the VM's own that outlives it, under Name: what
// the VM writes at Path goes there, not to the mount Path is in. In a
// policy Path is a host path the VM sees (a project's node_modules, whose
// copy on the host holds macOS binaries) or "" for the VM's home, where
// tools keep their caches; in a VMSpec it is the path in the VM.
type VMVolume struct {
	Name string
	Path string
	// Project is whose volume it is, for finding it again
	// (RemoveVMVolumes): the project's path on the host, or a key the
	// user chose in its place.
	Project string
	// Seed names the volume this one starts as a copy of, when it does
	// not exist yet and that one does: a warm start for a new key. Linux
	// only.
	Seed string
	// ReadOnly mounts the volume so the VM cannot change it (plan mode).
	ReadOnly bool
}

// VMVolumeName names a volume for what parts identify: the project, the
// image, the folder. Volumes are named for what they hold, so a session on
// the same project finds its predecessor's.
func VMVolumeName(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "malachi-" + hex.EncodeToString(sum[:8])
}

// VMMount is a host directory the VM sees at Target, which is its own
// path unless the policy moves it (Policy.VMPaths).
type VMMount struct {
	Path     string
	Target   string
	ReadOnly bool
}

// guest is where the VM sees m.
func (m VMMount) guest() string {
	if m.Target == "" {
		return m.Path
	}
	return m.Target
}

// guestPath is where host path p is seen in a VM made with s, or "" when
// the VM does not see it. The innermost mount holding p decides.
func (s VMSpec) guestPath(p string) string {
	for _, m := range slices.Backward(s.Mounts) {
		if within(p, m.Path) {
			rel, _ := filepath.Rel(m.Path, p)
			return filepath.Join(m.guest(), rel)
		}
	}
	return ""
}

// Key identifies s, for telling whether a running VM still fits a policy.
func (s VMSpec) Key() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d:%d\x00", s.Image, s.UID, s.GID)
	for _, m := range s.Mounts {
		fmt.Fprintf(h, "m%s\x00%s\x00%t\x00", m.Path, m.Target, m.ReadOnly)
	}
	for _, m := range s.Masked {
		fmt.Fprintf(h, "h%s\x00", m)
	}
	for _, c := range s.Setup {
		fmt.Fprintf(h, "s%s\x00", c)
	}
	for _, v := range s.Volumes {
		fmt.Fprintf(h, "v%s\x00%s\x00%t\x00", v.Name, v.Path, v.ReadOnly)
	}
	for _, e := range s.Env {
		fmt.Fprintf(h, "e%s\x00", e)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// VMSpecFor is the VM p describes. The VM sees the roots p grants beyond
// the built-in defaults: the project, its repository, settings' roots and
// those granted this session. The defaults (toolchains, caches, temp
// directories) are the host's, and the VM has its own. A root is read-only
// unless p lets it be written.
//
// Hidden directories inside a mount are masked. A hidden file inside one
// cannot be, so it is refused: commands would read it.
func VMSpecFor(p Policy) (VMSpec, error) {
	builtin := Build(Config{})
	isBuiltin := func(r string) bool {
		return slices.Contains(builtin.Writable, r) || slices.Contains(builtin.Readable, r)
	}
	modes := map[string]bool{} // path: read-only
	for _, r := range p.Readable {
		if !isBuiltin(r) {
			modes[r] = true
		}
	}
	for _, r := range p.Writable {
		if !isBuiltin(r) {
			modes[r] = false
		}
	}
	forced := map[string]bool{}
	for _, r := range p.VMReadOnly {
		modes[r], forced[r] = true, true
	}
	var mounts []VMMount
	for path, ro := range modes {
		if p.HiddenAtCanonical(path) != "" {
			continue // hidden wins, as it does on the host
		}
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			continue
		}
		target := path
		for from, to := range p.VMPaths {
			if within(path, from) {
				rel, _ := filepath.Rel(from, path)
				target = filepath.Join(to, rel)
			}
		}
		mounts = append(mounts, VMMount{Path: path, Target: target, ReadOnly: ro})
	}
	slices.SortFunc(mounts, func(a, b VMMount) int {
		return cmp.Or(cmp.Compare(len(a.Path), len(b.Path)), cmp.Compare(a.Path, b.Path))
	})
	// A root inside another adds nothing unless it may be written and the
	// one around it may not, or it is one of VMReadOnly inside one that may
	// be written: that is mounted over it, read-only.
	var kept []VMMount
	for _, m := range mounts {
		if !slices.ContainsFunc(kept, func(o VMMount) bool {
			return within(m.Path, o.Path) && m.guest() == filepath.Join(o.guest(), must(filepath.Rel(o.Path, m.Path))) &&
				(!o.ReadOnly || m.ReadOnly) && !(forced[m.Path] && !o.ReadOnly)
		}) {
			kept = append(kept, m)
		}
	}
	if len(kept) == 0 {
		return VMSpec{}, fmt.Errorf("the policy grants no directory for the VM to see")
	}
	spec := VMSpec{Image: p.VMImage, Mounts: kept, UID: os.Getuid(), GID: os.Getgid()}
	if spec.Image == "" {
		spec.Image = DefaultVMImage
	}
	for _, h := range p.Hidden {
		if !slices.ContainsFunc(kept, func(m VMMount) bool { return within(h, m.Path) }) {
			continue
		}
		info, err := os.Lstat(h)
		switch {
		case err != nil:
			continue // nothing there to read
		case info.IsDir():
			spec.Masked = append(spec.Masked, spec.guestPath(h))
		default:
			return VMSpec{}, fmt.Errorf("%s is hidden but inside %s, which the VM sees, and a single file cannot be hidden there; "+
				"run malachi in a directory that does not hold it, or use -sandbox on", h, mountHolding(kept, h))
		}
	}
	spec.Setup = slices.Clone(p.VMSetup)
	spec.Env = slices.Clone(p.VMEnv)
	for _, v := range p.VMVolumes {
		target := VMHome
		if v.Path != "" {
			if target = spec.guestPath(v.Path); target == "" {
				continue // in nothing the VM sees
			}
		}
		spec.Volumes = append(spec.Volumes, VMVolume{Name: v.Name, Path: target, Project: v.Project, ReadOnly: v.ReadOnly, Seed: v.Seed})
	}
	return spec, nil
}

func must(rel string, err error) string {
	if err != nil {
		return ""
	}
	return rel
}

func mountHolding(mounts []VMMount, path string) string {
	for _, m := range slices.Backward(mounts) {
		if within(path, m.Path) {
			return m.Path
		}
	}
	return ""
}
