//go:build darwin || linux

package sandbox

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ddombrow/malachi/sandbox/vmproto"
	"github.com/hashicorp/yamux"
	"golang.org/x/sys/unix"
)

var vmAvailable struct {
	sync.Mutex
	ok bool
}

// VMAvailable reports why sessions cannot run commands in a VM here, or
// nil. Success is remembered; a failure is checked again next time, since
// the user may fix it meanwhile.
func VMAvailable() error {
	vmAvailable.Lock()
	defer vmAvailable.Unlock()
	if vmAvailable.ok {
		return nil
	}
	if len(vmAgent(runtime.GOARCH)) == 0 {
		return fmt.Errorf("VMs are not supported on %s", runtime.GOARCH)
	}
	if err := vmHostReady(); err != nil {
		return err
	}
	if err := krunInstalled(); err != nil {
		return err
	}
	vmAvailable.ok = true
	return nil
}

// VM is a session's virtual machine: a process of malachi's own that is
// the VM (see runVMM). It runs until Close.
type VM struct {
	spec    VMSpec
	name    string
	dir     string // host directory for the VM's sockets and files, private to malachi
	socks   string // a directory of its own for the sockets, when dir's path is too long for them
	store   string // where images, volumes and the program that runs VMs are kept
	shell   string
	cmdSock string
	console string // the file the VM's console is written to
	making  bool   // its disk is an image being made
	egress  bool

	proc    *exec.Cmd
	exited  chan struct{}
	sess    *yamux.Session
	volumes []*os.File // locked while the VM uses them
	env     []string   // the image's, under each command's
}

// VM sizes. The memory is the most it may take; a VM takes what it uses.
const (
	vmMaxCPUs = 8
	vmMemMiB  = 4096
)

// StartVM starts a VM made with spec. dir is a directory of malachi's own
// for the VM's files on the host; it is made if missing, and Close removes
// it. Starting may pull the image into opts.Store, which can take minutes
// the first time, and run spec.Setup to make the image the VM runs, which
// can take longer.
//
// The VM has no network. With opts.Egress, it has a way out through
// malachi: see VMEgress.
func StartVM(ctx context.Context, spec VMSpec, dir string, opts VMOptions) (*VM, error) {
	if err := VMAvailable(); err != nil {
		return nil, err
	}
	if opts.Store == "" {
		return nil, errors.New("no directory to keep VM images and volumes in")
	}
	// The VM's process has a working directory of its own.
	var err error
	if dir, err = filepath.Abs(dir); err != nil {
		return nil, err
	}
	if opts.Store, err = filepath.Abs(opts.Store); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	notify := opts.Notify
	if notify == nil {
		notify = func(string) {}
	}
	image, err := vmImage(ctx, opts.Store, spec.Image, notify)
	if err != nil {
		return nil, err
	}
	if len(spec.Setup) > 0 {
		if image, err = setupImage(ctx, opts.Store, spec.Image, image, spec.Setup, notify); err != nil {
			return nil, err
		}
	}
	boot, err := bootDir(opts.Store)
	if err != nil {
		return nil, err
	}
	var id [6]byte
	_, _ = rand.Read(id[:])
	v := &VM{spec: spec, name: "malachi-" + hex.EncodeToString(id[:]), dir: dir, store: opts.Store, env: imageEnv(image)}

	agent := vmproto.Config{RootDisk: rootSerial, UID: spec.UID, GID: spec.GID, Home: VMHome, Masked: spec.Masked}
	cfg := krunConfig{Root: boot, Disks: []krunDisk{{ID: rootSerial, Path: filepath.Join(image, imageDisk), ReadOnly: true}}}
	for i, m := range spec.Mounts {
		tag := "m" + strconv.Itoa(i)
		cfg.Shares = append(cfg.Shares, krunShare{Tag: tag, Path: m.Path, ReadOnly: m.ReadOnly})
		agent.Mounts = append(agent.Mounts, vmproto.Mount{Tag: tag, Target: m.guest(), ReadOnly: m.ReadOnly})
	}
	busy, seedBusy := false, false
	for i, vol := range spec.Volumes {
		f, err := openVolume(opts.Store, vol, spec.UID, spec.GID, &seedBusy)
		if errors.Is(err, errVolumeBusy) {
			busy = true
			agent.Scratch = append(agent.Scratch, vol.Path)
			continue
		}
		if err != nil {
			v.unlock()
			return nil, err
		}
		v.volumes = append(v.volumes, f)
		serial := "malachi" + strconv.Itoa(i)
		cfg.Disks = append(cfg.Disks, krunDisk{ID: serial, Path: f.Name(), ReadOnly: vol.ReadOnly})
		agent.Disks = append(agent.Disks, vmproto.Disk{Serial: serial, Target: vol.Path, ReadOnly: vol.ReadOnly})
	}
	if seedBusy {
		notify("a VM volume to start from (-vm-volume-seed) is in use by another VM, so a new one starts empty instead: the first build is cold")
	}
	if busy {
		// A volume is one VM's at a time; another has it: another session
		// on the project, or this session's previous VM, still running a
		// job. This one gets empty folders, which go with it.
		notify("the project's VM volumes are in use by another VM (another session on this project, or a job in this " +
			"session's previous VM), so this VM's build folders and home start empty and are not kept")
	}
	if opts.Egress != nil {
		agent.Proxy, agent.CACert = VMProxy, string(opts.Egress.CACert)
	}
	if err := v.boot(ctx, cfg, agent, opts.Egress); err != nil {
		v.unlock()
		if v.socks != "" {
			_ = os.RemoveAll(v.socks)
		}
		return nil, err
	}
	v.egress = opts.Egress != nil
	return v, nil
}

