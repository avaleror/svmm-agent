package libvirt

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	"github.com/virtmm/svmm-agent/internal/hypervisor"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
	"libvirt.org/go/libvirtxml"
)

const minMemory = 64 << 20

var bootDevices = []string{"hd", "cdrom", "network", "fd"}

// renamer is what a Domain offers to change its name (virDomainRename).
type renamer interface{ Rename(name string) error }

// ChangeVMSettings edits the saved definition of a VM: see ChangeVmSettingsCommand. Everything
// that can be refused is refused before the definition is touched.
func (h *Hypervisor) ChangeVMSettings(_ context.Context, cmd *agentv1.ChangeVmSettingsCommand) (hypervisor.SettingsChanged, error) {
	var out hypervisor.SettingsChanged
	c, err := h.connection()
	if err != nil {
		return out, err
	}
	d, err := h.lookup(cmd.GetVmUuid())
	if err != nil {
		return out, err
	}
	defer func() { _ = d.Free() }()

	if det, ok := d.(domainDetails); ok {
		if persistent, err := det.Persistent(); err == nil && !persistent {
			return out, fmt.Errorf("%w: a transient VM has no saved definition to change", hypervisor.ErrInvalidState)
		}
	}
	cfg, err := d.ConfigXML()
	if err != nil {
		return out, err
	}
	var dom libvirtxml.Domain
	if err := dom.Unmarshal(cfg); err != nil {
		return out, fmt.Errorf("reading the definition of the VM: %w", err)
	}
	off := !active(d)
	oldName := dom.Name

	s := &settings{dom: &dom, cmd: cmd, off: off, uri: h.uri}
	if err := s.apply(c, oldName); err != nil {
		return out, err
	}
	out.VMRef = hypervisor.VMRef{UUID: dom.UUID, Name: oldName}
	out.Changed, out.Notes = s.changed, s.notes
	if len(s.changed) == 0 {
		return out, nil
	}
	if !off {
		out.Notes = append(out.Notes, "The VM is running: the changes apply when it starts next.")
	}

	if slices.ContainsFunc(s.changed, func(k string) bool { return k != "name" }) {
		domXML, err := dom.Marshal()
		if err != nil {
			return out, fmt.Errorf("building the new definition: %w", err)
		}
		// A rename is done by libvirt after the definition, which keeps the old name until then.
		dom2 := keepMetadata(cfg, domXML)
		if s.renaming {
			dom2 = strings.Replace(dom2, "<name>"+cmd.GetName()+"</name>", "<name>"+oldName+"</name>", 1)
		}
		nd, err := c.DefineDomain(dom2)
		if err != nil {
			return out, err
		}
		_ = nd.Free()
	}
	if s.renaming {
		rn, ok := d.(renamer)
		if !ok {
			return out, hypervisor.ErrUnsupported
		}
		if err := rn.Rename(cmd.GetName()); err != nil {
			return out, fmt.Errorf("renaming the VM (the other changes were saved): %w", err)
		}
		out.Name = cmd.GetName()
	}
	return out, nil
}

// settings applies one command to a parsed definition.
type settings struct {
	dom      *libvirtxml.Domain
	cmd      *agentv1.ChangeVmSettingsCommand
	off      bool
	uri      string
	renaming bool
	changed  []string
	notes    []string
}

func (s *settings) apply(c Conn, oldName string) error {
	steps := []func(Conn, string) error{s.name, s.memory, s.vcpus, s.firmware, s.secureBoot, s.bootOrder, s.tuning}
	for _, step := range steps {
		if err := step(c, oldName); err != nil {
			return err
		}
	}
	return nil
}

