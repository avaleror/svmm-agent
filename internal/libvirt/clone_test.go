package libvirt_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

const cloneXML = `<domain type="kvm"><name>linux-vm</name><uuid>11111111-2222-3333-4444-555555555555</uuid>
<genid>aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee</genid>
<metadata xmlns:libosinfo="http://libosinfo.org/xmlns/libvirt/domain/1.0"><libosinfo:libosinfo><libosinfo:os id="http://suse.com/sles/16"/></libosinfo:libosinfo><svmm:origin xmlns:svmm="https://svmm.io/xmlns/vm/1">created</svmm:origin></metadata>
<memory unit="KiB">1048576</memory><vcpu>2</vcpu>
<os firmware="efi"><type arch="x86_64" machine="q35">hvm</type><nvram template="/usr/share/OVMF/VARS.fd">/var/lib/libvirt/qemu/nvram/linux-vm_VARS.fd</nvram></os>
<cputune><vcpupin vcpu="0" cpuset="2"/></cputune>
<devices>
<disk type="file" device="disk"><driver name="qemu" type="qcow2"/><source file="/pool/a.qcow2"/><target dev="vda" bus="virtio"/></disk>
<disk type="file" device="disk"><driver name="qemu" type="raw"/><source file="/pool/b.img"/><target dev="vdb" bus="virtio"/></disk>
<disk type="file" device="cdrom"><driver name="qemu" type="raw"/><source file="/iso/install.iso"/><target dev="sda" bus="sata"/><readonly/></disk>
<interface type="network"><mac address="52:54:00:aa:bb:cc"/><source network="default"/><model type="virtio"/></interface>
<filesystem type="mount" accessmode="passthrough"><driver type="virtiofs"/><source dir="/srv"/><target dir="srv"/></filesystem>
<channel type="unix"><source mode="bind" path="/run/libvirt/qemu/channel/1-linux-vm/org.github.vhostmd.1"/><target type="virtio" name="org.github.vhostmd.1"/></channel>
<graphics type="vnc" port="5901" autoport="no"/>
<tpm model="tpm-crb"><backend type="emulator"/></tpm>
</devices></domain>`

// cloneHV is a shut-off VM with two images in the pool "default".
func cloneHV(t *testing.T) (*libvirt.Hypervisor, *fakeConn, *[]string) {
	t.Helper()
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.uuid = "11111111-2222-3333-4444-555555555555"
	c.dom.configXML = cloneXML
	c.poolInfos = []libvirt.PoolInfo{{Name: "default", Active: true, Available: 1 << 40, XML: `<pool type="dir"><name>default</name><target><path>/pool</path></target></pool>`}}
	c.poolVols = map[string][]libvirt.VolumeInfo{"default": {
		{Name: "a.qcow2", Path: "/pool/a.qcow2", Format: "qcow2", Capacity: 10 << 30, Allocation: 2 << 30},
		{Name: "b.img", Path: "/pool/b.img", Format: "raw", Capacity: 5 << 30, Allocation: 5 << 30},
	}}
	var copied []string
	hv.SetToolRunner(func(string, ...string) ([]byte, error) {
		return []byte(`{"format":"qcow2","virtual-size":1}`), nil
	})
	hv.SetStat(func(p string) (os.FileInfo, error) {
		if strings.HasSuffix(p, "_VARS.fd") && !strings.Contains(p, "copy") {
			return nil, nil // the source variable store exists
		}
		return nil, os.ErrNotExist
	})
	hv.SetFileCopier(func(src, dst string) error { copied = append(copied, src+"->"+dst); return nil }, func(p string) error {
		copied = append(copied, "rm "+p)
		return nil
	})
	return hv, c, &copied
}

func cloneCmd() *agentv1.CloneVmCommand {
	return &agentv1.CloneVmCommand{SourceUuid: "11111111-2222-3333-4444-555555555555", Name: "copy", Uuid: "99999999-2222-3333-4444-555555555555"}
}

