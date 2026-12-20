//go:build linux

package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/sandbox/vmproto"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
)

// A libkrun VM's root is a directory: an image unpacked into malachi's
// store, which the VM sees read-only, under a layer in memory, so what
// one session does there no other sees. Images are pulled once, for this
// machine's architecture; vmSetup makes a copy and changes it.

// imageDir is where the image named key is kept in store.
func imageDir(store, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(store, "images", hex.EncodeToString(sum[:8]))
}

// vmImage is the root of the image ref, pulled into store unless it was
// before.
func vmImage(ctx context.Context, store, ref string, notify func(string)) (string, error) {
	dir := imageDir(store, ref+"\x00"+runtime.GOARCH)
	rootfs := filepath.Join(dir, "rootfs")
	platform := crane.WithPlatform(&v1.Platform{OS: "linux", Architecture: runtime.GOARCH})
	if _, err := os.Stat(rootfs); err == nil {
		if _, err := os.Stat(filepath.Join(dir, imageEnvFile)); err != nil {
			// Pulled before images kept their environment: its config
			// is small to fetch.
			if b, err := crane.Config(ref, crane.WithContext(ctx), platform); err == nil {
				if cfg, err := v1.ParseConfigFile(bytes.NewReader(b)); err == nil {
					_ = writeImageEnv(dir, cfg.Config.Env)
				}
			}
		}
		return rootfs, nil
	}
	notify(fmt.Sprintf("pulling the VM's image %s; this happens once", ref))
	img, err := crane.Pull(ref, crane.WithContext(ctx), platform)
	if err != nil {
		return "", fmt.Errorf("cannot pull the VM's image %s: %w", ref, err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return "", fmt.Errorf("cannot read the VM's image %s: %w", ref, err)
	}
	return rootfs, keep(dir, func(tmp string) error {
		rc := mutate.Extract(img)
		defer rc.Close()
		if err := unpack(rc, tmp); err != nil {
			return fmt.Errorf("cannot unpack the VM's image %s: %w", ref, err)
		}
		if err := writeImageEnv(filepath.Dir(tmp), cfg.Config.Env); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(filepath.Dir(tmp), "ref"), []byte(ref+"\n"), 0o600)
	})
}

// imageEnvFile, beside an image's root, holds the environment the image
// gives its commands (PATH to its toolchains, say), as JSON.
const imageEnvFile = "env.json"

// defaultPath is the PATH of an image that sets none.
const defaultPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func writeImageEnv(dir string, env []string) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, imageEnvFile), b, 0o600)
}

// imageEnv is the environment the image whose root is rootfs gives its
// commands, with a PATH whether it sets one or not.
func imageEnv(rootfs string) []string {
	var env []string
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(rootfs), imageEnvFile)); err == nil {
		_ = json.Unmarshal(b, &env)
	}
	if !slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
		env = append(env, defaultPath)
	}
	return env
}

// overEnv is base with each of over's variables set, in place or added.
func overEnv(base, over []string) []string {
	out := make([]string, 0, len(base)+len(over))
	set := map[string]bool{}
	for _, kv := range over {
		name, _, _ := strings.Cut(kv, "=")
		set[name] = true
	}
	for _, kv := range base {
		if name, _, _ := strings.Cut(kv, "="); !set[name] {
			out = append(out, kv)
		}
	}
	return append(out, over...)
}

// keep makes dir by make, which fills a root file system in a directory
// beside it, and then puts it in place. Another malachi making the same
// meanwhile is fine: the first in place stays.
func keep(dir string, make func(rootfs string) error) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".making-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := make(filepath.Join(tmp, "rootfs")); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		if _, serr := os.Stat(filepath.Join(dir, "rootfs")); serr == nil {
			return nil
		}
		return err
	}
	return nil
}

// unpack writes the tar stream r into dir, which it makes. Nothing in it
// is written outside dir, whatever its names and links say; devices are
// left out, and set-id bits, as the files are the user's.
func unpack(r io.Reader, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	clean := func(name string) string {
		name = path.Clean("/" + name)
		return strings.TrimPrefix(name, "/")
	}
	tr := tar.NewReader(r)
	var dirs []*tar.Header
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := clean(h.Name)
		if name == "" {
			continue
		}
		if parent := path.Dir(name); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return err
			}
		}
		mode := os.FileMode(h.Mode) & 0o777
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
			h.Name = name
			dirs = append(dirs, h)
		case tar.TypeReg:
			_ = root.Remove(name)
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if err := root.Chmod(name, mode|0o400); err != nil {
				return err
			}
		case tar.TypeSymlink:
			_ = root.Remove(name)
			if err := root.Symlink(h.Linkname, name); err != nil {
				return err
			}
		case tar.TypeLink:
			_ = root.Remove(name)
			if err := root.Link(clean(h.Linkname), name); err != nil {
				return err
			}
		}
	}
	// Directories' modes last, so none kept the user from writing in it.
	for _, h := range dirs {
		mode := os.FileMode(h.Mode)&0o777 | 0o700
		if h.Mode&0o1000 != 0 {
			mode |= os.ModeSticky // /tmp's, so users there keep to their own files
		}
		_ = root.Chmod(h.Name, mode)
	}
	return nil
}

