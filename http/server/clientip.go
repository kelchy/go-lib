package server

import (
	"fmt"
	"net/http"
	"net/netip"

	"github.com/go-chi/chi/v5/middleware"
)

// clientIPMiddleware resolves the client IP read by ClientIP.
//
// With no trusted proxies (the default) it is the TCP peer address
// (RemoteAddr) only: forwarded headers such as X-Forwarded-For and
// X-Real-IP are never trusted, so a client cannot spoof its IP, and
// behind a reverse proxy the client IP is the proxy's IP.
//
// When the app declares trusted proxies, X-Forwarded-For is read, but
// only on requests whose TCP peer falls within a trusted prefix; the
// chain is walked right-to-left skipping trusted hops. A request from
// an untrusted peer ignores X-Forwarded-For and its peer address is
// the client IP, so declaring proxies does not open a spoofing hole
// for clients that reach the server directly.
//
// Each trusted proxy is a CIDR prefix ("10.0.0.0/8", "2001:db8::/32")
// or a single IP ("127.0.0.1", "::1"), treated as a /32 or /128.
// An invalid entry is an error, never a panic.
func clientIPMiddleware(trustedProxies []string) (func(http.Handler) http.Handler, error) {
	if len(trustedProxies) == 0 {
		return middleware.ClientIPFromRemoteAddr, nil
	}
	prefixes := make([]string, 0, len(trustedProxies))
	for _, proxy := range trustedProxies {
		if prefix, err := netip.ParsePrefix(proxy); err == nil {
			prefixes = append(prefixes, prefix.Masked().String())
			continue
		}
		addr, err := netip.ParseAddr(proxy)
		if err != nil {
			return nil, fmt.Errorf("server: invalid trusted proxy %q: want a CIDR prefix or IP address", proxy)
		}
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()).String())
	}
	return middleware.ClientIPFromXFF(prefixes...), nil
}
