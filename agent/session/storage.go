package session

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// File is one append-only session transcript. The file is created on the
// first Append, so a session that never gets a message leaves no trace.
type File struct {
	mu      sync.Mutex
	path    string
	entries []*Entry
	// torn is a final line Load could not parse because a write was cut
	// short; validLen is the length of the file before it. The next Append
	// sets torn aside and truncates it away, so the new entry does not join
	// the fragment into a corrupt line in the middle of the file.
	torn     []byte
	validLen int64
	// noNewline is set when the file's last entry is whole but not
	// newline-terminated, so the next Append starts a new line first.
	noNewline  bool
	dirCreated bool
}

// NewFile returns an empty, not-yet-created session at path.
func NewFile(path string) *File { return &File{path: path} }

// Load reads an existing session file. A last line cut short (no newline,
// not valid JSON) is what an interrupted Append leaves; it is dropped, Torn
// reports it, and the next Append repairs the file. Load itself never writes.
// A bad line anywhere else is corruption, and an error.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	nLines := bytes.Count(data, []byte{'\n'}) + 1
	sf := &File{
		path:       path,
		entries:    make([]*Entry, 0, nLines),
		dirCreated: true,
	}
	var offset int64
	for n, pos := 1, 0; pos < len(data); n++ {
		nl := bytes.IndexByte(data[pos:], '\n')
		var line []byte
		var last bool
		if nl < 0 {
			line = data[pos:]
			last = true
		} else {
			line = data[pos : pos+nl+1]
		}
		if len(bytes.TrimSpace(line)) > 0 {
			var e Entry
			if jerr := e.UnmarshalJSON(line); jerr != nil {
				if last {
					sf.torn, sf.validLen = bytes.Clone(line), offset
					break
				}
				return nil, fmt.Errorf("%s: invalid session entry on line %d: %w", path, n, jerr)
			}
			sf.entries = append(sf.entries, &e)
			sf.noNewline = last
		}
		offset += int64(len(line))
		pos += len(line)
	}
	return sf, nil
}

// Torn returns the size of an incomplete last entry Load dropped and the
// file that Append sets it aside in, or 0 when there was none.
func (f *File) Torn() (size int, savedAs string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.torn == nil {
		return 0, ""
	}
	return len(f.torn), f.path + ".torn"
}

func appendFile(path string, b []byte) error {
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := fh.Write(b); err != nil {
		fh.Close()
		return err
	}
	return fh.Close()
}

// repairLocked adds a torn tail to <path>.torn and cuts it from the
// file. Callers hold mu.
func (f *File) repairLocked() error {
	if f.torn == nil {
		return nil
	}
	// Appended, one fragment a line, so an earlier one is not lost.
	if err := appendFile(f.path+".torn", append(f.torn, '\n')); err != nil {
		return fmt.Errorf("saving the incomplete last entry of %s: %w", f.path, err)
	}
	if err := os.Truncate(f.path, f.validLen); err != nil {
		return err
	}
	f.torn = nil
	return nil
}

func (f *File) Path() string { return f.path }

// Entries returns a copy of the entries in file order.
func (f *File) Entries() []*Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*Entry(nil), f.entries...)
}

// TipID returns the id of the active tip, or "".
func (f *File) TipID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := Tip(f.entries); t != nil {
		return t.ID
	}
	return ""
}

// Append parents e on the current tip (unless ParentID is already set)
// and writes it, making it the new tip.
func (f *File) Append(e *Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e.ParentID == "" {
		if t := Tip(f.entries); t != nil {
			e.ParentID = t.ID
		}
	}
	line, err := e.MarshalJSON()
	if err != nil {
		return err
	}
	if err := f.repairLocked(); err != nil {
		return err
	}
	if f.noNewline {
		line = append([]byte{'\n'}, line...)
	}
	if !f.dirCreated {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return err
		}
		f.dirCreated = true
	}
	fh, err := os.OpenFile(f.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(filepath.Dir(f.path), 0o755); mkErr != nil {
			return mkErr
		}
		fh, err = os.OpenFile(f.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if err != nil {
		return err
	}
	if _, err := fh.Write(append(line, '\n')); err != nil {
		fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	f.noNewline = false
	f.entries = append(f.entries, e)
	return nil
}

// Exists reports whether the file has been created on disk.
func (f *File) Exists() bool {
	_, err := os.Stat(f.path)
	return err == nil
}

// Info summarizes a session file for pickers.
type Info struct {
	Path     string
	Modified time.Time
	Title    string
	Preview  string // first user message text
	Messages int
}

// List returns the sessions in dir, newest first.
func List(dir string) ([]Info, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, p := range matches {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		f, err := Load(p)
		if err != nil {
			continue
		}
		info := Info{Path: p, Modified: st.ModTime()}
		for _, e := range f.entries {
			switch {
			case e.Type == TypeSessionInfo:
				info.Title = e.String("title")
			case e.Type == TypeMessage:
				info.Messages++
				if u, ok := e.Message.(*agent.UserMessage); ok && info.Preview == "" {
					info.Preview = u.Content.String()
				}
			}
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	return out, nil
}

// Latest returns the newest session in dir, or fs.ErrNotExist. Like List it
// passes over files that do not load, but it reads only as many as it must:
// listing every session to find one made starting with -c slower with every
// session a project had accumulated.
func Latest(dir string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return "", err
	}
	type candidate struct {
		path     string
		modified time.Time
	}
	var found []candidate
	for _, p := range matches {
		if st, err := os.Stat(p); err == nil {
			found = append(found, candidate{p, st.ModTime()})
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].modified.After(found[j].modified) })
	for _, c := range found {
		if _, err := Load(c.path); err == nil {
			return c.path, nil
		}
	}
	return "", fs.ErrNotExist
}

// Find resolves a session reference: a path, or a (prefix of a) file name
// within dir.
func Find(dir, ref string) (string, error) {
	if _, err := os.Stat(ref); err == nil {
		return ref, nil
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	var found []string
	for _, m := range matches {
		base := filepath.Base(m)
		if strings.HasPrefix(base, ref) || strings.Contains(strings.TrimSuffix(base, ".jsonl"), ref) {
			found = append(found, m)
		}
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no session matching %q in %s", ref, dir)
	case 1:
		return found[0], nil
	}
	return "", errors.New("session reference " + ref + " is ambiguous")
}
