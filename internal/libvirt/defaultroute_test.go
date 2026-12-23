package libvirt

import (
	"os"
	"path/filepath"
	"testing"
)

const routeTable = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
br0	00000000	0101A8C0	0003	0	0	600	00000000	0	0	0
eno1	00000000	0201A8C0	0003	0	0	100	00000000	0	0	0
br0	0001A8C0	00000000	0001	0	0	600	00FFFFFF	0	0	0
`

const arpTable = `IP address       HW type     Flags       HW address            Mask     Device
192.168.1.2      0x1         0x2         aa:bb:cc:dd:ee:ff     *        eno1
192.168.1.1      0x1         0x0         00:00:00:00:00:00     *        br0
`

func write(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultRouteTakesTheLowestMetricAndChecksTheNeighbour(t *testing.T) {
	r := defaultRoute(write(t, "route", routeTable), write(t, "arp", arpTable))
	if !r.Present || r.Gateway != "192.168.1.2" || r.Interface != "eno1" || !r.GatewayResolved {
		t.Fatalf("unexpected route %+v", r)
	}
}

func TestDefaultRouteUnresolvedNextHop(t *testing.T) {
	route := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\n" +
		"br0\t00000000\t0101A8C0\t0003\t0\t0\t600\t00000000\n"
	r := defaultRoute(write(t, "route", route), write(t, "arp", arpTable))
	if !r.Present || r.Gateway != "192.168.1.1" || r.GatewayResolved {
		t.Fatalf("an incomplete ARP entry must not count: %+v", r)
	}
}

func TestDefaultRouteAbsentAndOnLink(t *testing.T) {
	none := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\n" +
		"br0\t0001A8C0\t00000000\t0001\t0\t0\t600\t00FFFFFF\n"
	if r := defaultRoute(write(t, "route", none), ""); r.Present {
		t.Fatalf("no default route expected: %+v", r)
	}
	onlink := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\n" +
		"ppp0\t00000000\t00000000\t0001\t0\t0\t0\t00000000\n"
	r := defaultRoute(write(t, "route", onlink), "")
	if !r.Present || r.Gateway != "" || r.GatewayResolved {
		t.Fatalf("an on-link route has no gateway: %+v", r)
	}
	if r := defaultRoute("/nonexistent", "/nonexistent"); r.Present {
		t.Fatalf("an unreadable table is no route: %+v", r)
	}
}

// On a Linux host this reads the real tables. It only logs: a CI runner may have no default route.
func TestDefaultRouteOfThisHost(t *testing.T) {
	if _, err := os.Stat(procNetRoute); err != nil {
		t.Skip("no /proc/net/route on this system")
	}
	r := defaultRoute(procNetRoute, procNetARP)
	t.Logf("default route of this host: %+v", r)
}
