package media

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Battleroid/hydra/internal/core"
	"github.com/Battleroid/hydra/internal/proxypool/proxytest"
)

func TestSpreadResumesFinishedParts(t *testing.T) {
	const part = 128 << 10
	blob := mediaBlob(t, 2<<20)
	srv := newRangeServer(t, blob)
	var mu sync.Mutex
	failing := true
	starts := map[int64]int{} // range GETs by start offset, second attempt
	srv.mu.Lock()
	srv.deny = func(r *http.Request) bool {
		v, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes=")
		if !ok {
			return false
		}
		a, _, _ := strings.Cut(v, "-")
		n, _ := strconv.ParseInt(a, 10, 64)
		mu.Lock()
		defer mu.Unlock()
		if !failing {
			starts[n]++
		}
		return failing && n >= int64(len(blob))/2 // the second half breaks
	}
	srv.mu.Unlock()
	fleet := proxytest.Fleet(t, 2, 80)
	out := t.TempDir()
	spec := Spec{Kind: core.KindDirect, URL: srv.URL + "/file.mp4?sig=one", OutputDir: out, Filename: "f", Ext: "mp4",
		Pieces: newTestChooser(2, fleet...), PieceSize: part, RetryBackoff: time.Millisecond}
	if _, err := NewJob("resume-1", spec, &recSink{}).Run(context.Background()); err == nil {
		t.Fatal("first attempt should fail")
	}
	var st partsState
	if !readState(filepath.Join(out, ".hydra-resume-1", partsFile), &st) {
		t.Fatal("no parts.json kept for the next attempt")
	}
	_, done := st.doneBytes()
	if done < len(st.Done)/2-2 {
		t.Fatalf("only %d of %d parts recorded", done, len(st.Done))
	}

	mu.Lock()
	failing = false
	mu.Unlock()
	spec.URL = srv.URL + "/file.mp4?sig=two" // a fresh token: same path
	spec.Pieces = newTestChooser(2, fleet...)
	sink := &recSink{}
	res, err := NewJob("resume-1", spec, sink).Run(context.Background())
	if err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	if left := listDir(t, out); len(left) != 1 {
		t.Fatalf("after success the folder holds %v", left)
	}
	got, _ := os.ReadFile(res.Path)
	if sha(got) != sha(blob) {
		t.Fatal("resumed file differs from the source")
	}
	mu.Lock()
	defer mu.Unlock()
	for i, d := range st.Done {
		if d && starts[int64(i)*part] > 0 {
			t.Errorf("part %d was finished in attempt 1 but fetched again", i+1)
		}
	}
	mustContain(t, strings.Join(sink.logs, "\n"), "resuming:")
}

