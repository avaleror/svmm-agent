package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/libvirt"
)

// onlyOK knows one pool volume, /pool/ok.img; any other path is in no pool.
type onlyOK struct{ *fakeConn }

var okPools = []libvirt.PoolInfo{dirPoolInfo("default", "/pool")}

func (onlyOK) VolumeAt(path string) (libvirt.VolumeRef, error) {
	if path == "/pool/ok.img" {
		return libvirt.VolumeRef{Pool: "default", Path: path}, nil
	}
	return libvirt.VolumeRef{}, lv.Error{Code: lv.ERR_NO_STORAGE_VOL, Message: "no storage vol " + path}
}

// TestDefineVMReadsDisksLikeLibvirt refuses XML where encoding/xml (last element or attribute
// wins, namespaces ignored) would check another path than the one libvirt (first wins) uses.
func TestDefineVMReadsDisksLikeLibvirt(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	dom := func(ns, disk string) string {
		return `<domain type="kvm"` + ns + `><name>x</name><memory>1048576</memory><devices>` + disk + `</devices></domain>`
	}
	const ns = ` xmlns:x="urn:x"`
	ok := dom("", `<disk type="file" device="disk"><source file="/pool/ok.img"/><target dev="vda"/></disk>`)
	if _, err := hv.DefineVM(context.Background(), ok, false); err != nil {
		t.Fatalf("a pool volume: %v", err)
	}
	bad := map[string]string{
		"two sources":        dom("", `<disk type="file"><source file="/etc/shadow"/><source file="/pool/ok.img"/><target dev="vda"/></disk>`),
		"namespaced file":    dom(ns, `<disk type="file"><source file="/etc/shadow" x:file="/pool/ok.img"/><target dev="vda"/></disk>`),
		"namespaced type":    dom(ns, `<disk type="file" x:type="volume"><source file="/etc/shadow"/><target dev="vda"/></disk>`),
		"two backing stores": dom("", `<disk type="file"><source file="/pool/ok.img"/><backingStore type="file"><source file="/etc/shadow"/></backingStore><backingStore/><target dev="vda"/></disk>`),
		"namespaced source":  dom(ns, `<disk type="file"><source file="/etc/shadow"/><x:source file="/pool/ok.img"/><target dev="vda"/></disk>`),
	}
	for name, x := range bad {
		if _, err := hv.DefineVM(context.Background(), x, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: want ErrInvalidSpec, got %v", name, err)
		}
	}
	if len(c.defined) != 1 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// TestDefineVMChecksDataStores: libvirt (10.10 and later) opens <source><dataStore> as the
// qcow2 external data file, so it is held to the same rules as a source.
func TestDefineVMChecksDataStores(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	dom := func(ns, src string) string {
		return `<domain type="kvm"` + ns + `><name>x</name><memory>1048576</memory><devices>` +
			`<disk type="file" device="disk"><driver name="qemu" type="qcow2"/>` + src + `<target dev="vda"/></disk></devices></domain>`
	}
	ok := dom("", `<source file="/pool/ok.img"><dataStore type="file"><format type="raw"/><source file="/pool/ok.img"/></dataStore></source>`)
	if _, err := hv.DefineVM(context.Background(), ok, false); err != nil {
		t.Fatalf("a data store in a pool: %v", err)
	}
	_, err := hv.DefineVM(context.Background(), dom("", `<source file="/pool/ok.img"><dataStore type="block"><format type="raw"/><source dev="/dev/sda"/></dataStore></source>`), false)
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("a data store on /dev/sda: %v", err)
	}
	const ns = ` xmlns:x="urn:x"`
	bad := map[string]string{
		"dir data store": dom("", `<source file="/pool/ok.img"><dataStore type="dir"><source dir="/"/></dataStore></source>`),
		"two data stores": dom("", `<source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/></dataStore>`+
			`<dataStore type="file"><source file="/pool/ok.img"/></dataStore></source>`),
		"two sources in a data store": dom("", `<source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/><source file="/pool/ok.img"/></dataStore></source>`),
		"namespaced data store":       dom(ns, `<source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/></dataStore><x:dataStore type="file"><source file="/pool/ok.img"/></x:dataStore></source>`),
		"in a backing store":          dom("", `<source file="/pool/ok.img"/><backingStore type="file"><source file="/pool/ok.img"><dataStore type="file"><source file="/etc/shadow"/></dataStore></source></backingStore>`),
	}
	for name, x := range bad {
		if _, err := hv.DefineVM(context.Background(), x, false); !errors.Is(err, domainxml.ErrInvalidSpec) {
			t.Errorf("%s: want ErrInvalidSpec, got %v", name, err)
		}
	}
	if len(c.defined) != 1 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// TestPoolVolumeDataFileMustBeAPoolVolume: libvirt's volume XML does not show a qcow2
// external data file, so qemu-img is asked about every image of the chain.
func TestPoolVolumeDataFileMustBeAPoolVolume(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	var asked []string
	dataFile := map[string]string{}
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		p := args[len(args)-1]
		asked = append(asked, p)
		if f, ok := dataFile[p]; ok {
			return []byte(`{"format":"qcow2","format-specific":{"type":"qcow2","data":{"data-file":"` + f + `"}}}`), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	define := func() error {
		_, err := hv.DefineVM(context.Background(), `<domain type="kvm"><name>x</name><memory>1048576</memory><devices>`+
			`<disk type="file" device="disk"><source file="/pool/ok.img"/><target dev="vda"/></disk></devices></domain>`, false)
		return err
	}
	if err := define(); err != nil || len(asked) != 1 || asked[0] != "/pool/ok.img" {
		t.Fatalf("no data file: %v asked=%v", err, asked)
	}
	dataFile["/pool/ok.img"] = "ok.img" // relative to the image: /pool/ok.img
	if err := define(); err != nil {
		t.Fatalf("a data file in a pool: %v", err)
	}
	dataFile["/pool/ok.img"] = "/dev/sda"
	err := define()
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("a data file on /dev/sda: %v", err)
	}
	err = hv.ChangeMedia(context.Background(), "vm-1", "sda", "/pool/ok.img")
	if !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("change media with a data file outside: %v", err)
	}
	// qemu-img cannot read it: refused, not passed.
	hv.SetToolRunner(func(string, ...string) ([]byte, error) { return nil, errors.New("exit 1") })
	if err := define(); err == nil {
		t.Fatal("an image qemu-img cannot read was accepted")
	}
	if len(c.defined) != 2 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// TestBackingChainIsReadFromTheHeader: libvirt does not probe block volumes (LVM, disk,
// iSCSI pools), so VolumeAt reports no backing file for a qcow2 header written into an LV.
// QEMU still follows the header: the chain is read from it with qemu-img.
func TestBackingChainIsReadFromTheHeader(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools}
	hv, _ := newHVWith(onlyOK{c})
	backing := "/dev/sda"
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if args[len(args)-1] == "/pool/ok.img" && backing != "" {
			return []byte(`{"format":"qcow2","backing-filename":"` + backing + `","full-backing-filename":"` + backing + `","backing-filename-format":"raw"}`), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	define := func() error {
		_, err := hv.DefineVM(context.Background(), `<domain type="kvm"><name>x</name><memory>1048576</memory><devices>`+
			`<disk type="block" device="disk"><driver name="qemu" type="qcow2"/><source dev="/pool/ok.img"/><target dev="vda"/></disk></devices></domain>`, false)
		return err
	}
	err := define()
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") || !strings.Contains(err.Error(), "backing file") {
		t.Fatalf("a header backing file on /dev/sda: %v", err)
	}
	backing = "/pool/ok.img"
	if err := define(); !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "loops") {
		t.Fatalf("a header backing loop: %v", err)
	}
	backing = ""
	if err := define(); err != nil {
		t.Fatalf("no backing file: %v", err)
	}
	if len(c.defined) != 1 {
		t.Fatalf("a refused define reached libvirt: %d", len(c.defined))
	}
}

