package libvirt_test

import (
	"errors"
	"strings"
	"testing"

	lv "libvirt.org/go/libvirt"

	"github.com/virtmm/svmm-agent/internal/domainxml"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

func TestChangeTuningReplacesAllOfIt(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{
		Vcpus: ptr(uint32(4)),
		Tuning: &agentv1.VmSpec_Tuning{
			Sockets: 1, Cores: 2, Threads: 2,
			VcpuPins:     []*agentv1.VmSpec_VcpuPin{{Vcpu: 3, HostCpus: "1"}},
			EmulatorCpus: "0",
			Iothreads:    2,
			HugepageKib:  2048, LockedMemory: true, NoBalloon: true, CpuCachePassthrough: true,
			NumaCells: []*agentv1.VmSpec_NumaCell{{Id: 0, Vcpus: "0-3", MemoryBytes: 1 << 30}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Changed, ",") != "vcpus,tuning" {
		t.Fatalf("changed = %v", got.Changed)
	}
	x := c.defined[0]
	for _, want := range []string{`<topology sockets="1" cores="2" threads="2">`, `<vcpupin vcpu="3" cpuset="1">`, `<emulatorpin cpuset="0">`,
		"<iothreads>2</iothreads>", `<page size="2048" unit="KiB">`, "<locked>", "<hard_limit", `<memballoon model="none">`, `<cache mode="passthrough">`, `<cell id="0" cpus="0-3"`,
		// What the command did not touch stays, and the vhostmd channel the tuning leaves out is gone.
		`file="/pool/a.qcow2"`, `<tpm model="tpm-crb">`} {
		if !strings.Contains(x, want) {
			t.Errorf("the definition lacks %q:\n%s", want, x)
		}
	}
	// The old pin to vCPU 0 is replaced, not added to.
	if strings.Contains(x, `<vcpupin vcpu="0"`) || strings.Contains(x, VhostmdName) {
		t.Errorf("the old tuning is still there:\n%s", x)
	}
	if !strings.Contains(strings.Join(got.Notes, " "), "Huge pages") {
		t.Errorf("notes = %v", got.Notes)
	}
}

const VhostmdName = "org.github.vhostmd.1"

func TestChangeTuningEmptyRemovesItAndVhostmdComesBack(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{}}); err != nil {
		t.Fatal(err)
	}
	x := c.defined[0]
	for _, gone := range []string{"<cputune", VhostmdName, "<memoryBacking", "<memtune"} {
		if strings.Contains(x, gone) {
			t.Errorf("%q should be gone:\n%s", gone, x)
		}
	}

	hv, c = settingsHV(lv.DOMAIN_SHUTOFF)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{
		Vhostmd: true, VcpuPins: []*agentv1.VmSpec_VcpuPin{{Vcpu: 0, HostCpus: "2"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	// The same tuning as before: nothing to define.
	if len(got.Changed) != 0 || len(c.defined) != 0 {
		t.Fatalf("an unchanged tuning was saved: %v, %d defined", got.Changed, len(c.defined))
	}
}

func TestChangeTuningKeepsWhatIsNotTuning(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_RUNNING)
	c.dom.configXML = strings.Replace(cloneXML, "<cputune>", `<cputune><shares>2048</shares>`, 1)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{EmulatorCpus: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.defined[0], "<shares>2048</shares>") || strings.Contains(c.defined[0], "<vcpupin") {
		t.Errorf("cputune:\n%s", c.defined[0])
	}
	if !strings.Contains(strings.Join(got.Notes, " "), "starts next") {
		t.Errorf("a running VM should be told: %v", got.Notes)
	}
}

func TestChangeTuningRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd  *agentv1.ChangeVmSettingsCommand
		want error
	}{
		"topology off":      {&agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{Sockets: 1, Cores: 3, Threads: 1}}, domainxml.ErrInvalidSpec},
		"pin vanishes":      {&agentv1.ChangeVmSettingsCommand{Vcpus: ptr(uint32(1)), Tuning: &agentv1.VmSpec_Tuning{VcpuPins: []*agentv1.VmSpec_VcpuPin{{Vcpu: 1, HostCpus: "0"}}}}, domainxml.ErrInvalidSpec},
		"huge pages memory": {&agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(1<<30 + 1<<20)), Tuning: &agentv1.VmSpec_Tuning{HugepageKib: 2048 * 1024}}, domainxml.ErrInvalidSpec},
		"numa memory":       {&agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{NumaCells: []*agentv1.VmSpec_NumaCell{{Id: 0, Vcpus: "0-1", MemoryBytes: 512 << 20}}}}, domainxml.ErrInvalidSpec},
		"bad cpu list":      {&agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{EmulatorCpus: "x"}}, domainxml.ErrInvalidSpec},
	} {
		t.Run(name, func(t *testing.T) {
			hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
			_, err := change(hv, tc.cmd)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(c.defined) != 0 {
				t.Fatal("something was changed")
			}
		})
	}
}

