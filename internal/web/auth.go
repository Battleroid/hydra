package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "hydra_session"
	csrfCookie    = "hydra_csrf"
	flashCookie   = "hydra_flash"
	sessionTTL    = 14 * 24 * time.Hour

	csrfHeader = "X-CSRF-Token"
	csrfField  = "_csrf"
)

// MinKeyLen is the shortest SessionKey New accepts.
const MinKeyLen = 32

// Access is who may call a route. Every route declares one.
type Access int

// Access levels.
const (
	accessUnset   Access = iota
	AccessPublic         // anyone
	AccessSession        // the UI: a valid session cookie
	AccessAPI            // a bearer token, or a valid session (then unsafe methods need the CSRF header)
)

// principal is who a request is acting as.
type principal struct {
	Kind  string // "session", "token" or "open" (no admin password configured)
	Token *Token
}

// authn holds the credentials and signs sessions and CSRF tokens.
type authn struct {
	key      []byte
	pwHash   [32]byte // sha256 of the admin password; compared in constant time
	open     bool     // no admin password: the UI is open
	secure   bool     // PublicURL is https: cookies are Secure
	host     string   // PublicURL host, accepted as an Origin
	limiter  *loginLimiter
	now      func() time.Time
	tokens   tokenChecker
	pwSigTag string // changes when the password changes, so old sessions die
}

type tokenChecker interface {
	Check(ctx context.Context, plaintext string) (Token, error)
}

func newAuthn(key []byte, password string, publicURL *url.URL, tokens tokenChecker) *authn {
	a := &authn{key: key, open: password == "", now: time.Now, tokens: tokens, limiter: newLoginLimiter()}
	if !a.open {
		a.pwHash = sha256.Sum256([]byte(password))
	}
	if publicURL != nil {
		a.secure = publicURL.Scheme == "https"
		a.host = publicURL.Host
	}
	sum := sha256.Sum256(append([]byte("pw|"), a.pwHash[:]...))
	a.pwSigTag = hex.EncodeToString(sum[:4])
	return a
}

func (a *authn) mac(parts ...string) string {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte(strings.Join(parts, "|")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// checkPassword compares in constant time. An empty password never matches.
func (a *authn) checkPassword(pw string) bool {
	if a.open || pw == "" {
		return false
	}
	h := sha256.Sum256([]byte(pw))
	return subtle.ConstantTimeCompare(h[:], a.pwHash[:]) == 1
}

// newSession is the cookie value for a login now: v1.<expiry>.<nonce>.<mac>.
func (a *authn) newSession() (value string, expires time.Time) {
	expires = a.now().Add(sessionTTL)
	var n [12]byte
	_, _ = rand.Read(n[:])
	nonce := base64.RawURLEncoding.EncodeToString(n[:])
	exp := strconv.FormatInt(expires.Unix(), 10)
	return "v1." + exp + "." + nonce + "." + a.mac("session", exp, nonce, a.pwSigTag), expires
}

func (a *authn) validSession(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 4 || parts[0] != "v1" {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || a.now().Unix() >= exp {
		return false
	}
	want := a.mac("session", parts[1], parts[2], a.pwSigTag)
	return hmac.Equal([]byte(want), []byte(parts[3]))
}

func (a *authn) hasSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	return err == nil && a.validSession(c.Value)
}

func (a *authn) cookie(name, value string, expires time.Time, httpOnly bool) *http.Cookie {
	c := &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: httpOnly, Secure: a.secure, SameSite: http.SameSiteLaxMode}
	if value == "" {
		c.MaxAge = -1
	} else if !expires.IsZero() {
		c.Expires = expires
		c.MaxAge = int(time.Until(expires).Seconds())
	}
	return c
}

// ---- CSRF: a signed double-submit cookie ----

// csrfToken returns the request's CSRF token, issuing the cookie when the
// browser has none (or a forged one). The token is random; the cookie also
// carries its MAC, so a token planted from a sibling subdomain does not verify.
func (a *authn) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(csrfCookie); err == nil {
		if tok, ok := a.splitCSRF(c.Value); ok {
			return tok
		}
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	tok := hex.EncodeToString(b[:])
	http.SetCookie(w, a.cookie(csrfCookie, tok+"."+a.mac("csrf", tok), time.Time{}, true))
	return tok
}

func (a *authn) splitCSRF(v string) (string, bool) {
	tok, sig, ok := strings.Cut(v, ".")
	if !ok || tok == "" || !hmac.Equal([]byte(a.mac("csrf", tok)), []byte(sig)) {
		return "", false
	}
	return tok, true
}

// csrfOK reports whether an unsafe request carries the cookie's token in
// the header or form field, and comes from this site.
func (a *authn) csrfOK(r *http.Request) bool {
	c, err := r.Cookie(csrfCookie)
	if err != nil {
		return false
	}
	want, ok := a.splitCSRF(c.Value)
	if !ok {
		return false
	}
	got := r.Header.Get(csrfHeader)
	if got == "" && isForm(r) {
		got = r.PostFormValue(csrfField)
	}
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return false
	}
	return a.sameSite(r)
}

func isForm(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	return strings.HasPrefix(ct, "application/x-www-form-urlencoded") || strings.HasPrefix(ct, "multipart/form-data")
}

