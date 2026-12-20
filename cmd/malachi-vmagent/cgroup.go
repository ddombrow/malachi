//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Each command runs in a cgroup of its own, which holds everything it
// starts, whatever leaves its process group (setsid, a daemon's double
// fork). Stopping a command signals the cgroup, so nothing it started is
// left running in the VM. The cgroups are root's and the commands are not:
// a command cannot move itself out.
const cgroupRoot = "/sys/fs/cgroup/malachi"

// cgroupsOK is whether the VM has cgroups to put commands in. Without
// them, a command is stopped by its process group, as before.
var cgroupsOK bool

var cgroupSerial atomic.Uint64

// setupCgroups mounts the cgroup v2 hierarchy, in the root at r.
func setupCgroups(in func(string) string) {
	_ = os.MkdirAll(in("/sys/fs/cgroup"), 0o755)
	if err := unix.Mount("cgroup2", in("/sys/fs/cgroup"), "cgroup2", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "nsdelegate"); err != nil && !errors.Is(err, unix.EBUSY) {
		return
	}
	if err := os.Mkdir(in(cgroupRoot), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return
	}
	cgroupsOK = true
}

// cgroup is one command's.
type cgroup struct {
	dir string
	fd  int // the directory, open, for starting the command in it
}

// newCgroup makes a cgroup for a command, removing those of commands
// before that are empty now.
func newCgroup() (*cgroup, error) {
	if !cgroupsOK {
		return nil, errors.New("no cgroups")
	}
	sweepCgroups()
	dir := filepath.Join(cgroupRoot, "c"+strconv.FormatUint(cgroupSerial.Add(1), 10))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	return &cgroup{dir: dir, fd: fd}, nil
}

// sweepCgroups removes the cgroups whose processes are all gone: a
// populated cgroup cannot be removed, so one still in use stays.
func sweepCgroups() {
	dirs, _ := filepath.Glob(filepath.Join(cgroupRoot, "c*"))
	for _, d := range dirs {
		_ = unix.Rmdir(d)
	}
}

// populated is whether any process is left in g. One that cannot be read
// counts as populated, so a stop never ends on a guess.
func (g *cgroup) populated() bool {
	b, err := os.ReadFile(filepath.Join(g.dir, "cgroup.events"))
	return err != nil || !strings.Contains(string(b), "populated 0")
}

// signal sends sig to every process in g. Each is signalled through a
// pidfd opened before checking it is still in g, so the signal never
// reaches another process that took a pid g's had.
func (g *cgroup) signal(sig unix.Signal) {
	b, err := os.ReadFile(filepath.Join(g.dir, "cgroup.procs"))
	if err != nil {
		return
	}
	member := "0::" + strings.TrimPrefix(g.dir, "/sys/fs/cgroup") + "\n"
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue
		}
		if c, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid)); err == nil && string(c) == member {
			_ = unix.PidfdSendSignal(fd, sig, nil, 0)
		}
		_ = unix.Close(fd)
	}
}

// kill kills every process in g at once.
func (g *cgroup) kill() {
	if os.WriteFile(filepath.Join(g.dir, "cgroup.kill"), []byte("1"), 0) != nil {
		g.signal(unix.SIGKILL) // a kernel before 5.14
	}
}

// stop asks every process in g to exit, and kills those left after grace.
func (g *cgroup) stop(grace time.Duration) {
	g.signal(unix.SIGTERM)
	deadline := time.Now().Add(grace)
	for g.populated() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if g.populated() {
		g.kill()
	}
}

// close lets go of g, removing it unless a process the command left
// running is still in it (sweepCgroups removes it later).
func (g *cgroup) close() {
	_ = unix.Close(g.fd)
	_ = unix.Rmdir(g.dir)
}
