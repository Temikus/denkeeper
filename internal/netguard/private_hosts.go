package netguard

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// ParsePrivateHosts splits allowed_private_hosts entries into exact host
// names (IDNA-mapped, lowercased, no trailing dot) and prefixes. A bare IP
// becomes a single-address prefix. A prefix must sit wholly inside a private
// range, so an entry can never open loopback, metadata or the public net.
func ParsePrivateHosts(entries []string) (names []string, prefixes []netip.Prefix, err error) {
	for _, e := range entries {
		// Trim first, so "10.0.0.20." is read as an IP, not a name.
		pfx, isAddr, err := parsePrivateAddr(strings.TrimSuffix(strings.TrimSpace(e), "."))
		if err != nil {
			return nil, nil, fmt.Errorf("entry %q: %w", e, err)
		}
		if isAddr {
			prefixes = append(prefixes, pfx)
			continue
		}
		name, err := privateHostName(e)
		if err != nil {
			return nil, nil, fmt.Errorf("entry %q: %w", e, err)
		}
		names = append(names, name)
	}
	return names, prefixes, nil
}

// parsePrivateAddr parses e as an IP or CIDR. isAddr is false when e is
// neither, so the caller treats it as a name.
func parsePrivateAddr(e string) (pfx netip.Prefix, isAddr bool, err error) {
	if strings.Contains(e, "/") {
		pfx, err = netip.ParsePrefix(e)
		if err != nil {
			return pfx, true, fmt.Errorf("not a valid CIDR: %w", err)
		}
	} else if addr, perr := netip.ParseAddr(e); perr == nil {
		if addr.Zone() != "" {
			return pfx, true, fmt.Errorf("zoned addresses aren't supported")
		}
		addr = addr.Unmap()
		pfx = netip.PrefixFrom(addr, addr.BitLen())
	} else {
		return pfx, false, nil
	}
	pfx = pfx.Masked()
	if pfx.Addr().Is4In6() && pfx.Bits() >= 96 {
		pfx = netip.PrefixFrom(pfx.Addr().Unmap(), pfx.Bits()-96)
	}
	if !insidePrivateRange(pfx) {
		return pfx, true, fmt.Errorf("not inside a private range (RFC1918, CGNAT 100.64.0.0/10, ULA fc00::/7 or 64:ff9b:1::/48); loopback needs allow_loopback")
	}
	if pfx.IsSingleIP() && Classify(pfx.Addr()) != ClassPrivate {
		return pfx, true, fmt.Errorf("%s is a %s address and never opens", pfx.Addr(), Classify(pfx.Addr()))
	}
	return pfx, true, nil
}

func privateHostName(e string) (string, error) {
	h := strings.TrimSuffix(strings.TrimSpace(e), ".")
	switch {
	case h == "":
		return "", fmt.Errorf("empty host")
	case strings.Contains(h, "*"):
		return "", fmt.Errorf("wildcards aren't supported; list each host, or use a CIDR")
	case strings.ContainsAny(h, ":/[]"):
		return "", fmt.Errorf("write a bare host name or IP, without scheme or port")
	}
	name, err := HostToASCII(h)
	if err != nil {
		return "", err
	}
	if HasEmptyLabel(name) || EndsInNumber(name) {
		return "", fmt.Errorf("not a host name; write an IP as a dotted quad")
	}
	return name, nil
}

// insidePrivateRange reports whether every address in p is in one private
// range. Never-open addresses inside it, such as 100.100.100.200, stay closed
// because Classify checks them first.
func insidePrivateRange(p netip.Prefix) bool {
	ranges := []netip.Prefix{nat64LocalUse}
	for _, r := range rules {
		if r.class == ClassPrivate {
			ranges = append(ranges, r.prefix)
		}
	}
	for _, r := range ranges {
		if r.Bits() <= p.Bits() && r.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// ListsHost reports whether host is a PrivateHosts name or an IP inside
// PrivatePrefixes.
func (p Policy) ListsHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if addr, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		return p.inPrivatePrefix(addr)
	}
	return slices.Contains(p.PrivateHosts, h)
}

// inPrivatePrefix matches addr and, for IPv6 forms that carry one, its IPv4
// address, the way Classify reads it.
func (p Policy) inPrivatePrefix(addr netip.Addr) bool {
	a := addr.WithZone("")
	v4 := embeddedIPv4(a)
	for _, pfx := range p.PrivatePrefixes {
		if pfx.Contains(a) || pfx.Contains(v4) {
			return true
		}
	}
	return false
}
