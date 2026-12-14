package netfilterTools

import (
	"net"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestGatewayIgnoresSpecificRoutesAndUsesDefaultMetric(t *testing.T) {
	for _, addresses := range [][3]string{{"192.0.2.99", "192.0.2.2", "192.0.2.1"}, {"2001:db8::99", "2001:db8::2", "2001:db8::1"}} {
		bits := 128
		if net.ParseIP(addresses[0]).To4() != nil {
			bits = 32
		}
		routes := []netlink.Route{
			{Dst: &net.IPNet{IP: net.ParseIP(addresses[0]), Mask: net.CIDRMask(bits, bits)}, Gw: net.ParseIP(addresses[0])},
			{Gw: net.ParseIP(addresses[1]), Priority: 100},
			{Gw: net.ParseIP(addresses[2]), Priority: 10},
		}
		if got := defaultGateway(routes); !got.Equal(net.ParseIP(addresses[2])) {
			t.Fatalf("selected %v, want default gateway %s", got, addresses[2])
		}
		if got := defaultGateway(routes[:1]); got != nil {
			t.Fatalf("specific route gateway incorrectly used as default: %v", got)
		}
	}
}

func TestRouteSnapshotRequiresSameTableFamilyGatewayAndDevice(t *testing.T) {
	route := netlink.Route{Family: unix.AF_INET, Table: 125, Priority: deviceRouteMetric, LinkIndex: 4, Gw: net.ParseIP("192.0.2.1"), Type: unix.RTN_UNICAST}
	snapshot := RouteSnapshot{tables: map[routeKey][]netlink.Route{{route.Family, route.Table}: {route}}}
	if !snapshot.contains(&route) {
		t.Fatal("snapshot missed an unchanged route")
	}
	for _, change := range []func(*netlink.Route){
		func(r *netlink.Route) { r.Table++ },
		func(r *netlink.Route) { r.Family = unix.AF_INET6 },
		func(r *netlink.Route) { r.LinkIndex++ },
		func(r *netlink.Route) { r.Priority++ },
		func(r *netlink.Route) { r.Gw = nil },
		func(r *netlink.Route) { r.Gw = net.ParseIP("192.0.2.2") },
	} {
		want := route
		change(&want)
		if snapshot.contains(&want) {
			t.Fatalf("snapshot incorrectly matched %+v", want)
		}
	}
}
