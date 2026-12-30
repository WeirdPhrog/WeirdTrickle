package netfilterTools

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Tests replace these to make single operations fail or to count them.
var ipsetAdd, ipsetList, ipsetSwap, ipsetTest = netlink.IpsetAdd, netlink.IpsetList, netlink.IpsetSwap, netlink.IpsetTest

// ipsetDestroy is slow on old kernels: they wait for about 20 ms, even if there is
// no such set. Do not call it for names that cannot exist.
var ipsetDestroy = netlink.IpsetDestroy

type IPSet struct {
	enabled atomic.Bool
	locker  sync.Mutex

	nh         *Helper
	linked     bool // firewall rules refer to the kernel sets or have done so
	incomplete bool // a kernel set may be missing; ensure creates it

	ipsetName string
	families  []ipsetFamily // address families with a working iptables
	times     ipsetTimes
	nextSweep time.Time
	kept      [len(spareNames)]bool // spare sets with a former content
}

// spareNames tell the sets that Replace prepares from those in use. An edit
// replaces a set twice at most, and both former contents may have to be kept,
// also those of an earlier edit that could not be undone.
const spareNames = "tuvwx"

// FormerIPSet is an earlier content of a set. The kernel has it under a spare
// name until it is recalled or discarded.
type FormerIPSet struct {
	spare    int
	families []ipsetFamily // the live set has that of the others
	times    ipsetTimes
}

type ipsetTimes [2]familyTimes

// familyTimes tells how long the entries of a kernel set stay. The kernel rounds
// timeouts to seconds, and up to version 4.15 lists the last one like none at all.
type familyTimes struct {
	until   map[netip.Prefix]time.Time // temporary entries
	forGood addressSet                 // other single addresses, which no DNS answer may limit
	subnets [129]bool                  // prefix lengths that other subnets have or have had
}

// addressSet has the addresses of one family. Lists may contain many thousands, and
// a netip.Addr or netip.Prefix as the key would take several times the memory.
type addressSet struct {
	v4 map[[4]byte]struct{}
	v6 map[[16]byte]struct{}
}

func (s *addressSet) has(addr netip.Addr) (found bool) {
	if addr.Is4() {
		_, found = s.v4[addr.As4()]
	} else {
		_, found = s.v6[addr.As16()]
	}
	return found
}

func (s *addressSet) add(addr netip.Addr) {
	if addr.Is4() {
		if s.v4 == nil {
			s.v4 = make(map[[4]byte]struct{})
		}
		s.v4[addr.As4()] = struct{}{}
		return
	}
	if s.v6 == nil {
		s.v6 = make(map[[16]byte]struct{})
	}
	s.v6[addr.As16()] = struct{}{}
}

func (s *addressSet) remove(addr netip.Addr) {
	if addr.Is4() {
		delete(s.v4, addr.As4())
	} else {
		delete(s.v6, addr.As16())
	}
}

type ipsetFamily struct {
	suffix string
	family uint8
	length int
	index  int
}

func (f ipsetFamily) spare(i int) string { return "_" + spareNames[i:i+1] + f.suffix[1:] }

var (
	ipsetIPv4 = ipsetFamily{"_4", unix.AF_INET, net.IPv4len, 0}
	ipsetIPv6 = ipsetFamily{"_6", unix.AF_INET6, net.IPv6len, 1}
)

// Handles reports whether the family of a prefix has a working iptables.
func (nh *Helper) Handles(prefix netip.Prefix) bool {
	if prefix.Addr().Is4() {
		return nh.IPTables4 != nil
	}
	return nh.IPTables6 != nil
}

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

// place returns the kernel set of a family and the times of its entries, also for a
// former content.
func (r *IPSet) place(f ipsetFamily, former *FormerIPSet) (name string, times *familyTimes) {
	if former != nil && slices.Contains(former.families, f) {
		return r.ipsetName + f.spare(former.spare), &former.times[f.index]
	}
	return r.ipsetName + f.suffix, &r.times[f.index]
}

func ipsetEntry(prefix netip.Prefix, timeout *uint32) *netlink.IPSetEntry {
	return &netlink.IPSetEntry{IP: prefix.Addr().AsSlice(), CIDR: uint8(prefix.Bits()), Timeout: timeout}
}

// ipsetTimeout returns the seconds until a time, rounded up. Zero means for good,
// as the zero time does.
func ipsetTimeout(until, now time.Time) uint32 {
	if until.IsZero() {
		return 0
	}
	return uint32(max((until.Sub(now)+time.Second-1)/time.Second, 1))
}

// lastsUntil reports whether the live set surely has an entry of its own for so long.
func (r *IPSet) lastsUntil(f ipsetFamily, prefix netip.Prefix, until time.Time) bool {
	if now := time.Now(); !now.Before(r.nextSweep) {
		for _, times := range r.times {
			maps.DeleteFunc(times.until, func(_ netip.Prefix, deadline time.Time) bool {
				return now.Sub(deadline) > 2*time.Second // The kernel has none of them any more.
			})
		}
		r.nextSweep = now.Add(time.Minute)
	}
	times := &r.times[f.index]
	return prefix.IsSingleIP() && times.forGood.has(prefix.Addr()) || !until.IsZero() && !times.until[prefix].Before(until)
}

