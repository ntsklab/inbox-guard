package main

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// defaultTrustedProxyCIDRs are the networks treated as trusted reverse proxies
// when TRUSTED_PROXIES is not set: loopback plus the private ranges used by
// container and cluster networks. A request whose direct peer is outside these
// ranges is never allowed to supply its own forwarding headers.
var defaultTrustedProxyCIDRs = []string{
	"127.0.0.0/8",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"fc00::/7",
	"fe80::/10",
}

func defaultTrustedProxies() []netip.Prefix {
	prefixes, err := parseTrustedProxies(strings.Join(defaultTrustedProxyCIDRs, ","))
	if err != nil {
		// The list above is a constant and is validated by the tests.
		panic(err)
	}
	return prefixes
}

// defaultStatusAllowedCIDRs are the networks allowed to read the status page
// and /metrics when STATUS_ALLOWED_CIDRS is not set. This is the LAN plus
// cluster/Tailscale ranges, never the public internet.
var defaultStatusAllowedCIDRs = []string{
	"127.0.0.0/8",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10", // CGNAT, used by Tailscale and some node networks
	"fc00::/7",
	"fe80::/10",
}

func defaultStatusAllowed() []netip.Prefix {
	prefixes, err := parseTrustedProxies(strings.Join(defaultStatusAllowedCIDRs, ","))
	if err != nil {
		panic(err)
	}
	return prefixes
}

// parseTrustedProxies parses a comma-separated list of CIDR prefixes and bare
// IP addresses. An empty list trusts nothing, which is the safest setting.
func parseTrustedProxies(s string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if strings.Contains(item, "/") {
			p, err := netip.ParsePrefix(item)
			if err != nil {
				return nil, fmt.Errorf("%q is not a valid CIDR prefix", item)
			}
			prefixes = append(prefixes, p.Masked())
			continue
		}
		ip, err := netip.ParseAddr(item)
		if err != nil {
			return nil, fmt.Errorf("%q is not a valid IP address or CIDR prefix", item)
		}
		ip = ip.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(ip, ip.BitLen()))
	}
	return prefixes, nil
}

func parsePeerAddr(remoteAddr string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap().WithZone(""), true
}

// parseForwardedAddr parses one entry of a forwarding header. Entries may carry
// a port ("1.2.3.4:5678") or IPv6 brackets.
func parseForwardedAddr(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(strings.Trim(s, `"`))
	if ip, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
		return ip.Unmap().WithZone(""), true
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
			return ip.Unmap().WithZone(""), true
		}
	}
	return netip.Addr{}, false
}

func ipTrusted(ip netip.Addr, prefixes []netip.Prefix) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func forwardedForChain(r *http.Request) []string {
	var chain []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				chain = append(chain, part)
			}
		}
	}
	return chain
}

// resolveClientIP returns the address the trusted proxy chain vouches for.
// Only the direct peer (or a proxy inside a trusted network) can extend the
// chain, and the chain is walked from right to left so a forged left-most
// entry supplied by the sender can never win.
func resolveClientIP(r *http.Request, trusted []netip.Prefix) (netip.Addr, bool) {
	peer, ok := parsePeerAddr(r.RemoteAddr)
	if !ok {
		return netip.Addr{}, false
	}
	if !ipTrusted(peer, trusted) {
		// Direct connection: every forwarding header is attacker-controlled.
		return peer, true
	}

	chain := append(forwardedForChain(r), peer.String())
	for i := len(chain) - 1; i >= 0; i-- {
		ip, ok := parseForwardedAddr(chain[i])
		if !ok {
			continue
		}
		if !ipTrusted(ip, trusted) {
			return ip, true
		}
	}
	return peer, true
}

// sanitizeForwardedHeaders rewrites the client address headers so the backend
// sees the address vouched for by the trusted proxy chain instead of a value
// supplied by the sender. It must run before the request is proxied.
func sanitizeForwardedHeaders(r *http.Request, trusted []netip.Prefix) {
	peer, ok := parsePeerAddr(r.RemoteAddr)
	peerTrusted := ok && ipTrusted(peer, trusted)

	// RFC 7239 Forwarded is not parsed or validated here, so drop it rather
	// than forward a second, unverified representation of the client address.
	r.Header.Del("Forwarded")
	// Some frameworks honour these as path overrides; never accept them from
	// an untrusted sender.
	r.Header.Del("X-Original-URL")
	r.Header.Del("X-Rewrite-URL")

	if !peerTrusted {
		r.Header.Del("X-Forwarded-Host")
		r.Header.Del("X-Forwarded-Proto")
	}

	ip, resolved := resolveClientIP(r, trusted)
	if !resolved {
		r.Header.Del("X-Forwarded-For")
		r.Header.Del("X-Real-IP")
		return
	}
	r.Header.Set("X-Forwarded-For", ip.String())
	r.Header.Set("X-Real-IP", ip.String())
}
