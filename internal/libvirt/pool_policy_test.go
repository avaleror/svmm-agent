package libvirt_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	"github.com/virtmm/svmm-agent/internal/poolpolicy"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// A pool may only be made under a root the administrator allowed, and never on a system directory.
func TestCreatePoolOutsideTheRootsIsRefused(t *testing.T) {
	for _, target := range []string{"/etc", "/etc/ssh", "/", "/var/lib/svmm", "/srv", "/srv/a/b", "/srv/other", "/srv/../etc", "/tmp/x"} {
		hv, conn := hvPools()
		err := hv.CreatePool(context.Background(), &agentv1.CreatePoolCommand{Name: "images", Type: dirPool.Type, TargetPath: target})
		if !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: err = %v", target, err)
		}
		if len(conn.pools) != 0 {
			t.Errorf("%s: a pool was defined", target)
		}
	}
}

// The caller need not choose a path: the pool goes to <root>/<name>.
func TestCreatePoolWithoutATargetGoesUnderTheFirstRoot(t *testing.T) {
	hv, conn := hvPools()
	if err := hv.CreatePool(context.Background(), &agentv1.CreatePoolCommand{Name: "ISO", Type: dirPool.Type}); err != nil {
		t.Fatal(err)
	}
	if x := conn.pools["ISO"].xml; !strings.Contains(x, "<path>/srv/ISO</path>") {
		t.Fatalf("xml = %s", x)
	}
	// A name that is a path is not a name.
	for _, name := range []string{"../etc", "a/b", ".hidden", "", strings.Repeat("a", 65)} {
		err := hv.CreatePool(context.Background(), &agentv1.CreatePoolCommand{Name: name, Type: dirPool.Type})
		if !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("name %q: err = %v", name, err)
		}
	}
}

// escapeHV is a host with a real pool directory that holds a link to a file outside of it.
func escapeHV(t *testing.T) (*libvirt.Hypervisor, *fakeConn, string, string) {
	t.Helper()
	root := t.TempDir()
	pool := filepath.Join(root, "pool")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{pool, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(outside, "shadow")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(pool, "link.qcow2")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pool, "ok.qcow2"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	policy, err := poolpolicy.New([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	hv.SetPoolPolicy(policy)
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {
		{Name: "link.qcow2", Path: filepath.Join(pool, "link.qcow2"), Format: "qcow2", Capacity: 10},
		{Name: "ok.qcow2", Path: filepath.Join(pool, "ok.qcow2"), Format: "qcow2", Capacity: 10},
		{Name: "shadow", Path: secret, Capacity: 10},
	}}
	c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("default", pool)}
	return hv, c, pool, secret
}

// libvirt lists whatever a pool directory holds: a link to /etc/shadow, or a pool that points at
// /etc, must not let a volume command touch a file outside the pool.
func TestVolumeCommandsRefuseAFileOutsideThePool(t *testing.T) {
	ctx := context.Background()
	hv, c, _, secret := escapeHV(t)

	if err := hv.DeleteVolume(ctx, "default", "link.qcow2"); !errors.Is(err, hypervisor.ErrInvalidState) && !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Errorf("delete through a link: %v", err)
	}
	if err := hv.DeleteVolume(ctx, "default", "shadow"); err == nil {
		t.Error("a volume that lives outside the pool was deleted")
	}
	if len(c.deleted) != 0 {
		t.Fatalf("deleted %v", c.deleted)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("the file outside is gone: %v", err)
	}

	for _, op := range []agentv1.ChangeVolumeCommand_Op{agentv1.ChangeVolumeCommand_OP_RESIZE, agentv1.ChangeVolumeCommand_OP_CLONE} {
		_, err := hv.ChangeVolume(ctx, &agentv1.ChangeVolumeCommand{Op: op, Pool: "default", Name: "link.qcow2", NewName: "copy", CapacityBytes: 1 << 30})
		if err == nil {
			t.Errorf("op %v followed a link out of the pool", op)
		}
	}

	// A volume inside the pool still works.
	if err := hv.DeleteVolume(ctx, "default", "ok.qcow2"); err != nil {
		t.Fatalf("a volume inside the pool: %v", err)
	}
}

func TestVolumeCommandsNeedAPoolTheHostKnows(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {{Name: "a", Path: "/pool/a"}}}
	if err := hv.DeleteVolume(context.Background(), "default", "a"); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}
