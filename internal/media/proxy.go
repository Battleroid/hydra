package media

// Proxying for the job's own connections and for ffmpeg's.
//
// A proxy is one URL: "" (direct), http://[user:pass@]host:port,
// https://[user:pass@]host:port (TLS to the proxy itself), socks5://[user:pass@]host:port (names resolved locally) or socks5h://...
// (names resolved by the proxy, so DNS never leaks locally). HTTP proxies go
// through net/http's own proxy support; SOCKS connections are dialled here.
//
// A configured proxy never falls back to direct: if it is down, the
// connection fails.

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var directDialer = &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}

// proxyConfig is a parsed Spec.Proxy.
type proxyConfig struct {
	u          *url.URL
	kind       string // "http" | "socks5"
	tls        bool   // https:// proxy: TLS to the proxy, then CONNECT
	remoteDNS  bool   // socks5h
	addr       string // host:port of the proxy
	user, pass string
}

// parseProxy returns nil for "" (direct).
func parseProxy(raw string) (*proxyConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid proxy %q", redactProxy(raw))
	}
	pc := &proxyConfig{u: u}
	defPort := "1080"
	switch strings.ToLower(u.Scheme) {
	case "http":
		pc.kind, defPort = "http", "8080"
	case "https":
		pc.kind, pc.tls, defPort = "http", true, "443"
	case "socks5":
		pc.kind = "socks5"
	case "socks5h":
		pc.kind, pc.remoteDNS = "socks5", true
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (want http, https, socks5 or socks5h)", u.Scheme)
	}
	port := u.Port()
	if port == "" {
		port = defPort
	}
	pc.addr = net.JoinHostPort(u.Hostname(), port)
	if u.User != nil {
		pc.user = u.User.Username()
		pc.pass, _ = u.User.Password()
	}
	return pc, nil
}

// redactProxy hides credentials in a proxy URL for error messages.
func redactProxy(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = url.User("xxx")
		return u.String()
	}
	return raw
}

// DialContext opens a connection to addr through the SOCKS proxy.
func (pc *proxyConfig) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := directDialer.DialContext(ctx, "tcp", pc.addr)
	if err != nil {
		return nil, fmt.Errorf("proxy %s is not reachable: %w", pc.addr, err)
	}
	deadline := time.Now().Add(20 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	target := addr
	if !pc.remoteDNS {
		target, err = resolveLocally(ctx, addr)
	}
	if err == nil {
		err = socks5Connect(conn, target, pc.user, pc.pass)
	}
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy could not reach %s: %w", addr, err)
	}
	return conn, nil
}

// connectDial opens a tunnel to addr through an HTTP or HTTPS proxy with
// CONNECT. net/http does this itself for its own requests; the ffmpeg relay
// needs it for an https:// proxy.
func (pc *proxyConfig) connectDial(ctx context.Context, _, addr string) (net.Conn, error) {
	conn, err := directDialer.DialContext(ctx, "tcp", pc.addr)
	if err != nil {
		return nil, fmt.Errorf("proxy %s is not reachable: %w", pc.addr, err)
	}
	deadline := time.Now().Add(20 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	if pc.tls {
		tc := tls.Client(conn, &tls.Config{ServerName: pc.u.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("proxy %s: TLS: %w", pc.addr, err)
		}
		conn = tc
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: http.Header{}}
	if pc.user != "" {
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(pc.user+":"+pc.pass)))
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy %s: no CONNECT reply: %w", pc.addr, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy %s refused CONNECT to %s: %s", pc.addr, addr, resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// bufConn keeps bytes a reader buffered past the CONNECT reply.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// resolveLocally turns host:port into ip:port (socks5 without the h).
func resolveLocally(ctx context.Context, addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	if net.ParseIP(host) != nil {
		return addr, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("no addresses for %s", host)
	}
	for _, ip := range ips { // prefer IPv4, which every SOCKS server speaks
		if ip.IP.To4() != nil {
			return net.JoinHostPort(ip.IP.String(), port), nil
		}
	}
	return net.JoinHostPort(ips[0].IP.String(), port), nil
}

// socks5Connect performs a SOCKS5 CONNECT on an open connection, with
// username/password authentication (RFC 1929) when user is set. A hostname
// target is sent as a name, so the proxy resolves it.
func socks5Connect(c net.Conn, addr, user, pass string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("bad port in %q", addr)
	}

	methods := []byte{5, 1, 0} // v5, 1 method: no auth
	if user != "" {
		methods = []byte{5, 2, 0, 2} // no auth or username/password
	}
	if _, err := c.Write(methods); err != nil {
		return err
	}
	var sel [2]byte
	if _, err := io.ReadFull(c, sel[:]); err != nil {
		return fmt.Errorf("no SOCKS5 greeting reply: %w", err)
	}
	if sel[0] != 5 {
		return errors.New("the proxy did not answer as a SOCKS5 proxy")
	}
	switch sel[1] {
	case 0:
	case 2:
		if user == "" {
			return errors.New("the SOCKS5 proxy requires a username and password")
		}
		if len(user) > 255 || len(pass) > 255 {
			return errors.New("SOCKS5 credentials too long")
		}
		auth := append([]byte{1, byte(len(user))}, user...)
		auth = append(append(auth, byte(len(pass))), pass...)
		if _, err := c.Write(auth); err != nil {
			return err
		}
		var ar [2]byte
		if _, err := io.ReadFull(c, ar[:]); err != nil {
			return fmt.Errorf("no SOCKS5 auth reply: %w", err)
		}
		if ar[1] != 0 {
			return errors.New("the SOCKS5 proxy rejected the username/password")
		}
	default:
		return errors.New("the SOCKS5 proxy offered no supported authentication method")
	}

	req := []byte{5, 1, 0} // CONNECT
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			req = append(append(req, 1), v4...)
		} else {
			req = append(append(req, 4), ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return errors.New("hostname too long for SOCKS5")
		}
		req = append(append(req, 3, byte(len(host))), host...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := c.Write(req); err != nil {
		return err
	}

	var head [4]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return fmt.Errorf("no SOCKS5 connect reply: %w", err)
	}
	if head[0] != 5 {
		return errors.New("malformed SOCKS5 reply")
	}
	if head[1] != 0 {
		return errors.New(socksReply(head[1]))
	}
	var skip int
	switch head[3] {
	case 1:
		skip = 4
	case 4:
		skip = 16
	case 3:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return err
		}
		skip = int(l[0])
	default:
		return errors.New("malformed SOCKS5 reply address")
	}
	_, err = io.ReadFull(c, make([]byte, skip+2)) // bound address + port
	return err
}

