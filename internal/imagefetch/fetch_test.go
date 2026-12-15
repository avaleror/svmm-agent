package imagefetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func TestFetchChecksTheDigest(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 3<<20)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()
	var got bytes.Buffer
	var last int64
	n, err := Fetch(context.Background(), Options{
		URL: srv.URL + "/a.iso", SHA256: strings.ToUpper(sum(body)), MaxBytes: 10 << 20, Client: srv.Client(),
		Progress: func(done, _ int64) { last = done },
	}, &got)
	if err != nil || n != int64(len(body)) || last != n || !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("n=%d last=%d err=%v", n, last, err)
	}
	_, err = Fetch(context.Background(), Options{URL: srv.URL, SHA256: sum([]byte("other")), MaxBytes: 10 << 20, Client: srv.Client()}, &bytes.Buffer{})
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("wrong digest: %v", err)
	}
}

func TestFetchSizeLimit(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 2000)
	// Content-Length known.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()
	if _, err := Fetch(context.Background(), Options{URL: srv.URL, SHA256: sum(body), MaxBytes: 1000, Client: srv.Client()}, &bytes.Buffer{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("known length: %v", err)
	}
	// Chunked, no length: the limit still holds.
	chunked := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 4 {
			_, _ = w.Write(body[:500])
			w.(http.Flusher).Flush()
		}
	}))
	defer chunked.Close()
	if _, err := Fetch(context.Background(), Options{URL: chunked.URL, SHA256: sum(body), MaxBytes: 1000, Client: chunked.Client()}, &bytes.Buffer{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("chunked: %v", err)
	}
}

func TestFetchRefusesWhatItShould(t *testing.T) {
	digest := sum(nil)
	for name, o := range map[string]Options{
		"http":      {URL: "http://example.com/a", SHA256: digest, MaxBytes: 1},
		"file":      {URL: "file:///etc/passwd", SHA256: digest, MaxBytes: 1},
		"password":  {URL: "https://u:p@example.com/a", SHA256: digest, MaxBytes: 1},
		"no host":   {URL: "https:///a", SHA256: digest, MaxBytes: 1},
		"no digest": {URL: "https://example.com/a", MaxBytes: 1},
		"short":     {URL: "https://example.com/a", SHA256: "abcd", MaxBytes: 1},
		"not hex":   {URL: "https://example.com/a", SHA256: strings.Repeat("z", 64), MaxBytes: 1},
		"no limit":  {URL: "https://example.com/a", SHA256: digest},
	} {
		if _, err := Fetch(context.Background(), o, &bytes.Buffer{}); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheDefaultClientNeverConnectsToAPrivateAddress(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the server was reached")
	}))
	defer srv.Close()
	// srv is on 127.0.0.1: the default client must not get through, even to a test server.
	_, err := Fetch(context.Background(), Options{URL: srv.URL, SHA256: sum(nil), MaxBytes: 1 << 20}, &bytes.Buffer{})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("loopback: %v", err)
	}
}

func TestRedirectsMustStayOnHTTPS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/a", http.StatusFound)
	}))
	defer srv.Close()
	c := safeClient()
	c.Transport = srv.Client().Transport // reach the test server, keep the redirect rule
	_, err := Fetch(context.Background(), Options{URL: srv.URL, SHA256: sum(nil), MaxBytes: 10, Client: c}, &bytes.Buffer{})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("redirect to http: %v", err)
	}
	loop := httptest.NewTLSServer(nil)
	loop.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, loop.URL, http.StatusFound) })
	defer loop.Close()
	c.Transport = loop.Client().Transport
	if _, err = Fetch(context.Background(), Options{URL: loop.URL, SHA256: sum(nil), MaxBytes: 10, Client: c}, &bytes.Buffer{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("redirect loop: %v", err)
	}
}

func TestBadStatus(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := Fetch(context.Background(), Options{URL: srv.URL, SHA256: sum(nil), MaxBytes: 10, Client: srv.Client()}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("404: %v", err)
	}
}

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "2606:4700:4700::1111": true, "93.184.216.34": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "fe80::1": false, "fd00::1": false, "0.0.0.0": false, "::": false,
		"224.0.0.1": false, "100.64.0.1": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false,
		"198.18.0.1": false, "255.255.255.255": false, "2001:db8::1": false,
	} {
		if got := Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %v", addr, got)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(Options{URL: "https://example.com/a", SHA256: sum(nil), MaxBytes: 1}); err != nil {
		t.Fatal(err)
	}
	if err := Validate(Options{URL: "http://example.com/a", SHA256: sum(nil), MaxBytes: 1}); err == nil {
		t.Fatal("http accepted")
	}
}

func TestFetchStreamsAnImageLargerThanItsBuffers(t *testing.T) {
	const size = 96 << 20
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	want := sha256.New()
	for range size >> 20 {
		want.Write(chunk)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		for range size >> 20 {
			_, _ = w.Write(chunk)
		}
	}))
	defer srv.Close()
	n, err := Fetch(context.Background(), Options{
		URL: srv.URL, SHA256: hex.EncodeToString(want.Sum(nil)), MaxBytes: 1 << 30, Client: srv.Client(),
	}, io.Discard)
	if err != nil || n != size {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestFetchGivesUpWhenTheDataStops(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("start"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	_, err := Fetch(context.Background(), Options{
		URL: srv.URL, SHA256: sum(nil), MaxBytes: 1 << 20, Client: srv.Client(), Stall: 200 * time.Millisecond,
	}, io.Discard)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("stall: %v", err)
	}
}

func TestASlowButSteadyDownloadIsNotAStall(t *testing.T) {
	body := []byte("abcdefghij")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := range body {
			_, _ = w.Write(body[i : i+1])
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
		}
	}))
	defer srv.Close()
	if _, err := Fetch(context.Background(), Options{
		URL: srv.URL, SHA256: sum(body), MaxBytes: 1 << 20, Client: srv.Client(), Stall: 200 * time.Millisecond,
	}, io.Discard); err != nil {
		t.Fatalf("steady download: %v", err)
	}
}