func TestCloneVMCopiesDisksAndMakesANewIdentity(t *testing.T) {
	hv, c, copied := cloneHV(t)
	got, err := hv.CloneVM(context.Background(), cloneCmd())
	if err != nil {
		t.Fatal(err)
	}
	if got.UUID != "new-uuid" || len(got.Volumes) != 2 {
		t.Fatalf("clone = %+v", got)
	}
	if len(c.cloned) != 2 || c.cloned[0] != "default/a.qcow2->default/copy-vda.qcow2:qcow2" ||
		c.cloned[1] != "default/b.img->default/copy-vdb.img:raw" {
		t.Fatalf("cloned = %v", c.cloned)
	}
	if len(*copied) != 1 || (*copied)[0] != "/var/lib/libvirt/qemu/nvram/linux-vm_VARS.fd->/var/lib/libvirt/qemu/nvram/copy_VARS.fd" {
		t.Fatalf("nvram copy = %v", *copied)
	}
	if len(c.defined) != 1 || c.created != 0 {
		t.Fatalf("defined %d, started %d: the clone must be defined and left off", len(c.defined), c.created)
	}
	x := c.defined[0]
	for _, want := range []string{
		"<name>copy</name>", "<uuid>99999999-2222-3333-4444-555555555555</uuid>",
		`file="/pool2/copy-vda.qcow2"`, `file="/pool2/copy-vdb.img"`, `file="/iso/install.iso"`,
		"copy_VARS.fd", "svmm.io/xmlns/vm/1",
		// libvirt declares namespaces on <metadata>; libvirtxml would drop them and leave invalid XML.
		`<metadata xmlns:libosinfo="http://libosinfo.org/xmlns/libvirt/domain/1.0">`, `<libosinfo:os id="http://suse.com/sles/16"/>`, `name="org.github.vhostmd.1"`, `autoport="yes"`,
		`<tpm model="tpm-crb">`, `<readonly>`,
	} {
		if !strings.Contains(x, want) {
			t.Errorf("the definition lacks %q:\n%s", want, x)
		}
	}
	for _, bad := range []string{"linux-vm_VARS", "52:54:00:aa:bb:cc", "aaaaaaaa-bbbb", "<filesystem", `path="/run/libvirt`, "/pool/a.qcow2", `port="5901"`} {
		if strings.Contains(x, bad) {
			t.Errorf("the definition still has %q:\n%s", bad, x)
		}
	}
	notes := strings.Join(got.Notes, "|")
	for _, want := range []string{"MAC", "generation", "shared director", "TPM", "pinning", "VNC"} {
		if !strings.Contains(notes, want) {
			t.Errorf("no note about %s: %v", want, got.Notes)
		}
	}
}

func TestCloneVMFindsAnImageMadeBehindThePoolsBack(t *testing.T) {
	hv, c, _ := cloneHV(t)
	// libvirt only learns of a file it did not make (an overlay of an external snapshot) on a refresh.
	c.lateVols = map[string][]libvirt.VolumeInfo{"default": {c.poolVols["default"][1]}}
	c.poolVols["default"] = c.poolVols["default"][:1]
	if _, err := hv.CloneVM(context.Background(), cloneCmd()); err != nil {
		t.Fatalf("a refresh should have found the image: %v", err)
	}
	if len(c.lateVols) != 0 {
		t.Fatal("the pool was not refreshed")
	}
}

func TestCloneVMNeedsAShutOffVM(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.uuid = "11111111-2222-3333-4444-555555555555"
	_, err := hv.CloneVM(context.Background(), cloneCmd())
	if !errors.Is(err, hypervisor.ErrInvalidState) || len(c.cloned) != 0 {
		t.Fatalf("err = %v, cloned %v", err, c.cloned)
	}
}

func TestCloneVMRefusesWhatCannotBeCopiedBeforeCopyingAnything(t *testing.T) {
	for name, tc := range map[string]struct{ from, to string }{
		"shareable":   {`<source file="/pool/b.img"/>`, `<source file="/pool/b.img"/><shareable/>`},
		"block disk":  {`<disk type="file" device="disk"><driver name="qemu" type="raw"/><source file="/pool/b.img"/>`, `<disk type="block" device="disk"><driver name="qemu" type="raw"/><source dev="/dev/sdb"/>`},
		"passthrough": {`<tpm`, `<hostdev mode="subsystem" type="pci" managed="yes"><source><address domain="0" bus="1" slot="0" function="0"/></source></hostdev><tpm`},
		"vmdk":        {`type="raw"/><source file="/pool/b.img"`, `type="vmdk"/><source file="/pool/b.img"`},
		"not a pool":  {`/pool/b.img`, `/elsewhere/b.img`},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c, copied := cloneHV(t)
			c.dom.configXML = strings.Replace(cloneXML, tc.from, tc.to, 1)
			_, err := hv.CloneVM(context.Background(), cloneCmd())
			if !errors.Is(err, domainxml.ErrInvalidSpec) {
				t.Fatalf("err = %v", err)
			}
			if len(c.cloned) != 0 || len(*copied) != 0 || len(c.defined) != 0 {
				t.Fatalf("something was made: %v %v %v", c.cloned, *copied, c.defined)
			}
		})
	}
}

