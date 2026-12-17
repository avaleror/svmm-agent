package domainxml

import (
	"reflect"

	"google.golang.org/protobuf/proto"
	"libvirt.org/go/libvirtxml"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// ReplaceTuning replaces all the tuning of an existing definition with t: pinning, vCPU
// topology, NUMA cells, huge pages, locked memory, the balloon, cache passthrough and the
// vhostmd channel. What t leaves out is removed; an empty t removes the tuning. Everything else
// in dom (shares and quotas, other backing options, other devices) stays. t is checked as for a
// new VM, against the memory and vCPUs dom will have (`vcpus`, `mem` in bytes) and the host.
// dom is only changed when the check passes.
func ReplaceTuning(dom *libvirtxml.Domain, t *agentv1.VmSpec_Tuning, vcpus uint32, mem uint64, host Host) error {
	spec := &agentv1.VmSpec{Vcpus: vcpus, MemoryBytes: mem, Tuning: t}
	if err := ValidateTuning(spec, host); err != nil {
		return err
	}
	var oldTopology *libvirtxml.DomainCPUTopology
	if dom.CPU != nil {
		oldTopology = dom.CPU.Topology
	}
	// A channel the VM has keeps its socket settings; it is only added when the VM has none.
	if t.GetVhostmd() && HasVhostmdChannel(dom) {
		spec.Tuning = proto.Clone(t).(*agentv1.VmSpec_Tuning)
		spec.Tuning.Vhostmd = false
		clearTuning(dom, true)
	} else {
		clearTuning(dom, false)
	}
	applyTuning(dom, spec, host)
	// libvirt writes dies and clusters of 1 itself: a topology that did not change stays as it was,
	// so that an unchanged tuning is seen as unchanged.
	if nt, ot := dom.CPU.Topology, oldTopology; nt != nil && ot != nil &&
		nt.Sockets == ot.Sockets && nt.Cores == ot.Cores && nt.Threads == ot.Threads &&
		max(ot.Dies, 1) == 1 && max(ot.Clusters, 1) == 1 {
		dom.CPU.Topology = ot
	}
	tidyTuning(dom)
	return nil
}

// clearTuning removes what applyTuning adds.
func clearTuning(dom *libvirtxml.Domain, keepVhostmd bool) {
	if c := dom.CPU; c != nil {
		c.Topology, c.Cache, c.Numa = nil, nil, nil
	}
	if ct := dom.CPUTune; ct != nil {
		ct.VCPUPin, ct.EmulatorPin, ct.IOThreadPin = nil, nil, nil
	}
	dom.IOThreads = 0
	dom.NUMATune = nil
	if mb := dom.MemoryBacking; mb != nil {
		if mb.MemoryLocked != nil && dom.MemoryTune != nil {
			// The hard limit goes with the lock: applyTuning sets it only for a locked guest.
			dom.MemoryTune.HardLimit = nil
		}
		mb.MemoryHugePages, mb.MemoryNosharepages, mb.MemoryLocked = nil, nil, nil
	}
	if dom.Devices == nil {
		dom.Devices = &libvirtxml.DomainDeviceList{}
	}
	if b := dom.Devices.MemBalloon; b != nil && b.Model == "none" {
		dom.Devices.MemBalloon = nil
	}
	kept := dom.Devices.Channels[:0]
	for _, ch := range dom.Devices.Channels {
		if !keepVhostmd && isVhostmd(ch) {
			continue
		}
		kept = append(kept, ch)
	}
	dom.Devices.Channels = kept
}

// tidyTuning drops the elements clearing left empty, so that the definition does not grow
// empty <cpu/>, <cputune/>, <memoryBacking/> and <memtune/> elements.
func tidyTuning(dom *libvirtxml.Domain) {
	if dom.CPU != nil && reflect.DeepEqual(*dom.CPU, libvirtxml.DomainCPU{}) {
		dom.CPU = nil
	}
	if dom.CPUTune != nil && reflect.DeepEqual(*dom.CPUTune, libvirtxml.DomainCPUTune{}) {
		dom.CPUTune = nil
	}
	if dom.MemoryBacking != nil && reflect.DeepEqual(*dom.MemoryBacking, libvirtxml.DomainMemoryBacking{}) {
		dom.MemoryBacking = nil
	}
	if dom.MemoryTune != nil && reflect.DeepEqual(*dom.MemoryTune, libvirtxml.DomainMemoryTune{}) {
		dom.MemoryTune = nil
	}
}

func isVhostmd(ch libvirtxml.DomainChannel) bool {
	return ch.Target != nil && ch.Target.VirtIO != nil && ch.Target.VirtIO.Name == VhostmdChannel
}

// HasVhostmdChannel reports whether a parsed definition has the vhostmd channel.
func HasVhostmdChannel(dom *libvirtxml.Domain) bool {
	if dom.Devices == nil {
		return false
	}
	for _, ch := range dom.Devices.Channels {
		if isVhostmd(ch) {
			return true
		}
	}
	return false
}
