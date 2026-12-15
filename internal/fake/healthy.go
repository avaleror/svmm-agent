package fake

import (
	_ "embed"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/virtmm/svmm-agent/internal/profile"
	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

// healthyHost is a real, healthy KVM host (openSUSE Leap 16.1, libvirt 12.4, QEMU 11: UEFI, TPM,
// virtiofs, every disk bus and image format, vhostmd running) captured with `svmm-agent
// -dump-profile` and made anonymous: a generic bridge and NIC, the default network and pool.
// Fake hosts report it unless told otherwise, so several of them agree and none shows a problem.
//
//go:embed healthy-host.json
var healthyHost []byte

var (
	healthyOnce sync.Once
	healthyErr  error
)

// HealthyProfile returns a fresh copy of the built-in healthy host, with the problem named by
// `odd` applied when it is not empty. Without a problem the hosts of a cluster do not differ.
func HealthyProfile(odd string) (*profile.Profile, error) {
	healthyOnce.Do(func() { _, healthyErr = profile.Parse(healthyHost) })
	if healthyErr != nil {
		return nil, fmt.Errorf("the built-in profile: %w", healthyErr)
	}
	p, _ := profile.Parse(healthyHost)
	return p, Degrade(p, odd)
}

// Problems are the ways a fake host can be made different or unhealthy, on request.
var Problems = map[string]string{
	"cpu":           "another CPU vendor, model and generation (hosts that cannot share live migration)",
	"arch":          "only aarch64 guests (a host that cannot run the cluster's VMs)",
	"libvirt":       "an old libvirt and QEMU, without the newer features",
	"vhostmd":       "vhostmd installed but its service stopped (a host that cannot serve SAP VMs)",
	"net-missing":   "no `default` network, only `isolated` (VMs that use `default` cannot start there)",
	"net-inactive":  "the `default` network is defined but not active",
	"net-differs":   "the `default` network has another address than on the other hosts",
	"pool-inactive": "the `default` storage pool is not active",
	"pool-full":     "the `default` storage pool is almost full (2% free)",
	"pool-differs":  "the `default` storage pool is an NFS share here and a directory on the other hosts",
	"pool-extra":    "an NFS pool `shared-images` that the other hosts do not have",
}

// Degrade changes the profile to have the problem `what` ("" and "none" leave it healthy).
func Degrade(p *profile.Profile, what string) error {
	what = strings.TrimSpace(what)
	reg := p.Registration
	caps := reg.GetCapabilities()
	switch what {
	case "", "none":
	case "cpu":
		reg.Host.CpuModel, reg.Host.CpuGeneration, reg.Host.CpuVendor = "Odd Silicon 9000", "odd-1", "OddCorp"
	case "arch":
		caps.GuestArchitectures = []string{"aarch64"}
	case "libvirt":
		caps.LibvirtVersion, caps.HypervisorVersion = "8.0.0", "6.2.0"
		caps.ImageFormats = []string{"raw", "qcow2"}
		caps.AvailableTools = []string{"qemu-img"}
		if caps.GetDomain() != nil {
			caps.Domain.Uefi = false
			caps.Domain.FirmwareValues = []string{"bios"}
			caps.Domain.DiskBusTypes = []string{"ide", "scsi", "virtio"}
		}
	case "vhostmd":
		if v := caps.GetVhostmd(); v != nil {
			v.Active = false
		} else {
			caps.Vhostmd = &agentv1.Vhostmd{Installed: true}
		}
	case "net-missing":
		for _, n := range p.Resources.Networks {
			if n.Name == "default" {
				n.Name, n.Bridge, n.Address = "isolated", "virbr1", "10.77.0.1/24"
			}
		}
	case "net-inactive":
		for _, n := range p.Resources.Networks {
			if n.Name == "default" {
				n.Active = false
			}
		}
	case "net-differs":
		for _, n := range p.Resources.Networks {
			if n.Name == "default" {
				n.Address, n.DhcpStart, n.DhcpEnd = "192.168.77.1/24", "192.168.77.2", "192.168.77.254"
			}
		}
	case "pool-inactive":
		for _, pool := range p.Resources.Pools {
			if pool.Name == "default" {
				pool.Active = false
			}
		}
	case "pool-full":
		for _, pool := range p.Resources.Pools {
			if pool.Name == "default" {
				pool.AvailableBytes = pool.CapacityBytes / 50
				pool.AllocationBytes = pool.CapacityBytes - pool.AvailableBytes
			}
		}
	case "pool-differs":
		for _, pool := range p.Resources.Pools {
			if pool.Name == "default" {
				pool.Type, pool.Source, pool.Path = "netfs", "nas.example.com:/export/images", "/mnt/images"
			}
		}
	case "pool-extra":
		p.Resources.Pools = append(p.Resources.Pools, &agentv1.HostResources_StoragePool{
			Name: "shared-images", Uuid: "pool-shared-images", Active: true, Persistent: true, Autostart: true,
			Type: "netfs", Source: "nas.example.com:/export/shared", Path: "/mnt/shared",
			CapacityBytes: 2_000_000_000_000, AllocationBytes: 500_000_000_000, AvailableBytes: 1_500_000_000_000,
		})
	default:
		names := make([]string, 0, len(Problems))
		for k := range Problems {
			names = append(names, k)
		}
		return fmt.Errorf("unknown problem %q: use one of %s", what, strings.Join(names, ", "))
	}
	return nil
}

// ProblemList is the help text of the -odd flag.
func ProblemList() string {
	names := make([]string, 0, len(Problems))
	for k := range Problems {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, k := range names {
		parts[i] = k + " (" + Problems[k] + ")"
	}
	return strings.Join(parts, "; ")
}
