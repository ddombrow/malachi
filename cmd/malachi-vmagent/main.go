//go:build linux

// Command malachi-vmagent is the program a libkrun VM runs, as root: it
// sets the VM up as malachi asks (vmproto.Config), connects out to malachi,
// serves the VM's way out on its loopback, and runs the commands malachi
// sends as the user. It is built for Linux and shipped inside malachi
// (go tool task vmagent), which adds it to the VM's root from memory.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ddombrow/malachi/sandbox/vmproto"
	"github.com/hashicorp/yamux"
	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"
)

func main() {
	var cfg vmproto.Config
	b, err := os.ReadFile(vmproto.ConfigPath)
	if err == nil {
		err = json.Unmarshal(b, &cfg)
	}
	conn, derr := vsock.Dial(vsock.Host, vmproto.NetPort, nil)
	if derr != nil {
		fmt.Fprintln(os.Stderr, "malachi-vmagent: cannot reach malachi:", derr)
		os.Exit(1)
	}
	var hello vmproto.Hello
	if err == nil {
		hello.Shell, err = setup(cfg)
	}
	// Listening before saying hello, so a command sent at once finds us.
	var cmds net.Listener
	if err == nil {
		cmds, err = vsock.Listen(vmproto.CmdPort, nil)
	}
	if err != nil {
		hello.Error = err.Error()
	}
	b, _ = json.Marshal(hello)
	if _, err := conn.Write(append(b, '\n')); err != nil || hello.Error != "" {
		time.Sleep(time.Second) // for the line to be read before the VM goes
		os.Exit(1)
	}
	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	sess, err := yamux.Client(conn, ycfg)
	if err != nil {
		os.Exit(1)
	}
	if cfg.Proxy != "" {
		ln, err := net.Listen("tcp", cfg.Proxy)
		if err != nil {
			fmt.Fprintln(os.Stderr, "malachi-vmagent:", err)
			os.Exit(1)
		}
		go serveProxy(ln, sess)
	}
	go func() {
		<-sess.CloseChan() // malachi went away: so does the VM
		os.Exit(0)
	}()
	for {
		c, err := cmds.Accept()
		if err != nil {
			continue
		}
		// Only malachi, on the host, may ask: a command in the VM could
		// otherwise connect here and run as root.
		if a, ok := c.RemoteAddr().(*vsock.Addr); !ok || a.ContextID != vsock.Host {
			c.Close()
			continue
		}
		go serveCommand(c, cfg)
	}
}

// root is where the VM's root is put together: the image's disk, or with
// the image read-only, the image under a layer in memory.
const root = "/run/malachi/root"

