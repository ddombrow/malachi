package coding

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// The clone is the VM's to write, while malachi reads and writes it on the
// host, unconfined: a link the VM puts in a path malachi then follows, or
// swaps in between a check and a use, could take malachi anywhere on the
// computer. So malachi works in the clone through an os.Root, which no
// path, link or race can leave.

// tempName is a name beside name no one can have guessed.
func tempName(name string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return filepath.Join(filepath.Dir(name), ".malachi-"+hex.EncodeToString(b[:]))
}

// copyInto makes name under root, which must not exist, a copy of src with
// mode perm. share, when given, may share src's data with the new file
// instead (a reflink), and reports whether it did.
func copyInto(src *os.File, root *os.Root, name string, perm os.FileMode, share func(*os.File) bool) error {
	dst, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if share == nil || !share(dst) {
		if _, err := io.Copy(dst, src); err != nil {
			dst.Close()
			_ = root.Remove(name)
			return err
		}
	}
	if err := dst.Close(); err != nil {
		_ = root.Remove(name)
		return err
	}
	return root.Chmod(name, perm) // the umask may have taken bits
}

// writeUnder writes data to rel under dir, replacing what is there, through
// no link out of dir: written under a new name, then renamed.
func writeUnder(dir, rel string, data []byte, perm os.FileMode) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
		return err
	}
	tmp := tempName(rel)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, rel)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// openIn opens the regular file rel under dir, through no link out of dir
// and not through a link at rel itself. Opening does not wait: a FIFO the
// VM put there would otherwise hold malachi until someone wrote to it.
func openIn(dir, rel string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// The root follows a link at rel within it, O_NOFOLLOW or not: what
	// was opened must be what was there before, which was no link.
	before, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, rel), Err: os.ErrInvalid}
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		f.Close()
		return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, rel), Err: os.ErrInvalid}
	}
	return f, nil
}

// errTooBig is a file past what readIn was asked to read.
var errTooBig = errors.New("file too large")

// readIn reads the regular file rel under dir as openIn opens it, and
// fails with errTooBig past max bytes: a file the VM grows as it is read
// cannot make malachi read without end.
func readIn(dir, rel string, max int64) ([]byte, error) {
	f, err := openIn(dir, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(data)) > max {
		err = errTooBig
	}
	return data, err
}
