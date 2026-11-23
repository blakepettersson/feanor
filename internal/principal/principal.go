// Package principal is the single seam for identity.
//
// MVP: there is no authentication. StubResolver returns a configured default
// (the local user under stdio) or "anonymous", optionally taking an
// unverified X-Feanor-User header for audit readability. Tools receive a
// Principal and never read credentials themselves, so adding OAuth later
// means writing a new Resolver and nothing else.
package principal

import "net/http"

// Principal is whoever is calling.
type Principal struct {
	Subject string `json:"subject"`
	// Verified is false until real authentication exists.
	Verified bool `json:"verified"`
}

// Resolver turns request metadata into a Principal. header is nil for stdio.
type Resolver interface {
	Resolve(header http.Header) Principal
}

// UserHeader is an optional, unverified hint for audit logs in the MVP.
const UserHeader = "X-Feanor-User"

// StubResolver is the MVP resolver. Replace with an OAuth-backed resolver.
type StubResolver struct {
	Default string // e.g. $USER for stdio; empty means "anonymous"
}

func (r StubResolver) Resolve(header http.Header) Principal {
	if header != nil {
		if u := header.Get(UserHeader); u != "" {
			return Principal{Subject: u}
		}
	}
	if r.Default != "" {
		return Principal{Subject: r.Default}
	}
	return Principal{Subject: "anonymous"}
}
