package libvirt_test

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

type devBoot = agentv1.ChangeVmSettingsCommand_DeviceBoot

func deviceOrder(devs ...*devBoot) *agentv1.ChangeVmSettingsCommand_DeviceBootOrder {
	return &agentv1.ChangeVmSettingsCommand_DeviceBootOrder{Devices: devs}
}

func disk(id string) *devBoot {
	return &devBoot{Kind: agentv1.ChangeVmSettingsCommand_DeviceBoot_KIND_DISK, Id: id}
}

func nic(id string) *devBoot {
	return &devBoot{Kind: agentv1.ChangeVmSettingsCommand_DeviceBoot_KIND_INTERFACE, Id: id}
}

func TestChangeSettingsDeviceBootOrder(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{
		DeviceBootOrder: deviceOrder(disk("sda"), nic("52:54:00:AA:BB:CC"), disk("vdb")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Changed, ",") != "boot_order" || len(c.defined) != 1 {
		t.Fatalf("changed %v, defined %d", got.Changed, len(c.defined))
	}
	x := c.defined[0]
	// Every device has an order (the listed ones first, then the rest); the <os> order is gone.
	if strings.Count(x, "<boot order=") != 4 || strings.Contains(x, `<boot dev=`) {
		t.Fatalf("expected an order on every device and none in <os>:\n%s", x)
	}
	for _, want := range []string{`<boot order="1">`, `<boot order="2">`, `<boot order="3">`, `<boot order="4">`} {
		if !strings.Contains(x, want) {
			t.Errorf("lacks %q:\n%s", want, x)
		}
	}
}

func TestChangeSettingsDeviceBootOrderReplacesTheOrderOfTheVM(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = strings.Replace(cloneXML, `<type arch="x86_64" machine="q35">hvm</type>`,
		`<type arch="x86_64" machine="q35">hvm</type><boot dev="cdrom"/>`, 1)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(disk("vda"))})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.defined[0], `<boot dev=`) || !strings.Contains(strings.Join(got.Notes, "|"), "replaced") {
		t.Fatalf("notes %v:\n%s", got.Notes, c.defined[0])
	}
}

func TestChangeSettingsDeviceBootOrderChangesAnOrderSetOnDevices(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	x := strings.Replace(cloneXML, `<target dev="vda" bus="virtio"/>`, `<target dev="vda" bus="virtio"/><boot order="1"/>`, 1)
	x = strings.Replace(x, `<target dev="vdb" bus="virtio"/>`, `<target dev="vdb" bus="virtio"/><boot order="2"/>`, 1)
	x = strings.Replace(x, `<target dev="sda" bus="sata"/>`, `<target dev="sda" bus="sata"/><boot order="3"/>`, 1)
	c.dom.configXML = strings.Replace(x, `<source network="default"/>`, `<source network="default"/><boot order="4"/>`, 1)
	// The same order, with the fallbacks that follow the listed devices, is no change.
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(disk("vda"), disk("vdb"), disk("sda"), nic("52:54:00:aa:bb:cc"))})
	if err != nil || len(got.Changed) != 0 || len(c.defined) != 0 {
		t.Fatalf("err %v, changed %v, defined %d", err, got.Changed, len(c.defined))
	}
	got, err = change(hv, &agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(nic("52:54:00:aa:bb:cc"), disk("vda"))})
	if err != nil || strings.Join(got.Changed, ",") != "boot_order" || len(c.defined) != 1 {
		t.Fatalf("err %v, changed %v", err, got.Changed)
	}
}

