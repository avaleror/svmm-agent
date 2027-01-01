// Package imagefetch downloads an image for a storage pool without being a way into the host's
// network: https only, never to a private, loopback or link-local address (checked on every
// connection, so a redirect or a DNS answer that changes cannot get round it), a size limit, and
// a SHA-256 the content must match.
package imagefetch

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Errors a caller tells apart.
var (
	// ErrRefused: the request itself is not acceptable (scheme, address, checksum missing).
	ErrRefused = errors.New("download refused")
	// ErrTooLarge: the file is larger than the limit.
	ErrTooLarge = errors.New("file too large")
	// ErrChecksum: the content does not match the expected SHA-256.
	ErrChecksum = errors.New("checksum does not match")
	// ErrStalled: no data arrived for too long.
	ErrStalled = errors.New("download stalled")
)

// maxRedirects is how many redirects are followed; each one must be https too.
const maxRedirects = 5

// Options says what to fetch and the limits.
type Options struct {
	URL string
	// SHA256 is the expected digest, 64 hex digits. It is required.
	SHA256 string
	// MaxBytes is the largest file accepted.
	MaxBytes int64
	// Progress, when set, is called with the bytes written so far and the total (0: unknown).
	Progress func(done, total int64)
	// Client replaces the HTTP client; for tests only. The default refuses private addresses.
	Client *http.Client
	// Stall is how long the download may go without receiving a byte before it is given up
	// (default one minute). The download as a whole has no time limit: a big image takes as long
	// as it takes, as long as it keeps coming.
	Stall time.Duration
}

// Fetch downloads the file to w and checks it. On any error what was written to w is not to be
// used. It returns the number of bytes written.
func Fetch(ctx context.Context, o Options, w io.Writer) (int64, error) {
	want, err := validate(o)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := o.Stall
	if stall <= 0 {
		stall = time.Minute
	}
	watchdog := time.AfterFunc(stall, func() { cancel(ErrStalled) })
	defer watchdog.Stop()
	client := o.Client
	if client == nil {
		client = safeClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.URL, nil)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrRefused, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		if c := context.Cause(ctx); errors.Is(c, ErrStalled) {
			return 0, c
		}
		return 0, fmt.Errorf("download: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download: the server answered %s", resp.Status)
	}
	if resp.ContentLength > o.MaxBytes {
		return 0, fmt.Errorf("%w: %d bytes, the limit is %d", ErrTooLarge, resp.ContentLength, o.MaxBytes)
	}

	sum := sha256.New()
	var done int64
	src := io.LimitReader(resp.Body, o.MaxBytes+1)
	buf := make([]byte, 1<<20)
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if done += int64(n); done > o.MaxBytes {
				return done, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, o.MaxBytes)
			}
			watchdog.Reset(stall)
			sum.Write(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				return done, werr
			}
			if o.Progress != nil {
				o.Progress(done, max(resp.ContentLength, 0))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if c := context.Cause(ctx); errors.Is(c, ErrStalled) {
				return done, c
			}
			return done, fmt.Errorf("download: %w", rerr)
		}
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		// The watchdog cancelled the request, and the server (or the connection) ended the stream
		// cleanly before the client saw the cancellation: a stall, not a bad file.
		if c := context.Cause(ctx); errors.Is(c, ErrStalled) {
			return done, c
		}
		return done, fmt.Errorf("%w: got %s", ErrChecksum, got)
	}
	return done, nil
}

// validate checks what the caller asked for and returns the digest in lower case.
func validate(o Options) (string, error) {
	u, err := url.Parse(o.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", fmt.Errorf("%w: the address must be an https URL without a password", ErrRefused)
	}
	want := strings.ToLower(o.SHA256)
	if raw, err := hex.DecodeString(want); err != nil || len(raw) != sha256.Size {
		return "", fmt.Errorf("%w: a SHA-256 of 64 hex digits is required", ErrRefused)
	}
	if o.MaxBytes <= 0 {
		return "", fmt.Errorf("%w: no size limit", ErrRefused)
	}
	return want, nil
}

// safeClient is an HTTP client that connects only to public addresses, follows a few https
// redirects, ignores proxy variables (a proxy would see the checks pass for its own address) and
// never sends credentials of its own.
func safeClient() *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, Control: refusePrivate}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("%w: more than %d redirects", ErrRefused, maxRedirects)
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("%w: redirect to %s", ErrRefused, req.URL.Scheme)
			}
			return nil
		},
	}
}

// refusePrivate is the Control hook of the dialer: it sees the address after name resolution,
// just before the connection, so every connection is checked, redirects and all.
func refusePrivate(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRefused, err)
	}
	if !Public(ap.Addr()) {
		return fmt.Errorf("%w: %s is not a public address", ErrRefused, ap.Addr())
	}
	return nil
}

// extra are ranges that are not global unicast in practice: carrier-grade NAT, IETF protocol
// assignments, benchmarking and the reserved block.
var extra = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// Public says whether an address is one on the open internet: not loopback, private (RFC 1918,
// unique local), link-local (cloud metadata is 169.254.169.254), multicast or unspecified.
func Public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range extra {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// Validate says whether the request is acceptable, without fetching anything (the fake agent
// uses it to refuse what a real agent would).
func Validate(o Options) error {
	_, err := validate(o)
	return err
}
