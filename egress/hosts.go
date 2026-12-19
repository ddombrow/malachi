package egress

import (
	"net/netip"
	"slices"
	"strings"
)

// Presets name the hosts a toolchain needs, for allowlists: "@go" in a
// list stands for Go's module proxy and checksum database, and so on.
var Presets = map[string][]string{
	"@go":     {"proxy.golang.org", "sum.golang.org", "storage.googleapis.com"},
	"@npm":    {"registry.npmjs.org", "registry.yarnpkg.com"},
	"@pypi":   {"pypi.org", "files.pythonhosted.org"},
	"@crates": {"crates.io", "index.crates.io", "static.crates.io"},
	"@github": {"github.com", "*.github.com", "*.githubusercontent.com"},
}

// ExpandHosts replaces presets in hosts with what they stand for. An
// unknown preset stands for nothing, so it allows nothing.
func ExpandHosts(hosts []string) []string {
	var out []string
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if strings.HasPrefix(h, "@") {
			out = append(out, Presets[strings.ToLower(h)]...)
			continue
		}
		out = append(out, h)
	}
	return slices.Compact(out)
}

// HostAllowed matches host against allow: an exact name, or "*.example.com"
// for example.com's subdomains. An empty list allows every host.
func HostAllowed(allow []string, host string) bool {
	if len(allow) == 0 {
		return true
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range ExpandHosts(allow) {
		a = strings.ToLower(a)
		if suffix, ok := strings.CutPrefix(a, "*."); ok {
			if strings.HasSuffix(host, "."+suffix) {
				return true
			}
		} else if host == a {
			return true
		}
	}
	return false
}

// cgnat is the shared address space (RFC 6598) carriers and some VPNs use
// for internal hosts; netip does not count it as private.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// PublicAddr reports whether a is an address on the internet: not loopback,
// private, link-local, shared or otherwise local. The check runs on the
// address actually dialed, after DNS, so a name cannot be pointed at a
// local service.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || cgnat.Contains(a) {
		return false
	}
	// IPv6 that carries an IPv4 address on to it (NAT64, 6to4) is as
	// public as that address.
	if v4, ok := embeddedIPv4(a); ok {
		return PublicAddr(v4)
	}
	return true
}

var (
	nat64      = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour  = netip.MustParsePrefix("2002::/16")
)

// embeddedIPv4 is the IPv4 address an IPv6 one translates to, if any.
func embeddedIPv4(a netip.Addr) (netip.Addr, bool) {
	b := a.As16()
	switch {
	case nat64.Contains(a):
		return netip.AddrFrom4([4]byte(b[12:16])), true
	case nat64Local.Contains(a):
		return netip.Addr{}, true // translates by local rules: never public
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte(b[2:6])), true
	}
	return netip.Addr{}, false
}
