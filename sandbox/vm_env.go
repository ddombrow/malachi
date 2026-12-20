package sandbox

import (
	"slices"
	"strconv"
	"strings"
)

// What commands in a VM are told, on every backend.

// The VM's files for its way out, owned by root there, so commands cannot
// change them.
const (
	vmCAPath     = "/etc/malachi/ca.pem"
	vmBundlePath = "/etc/malachi/ca-bundle.pem" // the system's authorities and the CA
)

// hostOnlyEnv are variables whose values are host paths or host programs,
// which mean nothing in the VM, or something else.
var hostOnlyEnv = []string{"PATH", "HOME", "SHELL", "TMPDIR", "TMP", "TEMP", "XDG_CACHE_HOME", "GOCACHE", "GOPATH", "GOMODCACHE", "PYTHONPYCACHEPREFIX",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"}

// proxyEnv name proxies, the host's, which the VM cannot reach: the VM's
// own way out replaces them.
var proxyEnv = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY"}

// egressEnv tells programs in a VM of its way out, and of the authority
// they are to trust.
var egressEnv = []string{
	"HTTP_PROXY=http://" + VMProxy, "HTTPS_PROXY=http://" + VMProxy, "http_proxy=http://" + VMProxy, "https_proxy=http://" + VMProxy,
	"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1",
	"NODE_USE_ENV_PROXY=1", // Node's own fetch heeds the variables only with this
	"SSL_CERT_FILE=" + vmBundlePath, "REQUESTS_CA_BUNDLE=" + vmBundlePath, "CURL_CA_BUNDLE=" + vmBundlePath,
	"GIT_SSL_CAINFO=" + vmBundlePath, "NODE_EXTRA_CA_CERTS=" + vmCAPath,
}

// VMSetsEnv is whether the VM sets the variable name itself, for its way
// out or its paths, so a stand-in (Policy.VMEnv) may not.
func VMSetsEnv(name string) bool {
	up := strings.ToUpper(name)
	if slices.Contains(hostOnlyEnv, up) || slices.Contains(proxyEnv, up) || up == "NODE_USE_ENV_PROXY" {
		return true
	}
	return slices.ContainsFunc(egressEnv, func(kv string) bool { return strings.HasPrefix(strings.ToUpper(kv), up+"=") })
}

// vmEnv is env as a command in a VM made with spec gets it: host paths
// dropped unless the VM sees them (plan mode's temp directory), HOME the
// VM's own, the host's proxies dropped, the VM's way out named when it has
// one (egress), and no value spanning lines, which an env file cannot
// carry.
func vmEnv(spec VMSpec, env []string, egress bool) []string {
	var out []string
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if strings.ContainsAny(kv, "\r\n") {
			continue
		}
		if slices.Contains(proxyEnv, strings.ToUpper(name)) {
			continue
		}
		if slices.Contains(hostOnlyEnv, strings.ToUpper(name)) {
			g := spec.guestPath(value)
			if g == "" {
				continue
			}
			kv = name + "=" + g
		}
		out = append(out, kv)
	}
	// The spec's own come after the command's, so they win, and before
	// the VM's way out, which they cannot name (VMSetsEnv).
	for _, kv := range spec.Env {
		name, _, _ := strings.Cut(kv, "=")
		out = slices.DeleteFunc(out, func(o string) bool { return strings.HasPrefix(o, name+"=") })
		out = append(out, kv)
	}
	if egress {
		out = append(out, egressEnv...)
	}
	// Go's images keep modules in /go, outside the home, which is the
	// volume that outlives the VM; the build cache is in the home already.
	if !slices.ContainsFunc(out, func(kv string) bool { return strings.HasPrefix(kv, "GOMODCACHE=") }) {
		out = append(out, "GOMODCACHE="+VMHome+"/go/pkg/mod")
	}
	return append(out, "HOME="+VMHome)
}

// lastLines is the end of a command's output, for an error.
func lastLines(out []byte, err error, n int) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return err.Error()
	}
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + one + "s"
}