func (s *settings) name(c Conn, oldName string) error {
	if s.cmd.Name == nil {
		return nil
	}
	name := s.cmd.GetName()
	if !domainxml.ValidName(name) {
		return refuseSpec("%q is not a valid VM name: use letters, digits, '.', '_' and '-', at most 64", name)
	}
	if name == oldName {
		return nil
	}
	if !s.off {
		return fmt.Errorf("%w: the VM must be shut off to be renamed", hypervisor.ErrInvalidState)
	}
	if other, err := c.LookupDomainByName(name); err == nil {
		_ = other.Free()
		return fmt.Errorf("%w: a VM named %q", hypervisor.ErrAlreadyExists, name)
	}
	s.dom.Name = name
	s.renaming = true
	s.changed = append(s.changed, "name")
	s.notes = append(s.notes, "The disk and variable store files keep their names.")
	return nil
}

func (s *settings) memory(Conn, string) error {
	if s.cmd.MemoryBytes == nil {
		return nil
	}
	bytes := s.cmd.GetMemoryBytes()
	if bytes < minMemory || bytes%(1<<20) != 0 {
		return refuseSpec("memory must be a whole number of MiB, at least 64 MiB")
	}
	kib := uint(bytes >> 10)
	dom := s.dom
	if dom.MaximumMemory != nil {
		return fmt.Errorf("%w: this VM has memory hotplug slots set by hand: change its XML instead", hypervisor.ErrInvalidState)
	}
	retuning := s.cmd.Tuning != nil // the new tuning is checked against the new memory
	if !retuning && dom.CPU != nil && dom.CPU.Numa != nil && len(dom.CPU.Numa.Cell) > 0 {
		var sum uint
		for _, cell := range dom.CPU.Numa.Cell {
			sum += toKiB(cell.Memory, cell.Unit)
		}
		if sum != kib {
			return fmt.Errorf("%w: this VM's NUMA cells hold %d MiB: change the cells in the same edit (Tuning), or set them first", hypervisor.ErrInvalidState, sum>>10)
		}
	}
	if mb := dom.MemoryBacking; !retuning && mb != nil && mb.MemoryHugePages != nil {
		for _, p := range mb.MemoryHugePages.Hugepages {
			if size := toKiB(p.Size, p.Unit); size > 0 && kib%size != 0 {
				return fmt.Errorf("%w: this VM uses %d KiB huge pages: memory must be a whole number of them (or change the huge pages in the same edit)", hypervisor.ErrInvalidState, size)
			}
		}
	}
	if dom.Memory != nil && dom.Memory.Value == kib && toKiB(dom.Memory.Value, dom.Memory.Unit) == uint(kib) &&
		(dom.CurrentMemory == nil || toKiB(dom.CurrentMemory.Value, dom.CurrentMemory.Unit) == kib) {
		return nil
	}
	dom.Memory = &libvirtxml.DomainMemory{Value: kib, Unit: "KiB"}
	if mt := dom.MemoryTune; mt != nil && mt.HardLimit != nil && dom.MemoryBacking != nil && dom.MemoryBacking.MemoryLocked != nil {
		// A locked guest needs a hard limit above its memory: it follows the memory.
		mt.HardLimit = &libvirtxml.DomainMemoryTuneLimit{Value: domainxml.LockedLimitKiB(uint64(kib)), Unit: "KiB"}
	}
	dom.CurrentMemory = &libvirtxml.DomainCurrentMemory{Value: kib, Unit: "KiB"}
	s.changed = append(s.changed, "memory")
	return nil
}

func (s *settings) vcpus(Conn, string) error {
	if s.cmd.Vcpus == nil {
		return nil
	}
	n := uint(s.cmd.GetVcpus())
	if n < 1 {
		return refuseSpec("a VM needs at least 1 vCPU")
	}
	dom := s.dom
	if dom.VCPUs != nil {
		return fmt.Errorf("%w: this VM has per-vCPU settings set by hand: change its XML instead", hypervisor.ErrInvalidState)
	}
	retuning := s.cmd.Tuning != nil // the new tuning is checked against the new vCPUs
	if !retuning && dom.CPU != nil && dom.CPU.Topology != nil {
		t := dom.CPU.Topology
		if total := uint(max(t.Sockets, 1) * max(t.Dies, 1) * max(t.Clusters, 1) * max(t.Cores, 1) * max(t.Threads, 1)); total != n {
			return fmt.Errorf("%w: the CPU topology of this VM is %d sockets x %d cores x %d threads = %d vCPUs: change the topology in the same edit (Tuning), or set it first", hypervisor.ErrInvalidState, t.Sockets, t.Cores, t.Threads, total)
		}
	}
	if dom.CPUTune != nil && !retuning {
		for _, pin := range dom.CPUTune.VCPUPin {
			if pin.VCPU >= n {
				return fmt.Errorf("%w: vCPU %d is pinned to host CPUs, and would no longer exist", hypervisor.ErrInvalidState, pin.VCPU)
			}
		}
	}
	if dom.VCPU != nil && dom.VCPU.Value == n && (dom.VCPU.Current == 0 || dom.VCPU.Current == n) {
		return nil
	}
	if dom.VCPU == nil {
		dom.VCPU = &libvirtxml.DomainVCPU{}
	}
	dom.VCPU.Value, dom.VCPU.Current = n, 0
	s.changed = append(s.changed, "vcpus")
	return nil
}

