package libvirt

import (
	"cmp"
	"context"
	"fmt"
	"math"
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
	steps := []func(Conn, string) error{s.name, s.memory, s.vcpus, s.firmware, s.secureBoot, s.bootOrder, s.deviceBootOrder, s.tuning}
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
	kib := bytes >> 10
	if kib > math.MaxUint {
		return refuseSpec("memory size %d KiB exceeds maximum supported integer size", kib)
	}
	dom := s.dom
	if dom.MaximumMemory != nil {
		return fmt.Errorf("%w: this VM has memory hotplug slots set by hand: change its XML instead", hypervisor.ErrInvalidState)
	}
	retuning := s.cmd.Tuning != nil // the new tuning is checked against the new memory
	if !retuning && dom.CPU != nil && dom.CPU.Numa != nil && len(dom.CPU.Numa.Cell) > 0 {
		var sum uint64
		for _, cell := range dom.CPU.Numa.Cell {
			sum += toKiB(uint64(cell.Memory), cell.Unit)
		}
		if sum != kib {
			return fmt.Errorf("%w: this VM's NUMA cells hold %d MiB: change the cells in the same edit (Tuning), or set them first", hypervisor.ErrInvalidState, sum>>10)
		}
	}
	if mb := dom.MemoryBacking; !retuning && mb != nil && mb.MemoryHugePages != nil {
		for _, p := range mb.MemoryHugePages.Hugepages {
			if size := toKiB(uint64(p.Size), p.Unit); size > 0 && kib%size != 0 {
				return fmt.Errorf("%w: this VM uses %d KiB huge pages: memory must be a whole number of them (or change the huge pages in the same edit)", hypervisor.ErrInvalidState, size)
			}
		}
	}
	if dom.Memory != nil && uint64(dom.Memory.Value) == kib && toKiB(uint64(dom.Memory.Value), dom.Memory.Unit) == kib &&
		(dom.CurrentMemory == nil || toKiB(uint64(dom.CurrentMemory.Value), dom.CurrentMemory.Unit) == kib) {
		return nil
	}
	dom.Memory = &libvirtxml.DomainMemory{Value: uint(kib), Unit: "KiB"}
	if mt := dom.MemoryTune; mt != nil && mt.HardLimit != nil && dom.MemoryBacking != nil && dom.MemoryBacking.MemoryLocked != nil {
		// A locked guest needs a hard limit above its memory: it follows the memory.
		mt.HardLimit = &libvirtxml.DomainMemoryTuneLimit{Value: domainxml.LockedLimitKiB(kib), Unit: "KiB"}
	}
	dom.CurrentMemory = &libvirtxml.DomainCurrentMemory{Value: uint(kib), Unit: "KiB"}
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
	if s.cmd.DeviceBootOrder != nil {
		return refuseSpec("boot_order and device_boot_order cannot be set together")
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
		return fmt.Errorf("%w: the boot order of this VM is set on its devices: change it with the order of devices", hypervisor.ErrInvalidState)
	}
	// What is not listed is tried after what is, so the VM still boots when a listed kind of
	// device is gone (a CD-ROM that was removed, a network card that was taken out).
	for _, dev := range []string{"hd", "cdrom", "network"} {
		if !slices.Contains(devs, dev) {
			devs = append(slices.Clone(devs), dev)
		}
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
	mem := toKiB(uint64(dom.Memory.Value), dom.Memory.Unit) << 10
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

// deviceBootOrder sets the boot order of single disks and interfaces: the first listed gets order
// 1, the next 2, and every other disk and interface none. The order of <os> goes, because libvirt
// does not allow both.
func (s *settings) deviceBootOrder(Conn, string) error {
	if s.cmd.DeviceBootOrder == nil {
		return nil
	}
	devs := s.cmd.GetDeviceBootOrder().GetDevices()
	if len(devs) == 0 {
		return refuseSpec("the boot order needs at least one device")
	}
	if s.dom.OS == nil || s.dom.Devices == nil {
		return fmt.Errorf("%w: the definition has no <os> or devices", hypervisor.ErrInvalidState)
	}
	// Find every device first, so nothing is changed when one is missing or listed twice.
	var disks []int
	var nics []int
	order := map[string]uint{}
	for i, dev := range devs {
		key := dev.GetKind().String() + "/" + strings.ToLower(dev.GetId())
		if _, dup := order[key]; dup {
			return refuseSpec("boot device %q is listed twice", dev.GetId())
		}
		order[key] = uint(i + 1)
		idx, err := s.findBootDevice(dev)
		if err != nil {
			return err
		}
		if dev.GetKind() == agentv1.ChangeVmSettingsCommand_DeviceBoot_KIND_DISK {
			disks = append(disks, idx)
		} else {
			nics = append(nics, idx)
		}
	}
	before := s.deviceOrders()
	for i := range s.dom.Devices.Disks {
		s.dom.Devices.Disks[i].Boot = nil
	}
	for i := range s.dom.Devices.Interfaces {
		s.dom.Devices.Interfaces[i].Boot = nil
	}
	others := s.otherBoots()
	n := 0
	for _, dev := range devs {
		n++
		if dev.GetKind() == agentv1.ChangeVmSettingsCommand_DeviceBoot_KIND_DISK {
			s.dom.Devices.Disks[disks[0]].Boot = &libvirtxml.DomainDeviceBoot{Order: uint(n)}
			disks = disks[1:]
		} else {
			s.dom.Devices.Interfaces[nics[0]].Boot = &libvirtxml.DomainDeviceBoot{Order: uint(n)}
			nics = nics[1:]
		}
	}
	n = s.appendUnlistedDevices(n)
	for i, boot := range others {
		boot.Order = uint(n + i + 1)
	}
	hadOS := len(s.dom.OS.BootDevices) > 0
	s.dom.OS.BootDevices = nil
	if !hadOS && before == s.deviceOrders() {
		return nil
	}
	s.changed = append(s.changed, "boot_order")
	if hadOS {
		s.notes = append(s.notes, "The boot order of the whole VM was replaced by the order of these devices.")
	}
	return nil
}

// appendUnlistedDevices gives the disks, CD-ROMs and interfaces that were not listed an order after
// the listed ones (disks first, then CD-ROMs, then interfaces). A VM that lists a device first must
// still boot when that device is gone, has no media or does not answer: the firmware then goes on
// to the next one, and without this it would have nothing else to try.
func (s *settings) appendUnlistedDevices(n int) int {
	for _, kind := range []string{"hd", "cdrom"} {
		for i := range s.dom.Devices.Disks {
			d := &s.dom.Devices.Disks[i]
			if d.Boot == nil && diskKind(d.Device) == kind {
				n++
				d.Boot = &libvirtxml.DomainDeviceBoot{Order: uint(n)}
			}
		}
	}
	for i := range s.dom.Devices.Interfaces {
		if s.dom.Devices.Interfaces[i].Boot == nil {
			n++
			s.dom.Devices.Interfaces[i].Boot = &libvirtxml.DomainDeviceBoot{Order: uint(n)}
		}
	}
	return n
}

// otherBoots is the boot entries of the passthrough and redirected devices, first to last. They
// cannot be listed, and no two devices may have the same number.
func (s *settings) otherBoots() []*libvirtxml.DomainDeviceBoot {
	var out []*libvirtxml.DomainDeviceBoot
	for _, d := range s.dom.Devices.Hostdevs {
		if d.Boot != nil {
			out = append(out, d.Boot)
		}
	}
	for _, d := range s.dom.Devices.RedirDevs {
		if d.Boot != nil {
			out = append(out, d.Boot)
		}
	}
	slices.SortStableFunc(out, func(a, b *libvirtxml.DomainDeviceBoot) int { return cmp.Compare(a.Order, b.Order) })
	return out
}

// diskKind is the kind of boot device a <disk> is, in the words of the boot order of the VM.
func diskKind(device string) string {
	switch device {
	case "cdrom":
		return "cdrom"
	case "floppy":
		return "fd"
	}
	return "hd"
}

// findBootDevice returns the index, in the disks or the interfaces, of the device a boot entry
// names, or NOT_FOUND.
func (s *settings) findBootDevice(dev *agentv1.ChangeVmSettingsCommand_DeviceBoot) (int, error) {
	id := strings.ToLower(dev.GetId())
	switch dev.GetKind() {
	case agentv1.ChangeVmSettingsCommand_DeviceBoot_KIND_DISK:
		for i, d := range s.dom.Devices.Disks {
			if d.Target != nil && strings.EqualFold(d.Target.Dev, id) {
				return i, nil
			}
		}
	case agentv1.ChangeVmSettingsCommand_DeviceBoot_KIND_INTERFACE:
		for i, n := range s.dom.Devices.Interfaces {
			if n.MAC != nil && strings.EqualFold(n.MAC.Address, id) {
				return i, nil
			}
		}
	default:
		return 0, refuseSpec("a boot device needs a kind: disk or interface")
	}
	return 0, fmt.Errorf("%w: the VM has no %s %q", hypervisor.ErrNotFound, strings.ToLower(strings.TrimPrefix(dev.GetKind().String(), "KIND_")), dev.GetId())
}

// deviceOrders is the boot order of the devices as one string, to compare.
func (s *settings) deviceOrders() string {
	var b strings.Builder
	for _, d := range s.dom.Devices.Disks {
		if d.Boot != nil && d.Target != nil {
			fmt.Fprintf(&b, "d:%s=%d;", d.Target.Dev, d.Boot.Order)
		}
	}
	for _, n := range s.dom.Devices.Interfaces {
		if n.Boot != nil && n.MAC != nil {
			fmt.Fprintf(&b, "n:%s=%d;", n.MAC.Address, n.Boot.Order)
		}
	}
	for _, o := range s.otherBoots() {
		fmt.Fprintf(&b, "o:%d;", o.Order)
	}
	return b.String()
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
func toKiB(v uint64, unit string) uint64 {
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
