package coding

import (
	"errors"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/sandbox"
)

// workspaceTools are the tools that work on files, and so on the clone in
// VM mode. bash and jobs run in the VM, which sees the clone at the
// project's paths already.
var workspaceTools = []string{"read", "grep", "glob", "edit", "write", "git"}

// openWorkspace is the clone a VM-mode session in cwd works on: prev, the
// replaced session's, when it is of the same project, otherwise a new one
// of the repository holding cwd, or of cwd outside one.
func openWorkspace(prev *workspace, cwd string, hidden []string, settings *Settings) (*workspace, error) {
	top := projectTop(cwd)
	if prev != nil && prev.real == top {
		return prev, nil
	}
	held := append(slices.Clone(DefaultHeldPaths), settings.Sandbox.VMHeldPaths...)
	_, _, volumes := settings.vmProject(top, VMOptions{})
	return newWorkspace(top, hidden, held, settings.Sandbox.VMReview, volumes)
}

// configureVM sets what pol's VM needs to work on w: the clone at the
// project's path, and the project's image, setup and volumes.
func (w *workspace) configureVM(pol *sandbox.Policy, settings *Settings, vo VMOptions) {
	pol.VMPaths = map[string]string{w.clone: w.real}
	image, setup, volumes := settings.vmProject(w.real, vo)
	if image != "" {
		pol.VMImage = image
	}
	pol.VMSetup = setup
	pol.VMVolumes = vmVolumes(w, pol.VMImage, setup, volumes, vo)
}

// wrapTools has the file tools among tools work on the clone in VM mode.
func (s *Session) wrapTools(tools []*agent.Tool) []*agent.Tool {
	if s.work == nil {
		return tools
	}
	out := slices.Clone(tools)
	for i, t := range out {
		if slices.Contains(workspaceTools, t.Name) {
			out[i] = s.work.wrap(t)
		}
	}
	return out
}

// syncWorkspace brings changes between the project and the clone, and
// reports what reached the project and what is held.
func (s *Session) syncWorkspace() {
	if s.work == nil {
		return
	}
	applied, commits, heldChanged := s.work.sync()
	if len(applied) > 0 || commits > 0 || heldChanged {
		st := s.work.state()
		s.emit(WorkspaceSyncedEvent{Applied: applied, Commits: commits, Held: st.Held, HeldCommits: st.Commits})
	}
}

var errNoWorkspace = errors.New("the session is not working on a clone of the project: that is VM mode (-sandbox vm)")

// Workspace reports the clone the session works on; ok is false outside VM
// mode.
func (s *Session) Workspace() (st WorkspaceState, ok bool) {
	if s.work == nil {
		return WorkspaceState{}, false
	}
	return s.work.state(), true
}

// ApplyChanges brings held changes at paths, or all of them, from the
// clone into the project, and returns the project paths it changed. It is
// for the user: no tool calls it.
func (s *Session) ApplyChanges(paths []string) ([]string, error) {
	return s.resolveChanges(paths, true)
}

// DiscardChanges puts the project's version of held changes at paths, or
// all of them, back in the clone. It is for the user: no tool calls it.
func (s *Session) DiscardChanges(paths []string) ([]string, error) {
	return s.resolveChanges(paths, false)
}

func (s *Session) resolveChanges(paths []string, toProject bool) ([]string, error) {
	if s.work == nil {
		return nil, errNoWorkspace
	}
	done, err := s.work.resolve(paths, toProject)
	if len(done) > 0 {
		st := s.work.state()
		ev := WorkspaceSyncedEvent{Held: st.Held, HeldCommits: st.Commits}
		if toProject {
			ev.Applied = done
		}
		s.emit(ev)
	}
	return done, err
}

// SetReview turns review on or off: on, nothing the session changes reaches
// the project until the user applies it. It is for the user: no tool calls
// it.
func (s *Session) SetReview(on bool) error {
	if s.work == nil {
		return errNoWorkspace
	}
	s.work.setReview(on)
	return nil
}

// projectTop is the directory VM mode clones for a session in cwd: the
// repository holding it, unless that holds the home directory, else cwd.
func projectTop(cwd string) string {
	if repo, ok := findRepo(cwd); ok {
		if home, err := os.UserHomeDir(); err != nil || !withinPath(canonicalPath(home), repo.Top) {
			return repo.Top
		}
	}
	return cwd
}

// SplitPaths splits the paths a user typed after /apply or /discard: at
// spaces, except within quotes ('a b' or "a b") or after a backslash, as a
// shell would, so a path with spaces can be named.
func SplitPaths(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	in, escaped := false, false
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped, in = false, true
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, in = r, true
		case unicode.IsSpace(r):
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}
