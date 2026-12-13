package egress

import (
	"context"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
)

// AddressVerdict describes why a resolved IP address was denied.
type AddressVerdict struct {
	Address string
	Reason  string
}

var metadataAddresses = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("168.63.129.16"),
	netip.MustParseAddr("192.0.0.192"),
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd20:ce::254"),
	netip.MustParseAddr("fd00:c1::a9fe:a9fe"),
	netip.MustParseAddr("fd00:42::42"),
}

var defaultDeniedNetworks = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
}

// Policy judges resolved IP addresses (loopback, link-local, metadata, host, custom deny/allow).
type Policy struct {
	deniedNetworks  []netip.Prefix
	deniedAddresses map[netip.Addr]struct{}
	allowed         map[netip.Addr]struct{}
	hostAddresses   map[netip.Addr]struct{}
}

// NewPolicy builds an EgressPolicy from optional extra denied IP/CIDRs and explicit allowed literals.
func NewPolicy(extraDenied, allowedLiterals []string, denyHostAddresses bool) (*Policy, error) {
	p := &Policy{
		deniedNetworks:  append([]netip.Prefix{}, defaultDeniedNetworks...),
		deniedAddresses: make(map[netip.Addr]struct{}, len(metadataAddresses)+len(extraDenied)),
		allowed:         make(map[netip.Addr]struct{}, len(allowedLiterals)),
	}
	for _, a := range metadataAddresses {
		p.deniedAddresses[a] = struct{}{}
	}
	for _, raw := range extraDenied {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		if strings.Contains(item, "/") {
			pfx, err := netip.ParsePrefix(item)
			if err != nil {
				return nil, err
			}
			p.deniedNetworks = append(p.deniedNetworks, pfx.Masked())
		} else {
			addr, err := netip.ParseAddr(item)
			if err != nil {
				return nil, err
			}
			p.deniedAddresses[addr] = struct{}{}
		}
	}
	for _, raw := range allowedLiterals {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		addr, err := netip.ParseAddr(item)
		if err != nil {
			return nil, err
		}
		p.allowed[addr] = struct{}{}
	}
	if denyHostAddresses {
		p.hostAddresses = HostAddresses()
	} else {
		p.hostAddresses = map[netip.Addr]struct{}{}
	}
	return p, nil
}

func unwrapIPv4(addr netip.Addr) netip.Addr {
	if addr.Is4() {
		return addr
	}
	if addr.Is4In6() {
		return addr.Unmap()
	}
	b := addr.As16()
	// 6to4: 2002::/16
	if b[0] == 0x20 && b[1] == 0x02 {
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
	}
	// Well-known NAT64: 64:ff9b::/96
	if b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b &&
		b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
		b[8] == 0 && b[9] == 0 && b[10] == 0 && b[11] == 0 {
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	return addr
}

// Check returns nil if address is permitted, or an AddressVerdict naming the class of denial.
func (p *Policy) Check(address string) *AddressVerdict {
	cleaned := strings.Trim(strings.TrimSpace(address), "[]")
	parsed, err := netip.ParseAddr(cleaned)
	if err != nil {
		return &AddressVerdict{Address: address, Reason: "not an IP address"}
	}
	// Strip zone for comparisons while preserving link-local classification.
	noZone := parsed.WithZone("")
	candidate := unwrapIPv4(noZone)
	if _, ok := p.allowed[candidate]; ok {
		return nil
	}
	if _, ok := p.allowed[noZone]; ok {
		return nil
	}

	checks := []netip.Addr{noZone}
	if candidate != noZone {
		checks = append(checks, candidate)
	}
	for _, value := range checks {
		if value.IsLoopback() {
			return &AddressVerdict{Address: address, Reason: "resolved to a loopback address"}
		}
		if value.IsUnspecified() {
			return &AddressVerdict{Address: address, Reason: "resolved to an unspecified address"}
		}
		if value.IsMulticast() {
			return &AddressVerdict{Address: address, Reason: "resolved to a multicast address"}
		}
		if value.IsLinkLocalUnicast() || value.IsLinkLocalMulticast() {
			return &AddressVerdict{Address: address, Reason: "resolved to a link-local address"}
		}
		if _, ok := p.deniedAddresses[value]; ok {
			return &AddressVerdict{Address: address, Reason: "resolved to a denied address"}
		}
		if _, ok := p.hostAddresses[value]; ok {
			return &AddressVerdict{Address: address, Reason: "resolved to this host's own address"}
		}
		for _, pfx := range p.deniedNetworks {
			if pfx.Addr().Is4() == value.Is4() && pfx.Contains(value) {
				return &AddressVerdict{Address: address, Reason: "resolved to a denied range"}
			}
		}
	}
	return nil
}

// Filter splits addresses into allowed strings and refused verdicts preserving input order.
func (p *Policy) Filter(addresses []string) (allowed []string, refused []AddressVerdict) {
	for _, addr := range addresses {
		if v := p.Check(addr); v != nil {
			refused = append(refused, *v)
		} else {
			allowed = append(allowed, addr)
		}
	}
	return allowed, refused
}

var (
	hostAddrOnce sync.Once
	hostAddrSet  map[netip.Addr]struct{}
)

// HostAddresses caches the local host's resolved addresses.
func HostAddresses() map[netip.Addr]struct{} {
	hostAddrOnce.Do(func() {
		hostAddrSet = make(map[netip.Addr]struct{})
		if hn, err := os.Hostname(); err == nil && hn != "" {
			for _, name := range []string{hn, hn + ".local"} {
				if ips, err := net.LookupHost(name); err == nil {
					for _, raw := range ips {
						raw = strings.SplitN(raw, "%", 2)[0]
						if a, err := netip.ParseAddr(raw); err == nil {
							hostAddrSet[a] = struct{}{}
						}
					}
				}
			}
		}
		if ifAddrs, err := net.InterfaceAddrs(); err == nil {
			for _, ifa := range ifAddrs {
				if ipNet, ok := ifa.(*net.IPNet); ok {
					if a, ok := netip.AddrFromSlice(ipNet.IP); ok {
						hostAddrSet[a.Unmap()] = struct{}{}
					}
				}
			}
		}
	})
	return hostAddrSet
}

// ResolveAndFilter resolves hostname once and filters all resulting IPs against policy.
func ResolveAndFilter(ctx context.Context, hostname string, policy *Policy) ([]string, []AddressVerdict) {
	ips, err := net.DefaultResolver.LookupHost(ctx, hostname)
	if err != nil || len(ips) == 0 {
		return nil, []AddressVerdict{{Address: hostname, Reason: "name does not resolve"}}
	}
	seen := make(map[string]struct{}, len(ips))
	addrs := make([]string, 0, len(ips))
	for _, raw := range ips {
		raw = strings.SplitN(raw, "%", 2)[0]
		a, err := netip.ParseAddr(raw)
		if err != nil {
			continue
		}
		s := a.String()
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			addrs = append(addrs, s)
		}
	}
	if len(addrs) == 0 {
		return nil, []AddressVerdict{{Address: hostname, Reason: "name does not resolve"}}
	}
	return policy.Filter(addrs)
}
