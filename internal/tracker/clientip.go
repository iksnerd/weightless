package tracker

import (
	"net"
	"net/http"
	"net/netip"
	"os"
)

// clientIP is the address a request came from.
//
// Behind a reverse proxy RemoteAddr is the proxy's, so CLIENT_IP_HEADER names
// the header the proxy puts the real one in. It must be a header the proxy sets
// itself, holding one address: a client can write anything into the others,
// including the start of X-Forwarded-For. Unset, no header is trusted.
func clientIP(r *http.Request) (string, error) {
	if name := os.Getenv("CLIENT_IP_HEADER"); name != "" {
		// A proxy that adds a line instead of replacing it puts its own last.
		if values := r.Header.Values(name); len(values) > 0 {
			addr, err := netip.ParseAddr(values[len(values)-1])
			if err == nil && addr.Zone() == "" {
				return addr.Unmap().String(), nil
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return host, err
}
