package netfilterTools

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

type IPSetTimeout *uint32

var zeroTimeout = IPSetTimeout(new(uint32))

type IPSet struct {
	enabled atomic.Bool
	locker  sync.Mutex

	ipsetName string
	families  []ipsetFamily // address families with a working iptables
	deadlines map[netip.Prefix]time.Time
	nextSweep time.Time
}

type ipsetFamily struct {
	suffix, tempSuffix string // tempSuffix names the set Replace prepares
	family             uint8
	length             int
}

var (
	ipsetIPv4 = ipsetFamily{"_4", "_t4", unix.AF_INET, net.IPv4len}
	ipsetIPv6 = ipsetFamily{"_6", "_t6", unix.AF_INET6, net.IPv6len}
)

// familyOf returns nil when the prefix belongs to a family without iptables.
// Nothing would read such a set, so it is not created and entries are skipped.
func (r *IPSet) familyOf(prefix netip.Prefix) *ipsetFamily {
	for i := range r.families {
		if (r.families[i].family == unix.AF_INET) == prefix.Addr().Is4() {
			return &r.families[i]
		}
	}
	return nil
}

// setName selects the kernel set by address family. A 16-byte address,
// including an IPv4-mapped one, belongs to the IPv6 set.
func (r *IPSet) setName(prefix netip.Prefix) string {
	if prefix.Addr().Is4() {
		return r.ipsetName + "_4"
	}
	return r.ipsetName + "_6"
}

func ipsetEntry(prefix netip.Prefix, timeout IPSetTimeout) *netlink.IPSetEntry {
	return &netlink.IPSetEntry{IP: prefix.Addr().AsSlice(), CIDR: uint8(prefix.Bits()), Timeout: timeout}
}

func (r *IPSet) longerTimeout(prefix netip.Prefix, timeout IPSetTimeout) bool {
	now := time.Now()
	if !now.Before(r.nextSweep) {
		for prefix, deadline := range r.deadlines {
			if !now.Before(deadline) {
				delete(r.deadlines, prefix)
			}
		}
		r.nextSweep = now.Add(time.Minute)
	}
	return timeout != nil && *timeout != 0 && r.deadlines[prefix].After(now.Add(time.Duration(*timeout)*time.Second))
}

func (r *IPSet) rememberTimeout(prefix netip.Prefix, timeout IPSetTimeout, addedAt time.Time) {
	if timeout == nil || *timeout == 0 {
		delete(r.deadlines, prefix)
		return
	}
	if r.deadlines == nil {
		r.deadlines = make(map[netip.Prefix]time.Time)
	}
	r.deadlines[prefix] = addedAt.Add(time.Duration(*timeout) * time.Second)
}

func (r *IPSet) Add(prefix netip.Prefix, timeout IPSetTimeout) error {
	r.locker.Lock()
	defer r.locker.Unlock()

	if !r.enabled.Load() || r.familyOf(prefix) == nil {
		return nil
	}
	if r.longerTimeout(prefix, timeout) {
		return nil
	}

	if timeout == nil {
		timeout = zeroTimeout
	}

	addedAt := time.Now()
	entry := ipsetEntry(prefix, timeout)
	entry.Replace = true
	if err := netlink.IpsetAdd(r.setName(prefix), entry); err != nil {
		return fmt.Errorf("failed to add address: %w", err)
	}

	r.rememberTimeout(prefix, timeout, addedAt)
	return nil
}

func (r *IPSet) Del(prefix netip.Prefix) error {
	r.locker.Lock()
	defer r.locker.Unlock()

	if !r.enabled.Load() || r.familyOf(prefix) == nil {
		return nil
	}

	err := netlink.IpsetDel(r.setName(prefix), ipsetEntry(prefix, nil))
	if err != nil && !errors.Is(err, nl.IPSetError(nl.IPSET_ERR_EXIST)) {
		return fmt.Errorf("failed to delete address: %w", err)
	}

	delete(r.deadlines, prefix)
	return nil
}

// Contains reports whether packets to the address match the set.
func (r *IPSet) Contains(addr netip.Addr) (bool, error) {
	r.locker.Lock()
	defer r.locker.Unlock()

	prefix := netip.PrefixFrom(addr, addr.BitLen())
	if !r.enabled.Load() || r.familyOf(prefix) == nil {
		return false, nil
	}
	found, err := netlink.IpsetTest(r.setName(prefix), ipsetEntry(prefix, nil))
	if err != nil {
		return false, fmt.Errorf("failed to look up address: %w", err)
	}
	return found, nil
}

// List returns the entries of all handled address families.
func (r *IPSet) List() (map[netip.Prefix]IPSetTimeout, error) {
	r.locker.Lock()
	defer r.locker.Unlock()

	if !r.enabled.Load() {
		return nil, nil
	}

	addresses := make(map[netip.Prefix]IPSetTimeout)
	for _, family := range r.families {
		list, err := netlink.IpsetList(r.ipsetName + family.suffix)
		if err != nil {
			return nil, err
		}
		for _, entry := range list.Entries {
			if len(entry.IP) != family.length {
				continue
			}
			addr, _ := netip.AddrFromSlice(entry.IP)
			bits := int(entry.CIDR)
			if bits == 0 {
				bits = addr.BitLen() // CIDR 0 has always denoted a host entry.
			}
			prefix := netip.PrefixFrom(addr, bits)
			if entry.Timeout != nil && *entry.Timeout == 0 {
				addresses[prefix] = nil
			} else {
				addresses[prefix] = entry.Timeout
			}
		}
	}

	return addresses, nil
}