// A <disk type="volume"> names a pool volume, but its header can still point anywhere: a guest
// can write a qcow2 header into a raw LV. Its image is checked like a path.
func TestVolumeDiskHeaderIsChecked(t *testing.T) {
	c := &fakeConn{dom: fakeDomain{uuid: "vm-1", name: "x"}, poolInfos: okPools,
		poolVols: map[string][]libvirt.VolumeInfo{"vg": {{Name: "lv", Path: "/pool/ok.img"}}}}
	hv, _ := newHVWith(onlyOK{c})
	backing := "/dev/sda"
	hv.SetToolRunner(func(_ string, args ...string) ([]byte, error) {
		if args[len(args)-1] == "/pool/ok.img" && backing != "" {
			return []byte(`{"format":"qcow2","full-backing-filename":"` + backing + `"}`), nil
		}
		return []byte(`{"format":"qcow2"}`), nil
	})
	define := func(pool, vol string) error {
		_, err := hv.DefineVM(context.Background(), `<domain type="kvm"><name>x</name><memory>1048576</memory><devices>`+
			`<disk type="volume" device="disk"><driver name="qemu" type="qcow2"/><source pool="`+pool+`" volume="`+vol+`"/><target dev="vda"/></disk></devices></domain>`, false)
		return err
	}
	if err := define("vg", "lv"); !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "/dev/sda") {
		t.Fatalf("a volume disk whose header names /dev/sda: %v", err)
	}
	if err := define("vg", "nope"); !errors.Is(err, domainxml.ErrInvalidSpec) {
		t.Fatalf("an unknown volume: %v", err)
	}
	backing = ""
	if err := define("vg", "lv"); err != nil || len(c.defined) != 1 {
		t.Fatalf("a clean volume disk: %v defined=%d", err, len(c.defined))
	}
}
