package media

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

// socksServer is a minimal SOCKS5 server for tests. It requires user/pass
// when user is set, records the address type and target of each CONNECT, and
// sends every connection to target.
type socksServer struct {
	ln     net.Listener
	user   string
	pass   string
	target string

	mu      sync.Mutex
	atyps   []byte
	targets []string
}

func newSocksServer(t *testing.T, user, pass, target string) *socksServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &socksServer{ln: ln, user: user, pass: pass, target: target}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *socksServer) url(scheme string) string {
	auth := ""
	if s.user != "" {
		auth = s.user + ":" + s.pass + "@"
	}
	return scheme + "://" + auth + s.ln.Addr().String()
}

func (s *socksServer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	if s.user != "" {
		_, _ = c.Write([]byte{5, 2})
		var v [2]byte
		if _, err := io.ReadFull(c, v[:]); err != nil {
			return
		}
		u := make([]byte, v[1])
		_, _ = io.ReadFull(c, u)
		var pl [1]byte
		_, _ = io.ReadFull(c, pl[:])
		p := make([]byte, pl[0])
		_, _ = io.ReadFull(c, p)
		if string(u) != s.user || string(p) != s.pass {
			_, _ = c.Write([]byte{1, 1})
			return
		}
		_, _ = c.Write([]byte{1, 0})
	} else {
		_, _ = c.Write([]byte{5, 0})
	}
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		_, _ = io.ReadFull(c, b)
		host = net.IP(b).String()
	case 3:
		var l [1]byte
		_, _ = io.ReadFull(c, l[:])
		b := make([]byte, l[0])
		_, _ = io.ReadFull(c, b)
		host = string(b)
	case 4:
		b := make([]byte, 16)
		_, _ = io.ReadFull(c, b)
		host = net.IP(b).String()
	}
	var pb [2]byte
	_, _ = io.ReadFull(c, pb[:])
	s.mu.Lock()
	s.atyps = append(s.atyps, req[3])
	s.targets = append(s.targets, net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb[:])))))
	s.mu.Unlock()

	up, err := net.Dial("tcp", s.target)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = up.Close() }()
	_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
	go func() { _, _ = io.Copy(up, c) }()
	_, _ = io.Copy(c, up)
}

func TestSOCKS5ProxyAuthAndDNS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "via proxy")
	}))
	defer srv.Close()
	port := portOf(srv)

	cases := []struct {
		name, scheme, user, pass, host string
		wantAtyp                       byte
		wantTarget                     string
	}{
		// socks5h: the proxy gets the name (no local DNS lookup).
		{"socks5h with auth", "socks5h", "alice", "s3cret", "media.invalid", 3, "media.invalid:" + port},
		// socks5: resolved locally, the proxy gets an IP.
		{"socks5 local dns", "socks5", "", "", "localhost", 1, "127.0.0.1:" + port},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ss := newSocksServer(t, c.user, c.pass, srv.Listener.Addr().String())
			client, err := NewHTTPClient(ss.url(c.scheme))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Get("http://" + c.host + ":" + port + "/x")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(body) != "via proxy" {
				t.Fatalf("body %q", body)
			}
			ss.mu.Lock()
			defer ss.mu.Unlock()
			if len(ss.atyps) != 1 || ss.atyps[0] != c.wantAtyp || ss.targets[0] != c.wantTarget {
				t.Fatalf("proxy saw atyp=%v target=%v", ss.atyps, ss.targets)
			}
		})
	}

	t.Run("bad password", func(t *testing.T) {
		ss := newSocksServer(t, "alice", "right", srv.Listener.Addr().String())
		client, _ := NewHTTPClient("socks5h://alice:wrong@" + ss.ln.Addr().String())
		if _, err := client.Get("http://media.invalid:" + port + "/x"); err == nil {
			t.Fatal("wrong password accepted")
		}
	})
}

func TestParseProxy(t *testing.T) {
	for _, bad := range []string{"ftp://h:1", "socks4://h:1", "http://", "::"} {
		if _, err := parseProxy(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	pc, err := parseProxy("http://u:p@proxy.local:3128")
	if err != nil || pc.kind != "http" || pc.addr != "proxy.local:3128" {
		t.Fatalf("%+v %v", pc, err)
	}
	if pc, _ := parseProxy(""); pc != nil {
		t.Fatal("empty proxy should be direct")
	}
	args, closeFn, err := ffmpegProxyArgs("http://proxy.local:3128")
	defer closeFn()
	if err != nil || len(args) != 2 || args[1] != "http://proxy.local:3128" {
		t.Fatalf("ffmpeg args %v %v", args, err)
	}
	if redactProxy("socks5h://alice:s3cret@h:1") == "socks5h://alice:s3cret@h:1" {
		t.Fatal("password not redacted")
	}
}