// A passthrough device cannot be listed: it keeps an order, after the others, that no other device has.
func TestChangeSettingsDeviceBootOrderMovesAPassthroughDevice(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = strings.Replace(cloneXML, "</devices>", `<hostdev mode="subsystem" type="pci" managed="yes"><source><address domain="0x0000" bus="0x41" slot="0x00" function="0x0"/></source><boot order="1"/></hostdev></devices>`, 1)
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(disk("vda"))}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`<boot order="(\d+)"`).FindAllStringSubmatch(c.defined[0], -1) {
		if seen[m[1]] {
			t.Fatalf("two devices have the order %s:\n%s", m[1], c.defined[0])
		}
		seen[m[1]] = true
	}
	_, hostdev, _ := strings.Cut(c.defined[0], "<hostdev")
	if !strings.Contains(hostdev, fmt.Sprintf(`<boot order="%d"`, len(seen))) {
		t.Fatalf("the passthrough device is not the last of %d:\n%s", len(seen), c.defined[0])
	}
}

func TestChangeSettingsDeviceBootOrderRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd  *agentv1.ChangeVmSettingsCommand
		want error
	}{
		"empty":           {&agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder()}, domainxml.ErrInvalidSpec},
		"listed twice":    {&agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(disk("vda"), disk("VDA"))}, domainxml.ErrInvalidSpec},
		"no kind":         {&agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(&devBoot{Id: "vda"})}, domainxml.ErrInvalidSpec},
		"unknown disk":    {&agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(disk("vdz"))}, hypervisor.ErrNotFound},
		"unknown nic":     {&agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(nic("52:54:00:00:00:00"))}, hypervisor.ErrNotFound},
		"missing is last": {&agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(disk("vda"), disk("vdz"))}, hypervisor.ErrNotFound},
		"both orders": {&agentv1.ChangeVmSettingsCommand{
			BootOrder:       &agentv1.ChangeVmSettingsCommand_BootOrder{Devices: []string{"hd"}},
			DeviceBootOrder: deviceOrder(disk("vda")),
		}, domainxml.ErrInvalidSpec},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
			_, err := change(hv, tc.cmd)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(c.defined) != 0 {
				t.Fatalf("something was defined: %d", len(c.defined))
			}
		})
	}
}

// A VM must still boot when what it lists first is gone: what is not listed follows.
func TestDeviceBootOrderKeepsTheOtherDevicesAsFallbacks(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	// Only the CD-ROM is listed. The disks and the network card must still have an order.
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{DeviceBootOrder: deviceOrder(disk("sda"))}); err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	if strings.Count(x, "<boot order=") != 4 {
		t.Fatalf("every disk, the CD-ROM and the interface need an order (4):\n%s", x)
	}
	i := func(sub string) int { return strings.Index(x, sub) }
	cd, vda, vdb, nic := i(`dev="sda"`), i(`dev="vda"`), i(`dev="vdb"`), i("52:54:00:aa:bb:cc")
	if cd < 0 || vda < 0 || vdb < 0 || nic < 0 {
		t.Fatalf("devices missing:\n%s", x)
	}
	// order="1" is the listed CD-ROM; the disks come next, then the interface.
	if !strings.Contains(x[cd:], `<boot order="1">`) {
		t.Fatalf("the listed device is not first:\n%s", x)
	}
	for _, want := range []string{`<boot order="2">`, `<boot order="3">`, `<boot order="4">`} {
		if !strings.Contains(x, want) {
			t.Errorf("lacks %s:\n%s", want, x)
		}
	}
}

func TestBootOrderByKindKeepsTheOtherKindsAsFallbacks(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	// Only the CD-ROM: with it gone, the VM must still be able to boot from its disk.
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{BootOrder: &agentv1.ChangeVmSettingsCommand_BootOrder{Devices: []string{"cdrom"}}}); err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	cdrom, hd, network := strings.Index(x, `<boot dev="cdrom">`), strings.Index(x, `<boot dev="hd">`), strings.Index(x, `<boot dev="network">`)
	if cdrom < 0 || hd < cdrom || network < hd {
		t.Fatalf("order is cdrom, hd, network; got %d %d %d:\n%s", cdrom, hd, network, x)
	}
	if strings.Contains(x, `<boot dev="fd">`) {
		t.Fatal("a floppy is not a fallback")
	}
}
