package sandbox

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// vmTestImage is small and has /bin/sh, which is all the tests need; most
// machines with the container tool have it already.
const vmTestImage = "alpine:3.22"

// requireVM skips without the container service, unless MALACHI_REQUIRE_VM
// is set, where its absence fails.
func requireVM(t *testing.T) {
	t.Helper()
	if err := VMAvailable(); err != nil {
		if os.Getenv("MALACHI_REQUIRE_VM") != "" {
			t.Fatalf("VM required but unavailable: %v", err)
		}
		t.Skipf("no VM here: %v", err)
	}
}

func startTestVM(t *testing.T, spec VMSpec) *VM {
	t.Helper()
	return startTestVMOut(t, spec, nil)
}

func startTestVMOut(t *testing.T, spec VMSpec, out *VMEgress) *VM {
	t.Helper()
	requireVM(t)
	if spec.Image == "" {
		spec.Image = vmTestImage
	}
	spec.UID, spec.GID = os.Getuid(), os.Getgid()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	vm, err := StartVM(ctx, spec, filepath.Join(t.TempDir(), "vm"), out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vm.Close() })
	return vm
}

// vmRun runs script in vm in dir and returns its output and exit code.
func vmRun(t *testing.T, vm *VM, dir string, env []string, script string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd, err := vm.Command(ctx, dir, env, script)
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("%s: %v", script, err)
	}
	return strings.TrimSpace(string(out)), cmd.ProcessState.ExitCode()
}

