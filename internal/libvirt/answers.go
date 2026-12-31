package libvirt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"
)

// statfs asks the file system that holds path about itself. An NFS client passes the question on
// to the server each time, where a stat or an open can be answered from its cache.
func statfs(path string) error {
	var st syscall.Statfs_t
	return syscall.Statfs(path, &st)
}

// answers fails when the storage that holds path gives no answer in time (a hung NFS mount). Ask
// before libvirt opens a file there: that call has no time limit, and while it waits libvirt keeps
// the pool locked, so calls about other pools wait too. Any other problem with path is left for
// the calls that follow.
//
// The system call cannot be stopped, so it keeps its thread until the storage is back. Asking
// again about the same path waits for the same call.
func (h *Hypervisor) answers(ctx context.Context, path string) error {
	h.askMu.Lock()
	done, asked := h.asking[path]
	if !asked {
		done = make(chan struct{})
		h.asking[path] = done
		go func() {
			if errors.Is(h.statfs(path), fs.ErrNotExist) {
				_ = h.statfs(filepath.Dir(path)) // that a file is missing can come from the cache
			}
			h.askMu.Lock()
			delete(h.asking, path)
			h.askMu.Unlock()
			close(done)
		}()
	}
	h.askMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("no answer about %s in time: %w", path, errNoAnswer)
		}
		return ctx.Err()
	}
}

// poolAnswers is answers for the directory of a pool. An unknown pool is left for the calls that
// follow.
func (h *Hypervisor) poolAnswers(ctx context.Context, c Conn, pool string) error {
	p, err := c.LookupPool(pool)
	if err != nil {
		return nil
	}
	defer func() { _ = p.Free() }()
	dir, err := p.TargetPath()
	if err != nil || dir == "" {
		return nil
	}
	return h.answers(ctx, dir)
}
