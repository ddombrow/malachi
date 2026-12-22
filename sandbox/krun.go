//go:build darwin || linux

package sandbox

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/ddombrow/malachi/sandbox/vmproto"
	"github.com/ebitengine/purego"
)

// VMs run with libkrun (github.com/containers/libkrun), on KVM on Linux
// and Hypervisor.framework on macOS, loaded at run time, so malachi builds
// without cgo and runs without libkrun until a session asks for a VM.
// libkrun's last call takes over the process calling it, which becomes
// the VM, so each VM is a process of its own: malachi again, told by
// vmmEnv to be one (see init).

// The environment that makes malachi a VM's process, or a command's client
// (vmExecEnv, see vm_krun.go), instead of itself.
const (
	vmmEnv    = "MALACHI_VMM"     // the path of the VM's krunConfig
	vmExecEnv = "MALACHI_VM_EXEC" // the path of a command's execRequest
)

func init() {
	// Before anything else of malachi's (or a test's) runs.
	if path := os.Getenv(vmmEnv); path != "" {
		os.Exit(runVMM(path))
	}
	if path := os.Getenv(vmExecEnv); path != "" {
		os.Exit(runExecClient(path))
	}
}

// krunConfig is what a VM's process makes the VM with.
type krunConfig struct {
	CPUs   int `json:"cpus"`
	MemMiB int `json:"memMiB"`
	// Root is the directory the VM starts on, read-only (bootDir).
	Root   string      `json:"root"`
	Shares []krunShare `json:"shares,omitempty"`
	Disks  []krunDisk  `json:"disks,omitempty"`
	// CmdSock is where malachi connects to run a command; NetSock is where
	// the agent connects to malachi.
	CmdSock string `json:"cmdSock"`
	NetSock string `json:"netSock"`
	Console string `json:"console"`
	// Network gives the VM the host's network (libkrun's TSI), to make an
	// image; otherwise it has none.
	Network  bool     `json:"network,omitempty"`
	AgentEnv []string `json:"agentEnv"`
	// AgentConfig is the agent's vmproto.Config, as JSON.
	AgentConfig string `json:"agentConfig"`
	Arch        string `json:"arch"`
}

