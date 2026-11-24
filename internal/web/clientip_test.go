package web

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientIPTrustsOnlyConfiguredProxies(t *testing.T) {
	s := &Server{d: Deps{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("172.31.250.0/24")}}}
	cases := []struct{ remote, xff, want string }{
		{"203.0.113.9:1234", "1.2.3.4", "203.0.113.9"},            // untrusted peer: header ignored
		{"172.31.250.2:5555", "1.2.3.4", "1.2.3.4"},               // via Caddy
		{"172.31.250.2:5555", "6.6.6.6, 1.2.3.4", "1.2.3.4"},      // spoofed left entry ignored
		{"172.31.250.2:5555", "1.2.3.4, 172.31.250.3", "1.2.3.4"}, // chained trusted proxies
		{"172.31.250.2:5555", "", "172.31.250.2"},                 // no header
		{"172.31.250.2:5555", "garbage", "172.31.250.2"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := s.clientIP(r); got != c.want {
			t.Errorf("%s / %q: got %s want %s", c.remote, c.xff, got, c.want)
		}
	}
}