// setupImage is the root made by running setup, as root and with the
// network, on a copy of base (the image ref's root), unless it was made
// before. It is kept for ref and setup, so a change to either makes
// another.
func setupImage(ctx context.Context, store, ref, base string, setup []string, notify func(string)) (string, error) {
	dir := imageDir(store, "setup\x00"+ref+"\x00"+runtime.GOARCH+"\x00"+strings.Join(setup, "\x00"))
	rootfs := filepath.Join(dir, "rootfs")
	if _, err := os.Stat(rootfs); err == nil {
		return rootfs, nil
	}
	notify(fmt.Sprintf("making the VM's image: %s with your vmSetup (%s); this happens once", ref, plural(len(setup), "command")))
	return rootfs, keep(dir, func(tmp string) error {
		if out, err := exec.CommandContext(ctx, "cp", "-a", "--reflink=auto", base, tmp).CombinedOutput(); err != nil {
			return fmt.Errorf("cannot copy the VM's image: %s", lastLines(out, err, 5))
		}
		baseEnv := imageEnv(base)
		if err := writeImageEnv(filepath.Dir(tmp), baseEnv); err != nil {
			return err
		}
		if err := writeResolvConf(tmp); err != nil {
			return err
		}
		vmDir, err := os.MkdirTemp("", "malachi-setup-")
		if err != nil {
			return err
		}
		v := &VM{name: "malachi-setup", dir: vmDir}
		defer v.Close()
		agent := vmproto.Config{Writable: true}
		if err := v.boot(ctx, krunConfig{Root: tmp, RootWritable: true, Network: true}, agent, nil); err != nil {
			return err
		}
		for _, c := range setup {
			var out limitedTail
			code, err := execOver(v.cmdSock, vmproto.Request{
				Argv: []string{v.shell, "-c", c}, Dir: "/", Env: overEnv(baseEnv, []string{"HOME=/root"}),
			}, &out, &out, nil)
			if err == nil && code != 0 {
				err = fmt.Errorf("exit status %d", code)
			}
			if err != nil {
				msg := lastLines(out.b, err, 15)
				if console, _ := os.ReadFile(filepath.Join(vmDir, "console.log")); len(console) > 0 && code == 0 {
					msg += "\n" + lastLines(console, nil, 10) // the VM stopped: why
				}
				return fmt.Errorf("vmSetup command %q failed: %s", c, msg)
			}
		}
		return nil
	})
}

// writeResolvConf gives the root being set up the host's name servers,
// but loopback ones, which in the VM would be its own.
func writeResolvConf(rootfs string) error {
	var servers []string
	for _, f := range []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"} {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || fields[0] != "nameserver" {
				continue
			}
			// IPv4 servers off the loopback (systemd-resolved's stub is
			// the host's), and not Tailscale's, which answers only on
			// its own interface.
			if a, err := netip.ParseAddr(fields[1]); err == nil && a.Is4() && !a.IsLoopback() && a.String() != "100.100.100.100" {
				servers = append(servers, line)
			}
		}
		if len(servers) > 0 {
			break
		}
	}
	if len(servers) == 0 {
		servers = []string{"nameserver 1.1.1.1", "nameserver 8.8.8.8"}
	}
	root, err := os.OpenRoot(rootfs)
	if err != nil {
		return err
	}
	defer root.Close()
	_ = root.MkdirAll("etc", 0o755)
	_ = root.Remove("etc/resolv.conf")
	// DNS over TCP: libkrun's network (TSI) carries glibc's queries over
	// UDP to no answer, and over TCP fine. musl ignores the option, and
	// does well over UDP.
	return root.WriteFile("etc/resolv.conf", []byte(strings.Join(servers, "\n")+"\noptions use-vc\n"), 0o644)
}

// limitedTail keeps the last 64 KiB written.
type limitedTail struct{ b []byte }

func (l *limitedTail) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if len(l.b) > 64<<10 {
		l.b = l.b[len(l.b)-64<<10:]
	}
	return len(p), nil
}