// boot starts the VM's process and waits for its agent to say it is ready.
func (v *VM) boot(ctx context.Context, cfg krunConfig, agent vmproto.Config, out *VMEgress) error {
	cfg.CPUs, cfg.MemMiB, cfg.Arch = min(runtime.NumCPU(), vmMaxCPUs), vmMemMiB, runtime.GOARCH
	// What the VM's process may write is a directory of its own: malachi
	// keeps more in v.dir (its commands' requests, see Command).
	own := filepath.Join(v.dir, "vmm")
	if err := os.MkdirAll(own, 0o700); err != nil {
		return err
	}
	socks := own
	if len(filepath.Join(socks, "cmd.sock")) > maxSockPath {
		// Too long for a socket's address: a shorter directory of its own.
		var err error
		if socks, err = os.MkdirTemp(shortTempDir(), sockDirPrefix); err != nil {
			return err
		}
		v.socks = socks
	}
	cfg.CmdSock = filepath.Join(socks, "cmd.sock")
	cfg.NetSock = filepath.Join(socks, "net.sock")
	cfg.Console = filepath.Join(own, "console.log")
	v.console = cfg.Console
	b, err := json.Marshal(agent)
	if err != nil {
		return err
	}
	cfg.AgentConfig = string(b)
	cfg.AgentEnv = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	v.cmdSock = cfg.CmdSock
	_ = os.Remove(cfg.NetSock)
	ln, err := net.Listen("unix", cfg.NetSock)
	if err != nil {
		return err
	}
	defer ln.Close()
	cfgPath := filepath.Join(v.dir, "vm.json")
	cb, _ := json.Marshal(cfg)
	if err := os.WriteFile(cfgPath, cb, 0o600); err != nil {
		return err
	}
	vmm, err := vmmProgram(v.store)
	if err != nil {
		return err
	}
	// The VM's process gets the pipe's reading end: it goes when malachi
	// does, as the pipe then ends.
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	proc := exec.Command(vmm)
	// Not the project's directory, whose files the loader might find.
	proc.Dir = "/"
	proc.Env = append([]string{vmmEnv + "=" + cfgPath}, vmmEnviron()...)
	proc.Stdin = pr
	var stderr strings.Builder
	proc.Stdout, proc.Stderr = io.Discard, &limitedWriter{w: &stderr, n: 4096}
	proc.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := proc.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return fmt.Errorf("cannot start the VM: %w", err)
	}
	_ = pr.Close()
	v.proc, v.exited = proc, make(chan struct{})
	go func() {
		_ = proc.Wait()
		_ = pw.Close()
		close(v.exited)
	}()
	fail := func(err error) error {
		_ = proc.Process.Kill()
		<-v.exited
		msg := strings.TrimSpace(stderr.String())
		if c, _ := os.ReadFile(cfg.Console); len(c) > 0 {
			msg = strings.TrimSpace(msg + "\n" + lastLines(c, nil, 10))
		}
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- c
		}
	}()
	// A connection accepted as boot gives up is closed, not left.
	defer func() {
		if v.sess == nil {
			select {
			case c := <-accepted:
				c.Close()
			default:
			}
		}
	}()
	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-v.exited:
		return fail(errors.New("the VM stopped as it started"))
	case <-time.After(30 * time.Second):
		return fail(errors.New("the VM did not start in time"))
	case <-ctx.Done():
		return fail(ctx.Err())
	}
	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	line, err := br.ReadBytes('\n')
	_ = conn.SetReadDeadline(time.Time{})
	var hello vmproto.Hello
	if err == nil {
		err = json.Unmarshal(line, &hello)
	}
	switch {
	case err != nil:
		conn.Close()
		return fail(fmt.Errorf("the VM's agent did not answer: %w", err))
	case hello.Error != "":
		conn.Close()
		return fail(fmt.Errorf("cannot set the VM up: %s", hello.Error))
	}
	v.shell = hello.Shell
	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	sess, err := yamux.Server(&bufferedConn{Conn: conn, r: br}, ycfg)
	if err != nil {
		conn.Close()
		return fail(err)
	}
	v.sess = sess
	go func() {
		for {
			c, err := sess.Accept()
			if err != nil {
				return
			}
			if out == nil {
				_ = c.Close()
				continue
			}
			go out.Serve(c)
		}
	}()
	return nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n > 0 {
		q := p[:min(len(p), l.n)]
		l.n -= len(q)
		_, _ = l.w.Write(q)
	}
	return len(p), nil
}

