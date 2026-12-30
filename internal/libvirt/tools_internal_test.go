package libvirt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/imagecheck"
)

func TestOnlyInfoHasATimeLimit(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "qemu-img")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexec sleep 0.5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { infoTimeout = d }(infoTimeout)
	infoTimeout = 50 * time.Millisecond
	if _, err := runToolAs(t.Context(), nil, tool, "info", "/x"); !errors.Is(err, errNoAnswer) {
		t.Fatalf("info: %v", err)
	}
	if _, err := runToolAs(t.Context(), nil, tool, "commit", "/x"); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestInfoStopsWithItsCommand(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "qemu-img")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexec sleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	h := &Hypervisor{runToolAs: runToolAs, findTool: func(string) (string, error) { return tool, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	run, err := h.qemuImgRunner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if _, err := imagecheck.ReadHeader(run, "/x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("it took %s", took)
	}
}
