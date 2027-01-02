package server

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Listen listens on addr, a host and a port. Until users have a login (M4b), the host must be
// localhost or a loopback address: everybody who can connect can read and delete everything.
func Listen(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	if !isLoopback(host) {
		return nil, fmt.Errorf("server: cannot listen on %q: without a login, only localhost is allowed", addr)
	}
	return net.Listen("tcp", addr)
}

// localOnly passes only requests of programs on this machine to next (API spec, P3). A web page
// can make the browser on this machine send requests too, in two ways: from its own origin, or
// with a name that its DNS moved to this machine. The Host header shows that name.
func localOnly(next http.Handler) http.Handler {
	next = http.NewCrossOriginProtection().Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host := (&url.URL{Host: r.Host}).Hostname(); !isLoopback(host) {
			http.Error(w, "only localhost is allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopback reports whether host is this machine. Only the name localhost counts: any other
// name can move to another address.
func isLoopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}
