package domainxml

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"libvirt.org/go/libvirtxml"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// pciAddress is a PCI address as the host reports it: domain, bus, slot and function in hex,
// for example 0000:01:00.0.
var pciAddress = regexp.MustCompile(`^([0-9a-fA-F]{4,8}):([0-9a-fA-F]{2}):([0-9a-fA-F]{2})\.([0-7])$`)

// pciBridgeClass is the start of the PCI class of a PCI-to-PCI bridge (0x0604xx). A bridge in an
// IOMMU group is never given to a VM and does not have to be: the kernel does not bind it to a
// driver the VM would need.
const pciBridgeClass = "0x0604"

// ValidateHostDevices checks the spec's host devices against the devices the host reports
// (host.Devices). It refuses passthrough on a session connection (VFIO needs root), a malformed
// or repeated address, a device the host does not report, one it does not report as assignable
// (also when it cannot tell), and an IOMMU group that is not given whole: every other device of
// the group must be listed too, except PCI bridges.
func ValidateHostDevices(s *agentv1.VmSpec, host Host) error {
	devs := s.GetHostDevices()
	if len(devs) == 0 {
		return nil
	}
	if host.Session {
		return invalid("PCI passthrough needs a system connection (qemu:///system): VFIO needs root")
	}
	byAddr := map[string]*agentv1.HostResources_NodeDevice{}
	for _, d := range host.Devices {
		byAddr[strings.ToLower(d.GetAddress())] = d
	}

	asked := map[string]bool{}
	for _, hd := range devs {
		addr := strings.ToLower(hd.GetAddress())
		if !pciAddress.MatchString(addr) {
			return invalid("host device %q is not a PCI address such as 0000:01:00.0", hd.GetAddress())
		}
		if asked[addr] {
			return invalid("host device %s is listed twice", addr)
		}
		asked[addr] = true
		d, ok := byAddr[addr]
		if !ok {
			return invalid("the host has no PCI device %s", addr)
		}
		switch {
		case d.Assignable == nil:
			return invalid("the agent cannot tell whether host device %s can be given to a VM (no IOMMU information)", addr)
		case !d.GetAssignable():
			reason := d.GetAssignableReason()
			if reason == "" {
				reason = "not assignable"
			}
			return invalid("host device %s cannot be given to a VM: %s", addr, reason)
		}
	}

	// A group goes to the VM whole: VFIO refuses a group whose other devices still have host drivers.
	for addr := range asked {
		group := byAddr[addr].GetIommuGroup()
		var missing []string
		for _, other := range host.Devices {
			o := strings.ToLower(other.GetAddress())
			if other.GetIommuGroup() != group || asked[o] || strings.HasPrefix(other.GetClass(), pciBridgeClass) {
				continue
			}
			missing = append(missing, o)
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return invalid("host device %s is in IOMMU group %d with %s: a group goes to a VM whole, so list them too",
				addr, group, strings.Join(missing, ", "))
		}
	}
	return nil
}

// applyHostDevices adds a managed VFIO <hostdev> for each host device: libvirt detaches it from
// its host driver when the VM starts and gives it back when the VM stops. The addresses were
// checked by ValidateHostDevices.
func applyHostDevices(dom *libvirtxml.Domain, s *agentv1.VmSpec) {
	for _, hd := range s.GetHostDevices() {
		addr, err := parsePCIAddress(hd.GetAddress())
		if err != nil {
			continue
		}
		dom.Devices.Hostdevs = append(dom.Devices.Hostdevs, libvirtxml.DomainHostdev{
			Managed: "yes",
			SubsysPCI: &libvirtxml.DomainHostdevSubsysPCI{
				Driver: &libvirtxml.DomainHostdevSubsysPCIDriver{Name: "vfio"},
				Source: &libvirtxml.DomainHostdevSubsysPCISource{Address: addr},
			},
		})
	}
}

// parsePCIAddress turns 0000:01:00.0 into libvirt's address.
func parsePCIAddress(s string) (*libvirtxml.DomainAddressPCI, error) {
	m := pciAddress.FindStringSubmatch(s)
	if m == nil {
		return nil, fmt.Errorf("%w: %q is not a PCI address", ErrInvalidSpec, s)
	}
	var parts [4]uint
	for i := range parts {
		n, err := strconv.ParseUint(m[i+1], 16, 32)
		if err != nil {
			return nil, fmt.Errorf("%w: %q is not a PCI address", ErrInvalidSpec, s)
		}
		parts[i] = uint(n)
	}
	return &libvirtxml.DomainAddressPCI{Domain: &parts[0], Bus: &parts[1], Slot: &parts[2], Function: &parts[3]}, nil
}
