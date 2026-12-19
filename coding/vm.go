package coding

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/ddombrow/malachi/sandbox"
)

// With the sandbox in VM mode (-sandbox vm), the session's shell commands
// and background jobs run in a Linux VM of the session's own, which sees
// only the project and the roots the user granted (sandbox.VMSpecFor). The
// VM starts with the first command and stops when the session ends. Its
// mounts are fixed when it starts, so a policy that changes them (a root
// granted, plan mode) gets a new VM; the old one stops once nothing runs
// in it. It has no network of its own; its way out follows the policy
// (egress.go).
//
// Everything else stays as it is: the file tools run in malachi and follow
// the policy, and git, scripts' tool calls and MCP servers run under the
// host's sandbox.

// sessionVM is a VM and the commands using it.
type sessionVM struct {
	vm      *sandbox.VM
	key     string
	users   int  // commands running in it
	retired bool // replaced; stops when users reaches 0
}

// vms holds a session's VM. It belongs to the jobManager, so a reopened
// session keeps the VM as it keeps the jobs.
type vms struct {
	// store is where a backend keeping images and volumes itself keeps
	// them: in malachi's home, which the sandbox hides.
	store   string
	mu      sync.Mutex
	current *sessionVM
	seq     int
	closed  bool
}

// acquireVM returns the VM for pol, starting one if the current one does
// not fit, and counts a user of it; releaseVM uncounts. Starting can take a
// while (the first time, the image is pulled), and is done without m.mu, so
// the session's jobs can still be listed meanwhile.
func (m *jobManager) acquireVM(ctx context.Context, pol sandbox.Policy) (*sessionVM, error) {
	spec, err := sandbox.VMSpecFor(pol)
	if err != nil {
		return nil, err
	}
	key := spec.Key()
	v := &m.vms
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, errors.New("the session is closing; no command can be started")
	}
	if c := v.current; c != nil && c.key == key {
		c.users++
		return c, nil
	}
	out, err := m.vmEgress()
	if err != nil {
		return nil, err
	}
	// An idle VM being replaced stops first, so its volumes are free for
	// the new one, rather than in use and replaced by empty folders.
	if old := v.current; old != nil && old.users == 0 {
		v.current = nil
		_ = old.vm.Close()
	}
	v.seq++
	vm, err := sandbox.StartVM(ctx, spec, filepath.Join(m.dir, fmt.Sprintf("vm-%d", v.seq)), sandbox.VMOptions{Egress: out, Notify: m.vmNotice, Store: v.store})
	if err != nil {
		return nil, err
	}
	if old := v.current; old != nil {
		old.retired = true
		if old.users == 0 {
			go old.vm.Close()
		}
	}
	v.current = &sessionVM{vm: vm, key: key, users: 1}
	return v.current, nil
}

// releaseVM uncounts a user of s, stopping s if it was replaced and this
// was its last.
func (m *jobManager) releaseVM(s *sessionVM) {
	m.vms.mu.Lock()
	s.users--
	stop := s.retired && s.users == 0
	m.vms.mu.Unlock()
	if stop {
		_ = s.vm.Close()
	}
}

// closeVMs stops the session's VM once nothing runs in it. Called when the
// manager closes, after its jobs have stopped.
func (m *jobManager) closeVMs() {
	v := &m.vms
	v.mu.Lock()
	v.closed = true
	c := v.current
	v.current = nil
	stop := c != nil && c.users == 0
	if c != nil {
		c.retired = true
	}
	v.mu.Unlock()
	if stop {
		_ = c.vm.Close()
	}
}

// script returns a command running script in dir with env under pol: in
// the session's VM when pol says so, otherwise under the host's sandbox in
// the namespace the session's commands share. The command is ready to
// start; release must be called once it has ended, or if it is never
// started.
func (m *jobManager) script(ctx context.Context, pol sandbox.Policy, dir string, env []string, script string) (*exec.Cmd, func(), error) {
	if pol.VM {
		s, err := m.acquireVM(ctx, pol)
		if err != nil {
			return nil, nil, err
		}
		cmd, err := s.vm.Command(ctx, dir, env, script)
		if err != nil {
			m.releaseVM(s)
			return nil, nil, err
		}
		return cmd, func() { m.releaseVM(s) }, nil
	}
	cmd, err := m.command(ctx, pol, shellPath(), "-c", script)
	if err != nil {
		return nil, nil, err
	}
	prepareHostCommand(cmd, dir, env)
	return cmd, func() {}, nil
}

// prepareHostCommand sets up a command run on the host: in dir with env,
// in a process group of its own that cancelling kills.
func prepareHostCommand(cmd *exec.Cmd, dir string, env []string) {
	cmd.Dir = dir
	cmd.Env = env
	configureProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
}
