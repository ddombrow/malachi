package coding

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/sandbox"
)

// VMProjectSettings are VM settings for one project: Image replaces
// vmImage, and Setup and Volumes add to vmSetup and vmVolumes.
type VMProjectSettings struct {
	Image   string   `json:"image,omitempty"`
	Setup   []string `json:"setup,omitempty"`
	Volumes []string `json:"volumes,omitempty"`
}

// vmProject is what settings say of the VM for the project at top: its
// image ("" for the default), setup and extra volumes.
func (s *Settings) vmProject(top string) (image string, setup, volumes []string) {
	sb := s.Sandbox
	image, setup, volumes = sb.VMImage, slices.Clone(sb.VMSetup), slices.Clone(sb.VMVolumes)
	for p, ps := range sb.VMProjects {
		if canonicalPath(resolvePath(top, p)) != top {
			continue
		}
		if ps.Image != "" {
			image = ps.Image
		}
		setup = append(setup, ps.Setup...)
		volumes = append(volumes, ps.Volumes...)
	}
	return image, setup, volumes
}

// buildFolders are folders a toolchain fills with what it builds or
// fetches for the platform it runs on, by the file that says a project
// uses it. In the clone they hold the host's, for macOS; the VM needs its
// own.
var buildFolders = []struct {
	dir     string
	markers []string
}{
	{"node_modules", []string{"package.json"}},
	{".venv", []string{"pyproject.toml", "requirements.txt", "setup.py", "uv.lock"}},
	{"target", []string{"Cargo.toml"}},
}

// vmVolumes are the volumes of the VM for the workspace w, whose image is
// image made with setup: its home, where tools keep their caches, and the
// project's build folders (buildFolders, if git ignores them, and extra).
// They are named for the project, image and folder, so the next session
// on the project finds them, and a change of image starts afresh, as what
// was built for one image may not run on another.
func vmVolumes(w *workspace, image string, setup, extra []string, keys VMVolumeKeys) []sandbox.VMVolume {
	return vmVolumesAt(w, w.clone, image, setup, extra, keys)
}

// VMVolumeKeys choose whose volumes a VM gets. Key names them in place of
// the project, as an orchestrator's slot does, so work in different
// places shares warm volumes, and work in parallel does not share any.
// Seed names a key whose volumes a new one starts as copies of (Linux).
// Both are the user's, by flag.
type VMVolumeKeys struct {
	Key, Seed string
}

var vmKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// check refuses a key that is not a short name.
func (k VMVolumeKeys) check() error {
	for _, v := range []string{k.Key, k.Seed} {
		if v != "" && !vmKeyPattern.MatchString(v) {
			return fmt.Errorf("a VM volume key is up to 64 letters, digits, dots, dashes and underscores, not %q", v)
		}
	}
	return nil
}

// owner is whose the volumes of the project at project are.
func (k VMVolumeKeys) owner(project string) string {
	if k.Key != "" {
		return vmKeyOwner(k.Key)
	}
	return project
}

func vmKeyOwner(key string) string { return "key:" + key }

// vmVolumesAt is vmVolumes with the folders mounted in at, the clone or,
// in place, the project.
func vmVolumesAt(w *workspace, at, image string, setup, extra []string, keys VMVolumeKeys) []sandbox.VMVolume {
	if image == "" {
		image = sandbox.DefaultVMImage
	}
	key := image + "\x00" + strings.Join(setup, "\x00")
	owner := keys.owner(w.real)
	seed := func(rel string) string {
		if keys.Seed == "" {
			return ""
		}
		return sandbox.VMVolumeName(vmKeyOwner(keys.Seed), key, rel)
	}
	vols := []sandbox.VMVolume{{Name: sandbox.VMVolumeName(owner, key, "~"), Project: owner, Seed: seed("~")}}
	for _, rel := range w.volumeFolders(extra) {
		path := filepath.Join(at, rel)
		// The VM mounts the volume here; the folder is ignored, so made
		// empty it is not synced. Not through a link: the clone, or in
		// place the project, is the VM's to change.
		if linkWithin(at, rel) || os.MkdirAll(path, 0o755) != nil {
			continue
		}
		vols = append(vols, sandbox.VMVolume{Name: sandbox.VMVolumeName(owner, key, rel), Path: path, Project: owner, Seed: seed(rel)})
	}
	return vols
}

// volumeFolders are the project's folders that are volumes of the VM,
// relative to its top: its build folders, if git ignores them, and extra.
// What decides is in the project, not the clone.
func (w *workspace) volumeFolders(extra []string) []string {
	var rels []string
	for _, b := range buildFolders {
		found := exists(filepath.Join(w.real, b.dir))
		for _, m := range b.markers {
			found = found || exists(filepath.Join(w.real, m))
		}
		if !found {
			continue
		}
		// One git does not ignore is source; without git, only one there.
		probe := b.dir + "/.malachi-probe"
		if w.git && !w.ignored([]string{probe})[probe] || !w.git && !exists(filepath.Join(w.real, b.dir)) {
			continue
		}
		rels = append(rels, b.dir)
	}
	for _, e := range extra {
		rel := filepath.Clean(e)
		if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, "../") {
			continue // the project's own folders only
		}
		rels = append(rels, rel)
	}
	slices.Sort(rels)
	return slices.Compact(rels)
}

// uncopiedFolders are the volume folders the clone can be made without:
// the VM sees its volume there, never the clone's copy, and the sync skips
// them whole (git ignores them, and nothing in them is tracked or let back
// in), so it does not take the copy's absence for a deletion.
func (w *workspace) uncopiedFolders(extra []string) []string {
	var out []string
	for _, rel := range w.volumeFolders(extra) {
		if w.skipped(filepath.ToSlash(rel)) {
			out = append(out, rel)
		}
	}
	return out
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// linkWithin reports whether a component of rel under top is a symbolic
// link (or cannot be told).
func linkWithin(top, rel string) bool {
	p := top
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		info, err := os.Lstat(p)
		if os.IsNotExist(err) {
			return false
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// ResetVMVolumes removes the volumes VM mode keeps for the project holding
// cwd (its build folders and the VM's home), or those of key when it is
// given, so the next session starts afresh, and returns their names. home
// is malachi's.
func ResetVMVolumes(home, cwd, key string) ([]string, error) {
	if key != "" {
		if err := (VMVolumeKeys{Key: key}).check(); err != nil {
			return nil, err
		}
		return sandbox.RemoveVMVolumes(vmStore(home), vmKeyOwner(key))
	}
	return sandbox.RemoveVMVolumes(vmStore(home), projectTop(canonicalPath(cwd)))
}

// vmStore is where VM images and volumes are kept, on a backend that
// keeps them itself: in malachi's home, which the sandbox hides, unless
// MALACHI_VM_STORE names another place (where tests share their images).
func vmStore(home string) string {
	if s := os.Getenv("MALACHI_VM_STORE"); s != "" {
		return s
	}
	return filepath.Join(home, "vm")
}
