package libvirt_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func diskXML(device, path, extra string) string {
	return `<disk type="file" device="` + device + `"><source file="` + path + `"/>` + extra + `</disk>`
}

func domainWith(disks ...string) string {
	return "<domain><devices>" + strings.Join(disks, "") + "</devices></domain>"
}

func TestDeleteVMRemovesTheDefinitionAndStopsARunningVM(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = domainWith(diskXML("disk", "/images/a.qcow2", ""))

	got, err := hv.DeleteVM(context.Background(), "vm-1", false, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if c.destr != 1 || c.undefined != 1 {
		t.Fatalf("destroyed %d, undefined %d", c.destr, c.undefined)
	}
	if len(got.Removed) != 0 || len(c.removedByPath) != 0 {
		t.Fatalf("storage touched without being asked: %v %v", got, c.removedByPath)
	}
}

func TestDeleteVMLeavesAStoppedVMAlone(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	if _, err := hv.DeleteVM(context.Background(), "vm-1", false, nil, false); err != nil {
		t.Fatal(err)
	}
	if c.destr != 0 || c.undefined != 1 {
		t.Fatalf("destroyed %d, undefined %d", c.destr, c.undefined)
	}
}

func TestDeleteVMRemovesOnlyTheDisksItOwns(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = domainWith(
		diskXML("disk", "/images/own.qcow2", ""),
		diskXML("disk", "/images/shared-with-other.qcow2", ""),
		diskXML("disk", "/images/base.qcow2", "<readonly/>"),
		diskXML("disk", "/images/data.raw", "<shareable/>"),
		diskXML("cdrom", "/isos/install.iso", ""),
	)
	c.others = []fakeDomain{{uuid: "vm-2", configXML: domainWith(diskXML("disk", "/images/shared-with-other.qcow2", ""))}}

	got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/images/own.qcow2"}; !reflect.DeepEqual(got.Removed, want) || !reflect.DeepEqual(c.removedByPath, want) {
		t.Fatalf("removed = %v, %v", got.Removed, c.removedByPath)
	}
	if len(got.Kept) != 3 {
		t.Fatalf("kept = %v", got.Kept)
	}
	for _, k := range got.Kept {
		if strings.Contains(k, "install.iso") {
			t.Fatalf("a CD-ROM is neither removed nor reported: %v", got.Kept)
		}
	}
}

func TestDeleteVMReportsADiskItCouldNotRemove(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = domainWith(diskXML("disk", "/outside/pools/x.img", ""))
	c.removeByPathOf = map[string]error{"/outside/pools/x.img": errors.New("not in a storage pool")}

	got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if c.undefined != 1 || len(got.Removed) != 0 || len(got.Kept) != 1 || !strings.Contains(got.Kept[0], "not in a storage pool") {
		t.Fatalf("got %v, undefined %d", got, c.undefined)
	}
}

