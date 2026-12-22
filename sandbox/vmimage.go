//go:build darwin || linux

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ddombrow/malachi/sandbox/vmproto"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
)

// A libkrun VM's root is an ext4 disk: the image, written into it by a VM
// of its own, as root, so it keeps the owners, modes and names the image
// gives, whatever the host's file system can hold (macOS's takes names
// that differ only in case for one). VMs mount it read-only, under a
// layer in memory, many at once, so what one session does there no other
// sees. Images are pulled once, for this machine's architecture; vmSetup
// makes a copy and changes it.

// imageDisk is the image's disk in its directory, beside imageEnvFile.
const imageDisk = "root.img"

// vmImageSize is how large an image's disk may grow. Its file is sparse:
// it takes what is written.
const vmImageSize = 64 << 30

// rootSerial is the serial the VM finds the image's disk by.
const rootSerial = "malachi-root"

// imageDir is where the image named key is kept in store.
func imageDir(store, key string) string {
	// "disk": images kept as directories, before, are not read as disks.
	sum := sha256.Sum256([]byte("disk\x00" + key))
	return filepath.Join(store, "images", hex.EncodeToString(sum[:8]))
}

// bootDir is the root VMs start on: empty but for the places the VM's
// own file systems go over, and the agent, which libkrun adds from memory.
func bootDir(store string) (string, error) {
	dir := filepath.Join(store, "boot")
	for _, d := range []string{"dev", "proc", "sys", "run", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// vmImage is the directory of the image ref, pulled into store unless it
// was before.
func vmImage(ctx context.Context, store, ref string, notify func(string)) (string, error) {
	dir := imageDir(store, ref+"\x00"+runtime.GOARCH)
	if _, err := os.Stat(filepath.Join(dir, imageDisk)); err == nil {
		return dir, nil
	}
	notify(fmt.Sprintf("pulling the VM's image %s; this happens once", ref))
	img, err := crane.Pull(ref, crane.WithContext(ctx), crane.WithPlatform(&v1.Platform{OS: "linux", Architecture: runtime.GOARCH}))
	if err != nil {
		return "", fmt.Errorf("cannot pull the VM's image %s: %w", ref, err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return "", fmt.Errorf("cannot read the VM's image %s: %w", ref, err)
	}
	return dir, keep(dir, func(tmp string) error {
		disk := filepath.Join(tmp, imageDisk)
		if err := makeDisk(disk, vmImageSize, 0, 0); err != nil {
			return err
		}
		rc := mutate.Extract(img)
		defer rc.Close()
		if err := writeImage(ctx, store, disk, rc); err != nil {
			return fmt.Errorf("cannot unpack the VM's image %s: %w", ref, err)
		}
		if err := writeImageEnv(tmp, cfg.Config.Env); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(tmp, "ref"), []byte(ref+"\n"), 0o600)
	})
}

// writeImage writes the tar stream r into the empty disk at disk, in a VM
// of its own.
func writeImage(ctx context.Context, store, disk string, r io.Reader) error {
	v, err := bootWritable(ctx, store, disk, false)
	if err != nil {
		return err
	}
	defer v.stop()
	defer v.killWhenDone(ctx)()
	if err := unpackOver(v.cmdSock, r); err != nil {
		return err
	}
	return v.Close() // written out, and left clean, or not kept
}

// killWhenDone kills v's process if ctx ends before the function it
// returns is called: an image given up on is not finished first.
func (v *VM) killWhenDone(ctx context.Context) func() bool {
	return context.AfterFunc(ctx, func() { _ = v.proc.Process.Kill() })
}

// bootWritable starts a VM whose root is the image's disk at disk,
// read-write, as root, to make an image: with network, the host's.
func bootWritable(ctx context.Context, store, disk string, network bool) (*VM, error) {
	boot, err := bootDir(store)
	if err != nil {
		return nil, err
	}
	vmDir, err := os.MkdirTemp("", "malachi-image-")
	if err != nil {
		return nil, err
	}
	v := &VM{name: "malachi-image", dir: vmDir, store: store, making: true}
	agent := vmproto.Config{RootDisk: rootSerial, Writable: true}
	if network {
		agent.ResolvConf = resolvConf()
	}
	cfg := krunConfig{Root: boot, Disks: []krunDisk{{ID: rootSerial, Path: disk}}, Network: network}
	if err := v.boot(ctx, cfg, agent, nil); err != nil {
		v.stop()
		return nil, err
	}
	return v, nil
}

// unpackOver sends the tar stream r to the VM taking commands at sock, to
// write into its root (vmproto.Request's Unpack).
func unpackOver(sock string, r io.Reader) error {
	c, err := dialVM(sock)
	if err != nil {
		return err
	}
	defer c.Close()
	line, _ := json.Marshal(vmproto.Request{Unpack: true})
	if _, err := c.Write(append(line, '\n')); err != nil {
		return err
	}
	sent := make(chan error, 1)
	go func() {
		buf := make([]byte, 1<<20)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if werr := vmproto.WriteFrame(c, vmproto.Stdout, buf[:n]); werr != nil {
					sent <- werr
					return
				}
			}
			if errors.Is(err, io.EOF) {
				sent <- vmproto.WriteFrame(c, vmproto.Exit, nil)
				return
			}
			if err != nil {
				sent <- err
				_ = c.Close() // the VM's side ends, with the stream broken off
				return
			}
		}
	}()
	var msg strings.Builder
	for {
		kind, data, err := vmproto.ReadFrame(c)
		if err != nil {
			if serr := <-sent; serr != nil {
				return serr
			}
			return errors.New("the VM stopped while it wrote the image")
		}
		switch kind {
		case vmproto.Stderr:
			msg.Write(data)
		case vmproto.Exit:
			if len(data) == 4 && data[3] == 0 && data[0]|data[1]|data[2] == 0 {
				return <-sent
			}
			return errors.New(strings.TrimSpace(msg.String()))
		}
	}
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

// imageEnv is the environment the image kept in dir gives its commands,
// with a PATH whether it sets one or not.
func imageEnv(dir string) []string {
	var env []string
	if b, err := os.ReadFile(filepath.Join(dir, imageEnvFile)); err == nil {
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

// keep makes dir by make, which fills a directory beside it with an
// image's disk and what goes with it, and then puts it in place. Another
// malachi making the same meanwhile is fine: the first in place stays.
func keep(dir string, make func(tmp string) error) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	removeAbandoned(filepath.Dir(dir))
	tmp, err := os.MkdirTemp(filepath.Dir(dir), makingPrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := make(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		if _, serr := os.Stat(filepath.Join(dir, imageDisk)); serr == nil {
			return nil
		}
		return err
	}
	return nil
}

// makingPrefix starts the name of a directory an image is being made in.
const makingPrefix = ".making-"

// removeAbandoned removes the directories in images that a malachi killed
// while making an image left: those not written to for a day.
func removeAbandoned(images string) {
	dirs, _ := filepath.Glob(filepath.Join(images, makingPrefix+"*"))
	for _, d := range dirs {
		var last time.Time
		for _, p := range []string{d, filepath.Join(d, imageDisk)} {
			if info, err := os.Lstat(p); err == nil && info.ModTime().After(last) {
				last = info.ModTime()
			}
		}
		if !last.IsZero() && time.Since(last) > 24*time.Hour {
			_ = os.RemoveAll(d)
		}
	}
}

// setupImage is the directory of the image made by running setup, as
// root and with the network, on a copy of base (the directory of the image
// ref), unless it was made before. It is kept for ref and setup, so a
// change to either makes another.
func setupImage(ctx context.Context, store, ref, base string, setup []string, notify func(string)) (string, error) {
	dir := imageDir(store, "setup\x00"+ref+"\x00"+runtime.GOARCH+"\x00"+strings.Join(setup, "\x00"))
	if _, err := os.Stat(filepath.Join(dir, imageDisk)); err == nil {
		return dir, nil
	}
	notify(fmt.Sprintf("making the VM's image: %s with your vmSetup (%s); this happens once", ref, plural(len(setup), "command")))
	return dir, keep(dir, func(tmp string) error {
		disk := filepath.Join(tmp, imageDisk)
		if err := copyDisk(filepath.Join(base, imageDisk), disk); err != nil {
			return fmt.Errorf("cannot copy the VM's image: %w", err)
		}
		baseEnv := imageEnv(base)
		if err := writeImageEnv(tmp, baseEnv); err != nil {
			return err
		}
		v, err := bootWritable(ctx, store, disk, true)
		if err != nil {
			return err
		}
		defer v.stop()
		defer v.killWhenDone(ctx)()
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
				if console, _ := os.ReadFile(v.console); len(console) > 0 && code == 0 {
					msg += "\n" + lastLines(console, nil, 10) // the VM stopped: why
				}
				return fmt.Errorf("vmSetup command %q failed: %s", c, msg)
			}
		}
		// Written out, and left clean, or not kept.
		return v.Close()
	})
}

// resolvConf is a resolv.conf for an image being set up: the host's name
// servers, but loopback ones, which in the VM would be its own.
func resolvConf() string {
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
	// DNS over TCP: libkrun's network (TSI) carries glibc's queries over
	// UDP to no answer, and over TCP fine. musl ignores the option, and
	// does well over UDP.
	return strings.Join(servers, "\n") + "\noptions use-vc\n"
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