// Spec is what v was made with.
func (v *VM) Spec() VMSpec { return v.spec }

// Running reports whether v is still running.
func (v *VM) Running() bool {
	select {
	case <-v.exited:
		return false
	default:
		return v.proc != nil
	}
}

// Name is v's name, for messages.
func (v *VM) Name() string { return v.name }

// execRequest is what a command's client takes: where the VM takes
// commands, and the command.
type execRequest struct {
	Sock    string          `json:"sock"`
	Request vmproto.Request `json:"request"`
}

// Command returns a command that runs script with v's shell in dir, inside
// v, with env (adjusted by vmEnv). It is malachi again, as the command's
// client on the host (runExecClient), in a process group of its own, as
// the host sandbox's commands are. Cancelling it asks the command to stop:
// what the command started in the VM gets SIGTERM, and is killed after
// vmproto.StopGrace. Killing the client stops it so too.
func (v *VM) Command(ctx context.Context, dir string, env []string, script string) (*exec.Cmd, error) {
	if g := v.spec.guestPath(dir); g != "" {
		dir = g
	}
	req := execRequest{Sock: v.cmdSock, Request: vmproto.Request{
		Argv: []string{v.shell, "-c", script}, Dir: dir, Env: overEnv(v.env, vmEnv(v.spec, env, v.egress)),
	}}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var tok [8]byte
	_, _ = rand.Read(tok[:])
	path := filepath.Join(v.dir, "exec-"+hex.EncodeToString(tok[:]))
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, self)
	cmd.Env = []string{vmExecEnv + "=" + path}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// Past the grace, and the moment the VM takes to say so, the client
	// is killed: the VM stops the command when it hangs up.
	cmd.WaitDelay = vmproto.StopGrace + 3*time.Second
	return cmd, nil
}

// runExecClient is a command's client: it sends the request at path to
// the VM and passes on the command's output and exit status. SIGTERM or
// SIGINT asks the VM to stop the command, whose output and status still
// come. It returns the exit status.
func runExecClient(path string) int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 125
	}
	b, err := os.ReadFile(path)
	_ = os.Remove(path)
	if err != nil {
		return fail(err)
	}
	var req execRequest
	if err := json.Unmarshal(b, &req); err != nil {
		return fail(err)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	stop := make(chan struct{})
	go func() {
		<-signals
		close(stop)
	}()
	code, err := execOver(req.Sock, req.Request, os.Stdout, os.Stderr, stop)
	if err != nil {
		return fail(err)
	}
	return code
}