func TestDeleteVMOfAnUnknownVM(t *testing.T) {
	hv, _ := newHV(lv.DOMAIN_SHUTOFF)
	if _, err := hv.DeleteVM(context.Background(), "nope", true, nil, false); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestDeleteVMRemovesExactlyTheChosenDisks(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = domainWith(
		diskXML("disk", "/images/own.qcow2", ""),
		diskXML("disk", "/images/also-own.qcow2", ""),
		diskXML("cdrom", "/isos/install.iso", ""),
		diskXML("disk", "/images/shared.qcow2", ""),
	)
	c.others = []fakeDomain{{uuid: "vm-2", configXML: domainWith(diskXML("disk", "/images/shared.qcow2", ""))}}

	got, err := hv.DeleteVM(context.Background(), "vm-1", false, []string{
		"/images/own.qcow2", "/isos/install.iso", "/images/shared.qcow2", "/etc/passwd",
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	// The ISO was picked by the operator, so it goes; the other VM's image and a path that is
	// not a disk of this VM do not.
	if want := []string{"/images/own.qcow2", "/isos/install.iso"}; !reflect.DeepEqual(got.Removed, want) {
		t.Fatalf("removed = %v", got.Removed)
	}
	if len(got.Kept) != 2 {
		t.Fatalf("kept = %v", got.Kept)
	}
	if len(c.removedByPath) != 2 {
		t.Fatalf("deleted through libvirt: %v", c.removedByPath)
	}
}

// What another VM needs is looked for as for a volume: in the running VM too, and below its disks.
func TestDeletingADiskKeepsWhatAnotherVMNeeds(t *testing.T) {
	ctx := context.Background()
	const own = "/images/own.qcow2"
	top := domainWith(qemuDisk("file", "qcow2", `file="/images/top.qcow2"`, ""))
	for name, tc := range map[string]struct {
		other   fakeDomain
		refused bool
	}{
		"only in the running VM": {other: fakeDomain{uuid: "vm-2", configXML: domainWith(), xml: domainWith(diskXML("disk", own, ""))}},
		"found by qemu-img":      {other: fakeDomain{uuid: "vm-2", configXML: top}},
		"VM not readable":        {other: fakeDomain{uuid: "vm-2", xmlErr: errors.New("boom")}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := newHV(lv.DOMAIN_SHUTOFF)
			c.dom.configXML = `<domain><devices><disk type="file" device="disk"><source file="` + own + `"/><target dev="vda"/></disk></devices></domain>`
			c.others = []fakeDomain{tc.other}
			before := c.dom.configXML
			hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
				if args[len(args)-1] == "/images/top.qcow2" {
					return []byte(`{"format":"qcow2","full-backing-filename":"` + own + `"}`), nil
				}
				return []byte(`{"format":"qcow2"}`), nil
			})
			err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vda", DeleteImage: true})
			if (err != nil) != tc.refused || (len(c.detached) == 0) != tc.refused || len(c.removedByPath) != 0 {
				t.Fatalf("remove disk: err = %v, detached %v, removed %v", err, c.detached, c.removedByPath)
			}
			c.dom.configXML = before
			got, err := hv.DeleteVM(ctx, "vm-1", true, nil, false)
			if (err != nil) != tc.refused || (c.undefined == 0) != tc.refused || len(c.removedByPath) != 0 {
				t.Fatalf("delete VM: err = %v, undefined %d, removed %v", err, c.undefined, c.removedByPath)
			}
			if !tc.refused && !reflect.DeepEqual(got.Kept, []string{own + " (used by another VM)"}) {
				t.Fatalf("kept = %v", got.Kept)
			}
		})
	}
}

// vda is built on base.qcow2, which is also the disk vdb: what is taken with vdb must not break vda.
func TestTheBaseOfADiskThatStaysIsKept(t *testing.T) {
	ctx := context.Background()
	const base = "/images/base.qcow2"
	for name, tc := range map[string]struct {
		top, reason string
	}{
		"base":      {`{"format":"qcow2","full-backing-filename":"` + base + `"}`, "a disk that stays needs it"},
		"data file": {`{"format":"qcow2","format-specific":{"data":{"data-file":"base.qcow2"}}}`, "a disk that stays needs it"},
		"unread":    {"", "/images/top.qcow2 cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := newHV(lv.DOMAIN_SHUTOFF)
			c.dom.configXML = domainWith(
				qemuDisk("file", "qcow2", `file="/images/top.qcow2"`, `<target dev="vda"/>`),
				qemuDisk("file", "qcow2", `file="`+base+`"`, `<target dev="vdb"/>`))
			hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
				switch {
				case args[len(args)-1] != "/images/top.qcow2":
					return []byte(`{"format":"qcow2"}`), nil
				case tc.top == "":
					return nil, errors.New("exit status 1")
				}
				return []byte(tc.top), nil
			})
			err := hv.ChangeDisk(ctx, &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vdb", DeleteImage: true})
			if !errors.Is(err, hypervisor.ErrInUse) || !strings.Contains(err.Error(), tc.reason) || len(c.detached) != 0 || len(c.removedByPath) != 0 {
				t.Fatalf("remove disk: err = %v, detached %v, removed %v", err, c.detached, c.removedByPath)
			}
			for _, snapshotFiles := range []bool{false, true} {
				got, err := hv.DeleteVM(ctx, "vm-1", false, []string{base}, snapshotFiles)
				if err != nil || len(c.removedByPath) != 0 || len(got.Kept) != 1 || !strings.Contains(got.Kept[0], base+" (") || !strings.Contains(got.Kept[0], tc.reason) {
					t.Fatalf("delete VM (snapshot files %v): err = %v, removed %v, kept %v", snapshotFiles, err, c.removedByPath, got.Kept)
				}
			}
			// Without named paths a read-only disk stays too, and with it what it needs.
			all := c.dom.configXML
			c.dom.configXML = strings.Replace(all, `<target dev="vda"/>`, `<target dev="vda"/><readonly/>`, 1)
			if got, err := hv.DeleteVM(ctx, "vm-1", true, nil, false); err != nil || len(c.removedByPath) != 0 || len(got.Kept) != 2 {
				t.Fatalf("read-only top: err = %v, removed %v, kept %v", err, c.removedByPath, got.Kept)
			}
			c.dom.configXML = all
			// With both chosen nothing stays, so both go.
			if got, err := hv.DeleteVM(ctx, "vm-1", false, []string{"/images/top.qcow2", base}, false); err != nil || len(got.Removed) != 2 {
				t.Fatalf("both chosen: err = %v, got %v", err, got)
			}
		})
	}
}

