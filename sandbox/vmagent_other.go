//go:build (linux && !amd64 && !arm64) || (darwin && !arm64)

package sandbox

// vmAgent is the agent for arch: there is none for this machine.
func vmAgent(string) []byte { return nil }
