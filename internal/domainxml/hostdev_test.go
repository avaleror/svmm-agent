package domainxml_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

// hostWithDevices has a GPU with its audio function in group 14 (behind a bridge), a NIC alone in
// group 21, a disk controller the host uses, and a device whose state is unknown.
func hostWithDevices() domainxml.Host {
	return domainxml.Host{Arch: "x86_64", KVM: true, Devices: []*agentv1.HostResources_NodeDevice{
		{Address: "0000:00:01.0", Class: "0x060400", IommuGroup: 14, Driver: "pcieport", Assignable: no(), AssignableReason: "used by the host"},
		{Address: "0000:01:00.0", Class: "0x030000", IommuGroup: 14, Driver: "vfio-pci", Assignable: yes()},
		{Address: "0000:01:00.1", Class: "0x040300", IommuGroup: 14, Driver: "vfio-pci", Assignable: yes()},
		{Address: "0000:41:00.0", Class: "0x020000", IommuGroup: 21, Driver: "vfio-pci", Assignable: yes()},
		{Address: "0000:03:00.0", Class: "0x010802", IommuGroup: 20, Driver: "nvme", Assignable: no(), AssignableReason: "used by the host (nvme0n1)"},
		{Address: "0000:05:00.0", Class: "0x020000", IommuGroup: 30, Driver: "e1000e"},
	}}
}

func withDevices(addrs ...string) *agentv1.VmSpec {
	s := &agentv1.VmSpec{Name: "gpu", MemoryBytes: 1 << 30, Vcpus: 2,
		Disk:   &agentv1.VmSpec_Disk{Kind: agentv1.VmSpec_Disk_KIND_NONE},
		Source: &agentv1.VmSpec_InstallSource{Kind: agentv1.VmSpec_InstallSource_KIND_PXE}}
	for _, a := range addrs {
		s.HostDevices = append(s.HostDevices, &agentv1.VmSpec_HostDevice{Address: a})
	}
	return s
}

func TestBuildHostDevices(t *testing.T) {
	out, err := domainxml.Build(withDevices("0000:01:00.0", "0000:01:00.1", "0000:41:00.0"), hostWithDevices(), "")
	if err != nil {
		t.Fatal(err)
	}
	var dom libvirtxml.Domain
	if err := dom.Unmarshal(out); err != nil {
		t.Fatal(err)
	}
	if n := len(dom.Devices.Hostdevs); n != 3 {
		t.Fatalf("want 3 hostdevs, got %d:\n%s", n, out)
	}
	h := dom.Devices.Hostdevs[2]
	a := h.SubsysPCI.Source.Address
	if h.Managed != "yes" || h.SubsysPCI.Driver.Name != "vfio" || *a.Domain != 0 || *a.Bus != 0x41 || *a.Slot != 0 || *a.Function != 0 {
		t.Errorf("hostdev = %+v, address %d:%d:%d.%d", h, *a.Domain, *a.Bus, *a.Slot, *a.Function)
	}
	if !strings.Contains(out, `<hostdev mode="subsystem" type="pci" managed="yes">`) {
		t.Errorf("no managed PCI hostdev in:\n%s", out)
	}
}

func TestNoHostDevicesChangesNothing(t *testing.T) {
	out, err := domainxml.Build(withDevices(), domainxml.Host{Arch: "x86_64", KVM: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "hostdev") {
		t.Errorf("hostdev without host devices:\n%s", out)
	}
}

func TestHostDeviceRefusals(t *testing.T) {
	session := hostWithDevices()
	session.Session = true
	cases := []struct {
		name string
		spec *agentv1.VmSpec
		host domainxml.Host
		want string
	}{
		{"session", withDevices("0000:41:00.0"), session, "system connection"},
		{"malformed", withDevices("41:00.0"), hostWithDevices(), "not a PCI address"},
		{"twice", withDevices("0000:41:00.0", "0000:41:00.0"), hostWithDevices(), "listed twice"},
		{"unknown", withDevices("0000:99:00.0"), hostWithDevices(), "no PCI device 0000:99:00.0"},
		{"used by the host", withDevices("0000:03:00.0"), hostWithDevices(), "used by the host (nvme0n1)"},
		{"assignable unknown", withDevices("0000:05:00.0"), hostWithDevices(), "cannot tell"},
		{"half a group", withDevices("0000:01:00.0"), hostWithDevices(), "IOMMU group 14 with 0000:01:00.1"},
		{"no device list", withDevices("0000:41:00.0"), domainxml.Host{Arch: "x86_64", KVM: true}, "no PCI device"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := domainxml.Build(c.spec, c.host, "")
			if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want one containing %q", err, c.want)
			}
		})
	}
}

func TestHostDeviceAddressIsCaseInsensitive(t *testing.T) {
	host := hostWithDevices()
	host.Devices = append(host.Devices, &agentv1.HostResources_NodeDevice{Address: "0000:af:00.0", Class: "0x020000", IommuGroup: 40, Assignable: yes()})
	if err := domainxml.ValidateHostDevices(withDevices("0000:AF:00.0"), host); err != nil {
		t.Errorf("upper-case address refused: %v", err)
	}
}