// An image that no VM uses can be built on a disk: the disk then stays, as a volume does.
func TestTheBaseOfAnImageThatNoVMUsesIsKept(t *testing.T) {
	ctx := context.Background()
	const own, mid = "/images/own.qcow2", "/images/mid.qcow2"
	remove := &agentv1.ChangeDiskCommand{VmUuid: "vm-1", Op: agentv1.ChangeDiskCommand_OP_REMOVE, Target: "vda", DeleteImage: true}
	setup := func(top func() ([]byte, error)) (*libvirt.Hypervisor, *fakeConn) {
		hv, c := newHV(lv.DOMAIN_SHUTOFF)
		c.dom.configXML = domainWith(
			qemuDisk("file", "qcow2", `file="`+own+`"`, `<target dev="vda"/>`),
			qemuDisk("file", "qcow2", `file="`+mid+`"`, `<target dev="vdb"/>`))
		c.poolInfos = []libvirt.PoolInfo{dirPoolInfo("images", "/images"), dirPoolInfo("other", "/other")}
		c.poolVols = map[string][]libvirt.VolumeInfo{
			"images": {{Name: "own.qcow2", Path: own, Format: "qcow2"}, {Name: "mid.qcow2", Path: mid, Format: "qcow2"}, {Name: "top.qcow2", Path: "/images/top.qcow2", Format: "qcow2"}},
			"other":  {{Name: "far.qcow2", Path: "/other/far.qcow2", Format: "qcow2"}},
		}
		hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
			switch args[len(args)-1] {
			case "/images/top.qcow2":
				return top()
			case "/other/far.qcow2":
				t.Error("a pool without the image was read")
			}
			return []byte(`{"format":"qcow2"}`), nil
		})
		return hv, c
	}

	t.Run("built on it", func(t *testing.T) {
		hv, c := setup(func() ([]byte, error) {
			return []byte(`{"format":"qcow2","full-backing-filename":"` + own + `","backing-filename-format":"qcow2"}`), nil
		})
		if err := hv.ChangeDisk(ctx, remove); !errors.Is(err, hypervisor.ErrInUse) || !strings.Contains(err.Error(), "top.qcow2") || len(c.detached) != 0 || len(c.removedByPath) != 0 {
			t.Fatalf("remove disk: err = %v, detached %v, removed %v", err, c.detached, c.removedByPath)
		}
		got, err := hv.DeleteVM(ctx, "vm-1", true, nil, false)
		if err != nil || c.undefined != 1 || !reflect.DeepEqual(c.removedByPath, []string{mid}) || !reflect.DeepEqual(got.Kept, []string{own + " (the image top.qcow2 is built on it)"}) {
			t.Fatalf("delete VM: err = %v, removed %v, kept %v", err, c.removedByPath, got.Kept)
		}
	})
	t.Run("not seen by libvirt before a refresh", func(t *testing.T) {
		for name, late := range map[string]int{"the image": 2, "the disk too": 0} {
			hv, c := setup(func() ([]byte, error) {
				return []byte(`{"format":"qcow2","full-backing-filename":"` + own + `","backing-filename-format":"qcow2"}`), nil
			})
			c.lateVols = map[string][]libvirt.VolumeInfo{"images": c.poolVols["images"][late:], "other": {{Name: "x", Path: "/other/x"}}}
			c.poolVols["images"] = slices.Clone(c.poolVols["images"][:late])
			if err := hv.ChangeDisk(ctx, remove); !errors.Is(err, hypervisor.ErrInUse) || len(c.detached) != 0 {
				t.Fatalf("%s: err = %v, detached %v", name, err, c.detached)
			}
			// libvirt stops a pool whose refresh fails: the others are left alone.
			if len(c.lateVols["other"]) != 1 {
				t.Fatalf("%s: a pool without the image was refreshed", name)
			}
		}
	})
	t.Run("broken image", func(t *testing.T) {
		hv, c := setup(func() ([]byte, error) { return nil, errors.New("exit status 1") })
		if got, err := hv.DeleteVM(ctx, "vm-1", true, nil, false); err != nil || len(c.removedByPath) != 2 {
			t.Fatalf("err = %v, got %v", err, got)
		}
	})
	t.Run("pool not listed", func(t *testing.T) {
		hv, c := setup(nil)
		c.volumeErr2 = errors.New("boom")
		if err := hv.ChangeDisk(ctx, remove); err == nil || len(c.detached) != 0 {
			t.Fatalf("remove disk: err = %v, detached %v", err, c.detached)
		}
		if _, err := hv.DeleteVM(ctx, "vm-1", true, nil, false); err == nil || c.undefined != 0 || len(c.removedByPath) != 0 {
			t.Fatalf("delete VM: err = %v, undefined %d, removed %v", err, c.undefined, c.removedByPath)
		}
	})
}

