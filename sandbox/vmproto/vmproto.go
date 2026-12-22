// Package vmproto is what malachi and its agent in a libkrun VM
// (cmd/malachi-vmagent) say to each other. It imports nothing else in
// this module, so the agent does not take in the sandbox package, which
// embeds it.
//
// The agent connects out to the host on NetPort when it has set the VM up,
// sends a Hello line, and then carries a yamux session over the
// connection, opening a stream for each connection to the proxy it serves
// in the VM. Commands come in on CmdPort, one connection each: a Request
// line, then Frames back until the exit.
package vmproto

import (
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// The vsock ports of the agent's connections.
const (
	CmdPort = 1000 // the host connects to the agent to run a command
	NetPort = 1001 // the agent connects to the host
)

// ConfigPath is where the agent finds its Config, as JSON, in the VM's root
// as it starts. (The environment would carry it on the kernel's command
// line, which is short.)
const ConfigPath = "/malachi-vmagent.json"

// Config is how the agent sets the VM up.
//
// The VM starts on a root of malachi's that holds only the agent and this
// file. The image is an ext4 disk, RootDisk, which the agent mounts and
// moves into: so the image keeps its owners, modes and names exactly as
// the image has them, whatever the host's file system can hold.
type Config struct {
	// RootDisk is the serial of the image's disk.
	RootDisk string `json:"rootDisk"`
	// Writable: the image's disk is the VM's, read-write, to make an
	// image; otherwise it is read-only, under a layer in memory.
	Writable bool `json:"writable,omitempty"`
	// ResolvConf, with Writable, is written to the image's
	// /etc/resolv.conf, for setup commands to reach the network with.
	ResolvConf string `json:"resolvConf,omitempty"`
	// Mounts are shared directories, parents before what they hold.
	Mounts []Mount `json:"mounts,omitempty"`
	// Disks are block devices, found by serial, mounted as ext4.
	Disks []Disk `json:"disks,omitempty"`
	// Masked are paths covered by an empty file system that is root's;
	// Scratch, by one that is the user's (volumes in use elsewhere).
	Masked  []string `json:"masked,omitempty"`
	Scratch []string `json:"scratch,omitempty"`
	UID     int      `json:"uid"`
	GID     int      `json:"gid"`
	Home    string   `json:"home"`
	// CACert, in PEM, is an authority to trust besides the system's.
	CACert string `json:"caCert,omitempty"`
	// Proxy is where the agent serves the way out ("" for none).
	Proxy string `json:"proxy,omitempty"`
}

// Mount is a shared directory, by its virtio-fs tag.
type Mount struct {
	Tag      string `json:"tag"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Disk is a block device, by its serial.
type Disk struct {
	Serial   string `json:"serial"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Hello is the agent's first line: the shell commands run with, or why the
// VM could not be set up.
type Hello struct {
	Shell string `json:"shell,omitempty"`
	Error string `json:"error,omitempty"`
}

// StopGrace is how long a command's processes have to exit, once asked,
// before they are killed. After a command's Request line, anything more
// from the host, or its hanging up, asks the command to stop: the agent
// sends SIGTERM to everything it started, and kills what is left after
// StopGrace. Its exit status still comes, as for a command that ended.
const StopGrace = 2 * time.Second

// Request is a command to run, as the Config's user (never one the request
// names: anything in the VM can connect to the agent), or, with Shutdown,
// that the VM is to stop:
// the agent writes out what the disks hold and answers with an exit.
//
// With Unpack, in a Writable VM, the host sends a tar stream as Stdout
// frames and ends it with an Exit frame; the agent writes it into the
// root, as root, with its owners and modes, and answers with an exit
// (and why it failed, on Stderr).
type Request struct {
	Shutdown bool     `json:"shutdown,omitempty"`
	Unpack   bool     `json:"unpack,omitempty"`
	Argv     []string `json:"argv"`
	Dir      string   `json:"dir"`
	Env      []string `json:"env"`
}

// Frame kinds.
const (
	Stdout byte = 1
	Stderr byte = 2
	Exit   byte = 3 // 4 bytes: the exit status (128+n for signal n)
)

// WriteFrame writes one frame.
func WriteFrame(w io.Writer, kind byte, data []byte) error {
	for {
		// More than ReadFrame takes goes as several frames.
		chunk := data[:min(len(data), maxFrame)]
		var head [5]byte
		head[0] = kind
		binary.BigEndian.PutUint32(head[1:], uint32(len(chunk)))
		if _, err := w.Write(append(head[:], chunk...)); err != nil {
			return err
		}
		if data = data[len(chunk):]; len(data) == 0 {
			return nil
		}
	}
}

// maxFrame bounds a frame read.
const maxFrame = 1 << 20

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > maxFrame {
		return 0, nil, errors.New("vmproto: frame too large")
	}
	data := make([]byte, n)
	_, err := io.ReadFull(r, data)
	return head[0], data, err
}
