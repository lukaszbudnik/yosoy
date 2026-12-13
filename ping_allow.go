package main

import (
	"context"
	"log"
	"net"
	"net/netip"
	"os"
	"strings"
)

type pingAllowList struct {
	configured bool
	allowAll   bool
	hosts      map[string]struct{}
	cidrs      []netip.Prefix
}

type pingDialer struct {
	lookupNetIP func(ctx context.Context, network, host string) ([]netip.Addr, error)
	dialContext func(ctx context.Context, network, address string) (net.Conn, error)
}

func newDefaultPingDialer() *pingDialer {
	resolver := net.DefaultResolver
	dialer := &net.Dialer{}
	return &pingDialer{
		lookupNetIP: resolver.LookupNetIP,
		dialContext: dialer.DialContext,
	}
}

var defaultPingDialer = newDefaultPingDialer()

func isPingEnabled() bool {
	v := strings.TrimSpace(os.Getenv("YOSOY_PING_ENABLED"))
	if v == "" {
		return true
	}
	return !(strings.EqualFold(v, "false") || v == "0" || strings.EqualFold(v, "no") || strings.EqualFold(v, "off"))
}

// normalizePingHost strips one pair of balanced brackets around an IPv6 literal
// (including zoned literals like "[fe80::1%eth0]" -> "fe80::1%eth0") so callers
// using bracketed IPv6 literals work cleanly with netip.ParseAddr and net.JoinHostPort.
func normalizePingHost(host string) string {
	if len(host) > 2 && host[0] == '[' && host[len(host)-1] == ']' {
		inner := host[1 : len(host)-1]
		if addr, err := netip.ParseAddr(inner); err == nil && addr.Is6() {
			return inner
		}
	}
	return host
}

func canonicalizeAllowHost(raw string) string {
	h := normalizePingHost(strings.TrimSpace(raw))
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.String()
	}
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

func lookupNetworkFor(network string) string {
	switch network {
	case "tcp4", "udp4":
		return "ip4"
	case "tcp6", "udp6":
		return "ip6"
	default:
		return "ip"
	}
}

func parsePingAllowList(raw string) pingAllowList {
	if strings.TrimSpace(raw) == "" {
		return pingAllowList{}
	}
	list := pingAllowList{configured: true}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == "*" {
			list.allowAll = true
			continue
		}
		if strings.Contains(entry, "/") {
			cidr, err := netip.ParsePrefix(entry)
			if err != nil {
				log.Printf("Invalid CIDR in YOSOY_PING_ALLOW: %v", entry)
				continue
			}
			list.cidrs = append(list.cidrs, cidr.Masked())
			continue
		}
		if list.hosts == nil {
			list.hosts = make(map[string]struct{})
		}
		list.hosts[canonicalizeAllowHost(entry)] = struct{}{}
	}
	return list
}

func (a pingAllowList) hostAllowed(host string) bool {
	if !a.configured || a.allowAll {
		return true
	}
	if len(a.hosts) == 0 {
		return false
	}
	_, ok := a.hosts[canonicalizeAllowHost(host)]
	return ok
}

func (a pingAllowList) addrAllowedByCIDR(addr netip.Addr) bool {
	check := addr.WithZone("")
	for _, cidr := range a.cidrs {
		candidate := check
		if cidr.Addr().Is4() {
			candidate = check.Unmap()
		}
		if cidr.Contains(candidate) {
			return true
		}
	}
	return false
}

// allAddrsAllowed enforces fail-closed CIDR matching: every resolved IP for the
// target must fall inside at least one configured CIDR prefix.
func (a pingAllowList) allAddrsAllowed(addrs []netip.Addr) bool {
	if !a.configured || a.allowAll {
		return true
	}
	if len(addrs) == 0 || len(a.cidrs) == 0 {
		return false
	}
	for _, addr := range addrs {
		if !a.addrAllowedByCIDR(addr) {
			return false
		}
	}
	return true
}

func dedupeAddrs(addrs []netip.Addr) []netip.Addr {
	seen := make(map[netip.Addr]struct{}, len(addrs))
	out := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if _, exists := seen[addr]; exists {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out
}

func (d *pingDialer) resolveAllowedAddrs(ctx context.Context, host, network string, allow pingAllowList) ([]netip.Addr, bool) {
	if allow.hostAllowed(host) {
		return nil, false
	}
	if len(allow.cidrs) == 0 {
		return nil, true
	}
	if literal, err := netip.ParseAddr(host); err == nil {
		addrs := []netip.Addr{literal}
		if !allow.allAddrsAllowed(addrs) {
			return nil, true
		}
		return addrs, false
	}

	resolved, err := d.lookupNetIP(ctx, lookupNetworkFor(network), host)
	if err != nil || len(resolved) == 0 {
		return nil, true
	}
	resolved = dedupeAddrs(resolved)
	if !allow.allAddrsAllowed(resolved) {
		return nil, true
	}
	return resolved, false
}

func (d *pingDialer) dialPinned(ctx context.Context, addrs []netip.Addr, network, port string) error {
	var lastErr error
	for _, addr := range addrs {
		conn, err := d.dialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if err == nil {
			conn.Close()
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return lastErr
}
