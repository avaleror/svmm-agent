package libvirt_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// downloadSetup is a host with a dir pool "default" in a temp directory, a web server that serves
// body over https, and a qemu-img that says what qemuOut says.
func downloadSetup(t *testing.T, body []byte, qemuOut string) (*libvirt.Hypervisor, *fakeConn, string, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	hv, c := diskHV(0)
	c.pools = map[string]*fakePool{"default": {active: true, target: dir}}
	c.poolInfos = []libvirt.PoolInfo{{
		Name: "default", Active: true, Available: 1 << 30,
		XML: fmt.Sprintf(`<pool type="dir"><name>default</name><target><path>%s</path></target></pool>`, dir),
	}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)
	hv.SetHTTPClient(srv.Client())
	hv.SetToolFinder(func(string) (string, error) { return "/usr/bin/qemu-img", nil })
	hv.SetToolRunner(func(string, ...string) ([]byte, error) { return []byte(qemuOut), nil })
	return hv, c, dir, srv
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func download(srv *httptest.Server, body []byte, name, format string) *agentv1.ChangeVolumeCommand {
	return &agentv1.ChangeVolumeCommand{
		Op: agentv1.ChangeVolumeCommand_OP_DOWNLOAD, Pool: "default", Name: name, Format: format,
		Url: srv.URL + "/image", Sha256: digest(body),
	}
}

func TestDownloadVolumeStoresACheckedImage(t *testing.T) {
	body := []byte("a qcow2 image")
	hv, c, dir, srv := downloadSetup(t, body, `{"format":"qcow2","virtual-size":1024}`)
	path, err := hv.ChangeVolume(context.Background(), download(srv, body, "base.qcow2", "qcow2"))
	if err != nil || path != filepath.Join(dir, "base.qcow2") {
		t.Fatalf("path %q err %v", path, err)
	}
	got, _ := os.ReadFile(path)
	st, _ := os.Stat(path)
	if string(got) != string(body) || st.Mode().Perm() != 0o644 {
		t.Fatalf("content %q mode %v", got, st.Mode())
	}
	if c.pools["default"].refreshed != 1 {
		t.Errorf("the pool was refreshed %d times", c.pools["default"].refreshed)
	}
	if seen := c.pools["default"].seen; len(seen) != 1 || seen[0] != "base.qcow2" {
		t.Errorf("the refresh saw %v", seen)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".svmm-download-*")); len(left) != 0 {
		t.Errorf("temporary file left: %v", left)
	}
}

func TestDownloadVolumeLeavesNothingBehindWhenRefused(t *testing.T) {
	body := []byte("evil")
	for name, tc := range map[string]struct {
		qemu string
		edit func(*agentv1.ChangeVolumeCommand)
		want error
	}{
		"backing file": {`{"format":"qcow2","backing-filename":"/etc/shadow"}`, nil, domainxml.ErrInvalidSpec},
		"wrong format": {`{"format":"qcow2"}`, func(c *agentv1.ChangeVolumeCommand) { c.Format = "raw" }, domainxml.ErrInvalidSpec},
		"checksum":     {`{"format":"qcow2"}`, func(c *agentv1.ChangeVolumeCommand) { c.Sha256 = digest([]byte("other")) }, domainxml.ErrInvalidSpec},
		"http":         {`{"format":"qcow2"}`, func(c *agentv1.ChangeVolumeCommand) { c.Url = strings.Replace(c.Url, "https", "http", 1) }, domainxml.ErrInvalidSpec},
		"no url":       {`{"format":"qcow2"}`, func(c *agentv1.ChangeVolumeCommand) { c.Url = "" }, domainxml.ErrInvalidSpec},
		"bad format":   {`{"format":"qcow2"}`, func(c *agentv1.ChangeVolumeCommand) { c.Format = "vmdk" }, domainxml.ErrInvalidSpec},
		"exists":       {`{"format":"qcow2"}`, func(c *agentv1.ChangeVolumeCommand) { c.Name = "data.qcow2" }, hypervisor.ErrAlreadyExists},
		"unknown pool": {`{"format":"qcow2"}`, func(c *agentv1.ChangeVolumeCommand) { c.Pool = "nope" }, hypervisor.ErrNotFound},
	} {
		hv, _, dir, srv := downloadSetup(t, body, tc.qemu)
		cmd := download(srv, body, "x.qcow2", "qcow2")
		if tc.edit != nil {
			tc.edit(cmd)
		}
		_, err := hv.ChangeVolume(context.Background(), cmd)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%s: left %v", name, entries)
		}
	}
}

func TestDownloadVolumeNeedsAFilePoolAndQemuImg(t *testing.T) {
	body := []byte("x")
	hv, c, _, srv := downloadSetup(t, body, `{"format":"raw"}`)
	c.poolInfos[0].XML = `<pool type="logical"><name>default</name><target><path>/dev/vg</path></target></pool>`
	if _, err := hv.ChangeVolume(context.Background(), download(srv, body, "x", "raw")); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("lvm pool: %v", err)
	}
	c.poolInfos[0].XML = fmt.Sprintf(`<pool type="dir"><name>default</name><target><path>%s</path></target></pool>`, t.TempDir())
	c.poolInfos[0].Active = false
	if _, err := hv.ChangeVolume(context.Background(), download(srv, body, "x", "raw")); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("inactive pool: %v", err)
	}
	c.poolInfos[0].Active = true
	hv.SetToolFinder(func(string) (string, error) { return "", errors.New("missing") })
	if _, err := hv.ChangeVolume(context.Background(), download(srv, body, "x", "raw")); !errors.Is(err, hypervisor.ErrUnsupported) {
		t.Fatalf("no qemu-img: %v", err)
	}
}

func TestDownloadVolumeStopsAtTheRoomOfThePool(t *testing.T) {
	body := make([]byte, 4096)
	hv, c, dir, srv := downloadSetup(t, body, `{"format":"raw"}`)
	c.poolInfos[0].Available = 1000
	if _, err := hv.ChangeVolume(context.Background(), download(srv, body, "big", "raw")); !errors.Is(err, hypervisor.ErrNoSpace) {
		t.Fatalf("pool too small: %v", err)
	}
	cmd := download(srv, body, "big", "raw")
	c.poolInfos[0].Available = 1 << 30
	cmd.MaxBytes = 100
	if _, err := hv.ChangeVolume(context.Background(), cmd); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("over the requested limit: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
}

func TestDownloadVolumeNeverReachesLoopbackByDefault(t *testing.T) {
	body := []byte("x")
	hv, _, _, srv := downloadSetup(t, body, `{"format":"raw"}`)
	hv.SetHTTPClient(nil)
	if _, err := hv.ChangeVolume(context.Background(), download(srv, body, "x", "raw")); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("loopback: %v", err)
	}
}