// add adds an entry to the set of its family or changes the time there.
func (r *IPSet) add(prefix netip.Prefix, until time.Time, former *FormerIPSet) error {
	f := r.familyOf(prefix)
	if f == nil {
		return nil
	}
	name, times := r.place(*f, former)
	timeout := ipsetTimeout(until, time.Now())
	entry := ipsetEntry(prefix, &timeout)
	entry.Replace = true
	if err := ipsetAdd(name, entry); err != nil {
		return fmt.Errorf("failed to add address: %w", err)
	}
	if !until.IsZero() {
		if times.until == nil {
			times.until = make(map[netip.Prefix]time.Time)
		}
		times.until[prefix] = until
		return nil
	}
	delete(times.until, prefix)
	if prefix.IsSingleIP() {
		times.forGood.add(prefix.Addr())
	} else {
		times.subnets[prefix.Bits()] = true
	}
	return nil
}

// Add adds an entry until the given time, or for good if that is zero. One that
// stays longer is left alone.
func (r *IPSet) Add(prefix netip.Prefix, until time.Time) error {
	r.locker.Lock()
	defer r.locker.Unlock()

	f := r.familyOf(prefix)
	if !r.enabled.Load() || f == nil || r.lastsUntil(*f, prefix, until) {
		return nil
	}
	if err := r.ensure(); err != nil {
		return err
	}
	return r.add(prefix, until, nil)
}

func (r *IPSet) Del(prefix netip.Prefix) error {
	r.locker.Lock()
	defer r.locker.Unlock()

	f := r.familyOf(prefix)
	if !r.enabled.Load() || f == nil {
		return nil
	}
	name, times := r.place(*f, nil)
	err := netlink.IpsetDel(name, ipsetEntry(prefix, nil))
	if err != nil && !errors.Is(err, nl.IPSetError(nl.IPSET_ERR_EXIST)) {
		return fmt.Errorf("failed to delete address: %w", err)
	}

	delete(times.until, prefix)
	if prefix.IsSingleIP() {
		times.forGood.remove(prefix.Addr())
	}
	return nil
}

// Contains reports whether packets to the address match the set.
func (r *IPSet) Contains(addr netip.Addr) (bool, error) {
	r.locker.Lock()
	defer r.locker.Unlock()

	return r.test(netip.PrefixFrom(addr, addr.BitLen()))
}

// Keeps reports whether packets to the address surely match the set until the given
// time, or for good if that is zero.
func (r *IPSet) Keeps(addr netip.Addr, until time.Time) bool {
	r.locker.Lock()
	defer r.locker.Unlock()

	prefix := netip.PrefixFrom(addr, addr.BitLen())
	if found, err := r.test(prefix); !found || err != nil {
		return false
	}
	times := &r.times[r.familyOf(prefix).index]
	deadline, temporary := times.until[prefix]
	if !temporary || !until.IsZero() && !deadline.Before(until) {
		return true
	}
	// The entry of the address does not stay, but there may be a subnet as well.
	for bits, used := range times.subnets {
		if !used {
			continue
		}
		subnet, _ := addr.Prefix(bits)
		if found, err := r.test(subnet); found && err == nil {
			return true
		}
	}
	return false
}

// test looks for an entry, or for any that matches if the prefix is an address.
func (r *IPSet) test(prefix netip.Prefix) (bool, error) {
	f := r.familyOf(prefix)
	if !r.enabled.Load() || f == nil {
		return false, nil
	}
	found, err := ipsetTest(r.ipsetName+f.suffix, ipsetEntry(prefix, nil))
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to look up address: %w", err)
	}
	return found, nil
}

// List returns the entries of all handled address families and until when they
// stay. The time is zero for those without a timeout.
func (r *IPSet) List() (map[netip.Prefix]time.Time, error) {
	r.locker.Lock()
	defer r.locker.Unlock()

	if !r.enabled.Load() {
		return nil, nil
	}
	return r.list(nil)
}

func (r *IPSet) list(former *FormerIPSet) (map[netip.Prefix]time.Time, error) {
	addresses := make(map[netip.Prefix]time.Time)
	for _, family := range r.families {
		name, times := r.place(family, former)
		list, err := ipsetList(name)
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
			until, known := times.until[prefix]
			if !known && entry.Timeout != nil && *entry.Timeout != 0 {
				until = time.Now().Add(time.Duration(*entry.Timeout) * time.Second)
			}
			addresses[prefix] = until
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
			continue
		}
		r.times[f.index] = familyTimes{}
	}
	return errors.Join(errs...)
}