// setup puts the VM together and returns the shell commands run with. The
// VM starts on malachi's root, which holds the agent; it mounts the
// image's disk at root, puts the rest in it, and moves in.
func setup(cfg vmproto.Config) (string, error) {
	r := root
	if err := unix.Mount("tmpfs", "/run", "tmpfs", 0, "mode=0755"); err != nil {
		return "", fmt.Errorf("tmpfs: %w", err)
	}
	dev, err := diskBySerial(cfg.RootDisk)
	if err != nil {
		return "", err
	}
	if cfg.Writable {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return "", err
		}
		if err := unix.Mount(dev, root, "ext4", unix.MS_NOATIME, ""); err != nil {
			return "", fmt.Errorf("the image: %w", err)
		}
	} else {
		const image = "/run/malachi/image"
		for _, d := range []string{image, "/run/malachi/upper", "/run/malachi/work", root} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				return "", err
			}
		}
		if err := mountExt4(dev, image, unix.MS_RDONLY|unix.MS_NOATIME); err != nil {
			return "", fmt.Errorf("the image: %w", err)
		}
		// No set-id: commands are the user's, as the image's root is not.
		if err := unix.Mount("overlay", root, "overlay", unix.MS_NOSUID, "lowerdir="+image+",upperdir=/run/malachi/upper,workdir=/run/malachi/work"); err != nil {
			return "", fmt.Errorf("the layer over the image: %w", err)
		}
	}
	in := func(p string) string { return filepath.Join(r, p) }
	type fs struct{ src, target, kind, opts string }
	for _, m := range []fs{{"proc", "/proc", "proc", ""}, {"sysfs", "/sys", "sysfs", ""}, {"devtmpfs", "/dev", "devtmpfs", ""},
		{"devpts", "/dev/pts", "devpts", "newinstance,ptmxmode=0666,mode=0620"}, {"tmpfs", "/dev/shm", "tmpfs", "mode=1777"}} {
		_ = os.MkdirAll(in(m.target), 0o755)
		if err := unix.Mount(m.src, in(m.target), m.kind, 0, m.opts); err != nil && !errors.Is(err, unix.EBUSY) {
			return "", fmt.Errorf("%s: %w", m.target, err)
		}
	}
	setupCgroups(in)
	for _, m := range cfg.Mounts {
		var flags uintptr
		if m.ReadOnly {
			flags = unix.MS_RDONLY
		}
		if err := os.MkdirAll(in(m.Target), 0o755); err != nil {
			return "", err
		}
		if err := unix.Mount(m.Tag, in(m.Target), "virtiofs", flags, ""); err != nil {
			return "", fmt.Errorf("%s: %w", m.Target, err)
		}
	}
	for _, d := range cfg.Disks {
		dev, err := diskBySerial(d.Serial)
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(in(d.Target), 0o755); err != nil {
			return "", err
		}
		flags := uintptr(unix.MS_NOATIME)
		if d.ReadOnly {
			flags |= unix.MS_RDONLY
		}
		if err := mountExt4(dev, in(d.Target), flags); err != nil {
			return "", fmt.Errorf("%s on %s: %w", dev, d.Target, err)
		}
	}
	for _, p := range cfg.Masked {
		if err := os.MkdirAll(in(p), 0o755); err != nil {
			return "", err
		}
		if err := unix.Mount("tmpfs", in(p), "tmpfs", 0, "mode=0755,size=1m"); err != nil {
			return "", fmt.Errorf("hiding %s: %w", p, err)
		}
	}
	for _, p := range cfg.Scratch {
		if err := os.MkdirAll(in(p), 0o755); err != nil {
			return "", err
		}
		if err := unix.Mount("tmpfs", in(p), "tmpfs", 0, fmt.Sprintf("mode=0755,uid=%d,gid=%d", cfg.UID, cfg.GID)); err != nil {
			return "", fmt.Errorf("%s: %w", p, err)
		}
	}
	if cfg.Home != "" {
		if err := os.MkdirAll(in(cfg.Home), 0o755); err != nil {
			return "", err
		}
		// The mounts' tops appear owned by root, which git takes for a
		// repository someone else planted; in the VM there is no one else.
		// The home may be a volume a command wrote: what it left at
		// .gitconfig, a link say, is replaced, not written through.
		gc := in(filepath.Join(cfg.Home, ".gitconfig"))
		if err := os.RemoveAll(gc); err != nil {
			return "", err
		}
		f, err := os.OpenFile(gc, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			return "", err
		}
		_, err = f.WriteString("[safe]\n\tdirectory = *\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", err
		}
		for _, p := range []string{in(cfg.Home), gc} {
			if err := os.Lchown(p, cfg.UID, cfg.GID); err != nil {
				return "", err
			}
		}
	}
	if cfg.Writable && cfg.ResolvConf != "" {
		if err := writeResolvConf(in("/"), cfg.ResolvConf); err != nil {
			return "", fmt.Errorf("resolv.conf: %w", err)
		}
	}
	if err := unix.Chroot(r); err != nil {
		return "", err
	}
	// In the root, where the system's bundle may be a link to an absolute
	// path (Alpine's, Fedora's) that leads into the read-only image
	// outside it.
	if cfg.CACert != "" {
		if err := installCA(func(p string) string { return p }, cfg.CACert); err != nil {
			return "", fmt.Errorf("the proxy's authority: %w", err)
		}
	}
	if err := os.Chdir("/"); err != nil {
		return "", err
	}
	if err := loopbackUp(); err != nil {
		return "", fmt.Errorf("loopback: %w", err)
	}
	if _, err := os.Stat("/bin/bash"); err == nil {
		return "/bin/bash", nil
	}
	return "/bin/sh", nil
}

