package sandbox

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func vmProject(t *testing.T) (project string, p Policy) {
	t.Helper()
	project = Canonical(t.TempDir())
	return project, Build(Config{Cwd: project, VM: true, NoNet: true})
}

func TestVMSpecMountsOnlyGrantedRoots(t *testing.T) {
	project, p := vmProject(t)
	spec, err := VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []VMMount{{Path: project, Target: project}}
	if !slices.Equal(spec.Mounts, want) {
		t.Fatalf("mounts = %v, want only the project %v: the built-in roots are the host's", spec.Mounts, want)
	}
	if spec.Image != DefaultVMImage {
		t.Fatalf("image %q, want the default image", spec.Image)
	}
}

func TestVMSpecModes(t *testing.T) {
	project, _ := vmProject(t)
	other := Canonical(t.TempDir())
	inner := filepath.Join(project, "sub")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Build(Config{Cwd: project, VM: true, Readable: []string{other, inner}})
	spec, err := VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	// inner is readable only, but inside the writable project: it adds
	// nothing. other is a mount of its own, read-only.
	want := []VMMount{{Path: project, Target: project}, {Path: other, Target: other, ReadOnly: true}}
	slices.SortFunc(want, func(a, b VMMount) int { return len(a.Path) - len(b.Path) })
	if !slices.Equal(spec.Mounts, want) {
		t.Fatalf("mounts = %v, want %v", spec.Mounts, want)
	}

	// Plan mode's shape: the project readable, not writable, with one
	// writable directory inside it.
	p.Writable = slices.DeleteFunc(slices.Clone(p.Writable), func(w string) bool { return w == project })
	p.Readable = append(p.Readable, project)
	p.Writable = append(p.Writable, inner)
	spec, err = VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spec.Mounts, VMMount{Path: project, Target: project, ReadOnly: true}) || !slices.Contains(spec.Mounts, VMMount{Path: inner, Target: inner}) {
		t.Fatalf("mounts = %v, want the project read-only and %s writable inside it", spec.Mounts, inner)
	}
}

