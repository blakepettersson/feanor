package delivery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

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
		if tc.code == 0 {
			assert.Nil(t, got, "%s %q", tc.method, tc.handle)
			continue
		}
		if !assert.NotNil(t, got, "%s %q", tc.method, tc.handle) {
			continue
		}
		assert.Equal(t, tc.code, got.code, "%s %q", tc.method, tc.handle)
		// A refused method says which one is allowed; nothing else does.
		assert.Equal(t, tc.code == http.StatusMethodNotAllowed, got.allow == http.MethodGet,
			"%s %q: %d with Allow %q, want %q only on a %d", tc.method, tc.handle, got.code, got.allow, http.MethodGet, http.StatusMethodNotAllowed)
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
		if tc.want == "" {
			assert.Nil(t, got, tc.name)
			continue
		}
		if assert.NotNil(t, got, tc.name) {
			assert.Equal(t, http.StatusGone, got.code, tc.name)
			assert.Contains(t, got.msg, tc.want, tc.name)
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
		assert.Equal(t, tc.code, got.code, "%v", tc.err)
		assert.Equal(t, tc.log, logIt, "%v: log", tc.err)
		assert.Contains(t, got.msg, tc.want, "%v", tc.err)
		if tc.log {
			assert.NotContains(t, got.msg, "postgres", "%v", tc.err)
		}
	}
}

func TestArchiveRefusal(t *testing.T) {
	a := bundle.Archive{Digest: "sha256:right"}
	assert.Nil(t, archiveRefusal(a, nil, "sha256:right"), "matching digest")
	if got := archiveRefusal(a, nil, "sha256:shown"); assert.NotNil(t, got, "changed digest") {
		assert.Equal(t, http.StatusConflict, got.code, "changed digest")
		assert.Contains(t, got.msg, "no longer matches", "changed digest")
	}
	if got := archiveRefusal(bundle.Archive{}, errors.New("too many files"), "sha256:shown"); assert.NotNil(t, got, "unpackable") {
		assert.Equal(t, http.StatusConflict, got.code, "unpackable")
		assert.Contains(t, got.msg, "too many files", "unpackable")
	}
}