// mountExt4 mounts the ext4 disk dev at target.
func mountExt4(dev, target string, flags uintptr) error {
	err := unix.Mount(dev, target, "ext4", flags, "")
	if err != nil && flags&unix.MS_RDONLY != 0 {
		// A journal left to replay cannot be on a read-only disk: the
		// disk is read as it was last written out.
		err = unix.Mount(dev, target, "ext4", flags, "noload")
	}
	return err
}

// writeResolvConf puts conf at etc/resolv.conf in the root at dir, in
// place of what is there (a link, in many images).
func writeResolvConf(dir, conf string) error {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer r.Close()
	_ = r.MkdirAll("etc", 0o755)
	_ = r.Remove("etc/resolv.conf")
	return r.WriteFile("etc/resolv.conf", []byte(conf), 0o644)
}

// diskBySerial is the device whose serial is serial.
func diskBySerial(serial string) (string, error) {
	for range 50 { // devices may take a moment to appear
		names, _ := filepath.Glob("/sys/block/vd*")
		for _, n := range names {
			b, err := os.ReadFile(filepath.Join(n, "serial"))
			if err == nil && strings.TrimSpace(string(b)) == serial {
				return "/dev/" + filepath.Base(n), nil
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return "", fmt.Errorf("no disk %s", serial)
}

// installCA writes the CA and a bundle with the system's authorities, and
// adds it to the system's bundle, for programs that read only that.
func installCA(in func(string) string, pem string) error {
	if err := os.MkdirAll(in("/etc/malachi"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(in("/etc/malachi/ca.pem"), []byte(pem), 0o644); err != nil {
		return err
	}
	var sys string
	var bundle []byte
	for _, f := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"} {
		if b, err := os.ReadFile(in(f)); err == nil {
			sys, bundle = f, b
			break
		}
	}
	if sys == "" {
		sys = "/etc/ssl/certs/ca-certificates.crt"
		_ = os.MkdirAll(in(filepath.Dir(sys)), 0o755)
	}
	if err := os.WriteFile(in("/etc/malachi/ca-bundle.pem"), append(append(bundle, '\n'), pem...), 0o644); err != nil {
		return err
	}
	// Through the link the system's bundle may be (Alpine's).
	target, err := filepath.EvalSymlinks(in(sys))
	if err != nil {
		target = in(sys)
	}
	return os.WriteFile(target, append(append(bundle, '\n'), pem...), 0o644)
}

// loopbackUp brings up the loopback, which the kernel then gives
// 127.0.0.1 and ::1.
func loopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

func serveProxy(ln net.Listener, sess *yamux.Session) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			s, err := sess.Open()
			if err != nil {
				return
			}
			defer s.Close()
			var wg sync.WaitGroup
			wg.Go(func() {
				_, _ = io.Copy(s, c)
				_ = s.Close()
			})
			_, _ = io.Copy(c, s)
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
			wg.Wait()
		}()
	}
}

// frameWriter sends what a command writes as frames of one kind.
type frameWriter struct {
	mu   *sync.Mutex
	w    io.Writer
	kind byte
}

func (f frameWriter) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := vmproto.WriteFrame(f.w, f.kind, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// serveCommand runs one command, as its request asks, in a cgroup and a
// process group of its own. Anything more from malachi, or its hanging
// up, before the command ends stops it (vmproto.StopGrace).
func serveCommand(c net.Conn, cfg vmproto.Config) {
	defer c.Close()
	br := bufio.NewReader(c)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var req vmproto.Request
	var mu sync.Mutex
	if err := json.Unmarshal(line, &req); err != nil || len(req.Argv) == 0 && !req.Shutdown && !req.Unpack {
		_ = vmproto.WriteFrame(c, vmproto.Stderr, []byte("malachi-vmagent: bad request\n"))
		_ = vmproto.WriteFrame(c, vmproto.Exit, []byte{0, 0, 0, 125})
		return
	}
	if req.Shutdown {
		status := byte(0)
		if err := shutdown(cfg); err != nil {
			_ = vmproto.WriteFrame(c, vmproto.Stderr, []byte(err.Error()+"\n"))
			status = 1
		}
		_ = vmproto.WriteFrame(c, vmproto.Exit, []byte{0, 0, 0, status})
		return
	}
	if req.Unpack {
		status := byte(0)
		if err := unpackFrames(br, cfg); err != nil {
			_ = vmproto.WriteFrame(c, vmproto.Stderr, []byte(err.Error()+"\n"))
			status = 1
		}
		_ = vmproto.WriteFrame(c, vmproto.Exit, []byte{0, 0, 0, status})
		return
	}
	cmd := exec.Command(req.Argv[0], req.Argv[1:]...)
	cmd.Dir, cmd.Env = req.Dir, req.Env
	cmd.Stdout = frameWriter{&mu, c, vmproto.Stdout}
	cmd.Stderr = frameWriter{&mu, c, vmproto.Stderr}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: &syscall.Credential{Uid: uint32(cfg.UID), Gid: uint32(cfg.GID), NoSetGroups: true}}
	cmd.WaitDelay = 2 * time.Second
	cg, cgErr := newCgroup()
	if cgErr == nil {
		defer cg.close()
		cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, cg.fd
	}
	status := 0
	if err := cmd.Start(); err != nil {
		mu.Lock()
		_ = vmproto.WriteFrame(c, vmproto.Stderr, []byte(err.Error()+"\n"))
		mu.Unlock()
		status = 127
	} else {
		done := make(chan struct{})
		stopped := make(chan struct{})
		var state sync.Mutex
		finished, stopping := false, false
		go func() {
			defer close(stopped)
			// Returns on a byte from malachi, or its hanging up.
			_, _ = br.ReadByte()
			state.Lock()
			if finished {
				state.Unlock()
				return
			}
			stopping = true
			state.Unlock()
			if cg != nil {
				cg.stop(vmproto.StopGrace)
				return
			}
			_ = unix.Kill(-cmd.Process.Pid, unix.SIGTERM)
			select {
			case <-done:
			case <-time.After(vmproto.StopGrace):
			}
			_ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		}()
		_ = cmd.Wait()
		close(done)
		state.Lock()
		finished = true
		wait := stopping
		state.Unlock()
		if wait {
			// A stop under way finishes first: what the command left is
			// gone before its exit is told, and before its cgroup goes.
			<-stopped
		}
		ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
		switch {
		case ws.Signaled():
			status = 128 + int(ws.Signal())
		default:
			status = ws.ExitStatus()
		}
	}
	mu.Lock()
	defer mu.Unlock()
	_ = vmproto.WriteFrame(c, vmproto.Exit, []byte{byte(status >> 24), byte(status >> 16), byte(status >> 8), byte(status)})
}

// shutdown writes out what the disks hold, before the VM is stopped: the
// host kills it, and what the guest had not written would be lost.
func shutdown(cfg vmproto.Config) error {
	unix.Sync()
	for _, d := range cfg.Disks {
		if !d.ReadOnly {
			trim(d.Target)
		}
	}
	for i := len(cfg.Disks) - 1; i >= 0; i-- {
		_ = unix.Unmount(cfg.Disks[i].Target, unix.MNT_DETACH)
	}
	if cfg.Writable {
		// The image being made is left clean, for VMs to mount read-only
		// after, many at once, and as small as what it holds.
		trim("/")
		if err := unix.Mount("", "/", "", unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
			return fmt.Errorf("the image cannot be left clean: %w", err)
		}
	}
	unix.Sync()
	return nil
}

// fitrim is FITRIM, which x/sys does not name: _IOWR('X', 121, struct
// fstrim_range).
const fitrim = 0xc0185879

// trim tells the disk mounted at dir which of its blocks the file system
// no longer uses, so the volume's file on the host gives them back: what
// a build deleted would otherwise stay taken for good.
func trim(dir string) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	r := struct{ start, len, minlen uint64 }{0, ^uint64(0), 0}
	_, _, _ = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fitrim, uintptr(unsafe.Pointer(&r)))
}
