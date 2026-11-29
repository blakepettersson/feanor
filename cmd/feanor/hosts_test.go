package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHostPolicy(t *testing.T) {
	p, err := newHostPolicy([]string{"feanor", "Feanor.Corp.Example.", "10.0.0.7", "2001:db8:0::7"}, "https://dl.corp.example:8443/base")
	require.NoError(t, err)
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"localhost:8080", true},
		{"127.0.0.1", true},
		{"[::1]:8080", true},
		{"feanor", true},
		{"feanor:80", true},
		{"FEANOR.corp.example", true},
		{"feanor.corp.example.:8080", true},
		{"dl.corp.example", true},
		{"10.0.0.7:8080", true},
		{"evil.example", false},
		{"evil.example:8080", false},
		{"feanor.evil.example", false},
		{"", false},
		{"10.0.0.8", false},
		{"[2001:db8::7]:8080", true},
	} {
		assert.Equal(t, tc.want, p.allows(tc.host), "%q", tc.host)
	}
	// A specific --addr is a name callers use; every interface adds none.
	listen, err := p.withListenAddr("10.0.0.9:8080")
	if assert.NoError(t, err, "the listen address") {
		assert.True(t, listen.allows("10.0.0.9:8080"), "the listen address")
	}
	assert.False(t, p.allows("10.0.0.9"), "withListenAddr changed the policy it was called on")
	all, _ := newHostPolicy(nil, "")
	for _, addr := range []string{":8080", "0.0.0.0:8080", "[::]:8080", "[::0]:8080"} {
		a, err := all.withListenAddr(addr)
		if assert.NoError(t, err, addr) {
			assert.False(t, a.allows("0.0.0.0"), addr)
			assert.False(t, a.allows("::"), addr)
			assert.Empty(t, a.names, addr)
		}
	}
	named, err := all.withListenAddr("Feanor.Internal:8080")
	if assert.NoError(t, err, "a host name --addr") {
		assert.True(t, named.allows("feanor.internal"), "a host name --addr")
	}
	_, err = all.withListenAddr("10.0.0.9")
	require.ErrorContains(t, err, "--addr", "an --addr without a port")
	// IPv6 addresses compare in their standard spelling.
	v6, err := p.withListenAddr("[2001:db8:0::1]:8080")
	if assert.NoError(t, err, "an IPv6 --addr") {
		assert.True(t, v6.allows("[2001:db8::1]:8080"), "an IPv6 --addr spelled two ways")
		assert.True(t, v6.allows("[2001:DB8:0:0::1]"), "an IPv6 --addr spelled two ways")
	}
	anyHost, err := newHostPolicy([]string{"*"}, "")
	if assert.NoError(t, err, "*") {
		assert.True(t, anyHost.allows("evil.example"), "*")
	}
	for _, bad := range []string{"", "feanor:8080", "https://feanor", "feanor/x", "*.corp.example", "[::1]", "feanor..", "a..b", ".feanor", "feanor:", "a:b:c", "fe80::1%eth0", "10.0.0.7:8080"} {
		_, err := newHostPolicy([]string{bad}, "")
		assert.Error(t, err, "%q accepted", bad)
	}
}

// /mcp and the download links refuse a Host that isn't allowed, as a web
// page rebinding its own name to this server sends; /healthz answers any.
func TestHTTPHandlerHosts(t *testing.T) {
	hosts, err := newHostPolicy([]string{"feanor.internal"}, "")
	require.NoError(t, err)
	downloads := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("archive")) })
	h := httpHandler(mcp.NewServer(&mcp.Implementation{Name: "feanor"}, nil), downloads, hosts)
	for _, tc := range []struct {
		method, path, host string
		forbidden          bool
	}{
		{http.MethodPost, "/mcp", "evil.example:8080", true},
		{http.MethodPost, "/mcp", "feanor.internal", false},
		{http.MethodPost, "/mcp", "localhost:8080", false},
		{http.MethodGet, "/deliveries/x", "evil.example", true},
		{http.MethodGet, "/deliveries/x", "feanor.internal:8080", false},
		{http.MethodGet, "/healthz", "evil.example", false},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, "http://"+tc.host+tc.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, tc.forbidden, rec.Code == http.StatusForbidden, "%s %s with Host %s: status %d (%s)", tc.method, tc.path, tc.host, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
}