// Replace prepares all families before publishing any. An invalid entry or
// a full set must leave the live routing set intact, not partially emptied.
// intact tells whether an error did so. A set that no rule has referred to yet is
// filled directly. With keep, the former content of any other set is returned,
// also after an error if the live set has lost it.
func (r *IPSet) Replace(entries map[netip.Prefix]time.Time, keep bool) (former *FormerIPSet, intact bool, err error) {
	r.locker.Lock()
	defer r.locker.Unlock()
	if !r.enabled.Load() {
		return nil, false, fmt.Errorf("ipset is disabled")
	}
	intact = true
	counts := make(map[uint8]int, len(r.families))
	for prefix := range entries {
		if !prefix.IsValid() {
			return nil, intact, fmt.Errorf("invalid routing prefix %s", prefix)
		}
		if f := r.familyOf(prefix); f != nil {
			counts[f.family]++
		}
	}
	spare := slices.Index(r.kept[:], false)
	if spare < 0 {
		return nil, intact, errors.New("no spare name for another ipset")
	}
	next := &FormerIPSet{spare: spare}
	defer func() {
		if r.kept[spare] = former != nil; former == nil {
			r.discard(next)
		}
	}()
	for _, f := range r.families {
		if r.linked || !r.destroyLive(f) {
			if err := r.nh.destroyIPSet(r.ipsetName + f.spare(spare)); err != nil {
				return nil, intact, err
			}
			next.families = append(next.families, f)
		} else {
			intact = false
		}
		// maxelem is a limit, not an up-front allocation. Leave room for DNS
		// hosts and allow subscriptions larger than ipset's 65536 default.
		timeout, count := uint32(300), counts[f.family]
		name, _ := r.place(f, next)
		if err := netlink.IpsetCreate(name, "hash:net", netlink.IpsetCreateOptions{
			Timeout: &timeout, Family: f.family,
			MaxElements: uint32(max(65536, count+count/4)),
		}); err != nil {
			return nil, intact, err
		}
	}
	r.incomplete = false
	for prefix, until := range entries {
		if err := r.add(prefix, until, next); err != nil {
			return nil, intact, fmt.Errorf("prepare set %s: %w", r.ipsetName, err)
		}
	}
	for i, f := range next.families {
		if err = r.exchange(next, f); err == nil {
			continue
		}
		next.families = slices.DeleteFunc(next.families[:i], func(f ipsetFamily) bool {
			undo := r.exchange(next, f)
			err = errors.Join(err, undo)
			return undo == nil
		})
		intact = intact && len(next.families) == 0
		break
	}
	if keep && r.linked && len(next.families) != 0 {
		former = next
	}
	return former, intact || err == nil, err
}

// exchange swaps the live set of a family and that of a former content.
func (r *IPSet) exchange(former *FormerIPSet, f ipsetFamily) error {
	if err := ipsetSwap(r.ipsetName+f.spare(former.spare), r.ipsetName+f.suffix); err != nil {
		return err
	}
	live, spare := &r.times[f.index], &former.times[f.index]
	*live, *spare = *spare, *live
	return nil
}

// ListFormer returns the entries that the set would have after Recall.
func (r *IPSet) ListFormer(former *FormerIPSet) (map[netip.Prefix]time.Time, error) {
	r.locker.Lock()
	defer r.locker.Unlock()
	return r.list(former)
}

// AddFormer adds an entry to a former content.
func (r *IPSet) AddFormer(former *FormerIPSet, prefix netip.Prefix, until time.Time) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	return r.add(prefix, until, former)
}

// Recall replaces the content by a former one, which the kernel still has, and
// discards the present one. After an error it may be repeated for the families
// that have not been replaced.
func (r *IPSet) Recall(former *FormerIPSet) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	var errs []error
	former.families = slices.DeleteFunc(former.families, func(f ipsetFamily) bool {
		err := r.exchange(former, f)
		errs = append(errs, err)
		return err == nil
	})
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("failed to restore the former ipset: %w", err)
	}
	r.discard(former)
	return nil
}

// Discard gives a former content up.
func (r *IPSet) Discard(former *FormerIPSet) {
	r.locker.Lock()
	defer r.locker.Unlock()
	r.discard(former)
}

func (r *IPSet) discard(former *FormerIPSet) {
	r.kept[former.spare] = false
	for _, f := range r.families {
		// A busy set is destroyed later.
		_ = r.nh.destroyIPSet(r.ipsetName + f.spare(former.spare))
	}
}

// destroyLive makes room for a larger set as long as no rule refers to the
// current one. It fails if something else does, such as a listing.
func (r *IPSet) destroyLive(f ipsetFamily) bool {
	r.incomplete = true
	if err := ipsetDestroy(r.ipsetName + f.suffix); err != nil && !os.IsNotExist(err) {
		return false
	}
	r.times[f.index] = familyTimes{}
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
	r.linked = true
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
	if err := ipsetDestroy(name); err != nil && !os.IsNotExist(err) {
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
	r.times = ipsetTimes{}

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
		errs = append(errs, r.nh.destroyIPSet(r.ipsetName+f.suffix))
		for i, kept := range r.kept {
			if kept {
				errs = append(errs, r.nh.destroyIPSet(r.ipsetName+f.spare(i)))
			}
		}
	}
	r.kept = [len(spareNames)]bool{}
	r.enabled.Store(false)
	r.times = ipsetTimes{}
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