func TestCloneVMRefusesAQcow2WithABackingFile(t *testing.T) {
	hv, c, _ := cloneHV(t)
	hv.SetToolRunner(func(string, ...string) ([]byte, error) {
		return []byte(`{"format":"qcow2","backing-filename":"/etc/shadow"}`), nil
	})
	_, err := hv.CloneVM(context.Background(), cloneCmd())
	if !errors.Is(err, domainxml.ErrInvalidSpec) || len(c.cloned) != 0 {
		t.Fatalf("err = %v, cloned %v", err, c.cloned)
	}
}

func TestCloneVMRefusesTakenNamesAndBadInput(t *testing.T) {
	hv, _, _ := cloneHV(t)
	ctx := context.Background()
	taken := cloneCmd()
	taken.Name = "linux-vm"
	if _, err := hv.CloneVM(ctx, taken); !errors.Is(err, hypervisor.ErrAlreadyExists) {
		t.Errorf("taken name: %v", err)
	}
	sameUUID := cloneCmd()
	sameUUID.Uuid = "11111111-2222-3333-4444-555555555555"
	if _, err := hv.CloneVM(ctx, sameUUID); !errors.Is(err, hypervisor.ErrAlreadyExists) {
		t.Errorf("taken uuid: %v", err)
	}
	bad := cloneCmd()
	bad.Name = "no spaces"
	if _, err := hv.CloneVM(ctx, bad); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Errorf("bad name: %v", err)
	}
	missing := cloneCmd()
	missing.SourceUuid = "nope"
	if _, err := hv.CloneVM(ctx, missing); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("missing source: %v", err)
	}
}

func TestCloneVMRemovesWhatItMadeWhenDefiningFails(t *testing.T) {
	hv, c, copied := cloneHV(t)
	c.defineErr = errors.New("libvirt said no")
	if _, err := hv.CloneVM(context.Background(), cloneCmd()); err == nil {
		t.Fatal("no error")
	}
	if len(c.removedByPath) != 2 {
		t.Fatalf("volumes removed = %v", c.removedByPath)
	}
	if got := strings.Join(*copied, "|"); !strings.Contains(got, "rm /var/lib/libvirt/qemu/nvram/copy_VARS.fd") {
		t.Fatalf("the variable store copy was left: %v", *copied)
	}
}

func TestCloneVMCopyFailureLeavesNothingBehind(t *testing.T) {
	hv, c, _ := cloneHV(t)
	hv.SetFileCopier(func(string, string) error { return os.ErrPermission }, func(string) error { return nil })
	_, err := hv.CloneVM(context.Background(), cloneCmd())
	if !errors.Is(err, hypervisor.ErrPermissionDenied) {
		t.Fatalf("err = %v", err)
	}
	if len(c.removedByPath) != 2 || len(c.defined) != 0 {
		t.Fatalf("removed %v, defined %d", c.removedByPath, len(c.defined))
	}
}

func TestCloneVMWithoutAVariableStoreFileLetsLibvirtMakeOne(t *testing.T) {
	hv, c, copied := cloneHV(t)
	hv.SetStat(func(string) (os.FileInfo, error) { return nil, os.ErrNotExist })
	if _, err := hv.CloneVM(context.Background(), cloneCmd()); err != nil {
		t.Fatal(err)
	}
	if len(*copied) != 0 || strings.Contains(c.defined[0], "_VARS.fd") || !strings.Contains(c.defined[0], "/usr/share/OVMF/VARS.fd") {
		t.Fatalf("copied %v\n%s", *copied, c.defined[0])
	}
}

func TestCloneVMToAnotherPoolChecksTheRoom(t *testing.T) {
	hv, c, _ := cloneHV(t)
	c.poolInfos = append(c.poolInfos, libvirt.PoolInfo{Name: "small", Active: true, Available: 1 << 20,
		XML: `<pool type="dir"><name>small</name><target><path>/small</path></target></pool>`})
	cmd := cloneCmd()
	cmd.Pool = "small"
	if _, err := hv.CloneVM(context.Background(), cmd); !errors.Is(err, hypervisor.ErrNoSpace) {
		t.Fatalf("err = %v", err)
	}
	if len(c.cloned) != 0 {
		t.Fatalf("cloned %v", c.cloned)
	}
}