// A directory of VMReadOnly is mounted read-only over the writable root
// holding it, or on its own where no root holds it.
func TestVMSpecReadOnlyInsideAWritableRoot(t *testing.T) {
	project, _ := vmProject(t)
	gitDir := filepath.Join(project, ".git")
	common := Canonical(t.TempDir())
	for _, d := range []string{gitDir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := Build(Config{Cwd: project, VM: true, VMInPlace: true})
	p.VMReadOnly = []string{gitDir, common}
	spec, err := VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []VMMount{{Path: project, Target: project}, {Path: common, Target: common, ReadOnly: true}, {Path: gitDir, Target: gitDir, ReadOnly: true}}
	slices.SortFunc(want, func(a, b VMMount) int {
		return cmp.Or(cmp.Compare(len(a.Path), len(b.Path)), cmp.Compare(a.Path, b.Path))
	})
	if !slices.Equal(spec.Mounts, want) {
		t.Fatalf("mounts = %v, want %v", spec.Mounts, want)
	}
	if !p.VMInPlace {
		t.Error("the policy lost VMInPlace")
	}
}

func TestVMSpecHidden(t *testing.T) {
	project, _ := vmProject(t)
	secrets := filepath.Join(project, "secrets")
	if err := os.Mkdir(secrets, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Build(Config{Cwd: project, VM: true, Hidden: []string{secrets, filepath.Join(project, "missing")}})
	spec, err := VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spec.Masked, []string{secrets}) {
		t.Fatalf("masked = %v, want the hidden directory that exists, %s", spec.Masked, secrets)
	}

	file := filepath.Join(project, ".env")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p = Build(Config{Cwd: project, VM: true, Hidden: []string{file}})
	if _, err := VMSpecFor(p); err == nil || !strings.Contains(err.Error(), file) {
		t.Fatalf("a hidden file inside the project: err = %v, want a refusal naming it", err)
	}

	// A granted root inside a hidden path is not mounted: hidden wins.
	p = Build(Config{Cwd: project, VM: true, Hidden: []string{secrets}, Readable: []string{secrets}})
	spec, err = VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(spec.Mounts, func(m VMMount) bool { return m.Path == secrets }) {
		t.Fatalf("mounts = %v, want no mount of the hidden %s", spec.Mounts, secrets)
	}
}

func TestVMSpecKey(t *testing.T) {
	_, p := vmProject(t)
	a, _ := VMSpecFor(p)
	p.Network = true
	b, _ := VMSpecFor(p)
	if a.Key() != b.Key() {
		t.Fatal("turning the network on changed the key: the VM's way out follows the policy, so the VM can stay")
	}
	p.Readable = append(p.Readable, Canonical(t.TempDir()))
	c, _ := VMSpecFor(p)
	if a.Key() == c.Key() {
		t.Fatal("granting a root kept the key: the running VM would be reused without it")
	}
}

func TestBuildVMNeedsTheSandbox(t *testing.T) {
	p := Build(Config{Cwd: t.TempDir(), VM: true, Disabled: true})
	if p.VM {
		t.Fatal("VM mode with the sandbox off")
	}
}

func TestVMSpecMovesRoots(t *testing.T) {
	clone, _ := vmProject(t)
	project := "/Users/someone/src/project"
	p := Build(Config{Cwd: clone, VM: true, NoNet: true})
	p.VMPaths = map[string]string{clone: project}
	spec, err := VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := []VMMount{{Path: clone, Target: project}}; !slices.Equal(spec.Mounts, want) {
		t.Fatalf("mounts = %v, want %v", spec.Mounts, want)
	}
	if g := spec.guestPath(filepath.Join(clone, "sub", "f")); g != project+"/sub/f" {
		t.Fatalf("guest path %q", g)
	}
	inner := filepath.Join(clone, "sub")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	p.Writable = append(p.Writable, inner)
	p.Readable = append(p.Readable, clone)
	if spec, _ = VMSpecFor(p); !slices.Contains(spec.Mounts, VMMount{Path: clone, Target: project}) {
		t.Fatalf("mounts = %v", spec.Mounts)
	}
	if g := spec.guestPath("/elsewhere"); g != "" {
		t.Fatalf("guest path of an unmounted path = %q", g)
	}
}

func TestVMSpecVolumesAndSetup(t *testing.T) {
	project, p := vmProject(t)
	clone := Canonical(t.TempDir())
	p.Writable = append(p.Writable, clone)
	p.VMPaths = map[string]string{clone: "/Users/x/project"}
	p.VMSetup = []string{"apk add go"}
	p.VMVolumes = []VMVolume{{Name: "home"}, {Name: "nm", Path: filepath.Join(clone, "node_modules")}, {Name: "out", Path: "/elsewhere/x"}}
	spec, err := VMSpecFor(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []VMVolume{{Name: "home", Path: VMHome}, {Name: "nm", Path: "/Users/x/project/node_modules"}}
	if !slices.Equal(spec.Volumes, want) || !slices.Equal(spec.Setup, p.VMSetup) {
		t.Fatalf("volumes %v setup %v, want %v and the policy's setup", spec.Volumes, spec.Setup, want)
	}
	_ = project
	a := spec.Key()
	p.VMSetup = nil
	b, _ := VMSpecFor(p)
	p.VMSetup, p.VMVolumes = []string{"apk add go"}, p.VMVolumes[:1]
	c, _ := VMSpecFor(p)
	if a == b.Key() || a == c.Key() {
		t.Fatal("a change of setup or volumes kept the key")
	}
	if VMVolumeName("p", "i", "node_modules") == VMVolumeName("p", "i", "target") || !strings.HasPrefix(VMVolumeName("x"), "malachi-") {
		t.Fatal("volume names")
	}
}