func TestChangeTuningOnASession(t *testing.T) {
	hv, c := newHV(lv.DOMAIN_SHUTOFF) // newHV is a session connection
	c.dom.uuid = "11111111-2222-3333-4444-555555555555"
	c.dom.configXML = cloneXML
	_, err := change(hv, &agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{HugepageKib: 2048}})
	if !errors.Is(err, domainxml.ErrInvalidSpec) || len(c.defined) != 0 {
		t.Fatalf("a session cannot take huge pages: %v", err)
	}
}

func TestChangeMemoryOfALockedGuestMovesTheHardLimit(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = strings.Replace(cloneXML, "<cputune>", `<memoryBacking><locked/></memoryBacking><memtune><hard_limit unit="KiB">2097152</hard_limit></memtune><cputune>`, 1)
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{MemoryBytes: ptr(uint64(4 << 30))}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.defined[0], ">5242880<") { // 4 GiB + 1 GiB
		t.Errorf("hard limit not moved:\n%s", c.defined[0])
	}
}

func TestChangeTuningIsCheckedAgainstTheHost(t *testing.T) {
	hv, c := tuned()
	c.dom.uuid, c.dom.configXML = "11111111-2222-3333-4444-555555555555", cloneXML
	c.dom.state = lv.DOMAIN_SHUTOFF
	_, err := change(hv, &agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{EmulatorCpus: "9"}})
	if !errors.Is(err, domainxml.ErrInvalidSpec) || !strings.Contains(err.Error(), "no CPU 9") || len(c.defined) != 0 {
		t.Fatalf("got %v", err)
	}
	if _, err := change(hv, &agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{EmulatorCpus: "1", HugepageKib: 2048}}); err != nil {
		t.Fatal(err)
	}
}

// libvirt writes the XML it keeps in its own way (dies and clusters of 1, units): sending the
// tuning the VM already has must not count as a change.
func TestChangeTuningTheSameAsLibvirtKeptItIsNoChange(t *testing.T) {
	hv, c := settingsHV(lv.DOMAIN_SHUTOFF)
	c.dom.configXML = strings.Replace(cloneXML, `<cputune><vcpupin vcpu="0" cpuset="2"/></cputune>`,
		`<memoryBacking><locked/></memoryBacking><memtune><hard_limit unit="KiB">2097152</hard_limit></memtune>`+
			`<cputune><vcpupin vcpu="0" cpuset="2"/><vcpupin vcpu="1" cpuset="3"/><emulatorpin cpuset="0-1"/></cputune>`+
			`<cpu><topology sockets="1" dies="1" clusters="1" cores="2" threads="1"/>`+
			`<numa><cell id="0" cpus="0-1" memory="1048576" unit="KiB"/></numa></cpu>`, 1)
	got, err := change(hv, &agentv1.ChangeVmSettingsCommand{Tuning: &agentv1.VmSpec_Tuning{
		Sockets: 1, Cores: 2, Threads: 1, LockedMemory: true, Vhostmd: true, EmulatorCpus: "0-1",
		VcpuPins:  []*agentv1.VmSpec_VcpuPin{{Vcpu: 0, HostCpus: "2"}, {Vcpu: 1, HostCpus: "3"}},
		NumaCells: []*agentv1.VmSpec_NumaCell{{Id: 0, Vcpus: "0-1", MemoryBytes: 1 << 30}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Changed) != 0 || len(c.defined) != 0 {
		t.Fatalf("an unchanged tuning was saved: %v", got.Changed)
	}
}