func (s *settings) firmware(Conn, string) error {
	if s.cmd.Firmware == nil {
		return nil
	}
	os := s.dom.OS
	if os == nil {
		return fmt.Errorf("%w: the definition has no <os> element", hypervisor.ErrInvalidState)
	}
	uefi := os.Firmware == "efi" || os.Loader != nil && os.Loader.Type == "pflash"
	var want bool
	switch s.cmd.GetFirmware() {
	case agentv1.VmSpec_FIRMWARE_UEFI:
		want = true
	case agentv1.VmSpec_FIRMWARE_BIOS:
	default:
		return refuseSpec("the firmware must be BIOS or UEFI")
	}
	if want == uefi {
		return nil
	}
	if !s.off {
		return fmt.Errorf("%w: the VM must be shut off to change its firmware", hypervisor.ErrInvalidState)
	}
	if !want && os.Type != nil && os.Type.Arch != "x86_64" && os.Type.Arch != "i686" {
		return fmt.Errorf("%w: only x86 VMs can use BIOS", hypervisor.ErrInvalidState)
	}
	os.Loader, os.NVRam, os.FirmwareInfo, os.Firmware = nil, nil, nil, ""
	if want {
		os.Firmware = "efi"
		s.notes = append(s.notes, "libvirt picks the UEFI image and makes a new variable store at the next start; a guest installed for BIOS may not boot with it.")
	} else {
		s.notes = append(s.notes, "The old variable store file stays on the host; a guest installed for UEFI may not boot with BIOS.")
		if f := s.dom.Features; f != nil {
			f.SMM = nil
		}
	}
	s.changed = append(s.changed, "firmware")
	return nil
}

func (s *settings) secureBoot(Conn, string) error {
	if s.cmd.SecureBoot == nil {
		return nil
	}
	on := s.cmd.GetSecureBoot()
	os := s.dom.OS
	if os == nil || os.Firmware != "efi" {
		if !on {
			return nil
		}
		return fmt.Errorf("%w: secure boot needs UEFI firmware picked by libvirt (set the firmware to UEFI first)", hypervisor.ErrInvalidState)
	}
	if on && os.Type != nil && !strings.HasPrefix(os.Type.Machine, "pc-q35") && os.Type.Machine != "q35" {
		return fmt.Errorf("%w: secure boot needs the q35 machine type, this VM has %q", hypervisor.ErrInvalidState, os.Type.Machine)
	}
	state := "no"
	if on {
		state = "yes"
	}
	if os.FirmwareInfo == nil {
		os.FirmwareInfo = &libvirtxml.DomainOSFirmwareInfo{}
	}
	found := false
	for i, f := range os.FirmwareInfo.Features {
		if f.Name == "secure-boot" {
			found = true
			if f.Enabled == state {
				return nil
			}
			os.FirmwareInfo.Features[i].Enabled = state
		}
	}
	if !found {
		if !on {
			return nil
		}
		os.FirmwareInfo.Features = append(os.FirmwareInfo.Features, libvirtxml.DomainOSFirmwareFeature{Name: "secure-boot", Enabled: "yes"})
	}
	if on {
		if s.dom.Features == nil {
			s.dom.Features = &libvirtxml.DomainFeatureList{}
		}
		s.dom.Features.SMM = &libvirtxml.DomainFeatureSMM{State: "on"}
	}
	s.changed = append(s.changed, "secure_boot")
	return nil
}

