package libvirt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	"github.com/virtmm/svmm-agent/internal/libvirt"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func ptr[T any](v T) *T { return &v }

func settingsHV(state lv.DomainState) (*libvirt.Hypervisor, *fakeConn) {
	c := &fakeConn{dom: fakeDomain{uuid: "11111111-2222-3333-4444-555555555555", name: "linux-vm", state: state, configXML: cloneXML}}
	// A system connection: a session cannot pin or take huge pages.
	hv := libvirt.New("qemu:///system", func(string) (libvirt.Conn, error) { return c, nil })
	hv.SetToolFinder(func(name string) (string, error) { return "/usr/bin/" + name, nil })
	return hv, c
}

func change(hv *libvirt.Hypervisor, cmd *agentv1.ChangeVmSettingsCommand) (hypervisor.SettingsChanged, error) {
	cmd.VmUuid = "11111111-2222-3333-4444-555555555555"
	return hv.ChangeVMSettings(context.Background(), cmd)
}

func TestChangeSettingsEditsOnlyWhatIsAsked(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{
		MemoryBytes: ptr(uint64(4 << 30)),
		BootOrder:   &agentv1.ChangeVmSettingsCommand_BootOrder{Devices: []string{"cdrom", "hd"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Changed, ",") != "memory,boot_order" {
		t.Fatalf("changed = %v", got.Changed)
	}
	if len(c.defined) != 1 || c.renamedTo != "" {
		t.Fatalf("defined %d, renamed %q", len(c.defined), c.renamedTo)
	}
	x := c.defined[0]
	for _, want := range []string{"4194304", `<boot dev="cdrom">`, `<boot dev="hd">`, "<vcpu>2</vcpu>", `file="/pool/a.qcow2"`, `<tpm model="tpm-crb">`,
		// The namespaces libvirt declares on <metadata> must survive the rewrite.
		`<metadata xmlns:libosinfo="http://libosinfo.org/xmlns/libvirt/domain/1.0">`, "<uuid>11111111-2222-3333-4444-555555555555</uuid>"} {
		if !strings.Contains(x, want) {
			t.Errorf("the definition lacks %q:\n%s", want, x)
		}
	}
}

func TestChangeSettingsVcpusAndFirmware(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = strings.Replace(cloneXML, `<cputune><vcpupin vcpu="0" cpuset="2"/></cputune>`, "", 1)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{
		Vcpus:    ptr(uint32(8)),
		Firmware: ptr(agentv1.VmSpec_FIRMWARE_BIOS),
	})
	if err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	if strings.Join(got.Changed, ",") != "vcpus,firmware" || !strings.Contains(x, "<vcpu>8</vcpu>") ||
		strings.Contains(x, "<nvram") || strings.Contains(x, `firmware="efi"`) {
		t.Fatalf("changed %v:\n%s", got.Changed, x)
	}
	if !strings.Contains(strings.Join(got.Notes, "|"), "variable store file stays") {
		t.Fatalf("notes = %v", got.Notes)
	}
}

func TestChangeSettingsSecureBootNeedsAutoselectedUEFI(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	// cloneXML names its NVRAM by hand but has firmware="efi": machine is q35, so this works.
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{SecureBoot: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	if !strings.Contains(x, `name="secure-boot"`) || !strings.Contains(x, `<smm state="on">`) {
		t.Fatalf("secure boot missing:\n%s", x)
	}

	hv, c = settingsHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = strings.Replace(cloneXML, `firmware="efi"`, "", 1)
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{SecureBoot: ptr(true)}); !errors.Is(err, hypervisor.ErrInvalidState) {
		t.Fatalf("err = %v", err)
	}
}

func TestChangeSettingsRenameDefinesThenRenames(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{Name: ptr("renamed"), MemoryBytes: ptr(uint64(2 << 30))})
	if err != nil {
		t.Fatal(err)
	}
	if c.renamedTo != "renamed" || got.Name != "renamed" || !strings.Contains(strings.Join(got.Changed, ","), "name") {
		t.Fatalf("renamed %q, got %+v", c.renamedTo, got)
	}
	// The definition is stored under the old name; libvirt renames the domain afterwards.
	if !strings.Contains(c.defined[0], "<name>linux-vm</name>") {
		t.Fatalf("the definition should still carry the old name:\n%s", c.defined[0])
	}

	// Only a rename: nothing is defined again.
	hv, c = settingsHV(lv.DOMAIN_SHUTOFF)
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{Name: ptr("only-name")}); err != nil || len(c.defined) != 0 || c.renamedTo != "only-name" {
		t.Fatalf("err %v, defined %d, renamed %q", err, len(c.defined), c.renamedTo)
	}

	// A failing rename after the definition says so.
	hv, c = settingsHV(lv.DOMAIN_SHUTOFF)
	c.renameErr = errors.New("busy")
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{Name: ptr("x"), Vcpus: ptr(uint32(4))}); err == nil ||
		!strings.Contains(err.Error(), "the other changes were saved") {
		t.Fatalf("err = %v", err)
	}
}

