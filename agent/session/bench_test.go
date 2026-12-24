package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

// benchFile writes a session of n messages, half of them long, and returns
// its path and size.
func benchFile(b *testing.B, n int) (path string, size int64) {
	b.Helper()
	path = filepath.Join(b.TempDir(), "s.jsonl")
	f := NewFile(path)
	for i := range n {
		text := "carry on"
		if i%2 == 1 {
			text = strings.Repeat("\tx := \"y\"\n", 200)
		}
		if err := f.Append(NewMessageEntry(agent.NewUserText(text))); err != nil {
			b.Fatal(err)
		}
	}
	st, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	return path, st.Size()
}

// Resuming a session: reading its file, then rebuilding the conversation.
func BenchmarkLoad(b *testing.B) {
	path, size := benchFile(b, 1000)
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Load(path); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReplay(b *testing.B) {
	path, _ := benchFile(b, 1000)
	f, err := Load(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		Replay(BranchPath(f.Entries(), f.TipID()))
	}
}

// Saving one message, which opens and closes the file each time.
func BenchmarkAppend(b *testing.B) {
	f := NewFile(filepath.Join(b.TempDir(), "s.jsonl"))
	m := agent.NewUserText(strings.Repeat("some words ", 100))
	b.ReportAllocs()
	for b.Loop() {
		if err := f.Append(NewMessageEntry(m)); err != nil {
			b.Fatal(err)
		}
	}
}
