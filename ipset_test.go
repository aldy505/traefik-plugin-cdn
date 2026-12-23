package cdnrealip

import (
	"net"
	"testing"
)

func TestIPSetContains(t *testing.T) {
	set, err := newIPSet([]string{
		"173.245.48.0/20",
		"203.0.113.7",
		"2a04:4e40::/32",
		"2606:4700::/32",
	})
	if err != nil {
		t.Fatalf("newIPSet: %v", err)
	}

	tests := []struct {
		ip   string
		want bool
	}{
		{"173.245.48.0", true},
		{"173.245.63.255", true},
		{"173.245.64.0", false},
		{"173.245.47.255", false},
		{"203.0.113.7", true},
		{"203.0.113.8", false},
		{"2a04:4e40::1", true},
		{"2a04:4e41::1", false},
		{"2606:4700:1::1", true},
		{"::ffff:173.245.48.5", true},
		{"::ffff:10.0.0.1", false},
	}

	for _, tc := range tests {
		ip := net.ParseIP(tc.ip)
		if ip == nil {
			t.Fatalf("bad test IP %q", tc.ip)
		}
		if got := set.contains(ip); got != tc.want {
			t.Errorf("contains(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestIPSetMergesAdjacentIPv4Ranges(t *testing.T) {
	set, err := newIPSet([]string{"10.0.0.0/24", "10.0.1.0/24", "10.0.0.128/25"})
	if err != nil {
		t.Fatalf("newIPSet: %v", err)
	}
	if len(set.v4) != 1 {
		t.Fatalf("expected one merged range, got %d", len(set.v4))
	}
	if !set.contains(net.ParseIP("10.0.1.255")) || set.contains(net.ParseIP("10.0.2.0")) {
		t.Fatal("merged range does not match the expected boundaries")
	}
}

func TestIPSetMatchesIPv4MappedPrefix(t *testing.T) {
	set, err := newIPSet([]string{"::ffff:10.0.0.0/104"})
	if err != nil {
		t.Fatalf("newIPSet: %v", err)
	}
	if !set.contains(net.ParseIP("10.0.0.5")) {
		t.Error("IPv4-mapped prefix should match 10.0.0.5")
	}
	if set.contains(net.ParseIP("10.1.0.1")) {
		t.Error("IPv4-mapped prefix should not match 10.1.0.1")
	}
}

func TestIPSetFullIPv4Range(t *testing.T) {
	set, err := newIPSet([]string{"0.0.0.0/0"})
	if err != nil {
		t.Fatalf("newIPSet: %v", err)
	}
	for _, ip := range []string{"0.0.0.0", "255.255.255.255", "203.0.113.9"} {
		if !set.contains(net.ParseIP(ip)) {
			t.Errorf("0.0.0.0/0 should contain %s", ip)
		}
	}
}

func TestNewIPSetRejectsInvalidEntries(t *testing.T) {
	for _, address := range []string{"", "not-an-ip", "10.0.0.0/33", "2001:db8::/129"} {
		if _, err := newIPSet([]string{address}); err == nil {
			t.Errorf("newIPSet(%q) should fail", address)
		}
	}
}

func TestIPSetEmpty(t *testing.T) {
	set, err := newIPSet(nil)
	if err != nil {
		t.Fatalf("newIPSet: %v", err)
	}
	if !set.empty() {
		t.Fatal("empty set should report empty")
	}
	if set.contains(net.ParseIP("1.2.3.4")) {
		t.Fatal("empty set should not contain anything")
	}
}
