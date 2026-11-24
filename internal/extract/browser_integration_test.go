package extract

import (
	"net"
	"os"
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
