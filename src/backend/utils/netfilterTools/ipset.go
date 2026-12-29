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

// Tests replace these to make single operations fail.
var ipsetAdd, ipsetList = netlink.IpsetAdd, netlink.IpsetList

type IPSetTimeout *uint32

var zeroTimeout = IPSetTimeout(new(uint32))

type IPSet struct {
	enabled atomic.Bool
	locker  sync.Mutex

	nh         *Helper
	linked     atomic.Bool // firewall rules may refer to the kernel sets
	incomplete bool        // a kernel set may be missing; ensure creates it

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

	if err := r.ensure(); err != nil {
		return err
	}
	addedAt := time.Now()
	entry := ipsetEntry(prefix, timeout)
	entry.Replace = true
	if err := ipsetAdd(r.setName(prefix), entry); err != nil {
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
	if err != nil && !os.IsNotExist(err) {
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
		list, err := ipsetList(r.ipsetName + family.suffix)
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

// Flush removes all entries at once, without a firewall commit.
func (r *IPSet) Flush() error {
	r.locker.Lock()
	defer r.locker.Unlock()

	if !r.enabled.Load() {
		return nil
	}
	var errs []error
	for _, f := range r.families {
		if err := netlink.IpsetFlush(r.ipsetName + f.suffix); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("failed to flush ipset: %w", err))
		}
	}
	r.deadlines = nil
	return errors.Join(errs...)
}

// Replace prepares all families before publishing any. An invalid entry or
// a full set must leave the live routing set intact, not partially emptied.
// The first result tells whether an error did so. A set that no rule refers to
// yet is filled directly.
func (r *IPSet) Replace(entries map[netip.Prefix]IPSetTimeout) (intact bool, err error) {
	r.locker.Lock()
	defer r.locker.Unlock()
	if !r.enabled.Load() {
		return false, fmt.Errorf("ipset is disabled")
	}
	intact = true
	counts := make(map[uint8]int, len(r.families))
	for prefix := range entries {
		if !prefix.IsValid() {
			return intact, fmt.Errorf("invalid routing prefix %s", prefix)
		}
		if f := r.familyOf(prefix); f != nil {
			counts[f.family]++
		}
	}
	preparedAt := time.Now()
	prepared := make(map[uint8]string, len(r.families))
	for _, f := range r.families {
		name := r.ipsetName + f.suffix
		if r.linked.Load() || !r.destroyLive(name) {
			name = r.ipsetName + f.tempSuffix
			if err := r.nh.destroyIPSet(name); err != nil {
				return intact, err
			}
			defer r.nh.destroyIPSet(name)
		} else {
			intact = false
		}
		// maxelem is a limit, not an up-front allocation. Leave room for DNS
		// hosts and allow subscriptions larger than ipset's 65536 default.
		timeout, count := uint32(300), counts[f.family]
		if err := netlink.IpsetCreate(name, "hash:net", netlink.IpsetCreateOptions{
			Timeout: &timeout, Family: f.family,
			MaxElements: uint32(max(65536, count+count/4)),
		}); err != nil {
			return intact, err
		}
		prepared[f.family] = name
	}
	r.incomplete = false
	for prefix, ttl := range entries {
		f := r.familyOf(prefix)
		if f == nil {
			continue
		}
		if ttl == nil {
			ttl = zeroTimeout
		}
		if err := ipsetAdd(prepared[f.family], ipsetEntry(prefix, ttl)); err != nil {
			return intact, fmt.Errorf("prepare set %s%s: %w", r.ipsetName, f.suffix, err)
		}
	}
	var published []ipsetFamily
	for _, f := range r.families {
		if prepared[f.family] != r.ipsetName+f.tempSuffix {
			continue
		}
		if err := netlink.IpsetSwap(r.ipsetName+f.tempSuffix, r.ipsetName+f.suffix); err != nil {
			for _, f := range published {
				if undo := netlink.IpsetSwap(r.ipsetName+f.tempSuffix, r.ipsetName+f.suffix); undo != nil {
					intact, err = false, errors.Join(err, undo)
				}
			}
			return intact, err
		}
		published = append(published, f)
	}
	r.deadlines = make(map[netip.Prefix]time.Time)
	for prefix, ttl := range entries {
		if ttl != nil && *ttl != 0 && r.familyOf(prefix) != nil {
			r.deadlines[prefix] = preparedAt.Add(time.Duration(*ttl) * time.Second)
		}
	}
	return true, nil
}

// destroyLive makes room for a larger set as long as no rule refers to the
// current one. It fails if something else does, such as a listing.
func (r *IPSet) destroyLive(name string) bool {
	r.incomplete = true
	if err := netlink.IpsetDestroy(name); err != nil && !os.IsNotExist(err) {
		return false
	}
	r.deadlines = nil
	return true
}

// ensure creates the kernel sets that are missing: a rule that refers to a
// missing set would fail every commit.
func (r *IPSet) ensure() error {
	if !r.incomplete {
		return nil
	}
	for _, f := range r.families {
		timeout := uint32(300)
		if err := netlink.IpsetCreate(r.ipsetName+f.suffix, "hash:net", netlink.IpsetCreateOptions{
			Timeout: &timeout, Family: f.family,
		}); err != nil && !os.IsExist(err) {
			return fmt.Errorf("failed to create ipset: %w", err)
		}
	}
	r.incomplete = false
	return nil
}

// link is called before rules refer to the set.
func (r *IPSet) link() error {
	r.locker.Lock()
	defer r.locker.Unlock()
	if err := r.ensure(); err != nil {
		return err
	}
	r.linked.Store(true)
	return nil
}

// destroyIPSet removes a kernel set that no rule of ours refers to. Something
// else may still use it, such as a listing: DestroyUnusedIPSets tries again.
func (nh *Helper) destroyIPSet(name string) error {
	nh.unusedMu.Lock()
	defer nh.unusedMu.Unlock()
	return nh.destroyIPSetLocked(name)
}

func (nh *Helper) destroyIPSetLocked(name string) error {
	if err := netlink.IpsetDestroy(name); err != nil && !os.IsNotExist(err) {
		if nh.unusedSets == nil {
			nh.unusedSets = make(map[string]struct{})
		}
		nh.unusedSets[name] = struct{}{}
		return fmt.Errorf("failed to destroy ipset %s: %w", name, err)
	}
	delete(nh.unusedSets, name)
	return nil
}

// takeIPSet empties a set for a new owner of its name and forgets that it was
// to be destroyed.
func (nh *Helper) takeIPSet(name string) error {
	nh.unusedMu.Lock()
	defer nh.unusedMu.Unlock()
	if nh.destroyIPSetLocked(name) == nil {
		return nil
	}
	if err := netlink.IpsetFlush(name); err != nil {
		return fmt.Errorf("failed to flush ipset %s: %w", name, err)
	}
	delete(nh.unusedSets, name)
	return nil
}

// DestroyUnusedIPSets removes the kernel sets that could not be removed before.
func (nh *Helper) DestroyUnusedIPSets() error {
	nh.unusedMu.Lock()
	defer nh.unusedMu.Unlock()
	var errs []error
	for name := range nh.unusedSets {
		errs = append(errs, nh.destroyIPSetLocked(name))
	}
	return errors.Join(errs...)
}

func (r *IPSet) enable() error {
	if !r.enabled.CompareAndSwap(false, true) {
		return nil
	}

	for _, f := range r.families {
		if err := r.nh.takeIPSet(r.ipsetName + f.suffix); err != nil {
			return err
		}
	}
	r.incomplete = true
	if err := r.ensure(); err != nil {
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
	var errs []error
	for _, f := range r.families {
		errs = append(errs, r.nh.destroyIPSet(r.ipsetName+f.suffix), r.nh.destroyIPSet(r.ipsetName+f.tempSuffix))
	}
	r.enabled.Store(false)
	r.deadlines = nil
	return errors.Join(errs...)
}

// Disable gives the set up; no rule may refer to it any more. After an error
// DestroyUnusedIPSets removes the rest.
func (r *IPSet) Disable() error {
	r.locker.Lock()
	defer r.locker.Unlock()

	return r.disable()
}

func (nh *Helper) IPSet(name string) *IPSet {
	set := &IPSet{nh: nh, ipsetName: nh.IpsetPrefix + name}
	if nh.IPTables4 != nil {
		set.families = append(set.families, ipsetIPv4)
	}
	if nh.IPTables6 != nil {
		set.families = append(set.families, ipsetIPv6)
	}
	return set
}
