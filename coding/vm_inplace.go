package coding

import (
	"github.com/ddombrow/malachi/sandbox"
)

// VM mode in place (-sandbox vm-in-place, "vmInPlace") has the VM work on
// the project itself: there is no clone, so nothing is synced or held, and
// a linked worktree is no obstacle. It is for a project that is already a
// throwaway copy, one an orchestrator owns, commits in and checks itself.
//
// What stays: commands run in the VM, behind its kernel and its proxy.
// The repository's git directories are read-only there, so the VM cannot
// write the hooks and configuration git runs on the host. A linked
// worktree's .git file is inside the project, and the VM can replace it:
// git run on the host there must name its git directory itself
// (--git-dir) or check the file first. The files that run outside the
// sandbox in the project (.envrc, editor tasks) are watched and reported,
// as without VM mode (projectwatch.go); a link out of the project is not
// looked for.

// configureInPlace sets what pol's VM needs to work on the project at cwd
// itself: the git directories read-only, and the project's image, setup
// and volumes.
func configureInPlace(pol *sandbox.Policy, cwd string, settings *Settings) {
	top := projectTop(cwd)
	// Only the project's own repository: a repository holding your home
	// (projectTop passes over it) is none of the VM's business.
	if repo, ok := findRepo(cwd); ok && repo.Top == top {
		pol.VMReadOnly = repo.GitDirs
	}
	image, setup, volumes := settings.vmProject(top)
	if image != "" {
		pol.VMImage = image
	}
	pol.VMSetup = setup
	// What decides which folders are volumes is read before the VM has
	// run, from the project as the session found it.
	w := &workspace{real: top, skip: map[string]bool{}, git: isGitWorkTree(top)}
	pol.VMVolumes = vmVolumesAt(w, top, pol.VMImage, setup, volumes)
}
