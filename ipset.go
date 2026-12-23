package cdnrealip

import (
	"encoding/binary"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

// ipv4Range is an inclusive, merged uint32 range.
type ipv4Range struct {
	lo uint32
	hi uint32
}

// ipv6Range is a network prefix.
type ipv6Range struct {
	prefix [16]byte
	bits   int
}

// ipSet is an immutable set of networks. Lookups must not mutate it, so it can
// be swapped by pointer under a lock and matched without holding it.
type ipSet struct {
	v4 []ipv4Range
	v6 []ipv6Range
}

func (s *ipSet) empty() bool {
	return s == nil || (len(s.v4) == 0 && len(s.v6) == 0)
}

func (s *ipSet) count() int {
	if s == nil {
		return 0
	}
	return len(s.v4) + len(s.v6)
}

// contains reports whether ip belongs to one of the networks.
func (s *ipSet) contains(ip net.IP) bool {
	if s == nil || ip == nil {
		return false
	}

	if v4 := ip.To4(); v4 != nil {
		value := binary.BigEndian.Uint32(v4)
		// Ranges are merged and sorted by lo, hence also by hi.
		i := sort.Search(len(s.v4), func(i int) bool { return s.v4[i].hi >= value })
		return i < len(s.v4) && s.v4[i].lo <= value
	}

	v6 := ip.To16()
	if v6 == nil {
		return false
	}
	for _, r := range s.v6 {
		if matchPrefix(r.prefix[:], v6, r.bits) {
			return true
		}
	}
	return false
}

func matchPrefix(prefix, ip []byte, bits int) bool {
	full := bits / 8
	// Classic loop on purpose: Traefik's Yaegi interpreter may predate Go 1.22
	// range-over-int support.
	for i := 0; i < full; i++ {
		if prefix[i] != ip[i] {
			return false
		}
	}
	if rem := bits % 8; rem != 0 {
		mask := byte(0xff) << uint(8-rem)
		return prefix[full]&mask == ip[full]&mask
	}
	return true
}

// newIPSet parses IPs and CIDRs (v4 and v6) into a matcher.
func newIPSet(addresses []string) (*ipSet, error) {
	set := &ipSet{}
	v4 := make([]ipv4Range, 0, len(addresses))

	for _, raw := range addresses {
		network, err := parseNetwork(raw)
		if err != nil {
			return nil, err
		}
		ones, bits := network.Mask.Size()
		if ones < 0 {
			return nil, fmt.Errorf("invalid mask in %q", raw)
		}

		if bits == 32 {
			v4Net := network.IP.To4()
			if v4Net == nil {
				return nil, fmt.Errorf("%q is not an IPv4 network", raw)
			}
			lo := binary.BigEndian.Uint32(v4Net)
			v4 = append(v4, ipv4Range{lo: lo, hi: lo | (^uint32(0) >> uint(ones))})
			continue
		}

		// An IPv4-mapped prefix such as ::ffff:10.0.0.0/104 describes IPv4
		// space; convert it so IPv4 clients match it.
		if mapped := network.IP.To4(); mapped != nil && ones >= 96 {
			hostBits := 32 - (ones - 96)
			lo := binary.BigEndian.Uint32(mapped)
			v4 = append(v4, ipv4Range{lo: lo, hi: lo | (^uint32(0) >> uint(hostBits))})
			continue
		}

		v6Net := network.IP.To16()
		if v6Net == nil {
			return nil, fmt.Errorf("invalid network %q", raw)
		}
		var r ipv6Range
		r.bits = ones
		copy(r.prefix[:], v6Net)
		set.v6 = append(set.v6, r)
	}

	set.v4 = mergeIPv4(v4)
	return set, nil
}

func mergeIPv4(ranges []ipv4Range) []ipv4Range {
	if len(ranges) < 2 {
		return ranges
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].lo == ranges[j].lo {
			return ranges[i].hi < ranges[j].hi
		}
		return ranges[i].lo < ranges[j].lo
	})

	merged := ranges[:0]
	for _, r := range ranges {
		if n := len(merged); n > 0 {
			last := &merged[n-1]
			if r.lo <= last.hi || (last.hi != ^uint32(0) && r.lo == last.hi+1) {
				if r.hi > last.hi {
					last.hi = r.hi
				}
				continue
			}
		}
		merged = append(merged, r)
	}
	return merged
}

// parseNetwork accepts "10.0.0.0/8" or a bare "10.1.2.3".
func parseNetwork(raw string) (*net.IPNet, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil, fmt.Errorf("empty address")
	}
	if strings.Contains(value, "/") {
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", value, err)
		}
		return network, nil
	}
	ip := net.ParseIP(value)
	if ip == nil {
		return nil, fmt.Errorf("invalid IP %q", value)
	}
	bits := 32
	if ip.To4() == nil {
		bits = 128
	}
	_, network, err := net.ParseCIDR(value + "/" + strconv.Itoa(bits))
	if err != nil {
		return nil, fmt.Errorf("invalid IP %q: %w", value, err)
	}
	return network, nil
}

func validAddress(raw string) bool {
	_, err := parseNetwork(raw)
	return err == nil
}
