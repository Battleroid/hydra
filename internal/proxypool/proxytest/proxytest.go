// Package proxytest runs fake proxies on loopback for tests: HTTP (CONNECT
// tunnels and plain forwarding) and SOCKS5, with optional auth. Each counts
// the bytes it relayed back to its clients, and can be told to cut
// connections part-way, stall, or refuse everything. A proxy can dial out
// from its own loopback address (127.0.0.N, Linux), so a server can tell
// proxies apart by source address.
package proxytest

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Proxy is one fake proxy.
type Proxy struct {
	kind       string // http | socks5
	ln         net.Listener
	user, pass string
	localIP    string
	target     string // WithTarget: every connection goes here instead

	bytes    atomic.Int64 // relayed to clients
	conns    atomic.Int64
	cutAfter atomic.Int64 // >0: cut every new connection after this many downstream bytes
	down     atomic.Bool  // refuse: close on accept
	stall    atomic.Bool  // accept but relay nothing

	mu      sync.Mutex
	targets []string
	open    map[net.Conn]bool
}

// Option configures a Proxy.
type Option func(*Proxy)

// WithAuth requires a username and password (Basic for HTTP, RFC 1929 for SOCKS5).
func WithAuth(user, pass string) Option { return func(p *Proxy) { p.user, p.pass = user, pass } }

// WithLocalIP makes the proxy dial targets from ip (e.g. "127.0.0.12").
func WithLocalIP(ip string) Option { return func(p *Proxy) { p.localIP = ip } }

// WithTarget sends every tunnel to addr whatever the client asked for, like a
// proxy that intercepts TLS with its own server.
func WithTarget(addr string) Option { return func(p *Proxy) { p.target = addr } }

// NewHTTP starts an HTTP proxy that tunnels CONNECT and forwards absolute-URI
// requests. It stops when the test ends.
func NewHTTP(t testing.TB, opts ...Option) *Proxy { return start(t, "http", opts) }

// NewSOCKS5 starts a SOCKS5 proxy (CONNECT only; IPv4, IPv6 and names).
func NewSOCKS5(t testing.TB, opts ...Option) *Proxy { return start(t, "socks5", opts) }

func start(t testing.TB, kind string, opts []Option) *Proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{kind: kind, ln: ln, open: map[net.Conn]bool{}}
	for _, o := range opts {
		o(p)
	}
	go p.accept()
	t.Cleanup(p.Close)
	return p
}

// Close stops the proxy and drops every open connection.
func (p *Proxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	for c := range p.open {
		_ = c.Close()
	}
	p.mu.Unlock()
}

// Addr is host:port.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// URL is the proxy URL with credentials, e.g. socks5://u:p@127.0.0.1:4321.
// scheme overrides the default (http or socks5), e.g. "socks5h".
func (p *Proxy) URL(scheme ...string) string {
	s := p.kind
	if len(scheme) > 0 {
		s = scheme[0]
	}
	auth := ""
	if p.user != "" {
		auth = p.user + ":" + p.pass + "@"
	}
	return s + "://" + auth + p.Addr()
}

// Bytes is how many bytes the proxy relayed back to its clients.
func (p *Proxy) Bytes() int64 { return p.bytes.Load() }

// Conns is how many connections the proxy accepted.
func (p *Proxy) Conns() int64 { return p.conns.Load() }

// Targets lists the host:port of every tunnel or forward, in order.
func (p *Proxy) Targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

// CutAfter makes every connection opened from now on break after n bytes
// have gone back to the client; 0 turns it off.
func (p *Proxy) CutAfter(n int64) { p.cutAfter.Store(n) }

// SetDown makes the proxy drop connections as soon as they arrive.
func (p *Proxy) SetDown(v bool) { p.down.Store(v) }

// SetStall makes new tunnels accept and then relay nothing.
func (p *Proxy) SetStall(v bool) { p.stall.Store(v) }

func (p *Proxy) track(c net.Conn, on bool) {
	p.mu.Lock()
	if on {
		p.open[c] = true
	} else {
		delete(p.open, c)
	}
	p.mu.Unlock()
}

func (p *Proxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.conns.Add(1)
		if p.down.Load() {
			_ = c.Close()
			continue
		}
		go func() {
			p.track(c, true)
			defer p.track(c, false)
			defer func() { _ = c.Close() }()
			if p.kind == "http" {
				p.serveHTTP(c)
			} else {
				p.serveSOCKS(c)
			}
		}()
	}
}

func (p *Proxy) dial(addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	if p.localIP != "" {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(p.localIP)}
	}
	p.mu.Lock()
	p.targets = append(p.targets, addr)
	p.mu.Unlock()
	if p.target != "" {
		addr = p.target
	}
	return d.Dial("tcp", addr)
}

