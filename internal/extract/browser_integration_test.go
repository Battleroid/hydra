package extract

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Battleroid/hls-hydra/internal/core"
	"github.com/Battleroid/hls-hydra/internal/testsite"
)

// TestBrowserIntegration drives a real headless-shell. It runs only when
// HYDRA_TEST_BROWSER_URL is set (e.g. ws://chrome:9222). The browser must be
// able to reach this process: the site listens on all interfaces and is
// addressed as HYDRA_TEST_SITE_HOST (default: the hostname), the CDN as
// this machine's first non-loopback IPv4 so it is a different site.
func TestBrowserIntegration(t *testing.T) {
	bu := os.Getenv("HYDRA_TEST_BROWSER_URL")
	if bu == "" {
		t.Skip("HYDRA_TEST_BROWSER_URL not set")
	}
	host := os.Getenv("HYDRA_TEST_SITE_HOST")
	if host == "" {
		host, _ = os.Hostname()
	}
	s := testsite.NewWith(t, testsite.Config{Addr: "0.0.0.0:0", Host: host, CDNAddr: "0.0.0.0:0", CDNHost: firstIPv4(t)})
	x := newX(t, Options{BrowserURL: bu, Timeout: 60 * time.Second})
	start := time.Now()
	res := resolve(t, x, core.Request{PageURL: s.Page(testsite.PathMSEPage), Headers: core.Headers{Cookie: "sid=from-client"}})
	t.Logf("resolved in %v", time.Since(start))
	if res.Resolver != StageBrowser || res.Kind != core.KindHLS || res.URL != s.Page(testsite.PathHLSMaster) {
		dumpCands(t, res)
		t.Fatalf("got %s %s %s", res.Resolver, res.Kind, res.URL)
	}
	if res.Headers.Cookie != "sid=from-client" || res.Headers.Referer != s.Page(testsite.PathMSEPage) {
		t.Errorf("headers the browser sent were not carried: %+v", res.Headers)
	}
	sawUA := false
	for _, r := range s.Requests() {
		if r.Path == testsite.PathMSEPage && r.Header.Get("Upgrade-Insecure-Requests") != "" && r.Header.Get("User-Agent") == DefaultUserAgent {
			sawUA = true
		}
	}
	if !sawUA {
		t.Error("browser did not use the UA override")
	}

	// A second job without cookies must not inherit the first one's: each
	// Browse runs in its own browser context, which is disposed afterwards.
	s.Reset()
	resolve(t, x, core.Request{PageURL: s.Page(testsite.PathMSEPage)})
	for _, r := range s.Requests() {
		if c := r.Header.Get("Cookie"); c != "" {
			t.Errorf("%s got cookie %q from an earlier job", r.Path, c)
		}
	}
	if n := openTabs(t, bu, s.URL()); n != 0 {
		t.Errorf("%d tabs on the test site left open in the browser", n)
	}
}

// openTabs counts page targets the browser still has open on prefix.
func openTabs(t *testing.T, browserURL, prefix string) int {
	u, err := url.Parse(browserURL)
	if err != nil {
		t.Fatal(err)
	}
	// DevTools' HTTP endpoint only answers Host headers that are IPs.
	ips, err := net.LookupHost(u.Hostname())
	if err != nil || len(ips) == 0 {
		t.Fatalf("lookup %s: %v", u.Hostname(), err)
	}
	resp, err := http.Get("http://" + net.JoinHostPort(ips[0], u.Port()) + "/json/list")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var targets []struct{ Type, URL string }
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, tg := range targets {
		if tg.Type == "page" && strings.HasPrefix(tg.URL, prefix) {
			n++
		}
	}
	return n
}

func firstIPv4(t *testing.T) string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	t.Skip("no non-loopback IPv4")
	return ""
}
