package fake_test

import (
	"context"
	"strings"
	"testing"

	"github.com/virtmm/svmm-agent/internal/fake"
	"github.com/virtmm/svmm-agent/internal/profile"
	"google.golang.org/protobuf/proto"
)

func TestHealthyProfileIsAHealthyHost(t *testing.T) {
	p, err := fake.HealthyProfile("")
	if err != nil {
		t.Fatal(err)
	}
	c := p.Registration.GetCapabilities()
	d := c.GetDomain()
	switch {
	case c.GetHypervisorType() != "QEMU" || !c.GetHardwareVirtualization():
		t.Errorf("not a KVM host: %v", c)
	case !d.GetUefi() || !d.GetFilesystem():
		t.Errorf("a modern x86_64 host has UEFI and virtiofs: %v", d)
	case len(c.GetImageFormats()) < 4 || len(c.GetAvailableTools()) < 3:
		t.Errorf("formats %v tools %v", c.GetImageFormats(), c.GetAvailableTools())
	case !c.GetVhostmd().GetActive() || !c.GetVhostmd().GetVirtioTransport():
		t.Errorf("vhostmd: %v", c.GetVhostmd())
	case len(p.Resources.GetPools()) == 0 || len(p.Resources.GetNetworks()) == 0:
		t.Error("a healthy host has a pool and a network")
	}
	if !p.Resources.GetPools()[0].GetActive() || !p.Resources.GetNetworks()[0].GetActive() {
		t.Error("the pool and the network are active")
	}
}

func TestEveryProblemChangesTheHostAndOnlyThatOne(t *testing.T) {
	healthy, _ := fake.HealthyProfile("")
	for name := range fake.Problems {
		odd, err := fake.HealthyProfile(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if proto.Equal(odd.Registration, healthy.Registration) && proto.Equal(odd.Resources, healthy.Resources) {
			t.Errorf("%s changed nothing", name)
		}
		// A problem on one copy never leaks into the next.
		again, _ := fake.HealthyProfile("")
		if !proto.Equal(again.Registration, healthy.Registration) || !proto.Equal(again.Resources, healthy.Resources) {
			t.Errorf("%s changed the shared profile", name)
		}
	}
	if _, err := fake.HealthyProfile("none"); err != nil {
		t.Error(err)
	}
	if _, err := fake.HealthyProfile("bogus"); err == nil || !strings.Contains(err.Error(), "cpu") {
		t.Errorf("an unknown problem should list the known ones: %v", err)
	}
}

func TestTwoHealthyFakesReportTheSameMachine(t *testing.T) {
	report := func(uuid, name string) *fakeReport {
		p, _ := fake.HealthyProfile("")
		h := fake.New(fake.Config{AgentID: "svma-" + name, HostUUID: uuid, Hostname: name, VMs: 1, Profile: p})
		reg, err := h.Registration(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return &fakeReport{reg.GetCapabilities(), reg.GetHost().GetCpuModel() + reg.GetHost().GetCpuGeneration()}
	}
	a, b := report("h1", "kvm1"), report("h2", "kvm2")
	if !proto.Equal(a.caps, b.caps) || a.cpu != b.cpu {
		t.Error("two healthy fake hosts must not differ")
	}
}

type fakeReport struct {
	caps proto.Message
	cpu  string
}

func TestStorageAndNetworkProblems(t *testing.T) {
	get := func(odd string) *profile.Profile {
		p, err := fake.HealthyProfile(odd)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if n := get("net-missing").Resources.Networks; len(n) != 1 || n[0].Name != "isolated" {
		t.Errorf("net-missing: %v", n)
	}
	if n := get("net-inactive").Resources.Networks[0]; n.Active || n.Name != "default" {
		t.Errorf("net-inactive: %v", n)
	}
	if n := get("net-differs").Resources.Networks[0]; n.Address == get("").Resources.Networks[0].Address {
		t.Errorf("net-differs: %v", n)
	}
	if p := get("pool-inactive").Resources.Pools[0]; p.Active {
		t.Errorf("pool-inactive: %v", p)
	}
	if p := get("pool-full").Resources.Pools[0]; p.AvailableBytes*10 >= p.CapacityBytes {
		t.Errorf("pool-full leaves %d of %d", p.AvailableBytes, p.CapacityBytes)
	}
	if p := get("pool-differs").Resources.Pools[0]; p.Type != "netfs" || p.Source == "" {
		t.Errorf("pool-differs: %v", p)
	}
	pools := get("pool-extra").Resources.Pools
	if len(pools) != 2 || pools[1].Name != "shared-images" || pools[1].Type != "netfs" {
		t.Errorf("pool-extra: %v", pools)
	}
	if len(get("").Resources.Pools) != 1 {
		t.Error("the healthy host has one pool")
	}
}
