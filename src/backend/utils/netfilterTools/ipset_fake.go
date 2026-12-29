//go:build testing || integration

package netfilterTools

import (
	"net"

	"github.com/vishvananda/netlink"
)

// FakeIPSetErrors asks fail before each addition to an ipset and before each
// listing and exchange, for which added is nil. The name in an exchange is that of
// the live set after "exchange ". Without a function nothing fails any more.
func FakeIPSetErrors(fail func(set string, added net.IP) error) {
	ipsetAdd, ipsetList, ipsetSwap = netlink.IpsetAdd, netlink.IpsetList, netlink.IpsetSwap
	if fail == nil {
		return
	}
	ipsetAdd = func(name string, entry *netlink.IPSetEntry) error {
		if err := fail(name, entry.IP); err != nil {
			return err
		}
		return netlink.IpsetAdd(name, entry)
	}
	ipsetList = func(name string) (*netlink.IPSetResult, error) {
		if err := fail(name, nil); err != nil {
			return nil, err
		}
		return netlink.IpsetList(name)
	}
	ipsetSwap = func(spare, live string) error {
		if err := fail("exchange "+live, nil); err != nil {
			return err
		}
		return netlink.IpsetSwap(spare, live)
	}
}
