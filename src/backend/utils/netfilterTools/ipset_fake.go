//go:build testing || integration

package netfilterTools

import (
	"net"

	"github.com/vishvananda/netlink"
)

// FakeIPSetErrors asks fail before each addition to an ipset and each listing,
// for which added is nil. Without a function nothing fails any more.
func FakeIPSetErrors(fail func(set string, added net.IP) error) {
	ipsetAdd, ipsetList = netlink.IpsetAdd, netlink.IpsetList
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
}
