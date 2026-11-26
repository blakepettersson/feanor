package delivery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/bundle"
)

// ServeHTTP's decisions, without a server; TestDownloadRefusals covers them
// through the handler.

func TestRequestRefusal(t *testing.T) {
	good := strings.Repeat("a", handleLen)
	for _, tc := range []struct {
		method, handle string
		code           int // 0: no refusal
	}{
		{http.MethodGet, good, 0},
		{http.MethodHead, good, http.StatusMethodNotAllowed},
		{http.MethodPost, good, http.StatusMethodNotAllowed},
		{http.MethodGet, good[1:], http.StatusNotFound},
		{http.MethodGet, good[1:] + "/", http.StatusNotFound},
	} {
		got := requestRefusal(tc.method, tc.handle)
		if (got == nil) != (tc.code == 0) || (got != nil && got.code != tc.code) {
			t.Errorf("%s %q: %+v, want %d", tc.method, tc.handle, got, tc.code)
		}
		// A refused method says which one is allowed; nothing else does.
		if got != nil && (got.allow == http.MethodGet) != (tc.code == http.StatusMethodNotAllowed) {
			t.Errorf("%s %q: %d with Allow %q, want %q only on a %d", tc.method, tc.handle, got.code, got.allow, http.MethodGet, http.StatusMethodNotAllowed)
		}
	}
}

func TestLinkRefusal(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name string
		d    Delivery
		want string // "" = no refusal
	}{
		{"fresh", Delivery{ExpiresAt: now.Add(time.Second)}, ""},
		{"expires now", Delivery{ExpiresAt: now}, "expired"},
		{"used", Delivery{ExpiresAt: now.Add(time.Hour), UsedAt: now.Add(-time.Minute)}, "already used"},
		{"used and expired", Delivery{ExpiresAt: now.Add(-time.Hour), UsedAt: now.Add(-2 * time.Hour)}, "already used"},
	} {
		got := linkRefusal(tc.d, now)
		if (got == nil) != (tc.want == "") || (got != nil && (got.code != http.StatusGone || !strings.Contains(got.msg, tc.want))) {
			t.Errorf("%s: %+v, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPrepareRefusal(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		log  bool
		want string
	}{
		{fmt.Errorf("render: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, false, "in time"},
		{context.Canceled, http.StatusServiceUnavailable, false, "in time"},
		{fmt.Errorf("%w: the name is taken", ErrStale), http.StatusConflict, false, "the name is taken"},
		// A timeout wins over staleness: it says nothing about the preview.
		{fmt.Errorf("%w: %w", ErrStale, context.DeadlineExceeded), http.StatusServiceUnavailable, false, "in time"},
		// Not shown to the caller, who may be anyone holding the link.
		{errors.New("postgres: connection refused"), http.StatusServiceUnavailable, true, "run the command again"},
	} {
		got, logIt := prepareRefusal(tc.err)
		if got.code != tc.code || logIt != tc.log || !strings.Contains(got.msg, tc.want) || (tc.log && strings.Contains(got.msg, "postgres")) {
			t.Errorf("%v: %+v, log %v", tc.err, got, logIt)
		}
	}
}

func TestArchiveRefusal(t *testing.T) {
	a := bundle.Archive{Digest: "sha256:right"}
	if got := archiveRefusal(a, nil, "sha256:right"); got != nil {
		t.Errorf("matching digest: %+v", got)
	}
	if got := archiveRefusal(a, nil, "sha256:shown"); got == nil || got.code != http.StatusConflict || !strings.Contains(got.msg, "no longer matches") {
		t.Errorf("changed digest: %+v", got)
	}
	if got := archiveRefusal(bundle.Archive{}, errors.New("too many files"), "sha256:shown"); got == nil || got.code != http.StatusConflict || !strings.Contains(got.msg, "too many files") {
		t.Errorf("unpackable: %+v", got)
	}
}
