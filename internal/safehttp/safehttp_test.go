package safehttp

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCredentialRedirects(t *testing.T) {
	from := &http.Request{URL: &url.URL{Scheme: "https", Host: "ghe.corp.example"}}
	for _, tc := range []struct {
		to string
		ok bool
	}{
		{"https://ghe.corp.example/api/v3/repositories/1", true},
		{"http://ghe.corp.example/api/v3/x", false}, // same host, plain http
		{"https://evil.example/x", false},           // another host
		{"https://x.ghe.corp.example/x", false},     // a subdomain, which net/http would send the token to
		{"https://ghe.corp.example:8443/x", false},  // another port is another host
		{"https://GHE.corp.example:443/x", true},    // the same host, spelled with its port
	} {
		u, _ := url.Parse(tc.to)
		if err := CredentialRedirects(&http.Request{URL: u}, []*http.Request{from}); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok=%v", tc.to, err, tc.ok)
		}
	}
	local := &http.Request{URL: &url.URL{Scheme: "http", Host: "127.0.0.1:9000"}}
	u, _ := url.Parse("http://127.0.0.1:9000/next")
	if err := CredentialRedirects(&http.Request{URL: u}, []*http.Request{local}); err != nil {
		t.Errorf("plain http on loopback: %v", err)
	}
	via := make([]*http.Request, maxRedirects)
	for i := range via {
		via[i] = from
	}
	u, _ = url.Parse("https://ghe.corp.example/again")
	if err := CredentialRedirects(&http.Request{URL: u}, via); err == nil {
		t.Error("a redirect loop was followed")
	}
}

// Through a real client: a redirect to another server is refused, and the
// token never reaches it.
func TestClientKeepsTokenHome(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { leaked = r.Header.Get("Authorization") }))
	defer other.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	}))
	defer api.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, api.URL, http.NoBody)
	req.Header.Set("Authorization", "Bearer secret")
	if resp, err := Client(nil).Do(req); err == nil {
		_ = resp.Body.Close()
		t.Error("the redirect was followed")
	}
	if leaked != "" {
		t.Errorf("the token reached the other server: %q", leaked)
	}
	custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if c := Client(custom); c.CheckRedirect == nil || c == custom {
		t.Error("a client's own CheckRedirect should be kept, on a copy")
	}
}

func TestErrorBody(t *testing.T) {
	if got := string(ErrorBody([]byte("  {\"message\":\"Not Found\"}\n"))); got != `{"message":"Not Found"}` {
		t.Errorf("short body = %q", got)
	}
	// Cut between characters, never inside one.
	if cut := ErrorBody([]byte(strings.Repeat("x", maxErrorBody-1) + "é and more")); !utf8.Valid(cut) {
		t.Errorf("cut inside a character: %q", cut[len(cut)-8:])
	}
	long := ErrorBody([]byte(strings.Repeat("x", 4<<20)))
	if len(long) > maxErrorBody+4 || !strings.HasSuffix(string(long), "…") {
		t.Errorf("long body: %d bytes", len(long))
	}
}
