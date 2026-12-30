package libvirt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// toolPaths are where distributions put programs that are not on the PATH of most: virtiofsd in
// /usr/libexec (Fedora, SUSE, RHEL) or /usr/lib/qemu (Debian, Ubuntu); vhostmd in /usr/sbin, which
// an unprivileged PATH lacks.
var toolPaths = map[string][]string{
	"virtiofsd": {"/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd", "/usr/lib/virtiofsd"},
	"vhostmd":   {"/usr/sbin/vhostmd", "/sbin/vhostmd", "/usr/local/sbin/vhostmd"},
}

// lookTool finds a helper program: on the PATH, and for those in toolPaths also where they are installed.
func lookTool(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err == nil {
		return path, err
	}
	for _, p := range toolPaths[name] {
		if st, serr := os.Stat(p); serr == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", err
}

// infoTimeout is how long `qemu-img info` may take. It only reads headers, so more than this means
// storage that does not answer (a hung NFS mount), which would stop the agent: commands run one at
// a time. The other tools have no limit, because a commit can take hours.
var infoTimeout = 30 * time.Second

var errNoAnswer = fmt.Errorf("the storage may be hanging: %w", context.DeadlineExceeded)

// runToolAs runs a helper program and returns what it printed. It runs as the user as, without
// supplementary groups, or as the agent's own user when as is nil. Only `qemu-img info` stops when
// ctx ends: the others would leave their work half done.
func runToolAs(ctx context.Context, as *syscall.Credential, path string, args ...string) ([]byte, error) {
	info := len(args) > 0 && args[0] == "info"
	if info {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, infoTimeout)
		defer cancel()
	} else {
		ctx = context.WithoutCancel(ctx)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	if as != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: as}
	}
	out, err := cmd.Output()
	switch {
	case err == nil || ctx.Err() == nil:
		return out, err
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, fmt.Errorf("no answer from %s in time: %w", filepath.Base(path), errNoAnswer)
	}
	return nil, ctx.Err()
}

// runTool runs a helper program as the agent's own user.
func (h *Hypervisor) runTool(path string, args ...string) ([]byte, error) {
	return h.runToolAs(context.Background(), nil, path, args...)
}

// imageFormatsOfInterest are the disk image formats worth offering, in the order shown.
var imageFormatsOfInterest = []string{"raw", "qcow2", "qed", "vdi", "vhdx", "vmdk", "vpc"}

// imageFormats lists the disk image formats qemu-img supports, from the "Supported formats:"
// line of `qemu-img --help`. Empty when qemu-img is missing or its output is not understood.
func (h *Hypervisor) imageFormats() []string {
	path, err := h.findTool("qemu-img")
	if err != nil {
		return nil
	}
	out, err := h.runTool(path, "--help")
	if err != nil {
		return nil
	}
	return parseImageFormats(string(out))
}

func parseImageFormats(help string) []string {
	have := map[string]bool{}
	// "Supported formats: a b c" on one line (older qemu-img), or "Supported image formats:" followed
	// by indented lines of names after a blank line (qemu-img 11).
	listing, seen := false, false
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		if listing {
			indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
			switch {
			case trimmed == "" && seen:
				listing = false
			case trimmed != "" && !indented:
				listing = false
			default:
				for _, f := range strings.Fields(trimmed) {
					have[f], seen = true, true
				}
			}
			continue
		}
		for _, heading := range []string{"Supported formats:", "Supported image formats:"} {
			if rest, ok := strings.CutPrefix(trimmed, heading); ok {
				listing, seen = true, false
				for _, f := range strings.Fields(rest) {
					have[f], seen = true, true
				}
			}
		}
	}
	var out []string
	for _, f := range imageFormatsOfInterest {
		if have[f] {
			out = append(out, f)
		}
	}
	return out
}