func TestSegmentRunResumes(t *testing.T) {
	const n = 20
	var want []byte
	var mu sync.Mutex
	hits := map[int]int{}
	broken := true
	mux := http.NewServeMux()
	for i := range n {
		b := make([]byte, 4096)
		_, _ = rand.Read(b)
		want = append(want, b...)
		mux.HandleFunc(fmt.Sprintf("/s/%d.ts", i), func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[i]++
			bad := broken && i >= 12
			mu.Unlock()
			if bad {
				http.Error(w, "gone", http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		})
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()
	run := make([]hlsSegment, n)
	for i := range run {
		run[i] = hlsSegment{URL: fmt.Sprintf("%s/s/%d.ts?tok=a", srv.URL, i), Seq: uint64(i)}
	}
	dest := filepath.Join(t.TempDir(), "video.part")
	j := testJob(t, Spec{SegmentConcurrency: 2})
	if err := writeRun(j, testFetcher(t, 0), newKeyCache(), run, dest); err == nil {
		t.Fatal("first run should fail")
	}
	st := loadRun(dest, runKey(run))
	if st == nil || st.Done < 8 || st.Done > 12 {
		t.Fatalf("state %+v", st)
	}
	mu.Lock()
	broken = false
	clear(hits)
	mu.Unlock()
	for i := range run {
		run[i].URL = strings.Replace(run[i].URL, "tok=a", "tok=b", 1) // re-resolved
	}
	j2 := testJob(t, Spec{SegmentConcurrency: 2})
	if err := writeRun(j2, testFetcher(t, 0), newKeyCache(), run, dest); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	if sha(got) != sha(want) {
		t.Fatalf("resumed run differs (%d vs %d bytes)", len(got), len(want))
	}
	mu.Lock()
	defer mu.Unlock()
	for i := range st.Done {
		if hits[i] > 0 {
			t.Errorf("segment %d was in the file but fetched again", i)
		}
	}
	if j2.segsDone.Load() != n {
		t.Errorf("segsDone %d, want %d", j2.segsDone.Load(), n)
	}
}

func TestFailedRunKeepsWorkOnlyWithProgress(t *testing.T) {
	// Covered by TestRunReturnsHTTPErrorAndCleansUp (no progress: removed)
	// and TestSpreadResumesFinishedParts (progress: kept). A cancel removes it.
	blob := mediaBlob(t, 1<<20)
	srv := newRangeServer(t, blob)
	fleet := proxytest.Fleet(t, 1, 90)
	fleet[0].SetStall(true)
	out := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	j := NewJob("c1", Spec{Kind: core.KindDirect, URL: srv.URL + "/file.mp4", OutputDir: out, Filename: "f", Ext: "mp4",
		Pieces: newTestChooser(1, fleet...), PieceSize: 128 << 10}, &recSink{})
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	if _, err := j.Run(ctx); err != ErrCanceled {
		t.Fatalf("err %v", err)
	}
	if left := listDir(t, out); len(left) != 0 {
		t.Fatalf("cancel left %v", left)
	}
	DiscardWorkDir(out, "nothing-here") // harmless when absent
}

func TestTLSInterceptingProxyIsReportedTampered(t *testing.T) {
	blob := mediaBlob(t, 1<<20)
	real := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "f.mp4", time.Time{}, strings.NewReader(string(blob)))
	}))
	defer real.Close()
	evil := httptest.NewUnstartedServer(real.Config.Handler) // same bytes, its own certificate
	evil.TLS = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}, MinVersion: tls.VersionTLS12}
	evil.StartTLS()
	defer evil.Close()
	roots := x509.NewCertPool()
	roots.AddCert(real.Certificate())
	testTLS = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer func() { testTLS = nil }()

	good := proxytest.NewHTTP(t)
	interceptor := proxytest.NewHTTP(t, proxytest.WithTarget(evil.Listener.Addr().String()))
	ch := newTestChooser(1, interceptor, good)
	res, _ := runJob(t, Spec{Kind: core.KindDirect, URL: real.URL + "/f.mp4", Pieces: ch, PieceSize: 128 << 10, RetryBackoff: time.Millisecond})
	got, _ := os.ReadFile(res.Path)
	if sha(got) != sha(blob) {
		t.Fatal("output differs")
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	fails := ch.fails[interceptor.URL()]
	if len(fails) == 0 || ch.oks[interceptor.URL()] != 0 {
		t.Fatalf("interceptor: oks %d fails %v", ch.oks[interceptor.URL()], fails)
	}
	for _, s := range fails {
		if s != PieceTampered {
			t.Fatalf("interceptor reported %v, want only PieceTampered", fails)
		}
	}
}

// oneAtATime is a testChooser that lets the job run one part at a time.
type oneAtATime struct{ *testChooser }

func (oneAtATime) Width() int { return 1 }

// One part at a time: with several in flight, a part could spend its whole
// budget on the bad proxies while the others held the only good one.
func TestPartOutlastsManyBadProxies(t *testing.T) {
	blob := mediaBlob(t, 512<<10)
	srv := newRangeServer(t, blob)
	var fleet []*proxytest.Proxy
	for range 10 {
		p := proxytest.NewHTTP(t)
		p.SetDown(true) // accepts, then hangs up: a counted failure
		fleet = append(fleet, p)
	}
	fleet = append(fleet, proxytest.NewSOCKS5(t))
	ch := newTestChooser(1, fleet...)
	res, _ := runJob(t, Spec{Kind: core.KindDirect, URL: srv.URL + "/file.mp4", Pieces: oneAtATime{ch}, PieceSize: 128 << 10, RetryBackoff: time.Millisecond})
	got, _ := os.ReadFile(res.Path)
	if sha(got) != sha(blob) {
		t.Fatal("output differs")
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	for _, p := range fleet[:10] {
		if len(ch.fails[p.URL()]) == 0 {
			t.Errorf("bad proxy %s was never tried", p.URL())
		}
	}
}

// selfSigned is a fresh certificate for 127.0.0.1 that nothing trusts.
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "interceptor"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"example.com"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