type krunShare struct {
	Tag      string `json:"tag"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

type krunDisk struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// krun is libkrun's functions malachi calls.
type krun struct {
	setLogLevel      func(uint32) int32
	createCtx        func() int32
	setVMConfig      func(uint32, uint8, uint32) int32
	addVirtiofs3     func(uint32, string, string, uint64, bool) int32
	addOverlayFile   func(uint32, string, string, *byte, uintptr, uint32, bool) int32
	addDisk          func(uint32, string, string, bool) int32
	disableVsock     func(uint32) int32
	addVsock         func(uint32, uint32) int32
	addVsockPort2    func(uint32, uint32, string, bool) int32
	setConsoleOutput func(uint32, string) int32
	setExec          func(uint32, string, **byte, **byte) int32
	startEnter       func(uint32) int32
}

// krunTSIHijackInet has libkrun carry the VM's IP sockets as the host's.
const krunTSIHijackInet = 1 << 0

var (
	libkrunOnce sync.Once
	libkrun     *krun
	libkrunPath string // the name it was loaded by
	libkrunErr  error
)

// loadKrun loads libkrun, once.
func loadKrun() (*krun, error) {
	libkrunOnce.Do(func() {
		var lib uintptr
		var err, why error
		for _, name := range libkrunNames {
			if lib, err = purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_GLOBAL); err == nil {
				libkrunPath = name
				break
			}
			// Why one that is there failed says more than that another
			// is not.
			if _, serr := os.Stat(name); why == nil || serr == nil {
				why = err
			}
		}
		if err != nil {
			libkrunErr = fmt.Errorf("libkrun is not installed (%v); %s", why, libkrunHint)
			return
		}
		k := &krun{}
		defer func() {
			if r := recover(); r != nil { // a function missing: too old
				libkrunErr = fmt.Errorf("this libkrun is too old for malachi (it needs 1.17 or later): %v", r)
			}
		}()
		for name, f := range map[string]any{
			"krun_set_log_level":          &k.setLogLevel,
			"krun_create_ctx":             &k.createCtx,
			"krun_set_vm_config":          &k.setVMConfig,
			"krun_add_virtiofs3":          &k.addVirtiofs3,
			"krun_fs_add_overlay_file":    &k.addOverlayFile,
			"krun_add_disk":               &k.addDisk,
			"krun_disable_implicit_vsock": &k.disableVsock,
			"krun_add_vsock":              &k.addVsock,
			"krun_add_vsock_port2":        &k.addVsockPort2,
			"krun_set_console_output":     &k.setConsoleOutput,
			"krun_set_exec":               &k.setExec,
			"krun_start_enter":            &k.startEnter,
		} {
			purego.RegisterLibFunc(f, lib, name)
		}
		libkrun = k
	})
	return libkrun, libkrunErr
}

// cStrings is ss as a C array of strings ending in NULL. The memory stays
// reachable from the result.
func cStrings(ss []string) **byte {
	arr := make([]*byte, len(ss)+1)
	for i, s := range ss {
		b := append([]byte(s), 0)
		arr[i] = &b[0]
	}
	return &arr[0]
}

// agentImage and agentConfig hold the agent and its configuration while
// the VM runs: libkrun serves them from this memory.
var agentImage, agentConfig []byte

// runVMM is a VM's process: it makes the VM the config at path describes
// and becomes it. It returns only on failure, with the exit status. Its
// standard input is a pipe from malachi: when malachi goes, so does the VM.
func runVMM(path string) int {
	fail := func(format string, args ...any) int {
		fmt.Fprintf(os.Stderr, "malachi VM: "+format+"\n", args...)
		return 125
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return fail("%v", err)
	}
	var cfg krunConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fail("%v", err)
	}
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0) // malachi went away
	}()
	k, err := loadKrun()
	if err != nil {
		return fail("%v", err)
	}
	agentImage, agentConfig = vmAgent(cfg.Arch), []byte(cfg.AgentConfig)
	if len(agentImage) == 0 {
		return fail("no agent for %s", cfg.Arch)
	}
	_ = k.setLogLevel(1) // errors
	id := k.createCtx()
	if id < 0 {
		return fail("cannot make a VM: %d", id)
	}
	ctx := uint32(id)
	steps := []struct {
		what string
		r    func() int32
	}{
		{"size", func() int32 { return k.setVMConfig(ctx, uint8(cfg.CPUs), uint32(cfg.MemMiB)) }},
		{"root", func() int32 {
			return k.addVirtiofs3(ctx, "/dev/root", cfg.Root, 0, true)
		}},
		{"agent", func() int32 {
			return k.addOverlayFile(ctx, "/dev/root", "malachi-vmagent", &agentImage[0], uintptr(len(agentImage)), 0o100755, false)
		}},
		{"agent's configuration", func() int32 {
			return k.addOverlayFile(ctx, "/dev/root", strings.TrimPrefix(vmproto.ConfigPath, "/"), &agentConfig[0], uintptr(len(agentConfig)), 0o100400, false)
		}},
	}
	for _, s := range cfg.Shares {
		steps = append(steps, struct {
			what string
			r    func() int32
		}{"share " + s.Path, func() int32 { return k.addVirtiofs3(ctx, s.Tag, s.Path, 0, s.ReadOnly) }})
	}
	for _, d := range cfg.Disks {
		steps = append(steps, struct {
			what string
			r    func() int32
		}{"disk " + d.Path, func() int32 { return k.addDisk(ctx, d.ID, d.Path, d.ReadOnly) }})
	}
	var tsi uint32
	if cfg.Network {
		tsi = krunTSIHijackInet
	}
	steps = append(steps, []struct {
		what string
		r    func() int32
	}{
		{"vsock", func() int32 { return k.disableVsock(ctx) }},
		{"vsock", func() int32 { return k.addVsock(ctx, tsi) }},
		{"commands", func() int32 { return k.addVsockPort2(ctx, vmproto.CmdPort, cfg.CmdSock, true) }},
		{"agent's port", func() int32 { return k.addVsockPort2(ctx, vmproto.NetPort, cfg.NetSock, false) }},
		{"console", func() int32 { return k.setConsoleOutput(ctx, cfg.Console) }},
		{"agent", func() int32 {
			return k.setExec(ctx, "/malachi-vmagent", cStrings([]string{"/malachi-vmagent"}), cStrings(cfg.AgentEnv))
		}},
	}...)
	for _, s := range steps {
		if r := s.r(); r < 0 {
			return fail("%s: error %d", s.what, r)
		}
	}
	if err := confineVMM(cfg); err != nil {
		return fail("cannot confine the VM's process: %v", err)
	}
	return fail("the VM did not start: error %d", k.startEnter(ctx))
}