// execOver runs req in the VM taking commands at sock, passing on its
// output, and returns its exit status. Closing stop (nil for never) asks
// the VM to stop the command.
func execOver(sock string, req vmproto.Request, stdout, stderr io.Writer, stop <-chan struct{}) (int, error) {
	c, err := dialVM(sock)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	line, _ := json.Marshal(req)
	if _, err := c.Write(append(line, '\n')); err != nil {
		return 0, err
	}
	if stop != nil {
		ended := make(chan struct{})
		defer close(ended)
		go func() {
			select {
			case <-stop:
				_, _ = c.Write([]byte{0}) // anything more is a stop (vmproto.StopGrace)
			case <-ended:
			}
		}()
	}
	for {
		kind, data, err := vmproto.ReadFrame(c)
		if err != nil {
			return 0, errors.New("the VM stopped while the command ran")
		}
		switch kind {
		case vmproto.Stdout:
			_, _ = stdout.Write(data)
		case vmproto.Stderr:
			_, _ = stderr.Write(data)
		case vmproto.Exit:
			if len(data) != 4 {
				return 0, errors.New("the VM sent a bad exit status")
			}
			return int(data[0])<<24 | int(data[1])<<16 | int(data[2])<<8 | int(data[3]), nil
		}
	}
}

// dialVM connects to the VM taking commands at sock.
func dialVM(sock string) (net.Conn, error) {
	var c net.Conn
	var err error
	for range 20 {
		if c, err = net.Dial("unix", sock); err == nil {
			return c, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil, fmt.Errorf("the VM is not running: %w", err)
}

// Close stops v and removes its files. The agent is asked first to write
// out what the disks hold, which would otherwise be lost with the VM: the
// error says when it did not.
func (v *VM) Close() error {
	var err error
	if v.sess != nil {
		err = v.flush()
	}
	v.stop()
	return err
}

// flush has the agent write out what the disks hold.
func (v *VM) flush() error {
	wait := 10 * time.Second
	if v.making {
		wait = 5 * time.Minute // all of an image may be left to write
	}
	done := make(chan error, 1)
	go func() {
		var msg strings.Builder
		code, err := execOver(v.cmdSock, vmproto.Request{Shutdown: true}, io.Discard, &limitedWriter{w: &msg, n: 4096}, nil)
		if err == nil && code != 0 {
			err = errors.New(strings.TrimSpace(msg.String()))
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("the VM did not write out its disks: %w", err)
		}
		return nil
	case <-time.After(wait):
		return fmt.Errorf("the VM did not write out its disks in %s", wait)
	}
}

// stop stops v as it is and removes its files.
func (v *VM) stop() {
	if v.sess != nil {
		_ = v.sess.Close()
		v.sess = nil
	}
	if v.proc != nil {
		_ = v.proc.Process.Kill()
		<-v.exited
	}
	v.unlock()
	_ = os.RemoveAll(v.dir)
	if v.socks != "" {
		_ = os.RemoveAll(v.socks)
	}
}

// maxSockPath is the longest a socket's path may be: macOS's sockaddr_un
// holds 104 bytes with the NUL (Linux's, 108).
const maxSockPath = 103

const sockDirPrefix = "malachi-vm-"

// shortTempDir is where a directory for sockets goes: the temporary
// directory, or /tmp when that is itself too long for a socket's path.
func shortTempDir() string {
	dir := os.TempDir()
	// os.MkdirTemp ends the name with up to 10 digits.
	if len(filepath.Join(dir, sockDirPrefix+"0123456789", "cmd.sock")) > maxSockPath {
		return "/tmp"
	}
	return dir
}

func (v *VM) unlock() {
	for _, f := range v.volumes {
		_ = f.Close() // the lock goes with it
	}
	v.volumes = nil
}

var errVolumeBusy = errors.New("in use")

// vmVolumeSize is how large a volume may grow. Its file is sparse: it
// takes what is written.
const vmVolumeSize = 64 << 30

// volumeMeta is kept beside a volume, to find a project's again.
type volumeMeta struct {
	Project string `json:"project,omitempty"`
}

// openVolume opens vol's disk in store, making it the first time, locked
// for this VM, or errVolumeBusy if another VM has it. seedBusy is set when
// it was made empty because its seed was in use.
func openVolume(store string, vol VMVolume, uid, gid int, seedBusy *bool) (*os.File, error) {
	dir := filepath.Join(store, "volumes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, vol.Name+".img")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		seeded := false
		if vol.Seed != "" {
			var busy bool
			var err error
			if seeded, busy, err = seedVolume(path, filepath.Join(dir, vol.Seed+".img")); err != nil {
				return nil, err
			}
			*seedBusy = *seedBusy || busy
		}
		if !seeded {
			if err := makeVolume(path, uid, gid); err != nil {
				return nil, err
			}
		}
		mb, _ := json.Marshal(volumeMeta{Project: vol.Project})
		_ = os.WriteFile(filepath.Join(dir, vol.Name+".json"), mb, 0o600)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errVolumeBusy
		}
		return nil, err
	}
	return f, nil
}

// seedVolume makes the disk at path a copy of the one at seed, sharing its
// blocks where the file system can (APFS, btrfs, XFS), unless one is there.
// It is false, and nothing is made, when there is no seed, or a VM has it
// (busy): a disk being written is no copy to start from.
func seedVolume(path, seed string) (seeded, busy bool, err error) {
	f, err := os.Open(seed)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	defer f.Close()
	if unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil {
		return false, true, nil // in use: start empty
	}
	defer unix.Flock(int(f.Fd()), unix.LOCK_UN) //nolint:errcheck
	var tok [8]byte
	_, _ = rand.Read(tok[:])
	tmp := path + "." + hex.EncodeToString(tok[:]) + ".tmp"
	defer os.Remove(tmp)
	if err := copyDisk(seed, tmp); err != nil {
		return false, false, fmt.Errorf("cannot copy the VM volume %s: %w", filepath.Base(seed), err)
	}
	// A link, as in makeVolume: one made meanwhile stays.
	if err := os.Link(tmp, path); err != nil && !errors.Is(err, os.ErrExist) {
		return false, false, err
	}
	return true, false, nil
}

// makeVolume makes an empty ext4 disk at path, whose top is the user's,
// unless one is there.
func makeVolume(path string, uid, gid int) error {
	var tok [8]byte
	_, _ = rand.Read(tok[:])
	tmp := path + "." + hex.EncodeToString(tok[:]) + ".tmp"
	defer os.Remove(tmp)
	if err := makeDisk(tmp, vmVolumeSize, uid, gid); err != nil {
		return fmt.Errorf("cannot make a VM volume: %w", err)
	}
	// A link, not a rename: one another malachi made meanwhile, and may
	// hold locked already, stays, and this one goes.
	if err := os.Link(tmp, path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// makeDisk makes a new, empty ext4 disk at path, sparse, of size bytes,
// whose top is uid's and gid's.
func makeDisk(path string, size int64, uid, gid int) error {
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		for _, p := range mkfsPaths {
			if _, serr := os.Stat(p); serr == nil {
				mkfs, err = p, nil
				break
			}
		}
	}
	if err != nil {
		return errors.New(mkfsHint)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(size)
	_ = f.Close()
	if err != nil {
		return err
	}
	// The journal and inode tables are not written out: the file is
	// sparse, so they read as zeros already, and writing them would take
	// space on the host for every disk, used or not.
	out, err := exec.Command(mkfs, "-q", "-F", "-E", fmt.Sprintf("root_owner=%d:%d,lazy_journal_init=1,lazy_itable_init=1", uid, gid), "-L", "malachi", path).CombinedOutput()
	if err != nil {
		return errors.New(lastLines(out, err, 5))
	}
	return nil
}

// copyDisk copies the disk at from to a new file at to, the user's alone,
// sharing its blocks where the file system can (APFS, btrfs, XFS).
func copyDisk(from, to string) error {
	if out, err := exec.Command(cpProgram, copyDiskArgs(from, to)...).CombinedOutput(); err != nil {
		return errors.New(lastLines(out, err, 5))
	}
	// cp made it by the umask.
	return os.Chmod(to, 0o600)
}

// RemoveVMVolumes removes the volumes kept in store for the project at
// project (all of them, with ""), and returns their names. One in use by
// a VM running is left, and said so in the error.
func RemoveVMVolumes(store, project string) ([]string, error) {
	dir := filepath.Join(store, "volumes")
	metas, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	var removed []string
	var errs []error
	for _, m := range metas {
		var meta volumeMeta
		if b, err := os.ReadFile(m); err != nil || json.Unmarshal(b, &meta) != nil {
			continue
		}
		if project != "" && meta.Project != project {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(m), ".json")
		img := filepath.Join(dir, name+".img")
		f, err := os.OpenFile(img, os.O_RDWR, 0)
		if err == nil {
			if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
				_ = f.Close()
				errs = append(errs, fmt.Errorf("%s: in use by a VM running", name))
				continue
			}
			_ = os.Remove(img)
			_ = f.Close()
		}
		_ = os.Remove(m)
		removed = append(removed, name)
	}
	return removed, errors.Join(errs...)
}
