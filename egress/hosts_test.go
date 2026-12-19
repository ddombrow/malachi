package egress

import (
	"net/netip"
	"testing"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":            true,
		"127.0.0.1":          false,
		"10.0.0.1":           false,
		"169.254.169.254":    false,
		"100.64.0.1":         false,
		"2606:4700::1111":    true,
		"::1":                false,
		"fe80::1":            false,
		"64:ff9b::8.8.8.8":   true,
		"64:ff9b::a9fe:a9fe": false, // 169.254.169.254, the cloud's metadata
		"64:ff9b::10.0.0.1":  false,
		"64:ff9b:1::8.8.8.8": false,
		"2002:7f00:1::":      false, // 6to4 of 127.0.0.1
		"2002:808:808::":     true,  // 6to4 of 8.8.8.8
		"::ffff:192.168.0.1": false,
	} {
		if got := PublicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: public = %v, want %v", addr, got, want)
		}
	}
}
