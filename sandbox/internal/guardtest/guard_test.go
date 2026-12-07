// Package guardtest checks that a program which runs sandboxed commands
// without ever calling sandbox.MaybeRunHelper (this test binary has no
// TestMain) still gets a working helper rather than a copy of itself.
package guardtest

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ddombrow/malachi/sandbox"
)

// reentered is set for the command; a helper that runs this binary's tests
// instead of the command finds it and stops at once, so a regression fails
// here rather than starting copies until the process limit.
const reentered = "MALACHI_GUARDTEST_PARENT"

func TestHelperWithoutTestMain(t *testing.T) {
	if os.Getenv(reentered) != "" {
		os.Exit(97)
	}
	if err := sandbox.Available(); err != nil {
		t.Skip("no sandbox here:", err)
	}
	t.Setenv(reentered, "1")
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd, err := sandbox.Command(ctx, sandbox.Build(sandbox.Config{Cwd: dir, Home: t.TempDir(), NoNet: true}), "sh", "-c", "echo ok")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "ok\n" {
		t.Fatalf("the helper did not run the command: %v, %q", err, out)
	}
}
