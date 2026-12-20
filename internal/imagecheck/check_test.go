package imagecheck

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runner(out string, err error) Runner {
	return func(args ...string) ([]byte, error) { return []byte(out), err }
}

func TestCheckAcceptsWhatItIsDeclaredToBe(t *testing.T) {
	for name, tc := range map[string]struct{ format, out string }{
		"qcow2": {"qcow2", `{"format":"qcow2","virtual-size":1073741824}`},
		"raw":   {"raw", `{"format":"raw","virtual-size":1024}`},
	} {
		if err := Check(runner(tc.out, nil), "/x", tc.format, 0); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		format, out, want string
		max               uint64
	}{
		"backing file":       {"qcow2", `{"format":"qcow2","backing-filename":"/etc/shadow"}`, "backing file", 0},
		"full backing":       {"qcow2", `{"format":"qcow2","full-backing-filename":"/etc/shadow"}`, "backing file", 0},
		"data file":          {"qcow2", `{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/dev/sda"}}}`, "external data file", 0},
		"raw that is qcow2":  {"raw", `{"format":"qcow2"}`, "declared raw but the content is qcow2", 0},
		"qcow2 that is raw":  {"qcow2", `{"format":"raw"}`, "declared qcow2", 0},
		"another format":     {"qcow2", `{"format":"vmdk"}`, "content is vmdk", 0},
		"too big":            {"raw", `{"format":"raw","virtual-size":2000}`, "limit", 1000},
		"garbage":            {"raw", `not json`, "no usable answer", 0},
		"format not offered": {"vmdk", `{}`, "not accepted", 0},
	} {
		err := Check(runner(tc.out, nil), "/x", tc.format, tc.max)
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckPassesOnWhatQemuImgSaid(t *testing.T) {
	err := Check(runner("", errors.New("boom")), "/x", "raw", 0)
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("a failing qemu-img must refuse: %v", err)
	}
}

func TestCheckISOLooksAtTheHeader(t *testing.T) {
	dir := t.TempDir()
	iso := filepath.Join(dir, "a.iso")
	data := make([]byte, 0x8001+5)
	copy(data[0x8001:], "CD001")
	if err := os.WriteFile(iso, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(runner(`{"format":"raw"}`, nil), iso, "iso", 0); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "b.iso")
	if err := os.WriteFile(bad, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(runner(`{"format":"raw"}`, nil), bad, "iso", 0); !errors.Is(err, ErrRefused) {
		t.Fatalf("not an ISO: %v", err)
	}
	if err := Check(runner(`{"format":"qcow2"}`, nil), iso, "iso", 0); !errors.Is(err, ErrRefused) {
		t.Fatalf("an ISO header on a qcow2: %v", err)
	}
	if err := Check(runner(`{}`, nil), filepath.Join(dir, "none"), "iso", 0); err == nil {
		t.Fatal("a missing file must fail")
	}
}

func TestBackingSaysWhatAnOverlayIsBasedOn(t *testing.T) {
	run := func(out string, err error) Runner {
		return func(args ...string) ([]byte, error) { return []byte(out), err }
	}
	file, format, err := Backing(run(`{"format":"qcow2","full-backing-filename":"/p/base.qcow2","backing-filename":"base.qcow2","backing-filename-format":"raw"}`, nil), "/p/o.qcow2")
	if err != nil || file != "/p/base.qcow2" || format != "raw" {
		t.Fatalf("Backing = %q %q %v", file, format, err)
	}
	// Only the relative name: still reported.
	if file, _, _ := Backing(run(`{"format":"qcow2","backing-filename":"base.qcow2"}`, nil), "/p/o.qcow2"); file != "base.qcow2" {
		t.Fatalf("relative name = %q", file)
	}
	if file, _, err := Backing(run(`{"format":"qcow2"}`, nil), "/p/o.qcow2"); err != nil || file != "" {
		t.Fatalf("no backing file: %q %v", file, err)
	}
	if _, _, err := Backing(run(`not json`, nil), "/p/o.qcow2"); err == nil {
		t.Fatal("bad output accepted")
	}
	if _, _, err := Backing(run(``, errors.New("exit 1")), "/p/o.qcow2"); err == nil {
		t.Fatal("a qemu-img failure was swallowed")
	}
}

func TestLinksSaysWhatTheHeaderOpens(t *testing.T) {
	b, d, err := Links(runner(`{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"/dev/sda"}}}`, nil), "/p/a.qcow2")
	if err != nil || b != "" || d != "/dev/sda" {
		t.Fatalf("data file: %q %q %v", b, d, err)
	}
	b, d, err = Links(runner(`{"format":"qcow2","full-backing-filename":"/dev/sda","backing-filename":"/dev/sda"}`, nil), "/p/a.qcow2")
	if err != nil || b != "/dev/sda" || d != "" {
		t.Fatalf("backing file: %q %q %v", b, d, err)
	}
	// Relative names are resolved against the image's directory.
	b, d, err = Links(runner(`{"format":"qcow2","backing-filename":"base.qcow2","format-specific":{"data":{"data-file":"d.raw"}}}`, nil), "/p/a.qcow2")
	if err != nil || b != "/p/base.qcow2" || d != "/p/d.raw" {
		t.Fatalf("relative: %q %q %v", b, d, err)
	}
	if b, d, err := Links(runner(`{"format":"qcow2"}`, nil), "/p/a.qcow2"); err != nil || b != "" || d != "" {
		t.Fatalf("no links: %q %q %v", b, d, err)
	}
	// Only a qcow2 has a data file: a raw image is read as it is.
	if _, d, err := Links(runner(`{"format":"raw","format-specific":{"data":{"data-file":"/dev/sda"}}}`, nil), "/p/a.img"); err != nil || d != "" {
		t.Fatalf("raw: %q %v", d, err)
	}
	if _, _, err := Links(runner(``, errors.New("exit 1")), "/p/a.qcow2"); err == nil {
		t.Fatal("a qemu-img failure was swallowed")
	}
	if _, _, err := Links(runner(`not json`, nil), "/p/a.qcow2"); err == nil {
		t.Fatal("bad output accepted")
	}
}
