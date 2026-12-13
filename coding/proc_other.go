//go:build !unix

package coding

import (
	"os"
	"os/exec"
)

func newSession(*exec.Cmd) {}

func configureProcessGroup(*exec.Cmd) {}

func exitSignal(*os.ProcessState) int { return 0 }
