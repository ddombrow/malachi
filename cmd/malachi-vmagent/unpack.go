//go:build linux

package main

import (
	"archive/tar"
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ddombrow/malachi/sandbox/vmproto"
)

// unpackFrames writes the tar stream the host sends as frames (see
// vmproto.Request) into the root, which must be the image's disk.
func unpackFrames(br *bufio.Reader, cfg vmproto.Config) error {
	if !cfg.Writable {
		return errors.New("the image is read-only")
	}
	return unpackStream(br, "/")
}

// unpackStream writes the tar stream in br's frames into dir. It reads the
// stream to its end, past the archive's: the host is still sending that,
// and would take a connection closed on it for a failure.
func unpackStream(br *bufio.Reader, dir string) error {
	pr, pw := io.Pipe()
	go func() {
		for {
			kind, data, err := vmproto.ReadFrame(br)
			switch {
			case err != nil:
				pw.CloseWithError(fmt.Errorf("the image's stream broke off: %w", err))
				return
			case kind == vmproto.Exit:
				pw.Close()
				return
			}
			if _, err := pw.Write(data); err != nil {
				return
			}
		}
	}()
	err := unpack(pr, dir)
	if err == nil {
		_, err = io.Copy(io.Discard, pr)
	}
	pr.CloseWithError(err) // the rest of the stream, if any, is dropped
	return err
}

// mounted are the root's directories with a file system of the VM's own
// over them: an image's files there are not written.
var mounted = map[string]bool{"proc": true, "sys": true, "dev": true}

// unpack writes the tar stream r into dir, as root: with the owners,
// modes and times the stream gives. Nothing is written outside dir,
// whatever names and links say; devices are left out (the VM has its own).
func unpack(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	clean := func(name string) string {
		return strings.TrimPrefix(path.Clean("/"+name), "/")
	}
	tr := tar.NewReader(r)
	var dirs []*tar.Header
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := clean(h.Name)
		if name == "" {
			continue
		}
		top, rest, _ := strings.Cut(name, "/")
		if mounted[top] && rest != "" {
			continue
		}
		if parent := path.Dir(name); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return err
			}
		}
		// chown clears set-id bits, so it comes before chmod.
		own := func() error { return root.Lchown(name, h.Uid, h.Gid) }
		mode := os.FileMode(h.Mode) & os.ModePerm
		if h.Mode&0o4000 != 0 {
			mode |= os.ModeSetuid
		}
		if h.Mode&0o2000 != 0 {
			mode |= os.ModeSetgid
		}
		if h.Mode&0o1000 != 0 {
			mode |= os.ModeSticky
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
			h.Name = name
			dirs = append(dirs, h)
		case tar.TypeReg:
			_ = root.Remove(name)
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				err = own()
			}
			if err == nil {
				err = root.Chmod(name, mode)
			}
			if err != nil {
				return err
			}
			_ = root.Chtimes(name, time.Time{}, h.ModTime)
		case tar.TypeSymlink:
			_ = root.Remove(name)
			if err := root.Symlink(h.Linkname, name); err != nil {
				return err
			}
			if err := own(); err != nil {
				return err
			}
		case tar.TypeLink:
			_ = root.Remove(name)
			if err := root.Link(clean(h.Linkname), name); err != nil {
				return err
			}
		}
	}
	// Directories last, so their modes and times hold: what was written in
	// them changed both.
	for _, h := range slices.Backward(dirs) {
		if mounted[h.Name] {
			continue
		}
		_ = root.Lchown(h.Name, h.Uid, h.Gid)
		mode := os.FileMode(h.Mode) & os.ModePerm
		if h.Mode&0o1000 != 0 {
			mode |= os.ModeSticky // /tmp's, so users there keep to their own files
		}
		if h.Mode&0o2000 != 0 {
			mode |= os.ModeSetgid
		}
		_ = root.Chmod(h.Name, mode)
		_ = root.Chtimes(h.Name, time.Time{}, h.ModTime)
	}
	return nil
}