// sameSite rejects cross-site browser requests by Origin / Fetch Metadata
// when the browser sends them; the token check above is the primary defence.
func (a *authn) sameSite(r *http.Request) bool {
	if s := r.Header.Get("Sec-Fetch-Site"); s == "cross-site" {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	if o == "null" {
		return false
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	return u.Host == r.Host || (a.host != "" && u.Host == a.host)
}

// ---- request authentication ----

var errUnauthenticated = errors.New("unauthenticated")

// bearer extracts the token from an Authorization: Bearer header.
func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) < 8 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(h[7:])
	return tok, tok != ""
}

// authenticate identifies the caller for a route of the given access level.
func (a *authn) authenticate(r *http.Request, acc Access) (*principal, error) {
	if acc == AccessPublic {
		return nil, nil
	}
	if acc == AccessAPI {
		if tok, ok := bearer(r); ok {
			if a.tokens == nil {
				return nil, errUnauthenticated
			}
			t, err := a.tokens.Check(r.Context(), tok)
			if err != nil {
				return nil, errUnauthenticated
			}
			return &principal{Kind: "token", Token: &t}, nil
		}
	}
	if a.open {
		return &principal{Kind: "open"}, nil
	}
	if a.hasSession(r) {
		return &principal{Kind: "session"}, nil
	}
	return nil, errUnauthenticated
}

// ---- login rate limiting ----

// loginLimiter allows maxFails wrong passwords per address inside window;
// after that the address is locked out until the window passes. The table is
// bounded, so a flood of addresses cannot grow it without limit.
type loginLimiter struct {
	mu       sync.Mutex
	byIP     map[string]*loginState
	maxFails int
	window   time.Duration
	maxIPs   int
	now      func() time.Time
}

type loginState struct {
	fails int
	first time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{byIP: map[string]*loginState{}, maxFails: 5, window: 15 * time.Minute, maxIPs: 10000, now: time.Now}
}

// allow reports whether ip may try a password now; if not, how long to wait.
func (l *loginLimiter) allow(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.byIP[ip]
	if st == nil {
		return true, 0
	}
	if l.now().Sub(st.first) >= l.window {
		delete(l.byIP, ip)
		return true, 0
	}
	if st.fails >= l.maxFails {
		return false, st.first.Add(l.window).Sub(l.now())
	}
	return true, 0
}

func (l *loginLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	st := l.byIP[ip]
	if st == nil || now.Sub(st.first) >= l.window {
		if st == nil && len(l.byIP) >= l.maxIPs {
			l.sweepLocked(now)
			if len(l.byIP) >= l.maxIPs { // still full: drop an arbitrary entry
				for k := range l.byIP {
					delete(l.byIP, k)
					break
				}
			}
		}
		st = &loginState{first: now}
		l.byIP[ip] = st
	}
	st.fails++
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.byIP, ip)
	l.mu.Unlock()
}

func (l *loginLimiter) sweepLocked(now time.Time) {
	for k, st := range l.byIP {
		if now.Sub(st.first) >= l.window {
			delete(l.byIP, k)
		}
	}
}

// clientIP is the connection's address, or — when the connection comes from a
// configured trusted proxy (Deps.TrustedProxies) — the rightmost
// X-Forwarded-For entry that is not itself a trusted proxy. Untrusted peers
// cannot spoof it, and behind Caddy each client gets its own rate-limit bucket.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !s.trusted(peer) {
		return host
	}
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			break
		}
		if !s.trusted(a) {
			return a.String()
		}
	}
	return host
}

func (s *Server) trusted(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range s.d.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// safeNext keeps a post-login redirect on this site: a path, never a URL.
func safeNext(next string) string {
	if next == "" || next[0] != '/' || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") || strings.ContainsAny(next, "\r\n\\") {
		return "/"
	}
	if strings.HasPrefix(next, "/login") || strings.HasPrefix(next, "/logout") {
		return "/"
	}
	return next
}

// ---- flash messages ----

// A flash is one message carried across a redirect in a short-lived cookie:
// "ok|title|body" or "down|title|body", URL-escaped. It is only ever shown as
// text, so a forged cookie can do no more than show the sender a message.
func setFlash(w http.ResponseWriter, a *authn, status, title, body string) {
	v := url.QueryEscape(status) + "|" + url.QueryEscape(title) + "|" + url.QueryEscape(body)
	c := a.cookie(flashCookie, v, time.Time{}, true)
	c.MaxAge = 60
	http.SetCookie(w, c)
}

type flash struct{ Status, Title, Body string }

func takeFlash(w http.ResponseWriter, r *http.Request, a *authn) *flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, a.cookie(flashCookie, "", time.Time{}, true))
	parts := strings.SplitN(c.Value, "|", 3)
	if len(parts) != 3 {
		return nil
	}
	f := &flash{}
	for i, p := range parts {
		v, err := url.QueryUnescape(p)
		if err != nil {
			return nil
		}
		switch i {
		case 0:
			f.Status = v
		case 1:
			f.Title = v
		case 2:
			f.Body = v
		}
	}
	switch f.Status {
	case "ok", "warn", "down", "info":
	default:
		f.Status = "info"
	}
	if len(f.Title) > 200 || len(f.Body) > 500 {
		return nil
	}
	return f
}
