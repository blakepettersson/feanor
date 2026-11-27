// Package principal is the single seam for identity.
//
// MVP: there is no authentication. StubResolver returns a configured default
// (the local user under stdio) or "anonymous", optionally taking an
// unverified X-Feanor-User header for audit readability. Tools receive a
// Principal and never read credentials themselves, so adding OAuth later
// means writing a new Resolver and nothing else.
package principal

import (
	"net/http"
	"regexp"
)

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

// UserHeader is an optional, unverified hint for audit logs in the MVP. A
// value that isn't a login or email (userRe) is ignored.
const UserHeader = "X-Feanor-User"

// StubResolver is the MVP resolver. Replace with an OAuth-backed resolver.
type StubResolver struct {
	Default string // e.g. $USER for stdio; empty means "anonymous"
}

// userRe is what UserHeader may hold: a login or an email. The value is
// stored as the creator, and as the owner of a project whose template has
// no owner input, and other callers' agents read it there, so free text is
// refused rather than carried.
var userRe = regexp.MustCompile(`^[\pL\pN][\pL\pN._@+-]{0,127}$`)

func (r StubResolver) Resolve(header http.Header) Principal {
	if header != nil {
		if u := header.Get(UserHeader); userRe.MatchString(u) && len(u) <= 128 {
			return Principal{Subject: u}
		}
	}
	if r.Default != "" {
		return Principal{Subject: r.Default}
	}
	return Principal{Subject: "anonymous"}
}
