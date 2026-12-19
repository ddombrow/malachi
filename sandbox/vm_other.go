//go:build !darwin && !linux

package sandbox

import (
	"context"
	"errors"
	"os/exec"
)

var errNoVM = errors.New("commands run in a VM only on macOS and Linux")

// VMAvailable reports why sessions cannot run commands in a VM here.
func VMAvailable() error { return errNoVM }

// VM is a session's virtual machine; there is none here.
type VM struct{}

// StartVM fails: there is no VM backend here.
func StartVM(context.Context, VMSpec, string, VMOptions) (*VM, error) { return nil, errNoVM }

// Spec is what v was made with.
func (*VM) Spec() VMSpec { return VMSpec{} }

// Name is v's name; there is none here.
func (*VM) Name() string { return "" }

// Command fails: there is no VM backend here.
func (*VM) Command(context.Context, string, []string, string) (*exec.Cmd, error) {
	return nil, errNoVM
}

// Running reports false: there is no VM here.
func (*VM) Running() bool { return false }

// Close does nothing.
func (*VM) Close() error { return nil }

// RemoveVMVolumes fails: there is no VM backend here.
func RemoveVMVolumes(string, string) ([]string, error) { return nil, errNoVM }