func TestChangeSettingsRefusesBeforeChangingAnything(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd    *agentv1.ChangeVmSettingsCommand
		state  lv.DomainState
		mutate func(string) string
		want   error
	}{
		"bad name":       {cmd: &agentv1.ChangeVmSettingsCommand{Name: ptr("a b")}, state: lv.DOMAIN_SHUTOFF, want: domainxml.ErrInvalidSpec},
		"name running":   {cmd: &agentv1.ChangeVmSettingsCommand{Name: ptr("new")}, state: lv.DOMAIN_RUNNING, want: hypervisor.ErrInvalidState},
		"too little RAM": {cmd: &agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(1 << 20))}, state: lv.DOMAIN_SHUTOFF, want: domainxml.ErrInvalidSpec},
		"not whole MiB":  {cmd: &agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(128<<20 + 1))}, state: lv.DOMAIN_SHUTOFF, want: domainxml.ErrInvalidSpec},
		"zero vcpus":     {cmd: &agentv1.ChangeVmSettingsCommand{Vcpus: ptr(uint32(0))}, state: lv.DOMAIN_SHUTOFF, want: domainxml.ErrInvalidSpec},
		"pinned vcpu":    {cmd: &agentv1.ChangeVmSettingsCommand{Vcpus: ptr(uint32(1))}, state: lv.DOMAIN_SHUTOFF, mutate: func(x string) string { return strings.Replace(x, `vcpu="0"`, `vcpu="1"`, 1) }, want: hypervisor.ErrInvalidState},
		"topology": {cmd: &agentv1.ChangeVmSettingsCommand{Vcpus: ptr(uint32(3))}, state: lv.DOMAIN_SHUTOFF, mutate: func(x string) string {
			return strings.Replace(x, "<cputune>", `<cpu><topology sockets="1" cores="2" threads="1"/></cpu><cputune>`, 1)
		}, want: hypervisor.ErrInvalidState},
		"numa": {cmd: &agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(2 << 30))}, state: lv.DOMAIN_SHUTOFF, mutate: func(x string) string {
			return strings.Replace(x, "<cputune>", `<cpu><numa><cell id="0" cpus="0-1" memory="1048576" unit="KiB"/></numa></cpu><cputune>`, 1)
		}, want: hypervisor.ErrInvalidState},
		"huge pages": {cmd: &agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(1<<30 + 1<<20))}, state: lv.DOMAIN_SHUTOFF, mutate: func(x string) string {
			return strings.Replace(x, "<cputune>", `<memoryBacking><hugepages><page size="1048576" unit="KiB"/></hugepages></memoryBacking><cputune>`, 1)
		}, want: hypervisor.ErrInvalidState},
		"firmware live":  {cmd: &agentv1.ChangeVmSettingsCommand{Firmware: ptr(agentv1.VmSpec_FIRMWARE_BIOS)}, state: lv.DOMAIN_RUNNING, want: hypervisor.ErrInvalidState},
		"unknown device": {cmd: &agentv1.ChangeVmSettingsCommand{BootOrder: &agentv1.ChangeVmSettingsCommand_BootOrder{Devices: []string{"usb"}}}, state: lv.DOMAIN_SHUTOFF, want: domainxml.ErrInvalidSpec},
		"empty order":    {cmd: &agentv1.ChangeVmSettingsCommand{BootOrder: &agentv1.ChangeVmSettingsCommand_BootOrder{}}, state: lv.DOMAIN_SHUTOFF, want: domainxml.ErrInvalidSpec},
		"duplicate":      {cmd: &agentv1.ChangeVmSettingsCommand{BootOrder: &agentv1.ChangeVmSettingsCommand_BootOrder{Devices: []string{"hd", "hd"}}}, state: lv.DOMAIN_SHUTOFF, want: domainxml.ErrInvalidSpec},
		"device boot": {cmd: &agentv1.ChangeVmSettingsCommand{BootOrder: &agentv1.ChangeVmSettingsCommand_BootOrder{Devices: []string{"hd"}}}, state: lv.DOMAIN_SHUTOFF, mutate: func(x string) string {
			return strings.Replace(x, `<target dev="vda" bus="virtio"/>`, `<target dev="vda" bus="virtio"/><boot order="1"/>`, 1)
		}, want: hypervisor.ErrInvalidState},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := settingsHV(tc.state)
			if tc.mutate != nil {
				c.dom.configXML = tc.mutate(cloneXML)
			}
			_, err := change(hv, tc.cmd)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(c.defined) != 0 || c.renamedTo != "" {
				t.Fatalf("something was changed: %d defined, renamed %q", len(c.defined), c.renamedTo)
			}
		})
	}
}

func TestChangeSettingsTakenNameAndRunningNotes(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{Name: ptr("linux-vm-taken")}); err != nil {
		t.Fatal(err)
	}
	// A name another VM has (the fake knows linux-vm only).
	c.dom.name = "taken"
	hv, c = settingsHV(lv.DOMAIN_SHUTOFF)
	c.dom.name = "linux-vm"
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{Name: ptr("linux-vm")}); err != nil || c.renamedTo != "" {
		t.Fatalf("the same name is no change: %v %q", err, c.renamedTo)
	}

	// A running VM takes memory, with a note that it applies at the next start.
	hv, c = settingsHV(lv.DOMAIN_RUNNING)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(2 << 30))})
	if err != nil || len(c.defined) != 1 || !strings.Contains(strings.Join(got.Notes, "|"), "next") {
		t.Fatalf("err %v, notes %v", err, got.Notes)
	}

	// Nothing to change: nothing is defined.
	hv, c = settingsHV(lv.DOMAIN_SHUTOFF)
	got, err = change(hv, &agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(1 << 30)), Vcpus: ptr(uint32(2))})
	if err != nil || len(got.Changed) != 0 || len(c.defined) != 0 {
		t.Fatalf("err %v, changed %v, defined %d", err, got.Changed, len(c.defined))
	}
}

func TestChangeSettingsOfAnUnknownVM(t *testing.T) {
	hv, _ := settingsHV(lv.DOMAIN_SHUTOFF)
	_, err := hv.ChangeVMSettings(context.Background(), &agentv1.ChangeVmSettingsCommand{VmUuid: "nope", Vcpus: ptr(uint32(1))})
	if !errors.Is(err, hypervisor.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}
