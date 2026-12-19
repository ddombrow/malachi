//go:build linux && amd64

package sandbox

import _ "embed"

// vmAgentBinary is cmd/malachi-vmagent built for this machine (go tool task
// vmagent): what a libkrun VM runs.
//
//go:embed vmagent-linux-amd64
var vmAgentBinary []byte

// vmAgent is the agent for arch, the VM's, which is the host's.
func vmAgent(arch string) []byte {
	if arch != "amd64" {
		return nil
	}
	return vmAgentBinary
}
