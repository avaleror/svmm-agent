package libvirt

import (
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	agentv1 "github.com/virtmm/svmm-proto/gen/go/svmm/agent/v1"
)

const sysClassNet = "/sys/class/net"

// hostInterfaces describes the network interfaces of the host from sysfs: physical cards,
// bridges, bonds and VLANs, and other virtual interfaces. The taps and veth pairs that are
// ports of a bridge are the VMs' and are left out, as is the loopback. root is
// /sys/class/net; addrs gives the CIDR addresses of an interface.
func hostInterfaces(root string, addrs func(name string) []string) []*agentv1.HostResources_HostInterface {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []*agentv1.HostResources_HostInterface
	for _, e := range entries {
		name := e.Name()
		if name == "lo" {
			continue
		}
		dir := filepath.Join(root, name)
		kind := interfaceKind(dir)
		master := base(dir, "master")
		if kind == "virtual" && master != "" {
			continue
		}
		hi := &agentv1.HostResources_HostInterface{
			Name:   name,
			Kind:   kind,
			Mac:    readTrim(filepath.Join(dir, "address")),
			LinkUp: readTrim(filepath.Join(dir, "operstate")) == "up",
			Master: master,
			Driver: base(dir, "device/driver"),
		}
		if n, err := strconv.ParseUint(readTrim(filepath.Join(dir, "mtu")), 10, 32); err == nil {
			hi.Mtu = uint32(n)
		}
		// Speed is -1 (or the read fails) while the link is down or for virtual interfaces.
		if n, err := strconv.ParseInt(readTrim(filepath.Join(dir, "speed")), 10, 32); err == nil && n > 0 {
			hi.SpeedMbps = uint32(n)
		}
		if addrs != nil {
			hi.Addresses = addrs(name)
		}
		out = append(out, hi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func interfaceKind(dir string) string {
	switch {
	case exists(filepath.Join(dir, "bridge")):
		return "bridge"
	case exists(filepath.Join(dir, "bonding")):
		return "bond"
	case strings.Contains(readTrim(filepath.Join(dir, "uevent")), "DEVTYPE=vlan"):
		return "vlan"
	case exists(filepath.Join(dir, "device")):
		return "physical"
	}
	return "virtual"
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// base is the last element of the symlink dir/rel, or "" when it is not one.
func base(dir, rel string) string {
	target, err := os.Readlink(filepath.Join(dir, rel))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// interfaceAddrs lists an interface's addresses as CIDR strings.
func interfaceAddrs(name string) []string {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	as, err := ifc.Addrs()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.String())
	}
	return out
}

const (
	procNetRoute = "/proc/net/route"
	procNetARP   = "/proc/net/arp"
)

// defaultRoute reads the IPv4 default route of the host (the entry with destination and mask 0)
// from the routing table `route` (/proc/net/route) and says whether the kernel has resolved its
// next hop through `arp` (/proc/net/arp: an entry with the "complete" flag, 0x2). Nothing is
// sent: it is what the kernel already knows. With several default routes the one with the lowest
// metric wins.
func defaultRoute(route, arp string) *agentv1.HostResources_DefaultRoute {
	out := &agentv1.HostResources_DefaultRoute{}
	best := -1
	for i, line := range strings.Split(readFile(route), "\n") {
		f := strings.Fields(line)
		// Iface Destination Gateway Flags RefCnt Use Metric Mask ...
		if i == 0 || len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&0x1 == 0 { // RTF_UP
			continue
		}
		metric, err := strconv.Atoi(f[6])
		if err != nil || (best >= 0 && metric >= best) {
			continue
		}
		best = metric
		out.Present = true
		out.Interface = f[0]
		out.Gateway = hexIPv4(f[2])
	}
	if out.Present && out.Gateway != "" {
		out.GatewayResolved = arpResolved(arp, out.Gateway, out.Interface)
	}
	return out
}

// hexIPv4 turns the kernel's little-endian hex address ("0102A8C0") into dotted form; "" for
// the zero address (an on-link route) or anything that is not an address.
func hexIPv4(h string) string {
	n, err := strconv.ParseUint(h, 16, 32)
	if err != nil || n == 0 {
		return ""
	}
	return net.IPv4(byte(n), byte(n>>8), byte(n>>16), byte(n>>24)).String()
}

// arpResolved reports whether the neighbour table has a complete entry for ip on dev.
func arpResolved(arp, ip, dev string) bool {
	for i, line := range strings.Split(readFile(arp), "\n") {
		f := strings.Fields(line)
		// IP address HW type Flags HW address Mask Device
		if i == 0 || len(f) < 6 || f[0] != ip || f[5] != dev {
			continue
		}
		flags, err := strconv.ParseUint(strings.TrimPrefix(f[2], "0x"), 16, 32)
		if err == nil && flags&0x2 != 0 && f[3] != "00:00:00:00:00:00" {
			return true
		}
	}
	return false
}

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}
