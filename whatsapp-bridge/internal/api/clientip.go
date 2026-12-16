package api

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
)

// Trusted reverse proxies, set once at startup from TRUSTED_PROXIES.
// Empty (the default) means X-Forwarded-For is never trusted.
var (
	trustedProxiesMu sync.RWMutex
	trustedProxies   []*net.IPNet
)

// ParseTrustedProxies parses a comma-separated list of IP addresses and CIDR
// ranges (for example "10.0.0.1, 172.18.0.0/16, ::1"). A bare IP is treated as
// a single-host range. An empty string returns an empty list.
func ParseTrustedProxies(spec string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, part := range strings.Split(spec, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			_, ipNet, err := net.ParseCIDR(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid TRUSTED_PROXIES entry %q: %w", entry, err)
			}
			nets = append(nets, ipNet)
			continue
		}
		ip := net.ParseIP(entry)
		if ip == nil {
			return nil, fmt.Errorf("invalid TRUSTED_PROXIES entry %q: not an IP address or CIDR range", entry)
		}
		bits := 128
		if ip4 := ip.To4(); ip4 != nil {
			ip, bits = ip4, 32
		}
		nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	return nets, nil
}

// ConfigureTrustedProxies sets the reverse proxies whose X-Forwarded-For header
// is honoured. It is called once at startup; an invalid entry returns an error
// and leaves the current setting unchanged.
func ConfigureTrustedProxies(spec string) error {
	nets, err := ParseTrustedProxies(spec)
	if err != nil {
		return err
	}
	trustedProxiesMu.Lock()
	trustedProxies = nets
	trustedProxiesMu.Unlock()
	return nil
}

// isTrustedProxy reports whether ip is inside one of the configured trusted proxy ranges.
func isTrustedProxy(ip net.IP) bool {
	if ip == nil {
		return false
	}
	trustedProxiesMu.RLock()
	defer trustedProxiesMu.RUnlock()
	for _, n := range trustedProxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP returns the address used for rate limiting and audit logs.
//
// By default it is r.RemoteAddr, unchanged, so a client cannot pick its own
// value by sending X-Forwarded-For. Only when the direct peer is a trusted
// proxy is X-Forwarded-For read: the hops are walked from right to left and the
// first one that is not itself a trusted proxy is returned. The right-most hops
// were appended by our own proxies, while everything to their left can be
// supplied by the client. If every hop is a trusted proxy, the left-most hop is
// returned. If a hop is not a valid IP, or there is no header, the peer
// address is used.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !isTrustedProxy(net.ParseIP(host)) {
		return r.RemoteAddr
	}

	var hops []string
	for _, header := range r.Header.Values("X-Forwarded-For") {
		for _, hop := range strings.Split(header, ",") {
			if hop = strings.TrimSpace(hop); hop != "" {
				hops = append(hops, hop)
			}
		}
	}
	if len(hops) == 0 {
		return r.RemoteAddr
	}

	for i := len(hops) - 1; i >= 0; i-- {
		ip := net.ParseIP(hops[i])
		if ip == nil {
			return r.RemoteAddr
		}
		if !isTrustedProxy(ip) {
			return ip.String()
		}
	}
	return net.ParseIP(hops[0]).String()
}
