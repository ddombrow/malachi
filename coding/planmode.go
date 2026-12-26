package coding

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/sandbox"
)

// planExcludedTools are the built-in tools plan mode takes out of the
// session, direct and in scripts: the ones that change files.
var planExcludedTools = []string{"write", "edit"}

// errPlanModeWritableRoot is AddWritableRoot's refusal in plan mode.
var errPlanModeWritableRoot = errors.New("cannot add a writable root while plan mode is on")

// planPolicy is the sandbox plan mode runs under, derived from the session's
// normal policy. It is enforced even where the normal one is off. Its only
// writable directory is tmp, the session's private temp directory: not the
// project, its git directories, the shared temp directory, the caches or any
// grant. Reads are what the normal policy allows, and so its writable roots
// too: under the user's home it reads some only as those, such as go's module
// cache, without which a verifier's go vet and go build fail. Added to them are
// roots (the project and its repository). Hidden paths stay hidden. The
// VM volumes are read-only, but for the home, which is not kept.
func planPolicy(normal sandbox.Policy, tmp string, roots []string) sandbox.Policy {
	p := normal
	p.Enabled = true
	p.Writable = []string{tmp}
	p.Readable = slices.Compact(slices.Sorted(slices.Values(slices.Concat(normal.Readable, normal.Writable, roots))))
	// The VM's volumes outlive it: plan mode reads the project's
	// (node_modules, a build's target) and does not write them. The home,
	// which commands write as they start, is the VM's own for plan mode,
	// gone with it.
	p.VMVolumes = nil
	for _, v := range normal.VMVolumes {
		if v.Path != "" {
			v.ReadOnly = true
			p.VMVolumes = append(p.VMVolumes, v)
		}
	}
	return p
}

// planRootsOf are the roots plan mode keeps readable: the project, and the
// repository holding it with its git directories, which may lie outside the
// project (a linked worktree's).
func planRootsOf(cwd string) []string {
	roots := []string{sandbox.Canonical(cwd)}
	if repo, ok := findRepo(cwd); ok {
		roots = append(roots, sandbox.Canonical(repo.Top))
		for _, g := range repo.GitDirs {
			roots = append(roots, sandbox.Canonical(g))
		}
	}
	return roots
}

// effectivePolicyLocked is the policy in force: the plan mode policy while
// plan mode is on, else the normal one. The caller holds sbMu.
func (s *Session) effectivePolicyLocked() sandbox.Policy {
	if s.planMode {
		return planPolicy(s.sandbox, s.planTmp, s.planRoots)
	}
	return s.sandbox
}

// planTempDirFor is the private temp directory of a session whose spill
// directory is spillDir. It lies under the spill directory, so Close removes
// it with the rest.
func planTempDirFor(spillDir string) string {
	return sandbox.Canonical(filepath.Join(spillDir, "tmp"))
}

// planTempDir is the private temp directory commands get as TMPDIR while
// plan mode is on, and "" otherwise.
func (s *Session) planTempDir() string {
	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	if !s.planMode {
		return ""
	}
	return s.planTmp
}

// PlanMode reports whether plan mode is on.
func (s *Session) PlanMode() bool {
	s.sbMu.Lock()
	defer s.sbMu.Unlock()
	return s.planMode
}

// SetPlanMode turns plan mode on or off for the rest of the session, and for
// sessions it reopens into. It takes effect from the next request and the
// next command or tool call. It is refused while the agent works.
//
// With plan mode on, the sandbox is on whatever the session was opened with,
// and confines commands, background jobs, scripts, git and MCP servers to
// read-only access to the workspace plus one private temp directory, which
// TMPDIR points at. Background jobs running when it turns on are stopped.
// write and edit are left out of requests and scripts, and the system prompt
// says plan mode is on. Turning it off restores the normal sandbox and tools.
// AddWritableRoot is refused while it is on.
//
// The sandbox is what enforces plan mode; the tool filter and the prompt are
// only there so the model does not try. MCP tools are offered and run in
// plan mode only where their server sets readOnlyHint. That hint is the
// server's own claim, which malachi does not verify: it is not enforced by
// malachi beyond the OS sandbox around the server process, which confines
// what the server can write but not what its read-only tools do within it.
func (s *Session) SetPlanMode(on bool) error {
	if err := s.claimChange(); err != nil {
		return err
	}
	defer s.releaseChange()
	if s.PlanMode() == on {
		return nil
	}
	if on {
		if err := os.MkdirAll(s.planTmp, 0o700); err != nil {
			return fmt.Errorf("cannot make plan mode's temp directory: %w", err)
		}
	}

	s.sbMu.Lock()
	before := s.effectivePolicyLocked()
	s.planMode = on
	after := s.effectivePolicyLocked()
	s.sbMu.Unlock()

	// Jobs are stopped after the policy changed, so none started in between
	// keeps the writable one. Each stop reports through JobsChangedEvent.
	if on && s.jobs != nil {
		s.jobs.stopRunning()
	}
	if s.mcp != nil {
		s.mcp.setReadOnly(on)
	}
	tools := s.toolsFor(s.CodeMode().Mode)
	s.mu.Lock()
	s.baseTools = tools
	s.system = s.buildPrompt(tools)
	system := s.system
	s.mu.Unlock()
	s.Harness.Update(func(c *agent.HarnessConfig) { c.System = system })
	s.syncMCPTools()

	if !reflect.DeepEqual(before, after) {
		s.emit(SandboxChangedEvent{State: stateOf(after)})
	}
	s.emitMCP()
	s.emit(PlanModeChangedEvent{Enabled: on})
	return nil
}
