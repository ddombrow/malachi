package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
)

// vmnet is cmd/malachi-vmnet built for the VM (go tool task vmnet): the
// VM's way out, carrying connections to malachi over its standard input
// and output.
//
//go:embed vmnet-linux-arm64
var vmnet []byte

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

	egress bool           // commands are told of the way out
	tunnel *exec.Cmd      // the helper carrying it, nil without one
	sess   *yamux.Session // over the helper's input and output
}

// StartVM starts a VM made with spec. dir is a directory of malachi's own
// for the VM's files on the host; it is made if missing, and Close removes
// it. Starting may pull the image, which can take minutes the first time.
//
// The VM has no network. With out, it has a way out through malachi: see
// VMEgress.
func StartVM(ctx context.Context, spec VMSpec, dir string, out *VMEgress) (*VM, error) {
	if err := VMAvailable(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var id [6]byte
	_, _ = rand.Read(id[:])
	v := &VM{spec: spec, name: "malachi-" + hex.EncodeToString(id[:]), dir: dir, envFiles: map[string]string{}}

	args := []string{"run", "--detach", "--rm", "--name", v.name, "--label", "malachi=session", "--network", "none"}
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
	sh, err := exec.CommandContext(ctx, vmTool, "exec", "--user", "0", v.name, "/bin/sh", "-c", setup).Output()
	if err != nil {
		_ = v.Close()
		return nil, fmt.Errorf("cannot set up the VM made from %s (it needs /bin/sh): %s", spec.Image, toolError(sh, err))
	}
	v.shell = strings.TrimSpace(string(sh))
	if out != nil {
		if err := v.startEgress(ctx, out); err != nil {
			_ = v.Close()
			return nil, fmt.Errorf("cannot give the VM its way out: %w", err)
		}
	}
	return v, nil
}

// The VM's files for its way out, owned by root there, so commands cannot
// change them.
const (
	vmnetPath    = "/usr/local/bin/malachi-vmnet"
	vmCAPath     = "/etc/malachi/ca.pem"
	vmBundlePath = "/etc/malachi/ca-bundle.pem" // the system's authorities and the CA
)

// installCA, run as root with the CA on its input, writes it and a bundle
// with the system's authorities, and adds it to the system's bundle, for
// programs that read only that.
const installCA = `set -e
mkdir -p /etc/malachi /etc/ssl/certs
cat > ` + vmCAPath + `
: > ` + vmBundlePath + `
sys=
for f in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
	if [ -f "$f" ]; then sys=$f; break; fi
done
if [ -n "$sys" ]; then cat "$sys" >> ` + vmBundlePath + `; else sys=/etc/ssl/certs/ca-certificates.crt; fi
cat ` + vmCAPath + ` >> "$sys"
cat ` + vmCAPath + ` >> ` + vmBundlePath + `
chmod 644 ` + vmCAPath + ` ` + vmBundlePath

// startEgress installs the helper and the CA in v and starts the helper,
// as nobody, so commands cannot stop it, handing each connection it
// carries to out.Serve.
func (v *VM) startEgress(ctx context.Context, out *VMEgress) error {
	root := func(stdin []byte, script string) error {
		cmd := exec.CommandContext(ctx, vmTool, "exec", "--interactive", "--user", "0", v.name, "/bin/sh", "-c", script)
		cmd.Stdin = bytes.NewReader(stdin)
		if b, err := cmd.CombinedOutput(); err != nil {
			return errors.New(toolError(b, err))
		}
		return nil
	}
	if err := root(vmnet, "mkdir -p /usr/local/bin && cat > "+vmnetPath+" && chmod 755 "+vmnetPath); err != nil {
		return err
	}
	if len(out.CACert) > 0 {
		if err := root(out.CACert, installCA); err != nil {
			return err
		}
	}
	cmd := exec.Command(vmTool, "exec", "--interactive", "--user", "65534:65534", v.name, vmnetPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ready := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		var last string
		for sc.Scan() {
			if last = sc.Text(); last == "ready" {
				ready <- last
				_, _ = io.Copy(io.Discard, stderr)
				return
			}
		}
		ready <- last
	}()
	stop := func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
	select {
	case line := <-ready:
		if line != "ready" {
			stop()
			return fmt.Errorf("the VM's helper did not start: %s", line)
		}
	case <-time.After(15 * time.Second):
		stop()
		return errors.New("the VM's helper did not start in time")
	case <-ctx.Done():
		stop()
		return ctx.Err()
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Server(pipeConn{stdout, stdin}, cfg)
	if err != nil {
		stop()
		return err
	}
	go func() {
		for {
			c, err := sess.Accept()
			if err != nil {
				return
			}
			go out.Serve(c)
		}
	}()
	v.egress, v.tunnel, v.sess = true, cmd, sess
	return nil
}

// pipeConn is a helper's output and input as one stream.
type pipeConn struct {
	io.ReadCloser
	w io.WriteCloser
}

func (p pipeConn) Write(b []byte) (int, error) { return p.w.Write(b) }

func (p pipeConn) Close() error {
	_ = p.w.Close()
	return p.ReadCloser.Close()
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
	envFile, err := v.envFile(vmEnv(v.spec, env, v.egress))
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
	if v.tunnel != nil {
		_ = v.sess.Close()
		_ = v.tunnel.Process.Kill()
		_ = v.tunnel.Wait()
	}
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
var hostOnlyEnv = []string{"PATH", "HOME", "SHELL", "TMPDIR", "TMP", "TEMP", "XDG_CACHE_HOME", "GOCACHE", "PYTHONPYCACHEPREFIX",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"}

// proxyEnv name proxies, the host's, which the VM cannot reach: the VM's
// own way out replaces them.
var proxyEnv = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY"}

// egressEnv tells programs in a VM of its way out, and of the authority
// they are to trust.
var egressEnv = []string{
	"HTTP_PROXY=http://" + VMProxy, "HTTPS_PROXY=http://" + VMProxy, "http_proxy=http://" + VMProxy, "https_proxy=http://" + VMProxy,
	"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1",
	"NODE_USE_ENV_PROXY=1", // Node's own fetch heeds the variables only with this
	"SSL_CERT_FILE=" + vmBundlePath, "REQUESTS_CA_BUNDLE=" + vmBundlePath, "CURL_CA_BUNDLE=" + vmBundlePath,
	"GIT_SSL_CAINFO=" + vmBundlePath, "NODE_EXTRA_CA_CERTS=" + vmCAPath,
}

// vmEnv is env as a command in a VM made with spec gets it: host paths
// dropped unless the VM sees them (plan mode's temp directory), HOME the
// VM's own, the host's proxies dropped, the VM's way out named when it has
// one (egress), and no value spanning lines, which an env file cannot
// carry.
func vmEnv(spec VMSpec, env []string, egress bool) []string {
	var out []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if strings.ContainsAny(kv, "\r\n") {
			continue
		}
		if slices.Contains(proxyEnv, strings.ToUpper(name)) {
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
	if egress {
		out = append(out, egressEnv...)
	}
	return append(out, "HOME="+VMHome)
}