func (s *settings) bootOrder(Conn, string) error {
	if s.cmd.BootOrder == nil {
		return nil
	}
	devs := s.cmd.GetBootOrder().GetDevices()
	if len(devs) == 0 {
		return refuseSpec("the boot order needs at least one device")
	}
	for i, dev := range devs {
		if !slices.Contains(bootDevices, dev) {
			return refuseSpec("unknown boot device %q: use hd, cdrom, network or fd", dev)
		}
		if slices.Contains(devs[:i], dev) {
			return refuseSpec("boot device %q is listed twice", dev)
		}
	}
	if s.dom.OS == nil {
		return fmt.Errorf("%w: the definition has no <os> element", hypervisor.ErrInvalidState)
	}
	if hasDeviceBoot(s.dom) {
		return fmt.Errorf("%w: the boot order of this VM is set on its devices: change its XML instead", hypervisor.ErrInvalidState)
	}
	var cur []string
	for _, b := range s.dom.OS.BootDevices {
		cur = append(cur, b.Dev)
	}
	if slices.Equal(cur, devs) {
		return nil
	}
	s.dom.OS.BootDevices = nil
	for _, dev := range devs {
		s.dom.OS.BootDevices = append(s.dom.OS.BootDevices, libvirtxml.DomainBootDevice{Dev: dev})
	}
	s.changed = append(s.changed, "boot_order")
	return nil
}

// tuning replaces the tuning of the VM: see ChangeVmSettingsCommand.tuning. It runs after the
// memory and vCPU steps, so it is checked against what the VM will have.
func (s *settings) tuning(c Conn, _ string) error {
	if s.cmd.Tuning == nil {
		return nil
	}
	dom := s.dom
	if dom.VCPU == nil || dom.Memory == nil {
		return fmt.Errorf("%w: the definition has no memory or vCPU count", hypervisor.ErrInvalidState)
	}
	caps, err := c.GetCapabilities()
	if err != nil {
		return err
	}
	host := hostFor(caps)
	host.Session = strings.Contains(s.uri, "/session")
	host.Topology = tuningTopology(caps)

	before, err := dom.Marshal()
	if err != nil {
		return err
	}
	mem := uint64(toKiB(dom.Memory.Value, dom.Memory.Unit)) << 10
	if err := domainxml.ReplaceTuning(dom, s.cmd.GetTuning(), uint32(dom.VCPU.Value), mem, host); err != nil {
		return err
	}
	after, err := dom.Marshal()
	if err != nil {
		return err
	}
	if before == after {
		return nil
	}
	s.changed = append(s.changed, "tuning")
	if s.cmd.GetTuning().GetHugepageKib() != 0 || s.cmd.GetTuning().GetLockedMemory() {
		s.notes = append(s.notes, "Huge pages and locked memory are taken from the host when the VM starts: it will not start if the host cannot give them.")
	}
	return nil
}

// hasDeviceBoot says whether a disk or interface carries its own <boot order=>, which libvirt
// does not allow next to the boot order of <os>.
func hasDeviceBoot(dom *libvirtxml.Domain) bool {
	if dom.Devices == nil {
		return false
	}
	for _, d := range dom.Devices.Disks {
		if d.Boot != nil {
			return true
		}
	}
	for _, i := range dom.Devices.Interfaces {
		if i.Boot != nil {
			return true
		}
	}
	return false
}

// toKiB converts a libvirt size with its unit (KiB when empty) to KiB.
func toKiB(v uint, unit string) uint {
	switch strings.ToLower(unit) {
	case "", "kib", "k":
		return v
	case "b", "bytes":
		return v >> 10
	case "mib", "m":
		return v << 10
	case "gib", "g":
		return v << 20
	case "tib", "t":
		return v << 30
	}
	return v
}
