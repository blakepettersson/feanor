// Package safehttp holds what Feanor's clients of credentialed APIs share:
// credentials kept on the host they were meant for when a request is
// redirected, and error responses quoted only in part.
package safehttp

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// maxRedirects is net/http's own default.
const maxRedirects = 10

// CredentialRedirects is a CheckRedirect that follows a redirect only to the
// host the request started at, over https (or plain http to loopback).
// net/http keeps Authorization on a redirect to the same host, or one of
// its subdomains, whatever the scheme, so a server or proxy answering with
// http:// would otherwise have the token sent in the clear.
func CredentialRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	first := via[0].URL
	if !sameHost(first, req.URL) {
		return fmt.Errorf("refusing a redirect from %s to another host, %s", first.Host, req.URL.Host)
	}
	if req.URL.Scheme != "https" && (req.URL.Scheme != "http" || !IsLoopback(req.URL.Hostname())) {
		return fmt.Errorf("refusing a redirect to %s://%s, which would send credentials unencrypted", req.URL.Scheme, req.URL.Host)
	}
	return nil
}

// sameHost compares hosts by name and port, a missing port being the
// scheme's: ghe.corp.example:443 and ghe.corp.example are one https host.
func sameHost(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "http" {
			return "80"
		}
		return "443"
	}
	return strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

// IsLoopback reports whether host names this machine only: localhost or a
// loopback address. The HTTP server's host policy uses it too, so the two
// agree on what loopback is.
func IsLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Client is a copy of c (a zero client when c is nil: callers bound their
// requests with a context) with CredentialRedirects, unless c has a
// CheckRedirect of its own.
func Client(c *http.Client) *http.Client {
	var out http.Client
	if c != nil {
		out = *c
	}
	if out.CheckRedirect == nil {
		out.CheckRedirect = CredentialRedirects
	}
	return &out
}

// maxErrorBody bounds how much of an error response an error quotes:
// enough for GitHub's message, not a whole HTML error page.
const maxErrorBody = 512

// ErrorBody is an error response's body to quote in an error: trimmed, and
// cut to maxErrorBody bytes, marked when cut.
func ErrorBody(b []byte) []byte {
	b = bytes.TrimSpace(b)
	if len(b) <= maxErrorBody {
		return b
	}
	n := maxErrorBody
	for n > 0 && !utf8.RuneStart(b[n]) { // cut between characters
		n--
	}
	return append(b[:n:n], "…"...)
}
