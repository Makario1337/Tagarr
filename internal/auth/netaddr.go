package auth

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Proxies is a set of trusted reverse-proxy networks. X-Forwarded-For / X-Forwarded-Proto are honoured only
// when the direct peer is in it.
type Proxies []netip.Prefix

// ParseProxies parses IPs and CIDRs.
func ParseProxies(list []string) (Proxies, error) {
	var out Proxies
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			a, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("trusted proxy %q: %w", s, err)
			}
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q: %w", s, err)
		}
		if p.Addr().Is4In6() {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func (ps Proxies) contains(a netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func peerAddr(r *http.Request) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// ClientAddr returns the client's address. Forwarding headers are only trusted from trusted proxies, and then
// the rightmost address that isn't itself a trusted proxy wins (the leftmost entries are client-controlled).
func (ps Proxies) ClientAddr(r *http.Request) (netip.Addr, bool) {
	a, ok := peerAddr(r)
	if !ok || !ps.contains(a) {
		return a, ok
	}
	var hops []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		h, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		h = h.Unmap()
		a = h
		if !ps.contains(h) {
			break
		}
	}
	return a, true
}

// ClientIP is ClientAddr as a string ("" when unparseable).
func (ps Proxies) ClientIP(r *http.Request) string {
	a, ok := ps.ClientAddr(r)
	if !ok {
		return ""
	}
	return a.String()
}

// IsHTTPS reports whether the client connected over TLS (directly or via a trusted proxy).
func (ps Proxies) IsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if a, ok := peerAddr(r); ok && ps.contains(a) {
		return strings.EqualFold(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]), "https")
	}
	return false
}

// IsLAN reports loopback, private (RFC 1918, fc00::/7) and link-local addresses.
func IsLAN(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
}

// Host returns the host the client used: X-Forwarded-Host from a trusted proxy (many proxies rewrite Host to the
// upstream's name), otherwise the Host header.
func (ps Proxies) Host(r *http.Request) string {
	if a, ok := peerAddr(r); ok && ps.contains(a) {
		if h := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); h != "" {
			return h
		}
	}
	return r.Host
}
