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

// question is a call to statfs with no reply yet.
type question struct {
	done chan struct{}
	late bool // somebody gave up waiting for it
}

// maxLate is how many late questions about paths in one directory may wait, each with a thread of
// its own. It is counted per directory, so that storage that hangs does not block the rest.
const maxLate = 16

// answers fails when the storage that holds path gives no answer in time (a hung NFS mount). Ask
// before libvirt opens a file there: that call has no time limit, and while it waits libvirt keeps
// the pool locked, so calls about other pools wait too. Any other problem with path is left for
// the calls that follow.
//
// The system call cannot be stopped, so it keeps its thread until the storage is back. Asking
// again about the same path waits for the same call.
func (h *Hypervisor) answers(ctx context.Context, path string) error {
	h.askMu.Lock()
	q, asked := h.asking[path]
	if !asked {
		late := 0
		for other, o := range h.asking {
			if o.late && filepath.Dir(other) == filepath.Dir(path) {
				late++
			}
		}
		if late >= maxLate {
			h.askMu.Unlock()
			return fmt.Errorf("%s was not asked, %d files next to it give no answer: %w", path, late, errNoAnswer)
		}
		q = &question{done: make(chan struct{})}
		h.asking[path] = q
		go func() {
			if errors.Is(h.statfs(path), fs.ErrNotExist) {
				_ = h.statfs(filepath.Dir(path)) // that a file is missing can come from the cache
			}
			h.askMu.Lock()
			delete(h.asking, path)
			h.askMu.Unlock()
			close(q.done)
		}()
	}
	h.askMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	select {
	case <-q.done:
	case <-ctx.Done():
		h.askMu.Lock()
		q.late = true
		h.askMu.Unlock()
	}
	// Also after an answer: the time can be up by now, and the libvirt calls that follow have no limit.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("no answer about %s in time: %w", path, errNoAnswer)
	}
	return ctx.Err()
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
