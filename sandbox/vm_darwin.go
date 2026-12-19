package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The VM backend drives Apple's container tool (github.com/apple/container),
// which runs each container in a lightweight VM of its own with its own
// kernel. malachi talks to it only through its command line.

// vmTool is the container command line, found on PATH.
const vmTool = "container"

var vmAvailable struct {
	sync.Mutex
	ok bool
}

// VMAvailable reports why sessions cannot run commands in a VM here, or
// nil. Success is remembered; a failure is checked again next time, since
// the user may start the container service meanwhile.
func VMAvailable() error {
	vmAvailable.Lock()
	defer vmAvailable.Unlock()
	if vmAvailable.ok {
		return nil
	}
	path, err := exec.LookPath(vmTool)
	if err != nil {
		return errors.New("Apple's container tool is not installed (https://github.com/apple/container)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "system", "status").CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("running")) {
		return errors.New("the container service is not running (start it with `container system start`)")
	}
	vmAvailable.ok = true
	return nil
}

// VM is a session's virtual machine. It runs until Close.
type VM struct {
	spec  VMSpec
	name  string
	shell string // bash if the image has it, else /bin/sh
	dir   string // host directory for env files, private to malachi

	mu       sync.Mutex
	envFiles map[string]string // env file by the hash of its contents
}

// StartVM starts a VM made with spec. dir is a directory of malachi's own
// for the VM's files on the host; it is made if missing, and Close removes
// it. Starting may pull the image, which can take minutes the first time.
func StartVM(ctx context.Context, spec VMSpec, dir string) (*VM, error) {
	if err := VMAvailable(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var id [6]byte
	_, _ = rand.Read(id[:])
	v := &VM{spec: spec, name: "malachi-" + hex.EncodeToString(id[:]), dir: dir, envFiles: map[string]string{}}

	args := []string{"run", "--detach", "--rm", "--name", v.name, "--label", "malachi=session"}
	if !spec.Network {
		args = append(args, "--network", "none")
	}
	for _, m := range spec.Mounts {
		opt := "type=bind,source=" + m.Path + ",target=" + m.guest()
		if m.ReadOnly {
			opt += ",readonly"
		}
		args = append(args, "--mount", opt)
	}
	for _, h := range spec.Masked {
		args = append(args, "--tmpfs", h)
	}
	// The VM's first process only keeps it running; commands come by exec.
	args = append(args, spec.Image, "tail", "-f", "/dev/null")
	if out, err := exec.CommandContext(ctx, vmTool, args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("cannot start a VM from %s: %s", spec.Image, toolError(out, err))
	}
	// As root: a home for commands, and the directory where each command
	// leaves its process group, for stopping it (see Command).
	owner := strconv.Itoa(spec.UID) + ":" + strconv.Itoa(spec.GID)
	// The mounts' tops appear owned by root in the VM, which git takes
	// for a repository someone else planted; in the VM there is no one
	// else, so git trusts every directory.
	setup := "mkdir -p " + VMHome + " /run/malachi && printf '[safe]\\n\\tdirectory = *\\n' > " + VMHome + "/.gitconfig && " +
		"chown -R " + owner + " " + VMHome + " /run/malachi && { command -v bash || echo /bin/sh; }"
	out, err := exec.CommandContext(ctx, vmTool, "exec", "--user", "0", v.name, "/bin/sh", "-c", setup).Output()
	if err != nil {
		_ = v.Close()
		return nil, fmt.Errorf("cannot set up the VM made from %s (it needs /bin/sh): %s", spec.Image, toolError(out, err))
	}
	v.shell = strings.TrimSpace(string(out))
	return v, nil
}

// Spec is what v was made with.
func (v *VM) Spec() VMSpec { return v.spec }

// Name is v's name for the container tool.
func (v *VM) Name() string { return v.name }

// Command returns a command that runs script with v's shell in dir, inside
// v, with env (adjusted by vmEnv). The command is in a process group of its
// own on the host, as the host sandbox's are; cancelling it, or killing its
// group, also kills what it started in the VM.
func (v *VM) Command(ctx context.Context, dir string, env []string, script string) (*exec.Cmd, error) {
	if g := v.spec.guestPath(dir); g != "" {
		dir = g
	}
	envFile, err := v.envFile(vmEnv(v.spec, env))
	if err != nil {
		return nil, err
	}
	var tok [8]byte
	_, _ = rand.Read(tok[:])
	pidFile := "/run/malachi/" + hex.EncodeToString(tok[:])
	// The exec'd process leads a process group in the VM; it records its
	// id so the group can be killed from outside, which killing the
	// container tool on the host does not do.
	wrapper := `echo $$ >` + pidFile + `; exec "$@"`
	cmd := exec.CommandContext(ctx, vmTool, "exec",
		"--user", strconv.Itoa(v.spec.UID)+":"+strconv.Itoa(v.spec.GID),
		"--workdir", dir, "--env-file", envFile,
		v.name, "/bin/sh", "-c", wrapper, "sh", v.shell, "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		kill, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = exec.CommandContext(kill, vmTool, "exec", "--user", "0", v.name,
			"/bin/sh", "-c", `p=$(cat `+pidFile+` 2>/dev/null) && kill -9 -"$p"`).Run()
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}

// envFile writes env to a file the container tool reads, so the values are
// not on its command line for every process to see. Commands mostly share
// an environment, so each file is kept for the next.
func (v *VM) envFile(env []string) (string, error) {
	body := strings.Join(env, "\n") + "\n"
	sum := sha256.Sum256([]byte(body))
	key := hex.EncodeToString(sum[:8])
	v.mu.Lock()
	defer v.mu.Unlock()
	if f, ok := v.envFiles[key]; ok {
		return f, nil
	}
	f := filepath.Join(v.dir, "env-"+key)
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		return "", err
	}
	v.envFiles[key] = f
	return f, nil
}

// Close stops v and removes its files.
func (v *VM) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, vmTool, "rm", "--force", v.name).CombinedOutput()
	_ = os.RemoveAll(v.dir)
	if err != nil {
		return fmt.Errorf("cannot stop VM %s: %s", v.name, toolError(out, err))
	}
	return nil
}

func toolError(out []byte, err error) string {
	if msg := strings.TrimSpace(string(out)); msg != "" {
		// Progress lines ("[3/6] Fetching kernel") are not the error.
		lines := strings.Split(msg, "\n")
		return lines[len(lines)-1]
	}
	return err.Error()
}

// hostOnlyEnv are variables whose values are host paths or host programs,
// which mean nothing in the VM, or something else.
var hostOnlyEnv = []string{"PATH", "HOME", "SHELL", "TMPDIR", "TMP", "TEMP", "XDG_CACHE_HOME", "GOCACHE", "PYTHONPYCACHEPREFIX"}

// vmEnv is env as a command in a VM made with spec gets it: host paths
// dropped unless the VM sees them (plan mode's temp directory), HOME the
// VM's own, and no value spanning lines, which an env file cannot carry.
func vmEnv(spec VMSpec, env []string) []string {
	var out []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if strings.ContainsAny(kv, "\r\n") {
			continue
		}
		if slices.Contains(hostOnlyEnv, strings.ToUpper(name)) {
			g := spec.guestPath(value)
			if g == "" {
				continue
			}
			kv = name + "=" + g
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+VMHome)
}
