package main

import (
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/blakepettersson/feanor/internal/safehttp"
)

// hostPolicy is the Host values the HTTP endpoints answer to. A web page
// whose own name an attacker points at this server (DNS rebinding) sends
// its own name as Host, and the same origin in Origin, so the cross-origin
// check passes it; refusing every name the operator didn't give is what
// stops it. Loopback names are always answered: only this machine reaches
// them.
type hostPolicy struct {
	anyHost bool
	names   map[string]bool
}

// newHostPolicy is the policy for --allowed-host and --public-url's host.
// "*" answers to any name, giving up the protection.
func newHostPolicy(allowed []string, publicURL string) (hostPolicy, error) {
	p := hostPolicy{names: map[string]bool{}}
	for _, h := range allowed {
		switch {
		case h == "*":
			p.anyHost = true
		case h == "" || strings.ContainsAny(h, "/@ *[]") || strings.Contains(h, "..") || strings.HasPrefix(h, ".") || notIPWithColon(h):
			return hostPolicy{}, fmt.Errorf("--allowed-host %q: give a host name or IP address, without a scheme, port or brackets (e.g. feanor.corp.example), or * for any", h)
		default:
			p.names[hostOnly(h)] = true
		}
	}
	if publicURL != "" {
		u, err := url.Parse(publicURL)
		if err != nil {
			return hostPolicy{}, err
		}
		p.names[hostOnly(u.Host)] = true
	}
	return p, nil
}

// hostOnly is a Host value's name, lower case, without a port, brackets
// or a trailing dot; an IP address in its standard spelling, so
// 2001:db8:0::1 and 2001:db8::1 compare equal.
func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.ToLower(strings.TrimSuffix(strings.Trim(h, "[]"), "."))
	if ip := net.ParseIP(h); ip != nil {
		return ip.String()
	}
	return h
}

func (p hostPolicy) allows(host string) bool {
	h := hostOnly(host)
	return p.anyHost || safehttp.IsLoopback(h) || p.names[h]
}

// handler refuses a request whose Host isn't allowed, before next sees it.
func (p hostPolicy) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !p.allows(r.Host) {
			http.Error(w, fmt.Sprintf("Forbidden: this server doesn't answer to host %.64q; its operator can add it with --allowed-host", hostOnly(r.Host)), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withListenAddr is p plus the address of --addr when it names one (an IP
// or a host name, not every interface). p itself is left as it was.
func (p hostPolicy) withListenAddr(addr string) (hostPolicy, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return hostPolicy{}, fmt.Errorf("--addr %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		return p, nil
	}
	p.names = maps.Clone(p.names)
	p.names[hostOnly(host)] = true
	return p, nil
}

// notIPWithColon reports whether h has a colon but isn't an IP address:
// host:port, or a name (a zoned IPv6 address among them) that no Host
// value can match. Only an IPv6 address may contain colons.
func notIPWithColon(h string) bool {
	return strings.Contains(h, ":") && net.ParseIP(strings.TrimSuffix(h, ".")) == nil
}