// Replace prepares all families before publishing any. An invalid entry or
// a full set must leave the live routing set intact, not partially emptied.
func (r *IPSet) Replace(entries map[netip.Prefix]IPSetTimeout) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	if !r.enabled.Load() {
		return fmt.Errorf("ipset is disabled")
	}
	counts := make(map[uint8]int, len(r.families))
	for prefix := range entries {
		if !prefix.IsValid() {
			return fmt.Errorf("invalid routing prefix %s", prefix)
		}
		if f := r.familyOf(prefix); f != nil {
			counts[f.family]++
		}
	}
	preparedAt := time.Now()
	for _, f := range r.families {
		name := r.ipsetName + f.tempSuffix
		if err := netlink.IpsetDestroy(name); err != nil && !os.IsNotExist(err) {
			return err
		}
		defer netlink.IpsetDestroy(name)
		// maxelem is a limit, not an up-front allocation. Leave room for DNS
		// hosts and allow subscriptions larger than ipset's 65536 default.
		timeout, count := uint32(300), counts[f.family]
		if err := netlink.IpsetCreate(name, "hash:net", netlink.IpsetCreateOptions{
			Timeout: &timeout, Family: f.family,
			MaxElements: uint32(max(65536, count+count/4)),
		}); err != nil {
			return err
		}
	}
	for prefix, ttl := range entries {
		f := r.familyOf(prefix)
		if f == nil {
			continue
		}
		if ttl == nil {
			ttl = zeroTimeout
		}
		if err := netlink.IpsetAdd(r.ipsetName+f.tempSuffix, ipsetEntry(prefix, ttl)); err != nil {
			return fmt.Errorf("prepare set %s%s: %w", r.ipsetName, f.suffix, err)
		}
	}
	for i, f := range r.families {
		if err := netlink.IpsetSwap(r.ipsetName+f.tempSuffix, r.ipsetName+f.suffix); err != nil {
			errs := []error{err}
			for _, published := range r.families[:i] {
				errs = append(errs, netlink.IpsetSwap(r.ipsetName+published.tempSuffix, r.ipsetName+published.suffix))
			}
			return errors.Join(errs...)
		}
	}
	r.deadlines = make(map[netip.Prefix]time.Time)
	for prefix, ttl := range entries {
		if ttl != nil && *ttl != 0 && r.familyOf(prefix) != nil {
			r.deadlines[prefix] = preparedAt.Add(time.Duration(*ttl) * time.Second)
		}
	}
	return nil
}

func (r *IPSet) ipsetCreate() error {
	for _, f := range r.families {
		if err := netlink.IpsetCreate(r.ipsetName+f.suffix, "hash:net", netlink.IpsetCreateOptions{
			Timeout: func(i uint32) *uint32 { return &i }(300),
			Family:  f.family,
		}); err != nil {
			return fmt.Errorf("failed to create ipset: %w", err)
		}
	}
	return nil
}

func (r *IPSet) ipsetDestroy() error {
	var errs []error
	for _, f := range r.families {
		// Replace may have failed to remove its temporary set.
		for _, suffix := range []string{f.suffix, f.tempSuffix} {
			if err := netlink.IpsetDestroy(r.ipsetName + suffix); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	if errs != nil {
		return fmt.Errorf("failed to destroy ipsets: %w", errors.Join(errs...))
	}
	return nil
}

func (r *IPSet) enable() error {
	if !r.enabled.CompareAndSwap(false, true) {
		return nil
	}

	err := r.ipsetDestroy()
	if err != nil {
		return err
	}

	err = r.ipsetCreate()
	if err != nil {
		return err
	}
	r.deadlines = nil

	return nil
}

func (r *IPSet) Enable() error {
	r.locker.Lock()
	defer r.locker.Unlock()

	err := r.enable()
	if err != nil {
		r.disable()
	}

	return err
}

func (r *IPSet) disable() error {
	if !r.enabled.Load() {
		return nil
	}
	if err := r.ipsetDestroy(); err != nil {
		return err
	}
	r.enabled.Store(false)
	r.deadlines = nil
	return nil
}

func (r *IPSet) Disable() error {
	r.locker.Lock()
	defer r.locker.Unlock()

	return r.disable()
}

func (nh *Helper) IPSet(name string) *IPSet {
	set := &IPSet{ipsetName: nh.IpsetPrefix + name}
	if nh.IPTables4 != nil {
		set.families = append(set.families, ipsetIPv4)
	}
	if nh.IPTables6 != nil {
		set.families = append(set.families, ipsetIPv6)
	}
	return set
}
