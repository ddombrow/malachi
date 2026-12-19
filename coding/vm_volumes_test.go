package coding

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ddombrow/malachi/sandbox"
)

func volumePaths(w *workspace, vols []sandbox.VMVolume) []string {
	var out []string
	for _, v := range vols {
		rel, _ := filepath.Rel(w.clone, v.Path)
		if v.Path == "" {
			rel = "~"
		}
		out = append(out, rel)
	}
	return out
}

func TestVMVolumesAreTheProjectsBuildFolders(t *testing.T) {
	w := gitWorkspace(t)
	writeFile(t, filepath.Join(w.real, ".gitignore"), "node_modules/\n.venv/\n")
	writeFile(t, filepath.Join(w.real, "package.json"), "{}")    // node_modules, ignored: a volume
	writeFile(t, filepath.Join(w.real, "Cargo.toml"), "")        // target, not ignored: source
	writeFile(t, filepath.Join(w.real, "requirements.txt"), "")  // .venv, ignored
	writeFile(t, filepath.Join(w.real, "pkg", "dist", "x"), "x") // listed by the user
	vols := vmVolumes(w, "", nil, []string{"pkg/dist", "../escape", "/abs"})
	got := volumePaths(w, vols)
	if want := []string{"~", ".venv", "node_modules", "pkg/dist"}; !slices.Equal(got, want) {
		t.Fatalf("volumes for %v, want %v", got, want)
	}
	if info, err := os.Stat(filepath.Join(w.clone, "node_modules")); err != nil || !info.IsDir() {
		t.Fatal("no folder in the clone for the VM to mount the volume on")
	}
	if again := vmVolumes(w, "", nil, []string{"pkg/dist"}); !slices.Equal(again, vols) {
		t.Fatal("the same project's volumes are named differently")
	}
	if other := vmVolumes(w, "golang:1.27", nil, []string{"pkg/dist"}); other[0].Name == vols[0].Name {
		t.Fatal("another image shares the volumes, holding what was built for this one")
	}
	if withSetup := vmVolumes(w, "", []string{"apt-get install -y go"}, nil); withSetup[0].Name == vols[0].Name {
		t.Fatal("another setup shares the volumes")
	}
}

func TestVMVolumesNotThroughLinks(t *testing.T) {
	w := gitWorkspace(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(w.clone, "out")); err != nil {
		t.Fatal(err)
	}
	if got := volumePaths(w, vmVolumes(w, "", nil, []string{"out/build"})); !slices.Equal(got, []string{"~"}) {
		t.Fatalf("volumes %v", got)
	}
	if _, err := os.Stat(filepath.Join(outside, "build")); err == nil {
		t.Fatal("a folder was made through a link out of the clone")
	}
}

func TestVMProjectSettings(t *testing.T) {
	top := sandbox.Canonical(t.TempDir())
	s := &Settings{}
	s.Sandbox.VMImage, s.Sandbox.VMSetup, s.Sandbox.VMVolumes = "debian", []string{"base"}, []string{"a"}
	s.Sandbox.VMProjects = map[string]VMProjectSettings{
		top:           {Image: "golang:1.27", Setup: []string{"more"}, Volumes: []string{"b"}},
		"/not/this/1": {Image: "nope"},
	}
	image, setup, vols := s.vmProject(top)
	if image != "golang:1.27" || !slices.Equal(setup, []string{"base", "more"}) || !slices.Equal(vols, []string{"a", "b"}) {
		t.Fatalf("%q %q %q", image, setup, vols)
	}
	if image, _, _ := s.vmProject(sandbox.Canonical(t.TempDir())); image != "debian" {
		t.Fatalf("another project's image: %q", image)
	}
}