// The images go from the top down. When one cannot be deleted, what it is built on stays.
func TestDeleteVMKeepsTheBaseOfAnImageItCouldNotDelete(t *testing.T) {
	const base, top, other = "/images/base.qcow2", "/images/top.qcow2", "/images/zz.qcow2"
	for name, tc := range map[string]struct {
		info    string
		fails   bool
		removed []string
	}{
		"all deleted":     {`{"format":"qcow2","full-backing-filename":"` + base + `","backing-filename-format":"qcow2"}`, false, []string{top, base, other}},
		"top not":         {`{"format":"qcow2","full-backing-filename":"` + base + `","backing-filename-format":"qcow2"}`, true, []string{other}},
		"top not, broken": {"", true, nil},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := newHV(lv.DOMAIN_SHUTOFF)
			c.dom.configXML = domainWith(qemuDisk("file", "qcow2", `file="`+base+`"`, ""), qemuDisk("file", "qcow2", `file="`+top+`"`, ""), qemuDisk("file", "qcow2", `file="`+other+`"`, ""))
			hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
				switch {
				case args[len(args)-1] != top:
					return []byte(`{"format":"qcow2"}`), nil
				case tc.info == "":
					return nil, errors.New("exit status 1")
				}
				return []byte(tc.info), nil
			})
			if tc.fails {
				c.removeByPathOf = map[string]error{top: errors.New("not in a storage pool")}
			}
			got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil, false)
			if err != nil || !reflect.DeepEqual(c.removedByPath, tc.removed) || len(got.Removed)+len(got.Kept) != 3 {
				t.Fatalf("err = %v, removed %v, kept %v", err, c.removedByPath, got.Kept)
			}
		})
	}
}

// Two images that cannot be read to the end still go from the top down.
func TestDeleteVMOrdersImagesOverABrokenBase(t *testing.T) {
	const base, top = "/images/a-base.qcow2", "/images/b-top.qcow2"
	hv, c := newHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = domainWith(qemuDisk("file", "qcow2", `file="`+base+`"`, ""), qemuDisk("file", "qcow2", `file="`+top+`"`, ""))
	below := map[string]string{top: base, base: "/images/broken.qcow2"}
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if b := below[args[len(args)-1]]; b != "" {
			return []byte(`{"format":"qcow2","full-backing-filename":"` + b + `","backing-filename-format":"qcow2"}`), nil
		}
		return nil, errors.New("exit status 1")
	})
	c.removeByPathOf = map[string]error{top: errors.New("busy")}
	got, err := hv.DeleteVM(context.Background(), "vm-1", true, nil, false)
	if err != nil || len(c.removedByPath) != 0 || len(got.Kept) != 2 {
		t.Fatalf("err = %v, removed %v, kept %v", err, c.removedByPath, got.Kept)
	}
}
