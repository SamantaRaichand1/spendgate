package store

import (
	"net/netip"
	"reflect"
	"testing"
)

func TestNormalizeAllowedIPs(t *testing.T) {
	got, err := NormalizeAllowedIPs([]string{
		"203.0.113.7", "198.51.100.99/24", "2001:db8::1", " 10.0.0.0/8 ", "",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"203.0.113.7/32", "198.51.100.0/24", "2001:db8::1/128", "10.0.0.0/8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, bad := range []string{"not-an-ip", "203.0.113.0/33", "203.0.113.256"} {
		if _, err := NormalizeAllowedIPs([]string{bad}); err == nil {
			t.Fatalf("%q accepted, want error", bad)
		}
	}
	if got, err := NormalizeAllowedIPs(nil); err != nil || got != nil {
		t.Fatalf("nil -> %v, %v", got, err)
	}
}

func TestIPAllowed(t *testing.T) {
	allowed := []string{"203.0.113.0/24", "2001:db8::/32"}
	cases := []struct {
		addr string
		want bool
	}{
		{"203.0.113.9", true},
		{"203.0.114.9", false},
		{"2001:db8::5", true},
		{"2001:db9::5", false},
		{"::ffff:203.0.113.9", true}, // IPv4-mapped form of an allowed v4
	}
	for _, c := range cases {
		if got := IPAllowed(allowed, netip.MustParseAddr(c.addr)); got != c.want {
			t.Errorf("IPAllowed(%s)=%v, want %v", c.addr, got, c.want)
		}
	}
	if !IPAllowed(nil, netip.MustParseAddr("192.0.2.1")) {
		t.Error("empty allowlist must allow any address")
	}
	if IPAllowed([]string{"garbage"}, netip.MustParseAddr("192.0.2.1")) {
		t.Error("unparseable entry must not match")
	}
	if IPAllowed(allowed, netip.Addr{}) {
		t.Error("zero address must not match a non-empty allowlist")
	}
}