func socksReply(code byte) string {
	switch code {
	case 1:
		return "SOCKS5: general failure"
	case 2:
		return "SOCKS5: connection not allowed"
	case 3:
		return "SOCKS5: network unreachable"
	case 4:
		return "SOCKS5: host unreachable"
	case 5:
		return "SOCKS5: connection refused"
	case 6:
		return "SOCKS5: TTL expired"
	case 7:
		return "SOCKS5: command not supported"
	case 8:
		return "SOCKS5: address type not supported"
	}
	return fmt.Sprintf("SOCKS5: error %d", code)
}

/* ------------------------------------------------------------------ */
/* loopback relay for ffmpeg / ffprobe                                  */
/* ------------------------------------------------------------------ */

// ffmpeg's HTTP stack has no SOCKS support, but it honours an HTTP proxy for
// both plain requests and (via CONNECT) HTTPS, and passes the setting on to the
// playlist and segment requests HLS/DASH make. This relay is that proxy: it
// listens on loopback only and forwards each connection through the SOCKS
// dialer.
type relay struct {
	ln   net.Listener
	srv  *http.Server
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
	tr   *http.Transport
}

func startRelay(dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*relay, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("cannot start the proxy relay: %w", err)
	}
	rl := &relay{
		ln:   ln,
		dial: dial,
		tr: &http.Transport{
			DialContext:           dial,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       30 * time.Second,
		},
	}
	rl.srv = &http.Server{Handler: rl, ReadHeaderTimeout: 20 * time.Second}
	go func() { _ = rl.srv.Serve(ln) }()
	return rl, nil
}

func (rl *relay) URL() string { return "http://" + rl.ln.Addr().String() }

func (rl *relay) Close() {
	_ = rl.srv.Close()
	rl.tr.CloseIdleConnections()
}

var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func (rl *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodConnect {
		rl.tunnel(w, req)
		return
	}
	if req.URL.Scheme == "" || req.URL.Host == "" {
		http.Error(w, "the relay only forwards proxy-style requests", http.StatusBadRequest)
		return
	}
	out := req.Clone(req.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	resp, err := rl.tr.RoundTrip(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (rl *relay) tunnel(w http.ResponseWriter, req *http.Request) {
	up, err := rl.dial(req.Context(), "tcp", req.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = up.Close()
		http.Error(w, "tunnelling unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	if n := buf.Reader.Buffered(); n > 0 { // bytes sent right behind the CONNECT
		b, _ := buf.Peek(n)
		_, _ = up.Write(b)
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, client); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
	<-done // either side finishing ends the tunnel
	_ = client.Close()
	_ = up.Close()
	<-done
}

// ffmpegProxyArgs returns the input options that send ffmpeg/ffprobe through
// the proxy, plus a cleanup func. An HTTP proxy is handed to ffmpeg as is; a
// SOCKS proxy goes through a loopback relay.
func ffmpegProxyArgs(proxy string) ([]string, func(), error) {
	pc, err := parseProxy(proxy)
	if err != nil {
		return nil, func() {}, err
	}
	if pc == nil {
		return nil, func() {}, nil
	}
	if pc.kind == "http" && !pc.tls {
		return []string{"-http_proxy", pc.u.String()}, func() {}, nil
	}
	dial := pc.DialContext
	if pc.tls {
		dial = pc.connectDial // ffmpeg cannot speak TLS to a proxy
	}
	rl, err := startRelay(dial)
	if err != nil {
		return nil, func() {}, err
	}
	return []string{"-http_proxy", rl.URL()}, rl.Close, nil
}