func TestVMSeesOnlyItsMounts(t *testing.T) {
	project, other := Canonical(t.TempDir()), Canonical(t.TempDir())
	masked := filepath.Join(project, "secrets")
	if err := os.Mkdir(masked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(masked, "key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "doc"), []byte("readable"), 0o644); err != nil {
		t.Fatal(err)
	}
	vm := startTestVM(t, VMSpec{
		Mounts: []VMMount{{Path: project}, {Path: other, ReadOnly: true}},
		Masked: []string{masked},
	})

	if out, code := vmRun(t, vm, project, nil, "echo made > new && pwd"); code != 0 || out != project {
		t.Fatalf("writing in the project: %q exit %d, want the project's path %s", out, code, project)
	}
	if b, err := os.ReadFile(filepath.Join(project, "new")); err != nil || string(b) != "made\n" {
		t.Fatalf("the VM's write is not on the host: %q %v", b, err)
	}
	if out, code := vmRun(t, vm, project, nil, "cat "+filepath.Join(other, "doc")); code != 0 || out != "readable" {
		t.Fatalf("reading a read-only mount: %q exit %d", out, code)
	}
	if _, code := vmRun(t, vm, project, nil, "touch "+filepath.Join(other, "x")); code == 0 {
		t.Fatal("wrote to a read-only mount")
	}
	if out, _ := vmRun(t, vm, project, nil, "ls -A "+masked); out != "" {
		t.Fatalf("a masked directory shows %q", out)
	}
	home, _ := os.UserHomeDir()
	if _, code := vmRun(t, vm, project, nil, "ls "+home); code == 0 {
		t.Fatalf("the VM sees the home directory %s", home)
	}
	if _, code := vmRun(t, vm, project, nil, "wget -q -T 2 -O /dev/null http://1.1.1.1/"); code == 0 {
		t.Fatal("reached the network with it off")
	}
}

func TestVMCommandEnvironmentAndExit(t *testing.T) {
	project := Canonical(t.TempDir())
	vm := startTestVM(t, VMSpec{Mounts: []VMMount{{Path: project}}})
	env := []string{"FOO=bar baz", "PATH=/opt/homebrew/bin:/usr/bin", "HOME=/Users/someone", "TMPDIR=/var/folders/x", "MULTI=a\nb"}
	out, code := vmRun(t, vm, project, env, `echo "$FOO|$HOME|${TMPDIR-unset}|${MULTI-unset}|$(id -u)"; echo "$PATH" | grep -c homebrew; exit 3`)
	want := "bar baz|" + VMHome + "|unset|unset|" + strconv.Itoa(os.Getuid()) + "\n0"
	if code != 3 || out != want {
		t.Fatalf("got %q exit %d, want %q exit 3", out, code, want)
	}
}

func TestVMCancelKillsWhatTheCommandStarted(t *testing.T) {
	project := Canonical(t.TempDir())
	vm := startTestVM(t, VMSpec{Mounts: []VMMount{{Path: project}}})
	ctx, cancel := context.WithCancel(context.Background())
	cmd, err := vm.Command(ctx, project, nil, "sleep 301 & sleep 302")
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	cancel()
	_ = cmd.Wait()
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, _ := vmRun(t, vm, "/", nil, "ps -o args")
		if !strings.Contains(out, "sleep 30") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still running in the VM after cancel:\n%s", out)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestVMEnv(t *testing.T) {
	spec := VMSpec{Mounts: []VMMount{{Path: "/work/project"}, {Path: "/work/tmp"}}}
	spec.Mounts = append(spec.Mounts, VMMount{Path: "/work/clone", Target: "/Users/x/project"})
	env := []string{"PATH=/opt/homebrew/bin", "LANG=C", "TMPDIR=/work/tmp/plan", "GOCACHE=/Users/x/Library/Caches/go-build", "A=1\n2",
		"XDG_CACHE_HOME=/work/clone/.cache", "https_proxy=http://corp:8080", "SSL_CERT_FILE=/etc/corp.pem"}
	got := vmEnv(spec, env, false)
	want := []string{"LANG=C", "TMPDIR=/work/tmp/plan", "XDG_CACHE_HOME=/Users/x/project/.cache", "HOME=" + VMHome}
	if !slices.Equal(got, want) {
		t.Fatalf("vmEnv = %q, want %q", got, want)
	}
	got = vmEnv(spec, env, true)
	if !slices.Contains(got, "HTTPS_PROXY=http://"+VMProxy) || !slices.Contains(got, "https_proxy=http://"+VMProxy) || !slices.Contains(got, "SSL_CERT_FILE="+vmBundlePath) {
		t.Fatalf("with a way out, vmEnv = %q", got)
	}
}

func TestVMMountsAtAnotherPath(t *testing.T) {
	clone := Canonical(t.TempDir())
	target := "/Users/nobody-" + strconv.Itoa(os.Getpid()) + "/project"
	vm := startTestVM(t, VMSpec{Mounts: []VMMount{{Path: clone, Target: target}}})
	if out, code := vmRun(t, vm, clone, nil, "pwd; echo hi > f"); code != 0 || out != target {
		t.Fatalf("a command in the clone ran in %q (exit %d), want %s", out, code, target)
	}
	if b, err := os.ReadFile(filepath.Join(clone, "f")); err != nil || string(b) != "hi\n" {
		t.Fatalf("written at the target, not in the clone: %q %v", b, err)
	}
}

func TestVMGitTrustsTheMounts(t *testing.T) {
	project := Canonical(t.TempDir())
	vm := startTestVM(t, VMSpec{Image: DefaultVMImage, Mounts: []VMMount{{Path: project}}})
	if out, code := vmRun(t, vm, project, nil, "git init -q && git status --short && echo ok"); code != 0 || !strings.HasSuffix(out, "ok") {
		t.Fatalf("git in a mount: %q exit %d", out, code)
	}
}

// TestVMWayOut: a VM has no network, only the helper, which carries
// connections to the host's Serve; and the CA given is trusted there.
func TestVMWayOut(t *testing.T) {
	project := Canonical(t.TempDir())
	ca := []byte("-----BEGIN CERTIFICATE-----\nMALACHITESTCA\n-----END CERTIFICATE-----\n")
	served := make(chan string, 4)
	vm := startTestVMOut(t, VMSpec{Mounts: []VMMount{{Path: project}}}, &VMEgress{CACert: ca, Serve: func(c net.Conn) {
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		served <- strings.TrimSpace(line)
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 13\r\nConnection: close\r\n\r\nvia malachi\r\n")
	}})
	out, code := vmRun(t, vm, project, nil, "wget -qO- http://example.com/x")
	if code != 0 || !strings.Contains(out, "via malachi") {
		t.Fatalf("through the way out: %q exit %d", out, code)
	}
	if got := <-served; got != "GET http://example.com/x HTTP/1.1" {
		t.Fatalf("the host was asked %q", got)
	}
	if out, code := vmRun(t, vm, project, nil, "unset http_proxy HTTP_PROXY; wget -T 3 -qO- http://1.1.1.1/ 2>&1"); code == 0 {
		t.Fatalf("the VM reached the internet by itself: %q", out)
	}
	if out, _ := vmRun(t, vm, project, nil, "grep -c MALACHITESTCA $SSL_CERT_FILE /etc/ssl/certs/ca-certificates.crt; echo > /etc/malachi/ca.pem 2>/dev/null || echo protected"); !strings.Contains(out, "protected") ||
		strings.Count(out, ":1") != 2 {
		t.Fatalf("the CA in the VM: %q", out)
	}
	vmRun(t, vm, project, nil, "pkill -9 malachi-vmnet; kill -9 $(pidof malachi-vmnet)")
	if out, code := vmRun(t, vm, project, nil, "wget -qO- http://example.com/again"); code != 0 || !strings.Contains(out, "via malachi") {
		t.Fatalf("a command stopped the way out: %q exit %d", out, code)
	}
	<-served
}
