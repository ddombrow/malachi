package coding

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	vols := vmVolumes(w, "", nil, []string{"pkg/dist", "../escape", "/abs"}, VMVolumeKeys{})
	got := volumePaths(w, vols)
	if want := []string{"~", ".venv", "node_modules", "pkg/dist"}; !slices.Equal(got, want) {
		t.Fatalf("volumes for %v, want %v", got, want)
	}
	if info, err := os.Stat(filepath.Join(w.clone, "node_modules")); err != nil || !info.IsDir() {
		t.Fatal("no folder in the clone for the VM to mount the volume on")
	}
	if again := vmVolumes(w, "", nil, []string{"pkg/dist"}, VMVolumeKeys{}); !slices.Equal(again, vols) {
		t.Fatal("the same project's volumes are named differently")
	}
	if other := vmVolumes(w, "golang:1.27", nil, []string{"pkg/dist"}, VMVolumeKeys{}); other[0].Name == vols[0].Name {
		t.Fatal("another image shares the volumes, holding what was built for this one")
	}
	if withSetup := vmVolumes(w, "", []string{"apt-get install -y go"}, nil, VMVolumeKeys{}); withSetup[0].Name == vols[0].Name {
		t.Fatal("another setup shares the volumes")
	}
}

func TestVMVolumesNotThroughLinks(t *testing.T) {
	w := gitWorkspace(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(w.clone, "out")); err != nil {
		t.Fatal(err)
	}
	if got := volumePaths(w, vmVolumes(w, "", nil, []string{"out/build"}, VMVolumeKeys{})); !slices.Equal(got, []string{"~"}) {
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

// A key names the volumes in place of the project: two projects under one
// key share them, and a seed names the same volumes of another key.
func TestVMVolumesUnderAKey(t *testing.T) {
	a, b := gitWorkspace(t), gitWorkspace(t)
	for _, w := range []*workspace{a, b} {
		writeFile(t, filepath.Join(w.real, ".gitignore"), "node_modules/\n")
		writeFile(t, filepath.Join(w.real, "package.json"), "{}")
	}
	own := vmVolumes(a, "", nil, nil, VMVolumeKeys{})
	slotA := vmVolumes(a, "", nil, nil, VMVolumeKeys{Key: "slot-1"})
	slotB := vmVolumes(b, "", nil, nil, VMVolumeKeys{Key: "slot-1"})
	seeded := vmVolumes(b, "", nil, nil, VMVolumeKeys{Key: "slot-2", Seed: "slot-1"})
	if len(own) != 2 || len(slotA) != 2 || len(seeded) != 2 {
		t.Fatalf("volumes %d, %d, %d: want the home and node_modules", len(own), len(slotA), len(seeded))
	}
	for i := range slotA {
		switch {
		case slotA[i].Name == own[i].Name:
			t.Fatal("a key's volumes are the project's")
		case slotA[i].Name != slotB[i].Name || slotA[i].Project != "key:slot-1":
			t.Fatalf("one key's volumes differ by project: %+v, %+v", slotA[i], slotB[i])
		case seeded[i].Name == slotA[i].Name || seeded[i].Seed != slotA[i].Name || slotA[i].Seed != "":
			t.Fatalf("seeded %+v from %+v", seeded[i], slotA[i])
		}
	}
	for _, bad := range []VMVolumeKeys{{Key: "a/b"}, {Seed: "x y"}, {Key: strings.Repeat("k", 65)}} {
		if bad.check() == nil {
			t.Errorf("%+v passed", bad)
		}
	}
}
