package server

import (
	"fmt"
	"net/http"
	"net/netip"
)

// parsePrefixes parses CIDR prefixes ("10.0.0.0/8") and single IPs
// ("127.0.0.1", treated as a /32 or /128) for an Options field.
// An invalid entry is an error, never a panic.
func parsePrefixes(field string, entries []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			prefixes = append(prefixes, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("server: invalid %s %q: want a CIDR prefix or IP address", field, entry)
		}
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

// trustTraceSource reports whether incoming trace context from this
// request may be continued. The source is the resolved client IP
// (see ClientIP): RemoteAddr, or the X-Forwarded-For client when the
// TCP peer is a declared TrustedProxies entry. X-Forwarded-For from
// an undeclared peer is never read, so it cannot be spoofed. An
// unresolved client IP is never trusted.
//
// With no TrustedTraceSources configured (nil) only internal sources
// are trusted: loopback and private addresses (RFC 1918 and IPv6
// unique-local). Link-local addresses are not trusted by default.
// A configured list trusts only sources inside it, so an empty list
// trusts nobody and 0.0.0.0/0 plus ::/0 trusts everybody.
func (rtr *Router) trustTraceSource(r *http.Request) bool {
	addr, err := netip.ParseAddr(ClientIP(r))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if rtr.traceSources == nil {
		return addr.IsLoopback() || addr.IsPrivate()
	}
	for _, prefix := range rtr.traceSources {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
