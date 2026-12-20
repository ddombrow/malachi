package acp

import (
	"strings"
	"testing"

	"github.com/ddombrow/malachi/coding"
)

func TestHeldChangesTextFencesTheDiff(t *testing.T) {
	patch := "diff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -1 +1,3 @@\n+```\n+# not a heading of the reply\n+````\n"
	st := coding.WorkspaceState{Held: []coding.HeldChange{{Path: "/p/README.md", Change: "modified", Reason: "review"}}}
	var asked []string
	text := heldChangesText(st, nil, func(paths []string) (coding.HeldDiff, error) {
		asked = paths
		return coding.HeldDiff{Patch: patch, Commits: "abc sneaky"}, nil
	})
	if asked != nil {
		t.Errorf("asked for %q, want all", asked)
	}
	// The fence is longer than any run of backticks in the file.
	if !strings.Contains(text, "`````diff\n"+strings.TrimSuffix(patch, "\n")+"\n`````") {
		t.Fatalf("the patch is not fenced whole:\n%s", text)
	}
	if !strings.Contains(text, "README.md") || !strings.Contains(text, "abc sneaky") {
		t.Errorf("missing the list or the commits:\n%s", text)
	}
}

func TestHeldChangesTextFencesTheList(t *testing.T) {
	st := coding.WorkspaceState{Held: []coding.HeldChange{{Path: "/p/a```b", Change: "added", Reason: "review"}}}
	text := heldChangesText(st, nil, func([]string) (coding.HeldDiff, error) { return coding.HeldDiff{}, nil })
	if !strings.HasPrefix(text, "````text\n") || !strings.HasSuffix(text, "\n````") {
		t.Fatalf("a name with backticks ends the list's block:\n%s", text)
	}
}
