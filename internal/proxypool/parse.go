package proxypool

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Size caps for anything parsed from outside.
const (
	MaxListBytes = 4 << 20 // a free list or proxies.txt
	maxLineLen   = 512
)

// Entry is one parsed proxy line.
type Entry struct {
	Scheme     string // http | https | socks5 | socks5h; "" = detect on the first check
	Host       string
	Port       int
	User, Pass string
}

// Key identifies a proxy whatever scheme a list claims for it: host, port and
// username. The same address listed as http and socks5 is one proxy.
func (e Entry) Key() string {
	return strings.ToLower(e.Host) + ":" + strconv.Itoa(e.Port) + "|" + e.User
}

// ID is a short stable id for URLs and the database.
func (e Entry) ID() string {
	sum := sha256.Sum256([]byte(e.Key()))
	return hex.EncodeToString(sum[:8])
}

// Addr is host:port.
func (e Entry) Addr() string { return net.JoinHostPort(e.Host, strconv.Itoa(e.Port)) }

// URL is the proxy URL with credentials, for dialing; scheme overrides
// Entry.Scheme (detection tries several).
func (e Entry) URL(scheme string) string {
	if scheme == "" {
		scheme = e.Scheme
	}
	u := url.URL{Scheme: scheme, Host: e.Addr()}
	if e.User != "" {
		u.User = url.UserPassword(e.User, e.Pass)
	}
	return u.String()
}

var errSkip = errors.New("blank or comment")

// ParseLine reads one proxy: "ip:port", "host:port", "[v6]:port",
// "host:port:user:pass", or "scheme://[user:pass@]host:port". Anything after
// the first whitespace is ignored (lists append country codes and notes).
// defScheme applies to lines without a scheme. Blank lines and # comments
// return errSkip.
func ParseLine(line, defScheme string) (Entry, error) {
	line = strings.TrimSpace(strings.TrimPrefix(line, string(rune(0xFEFF))))
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
		return Entry{}, errSkip
	}
	if len(line) > maxLineLen {
		return Entry{}, errors.New("line too long")
	}
	if i := strings.IndexAny(line, " \t,;"); i >= 0 {
		line = line[:i]
	}
	var e Entry
	if strings.Contains(line, "://") {
		u, err := url.Parse(line)
		if err != nil {
			return Entry{}, fmt.Errorf("not a URL: %w", err)
		}
		e.Scheme = strings.ToLower(u.Scheme)
		if !validScheme(e.Scheme) {
			return Entry{}, fmt.Errorf("unsupported scheme %q (http, https, socks5, socks5h)", u.Scheme)
		}
		if u.User != nil {
			e.User = u.User.Username()
			e.Pass, _ = u.User.Password()
		}
		if u.Path != "" && u.Path != "/" || u.RawQuery != "" {
			return Entry{}, errors.New("a proxy URL has no path or query")
		}
		host, port, err := hostPort(u.Host)
		if err != nil {
			return Entry{}, err
		}
		e.Host, e.Port = host, port
	} else {
		hp := line
		// host:port:user:pass, the usual paid-list layout.
		if !strings.HasPrefix(hp, "[") && strings.Count(hp, ":") == 3 {
			parts := strings.SplitN(hp, ":", 4)
			hp, e.User, e.Pass = parts[0]+":"+parts[1], parts[2], parts[3]
		}
		if at := strings.LastIndex(hp, "@"); at >= 0 {
			cred := hp[:at]
			hp = hp[at+1:]
			e.User, e.Pass, _ = strings.Cut(cred, ":")
		}
		host, port, err := hostPort(hp)
		if err != nil {
			return Entry{}, err
		}
		e.Host, e.Port, e.Scheme = host, port, defScheme
	}
	return e, nil
}

func validScheme(s string) bool {
	switch s {
	case "http", "https", "socks5", "socks5h":
		return true
	}
	return false
}

func hostPort(hp string) (string, int, error) {
	host, ps, err := net.SplitHostPort(hp)
	if err != nil {
		return "", 0, fmt.Errorf("want host:port, got %q", hp)
	}
	port, err := strconv.Atoi(ps)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("bad port %q", ps)
	}
	if host == "" {
		return "", 0, errors.New("missing host")
	}
	if _, err := netip.ParseAddr(host); err != nil && !validHostname(host) {
		return "", 0, fmt.Errorf("bad host %q", host)
	}
	return strings.ToLower(host), port, nil
}

func validHostname(h string) bool {
	if len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, r := range label {
			ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
			if !ok {
				return false
			}
		}
	}
	return true
}

// publicAddr reports whether a list entry may be dialed: a free list from
// the internet must not point the server at its own network, so only IP
// literals outside loopback, private, link-local, CGNAT and other special
// ranges pass. Hand-entered proxies (paste, proxies.txt) skip this check.
func publicAddr(host string) bool {
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false // names could resolve anywhere
	}
	a = a.Unmap()
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsMulticast() || a.IsUnspecified() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range specialRanges {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var specialRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// ListResult is what parsing a list found.
type ListResult struct {
	Entries []Entry
	Invalid int // lines that were not proxies (or not allowed)
}

// ParseList reads a list of at most MaxListBytes, one proxy per line. With
// publicOnly, entries that are not public IP literals count as invalid.
// Duplicates within the list are dropped.
func ParseList(r io.Reader, defScheme string, publicOnly bool) (ListResult, error) {
	var res ListResult
	lr := &io.LimitedReader{R: r, N: MaxListBytes + 1}
	sc := bufio.NewScanner(lr)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	seen := map[string]bool{}
	for sc.Scan() {
		e, err := ParseLine(sc.Text(), defScheme)
		switch {
		case errors.Is(err, errSkip):
			continue
		case err != nil, publicOnly && !publicAddr(e.Host):
			res.Invalid++
			continue
		}
		if seen[e.Key()] {
			continue
		}
		seen[e.Key()] = true
		res.Entries = append(res.Entries, e)
	}
	if lr.N <= 0 {
		return ListResult{}, fmt.Errorf("the list is larger than %d MiB", MaxListBytes>>20)
	}
	if err := sc.Err(); err != nil {
		return ListResult{}, err
	}
	return res, nil
}

// ParseSource splits "socks5=https://host/list.txt" into the list URL and
// the scheme its bare lines use. Without a prefix the scheme is guessed from
// the URL path ("socks5" in it: socks5; "http" in the file name: http), else
// left empty for detection. socks4 lists are refused: there is no socks4
// support.
func ParseSource(raw string) (listURL, scheme string, err error) {
	raw = strings.TrimSpace(raw)
	if pre, rest, ok := strings.Cut(raw, "="); ok && !strings.Contains(pre, "/") && !strings.Contains(pre, ":") {
		pre = strings.ToLower(pre)
		if !validScheme(pre) {
			return "", "", fmt.Errorf("unsupported scheme prefix %q (http, https, socks5, socks5h)", pre)
		}
		raw, scheme = rest, pre
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", fmt.Errorf("%q is not an http(s) URL", raw)
	}
	if scheme == "" {
		p := strings.ToLower(u.Path)
		file := p[strings.LastIndex(p, "/")+1:]
		switch {
		case strings.Contains(p, "socks4"):
			return "", "", errors.New("socks4 lists are not supported (http, https, socks5 only)")
		case strings.Contains(p, "socks5"):
			scheme = "socks5"
		case strings.Contains(file, "http"):
			scheme = "http"
		}
	}
	return u.String(), scheme, nil
}
