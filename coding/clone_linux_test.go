package coding

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCloneTreeSkipsFoldersAndKeepsTheRest(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "clone")
	writeFile(t, filepath.Join(src, "a.txt"), "a")
	writeFile(t, filepath.Join(src, "node_modules", "big", "index.js"), "big")
	writeFile(t, filepath.Join(src, "packages", "app", "node_modules", "x"), "x")
	writeFile(t, filepath.Join(src, "packages", "app", "main.js"), "main")
	writeFile(t, filepath.Join(src, "packages", "lib", "only.js"), "only") // one entry: copied into its folder
	writeFile(t, filepath.Join(src, "target", "kept"), "a folder not skipped")
	if err := os.Symlink("packages/lib", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "packages", "app"), 0o750); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, p := range []string{"a.txt", "packages/app", "node_modules"} {
		if err := os.Chtimes(filepath.Join(src, p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := cloneTree(src, dst, []string{"node_modules", "packages/app/node_modules", "nothing/there"}); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{
		"a.txt": "a", "packages/app/main.js": "main", "packages/lib/only.js": "only", "target/kept": "a folder not skipped",
	} {
		if got := readFile(t, filepath.Join(dst, rel)); got != want {
			t.Errorf("%s: %q, want %q", rel, got, want)
		}
	}
	for _, rel := range []string{"node_modules", "packages/app/node_modules"} {
		entries, err := os.ReadDir(filepath.Join(dst, rel))
		if err != nil || len(entries) != 0 {
			t.Errorf("%s in the clone: %v %v, want an empty folder", rel, entries, err)
		}
	}
	if target, err := os.Readlink(filepath.Join(dst, "link")); err != nil || target != "packages/lib" {
		t.Errorf("the link: %q %v", target, err)
	}
	if info, err := os.Stat(filepath.Join(dst, "packages", "app")); err != nil || info.Mode().Perm() != 0o750 || !info.ModTime().Equal(old) {
		t.Errorf("a folder on the way: %v %v, want mode 0750 and its time kept", info.Mode(), info.ModTime())
	}
	for _, rel := range []string{"a.txt", "node_modules"} {
		if info, err := os.Stat(filepath.Join(dst, rel)); err != nil || !info.ModTime().Equal(old) {
			t.Errorf("%s's time: %v %v", rel, info.ModTime(), err)
		}
	}
}