// pipe relays both ways until either side ends, counting (and maybe cutting)
// what goes back to the client.
func (p *Proxy) pipe(client net.Conn, clientR io.Reader, up net.Conn) {
	p.track(up, true)
	defer p.track(up, false)
	if p.stall.Load() {
		if clientR != nil {
			_, _ = io.Copy(io.Discard, clientR) // hold the line, send nothing
		} else {
			_, _ = io.Copy(io.Discard, client)
		}
		_ = up.Close()
		return
	}
	limit := p.cutAfter.Load()
	done := make(chan struct{}, 2)
	if clientR == nil { // forwarded request: only the response flows
		done <- struct{}{}
	} else {
		go func() { _, _ = io.Copy(up, clientR); done <- struct{}{} }()
	}
	go func() {
		buf := make([]byte, 16<<10)
		var sent int64
		for {
			n, err := up.Read(buf)
			if n > 0 {
				if limit > 0 && sent+int64(n) > limit {
					n = int(limit - sent)
				}
				w, werr := client.Write(buf[:n])
				sent += int64(w)
				p.bytes.Add(int64(w))
				if werr != nil || (limit > 0 && sent >= limit) {
					break
				}
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	if clientR != nil {
		<-done
		_ = client.Close()
		_ = up.Close()
		<-done
	} else {
		<-done
		<-done
	}
	_ = client.Close()
	_ = up.Close()
}

/* --- HTTP ------------------------------------------------------------- */

func (p *Proxy) authOK(r *http.Request) bool {
	if p.user == "" {
		return true
	}
	v, ok := strings.CutPrefix(r.Header.Get("Proxy-Authorization"), "Basic ")
	if !ok {
		return false
	}
	b, err := base64.StdEncoding.DecodeString(v)
	return err == nil && string(b) == p.user+":"+p.pass
}

func (p *Proxy) serveHTTP(c net.Conn) {
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if !p.authOK(req) {
		_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"test\"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	if req.Method == http.MethodConnect {
		up, err := p.dial(req.Host)
		if err != nil {
			_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		p.pipe(c, br, up)
		return
	}
	// Plain forwarding: one request per connection, response relayed raw.
	if req.URL.Host == "" {
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	host := req.URL.Host
	if req.URL.Port() == "" {
		host = net.JoinHostPort(req.URL.Hostname(), "80")
	}
	up, err := p.dial(host)
	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Proxy-Connection")
	req.RequestURI = ""
	req.Close = true
	if err := req.Write(up); err != nil {
		_ = up.Close()
		return
	}
	p.pipe(c, nil, up)
}

/* --- SOCKS5 ----------------------------------------------------------- */

func (p *Proxy) serveSOCKS(c net.Conn) {
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	if p.user != "" {
		_, _ = c.Write([]byte{5, 2})
		var v [2]byte
		if _, err := io.ReadFull(c, v[:]); err != nil {
			return
		}
		u := make([]byte, v[1])
		_, _ = io.ReadFull(c, u)
		var pl [1]byte
		_, _ = io.ReadFull(c, pl[:])
		pw := make([]byte, pl[0])
		_, _ = io.ReadFull(c, pw)
		if string(u) != p.user || string(pw) != p.pass {
			_, _ = c.Write([]byte{1, 1})
			return
		}
		_, _ = c.Write([]byte{1, 0})
	} else {
		_, _ = c.Write([]byte{5, 0})
	}
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		_, _ = io.ReadFull(c, b)
		host = net.IP(b).String()
	case 4:
		b := make([]byte, 16)
		_, _ = io.ReadFull(c, b)
		host = net.IP(b).String()
	case 3:
		var l [1]byte
		_, _ = io.ReadFull(c, l[:])
		b := make([]byte, l[0])
		_, _ = io.ReadFull(c, b)
		host = string(b)
	default:
		return
	}
	var pb [2]byte
	if _, err := io.ReadFull(c, pb[:]); err != nil {
		return
	}
	addr := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb[:]))))
	up, err := p.dial(addr)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
	p.pipe(c, c, up)
}

// Fleet starts n proxies of alternating kinds (HTTP, SOCKS5, ...) that dial
// out from 127.0.0.<base+i>.
func Fleet(t testing.TB, n, base int) []*Proxy {
	out := make([]*Proxy, n)
	for i := range n {
		ip := WithLocalIP(fmt.Sprintf("127.0.0.%d", base+i))
		if i%2 == 0 {
			out[i] = NewHTTP(t, ip)
		} else {
			out[i] = NewSOCKS5(t, ip)
		}
	}
	return out
}
