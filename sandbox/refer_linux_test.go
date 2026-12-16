package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A command can move and hard link files between the directories it may
// write, as rustc does with each library it builds, and cannot use either to
// carry a file across the edge of them. It is tested by system call: mv
// copies when a rename is refused, which hides the refusal.
func TestSandboxedMovesBetweenDirectories(t *testing.T) {
	requireBackend(t)
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	for _, c := range []struct {
		name        string
		unixSockets bool
	}{
		{"own unix sockets", false},
		{"all unix sockets", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, project, outside, _, _ := fixture(t)
			p = projectOnly(p, project)
			p.UnixSockets = c.unixSockets
			for _, d := range []string{"a", "b"} {
				if err := os.Mkdir(filepath.Join(project, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range []string{filepath.Join(project, "a", "f"), filepath.Join(outside, "f")} {
				if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, m := range []struct {
				call, from, to string
				ok             bool
			}{
				{"link", "a/f", "b/linked", true},
				{"rename", "a/f", "b/moved", true},
				{"link", "../outside/f", "b/in", false},
				{"rename", "../outside/f", "b/in", false},
				{"link", "b/moved", "../outside/out", false},
				{"rename", "b/moved", "../outside/out", false},
			} {
				out, ok := sh(t, p, project, py+" -c 'import os; os."+m.call+`("`+m.from+`", "`+m.to+`")'`)
				if ok != m.ok {
					t.Errorf("%s %s to %s: succeeded=%v, want %v; output: %s", m.call, m.from, m.to, ok, m.ok, out)
				}
			}
		})
	}
}
