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
var ipsetAdd, ipsetList, ipsetSwap = netlink.IpsetAdd, netlink.IpsetList, netlink.IpsetSwap

type IPSetTimeout *uint32

var zeroTimeout = IPSetTimeout(new(uint32))

type IPSet struct {
	enabled atomic.Bool
	locker  sync.Mutex

	nh         *Helper
	linked     atomic.Bool // firewall rules refer to the kernel sets or have done so
	incomplete bool        // a kernel set may be missing; ensure creates it

	ipsetName string
	families  []ipsetFamily // address families with a working iptables
	deadlines map[netip.Prefix]time.Time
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
	spare     int
	deadlines map[netip.Prefix]time.Time
}

type ipsetFamily struct {
	suffix string
	family uint8
	length int
}

func (f ipsetFamily) spare(i int) string { return "_" + spareNames[i:i+1] + f.suffix[1:] }

var (
	ipsetIPv4 = ipsetFamily{"_4", unix.AF_INET, net.IPv4len}
	ipsetIPv6 = ipsetFamily{"_6", unix.AF_INET6, net.IPv6len}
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

func rememberTimeout(deadlines *map[netip.Prefix]time.Time, prefix netip.Prefix, timeout IPSetTimeout, addedAt time.Time) {
	if timeout == nil || *timeout == 0 {
		delete(*deadlines, prefix)
		return
	}
	if *deadlines == nil {
		*deadlines = make(map[netip.Prefix]time.Time)
	}
	(*deadlines)[prefix] = addedAt.Add(time.Duration(*timeout) * time.Second)
}

// addEntry adds an entry to a kernel set or changes its timeout there.
func addEntry(name string, deadlines *map[netip.Prefix]time.Time, prefix netip.Prefix, timeout IPSetTimeout) error {
	if timeout == nil {
		timeout = zeroTimeout
	}
	addedAt := time.Now()
	entry := ipsetEntry(prefix, timeout)
	entry.Replace = true
	if err := ipsetAdd(name, entry); err != nil {
		return fmt.Errorf("failed to add address: %w", err)
	}
	rememberTimeout(deadlines, prefix, timeout, addedAt)
	return nil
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
	if err := r.ensure(); err != nil {
		return err
	}
	return addEntry(r.setName(prefix), &r.deadlines, prefix, timeout)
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
	return r.list(func(f ipsetFamily) string { return f.suffix }, r.deadlines)
}

// list rounds known timeouts up. The kernel rounds them down.
func (r *IPSet) list(suffix func(ipsetFamily) string, deadlines map[netip.Prefix]time.Time) (map[netip.Prefix]IPSetTimeout, error) {
	addresses := make(map[netip.Prefix]IPSetTimeout)
	for _, family := range r.families {
		list, err := ipsetList(r.ipsetName + suffix(family))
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
			timeout := entry.Timeout
			if timeout != nil && *timeout == 0 {
				timeout = nil
			} else if deadline, found := deadlines[prefix]; found && timeout != nil {
				left := time.Until(deadline) + time.Second - 1
				timeout = new(uint32(max(left/time.Second, 1)))
			}
			addresses[prefix] = timeout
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
// intact tells whether an error did so. A set that no rule has referred to yet is
// filled directly. With keep, the former content of any other set is returned.
func (r *IPSet) Replace(entries map[netip.Prefix]IPSetTimeout, keep bool) (former *FormerIPSet, intact bool, err error) {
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
	spare := 0
	for ; r.kept[spare]; spare++ {
		if spare == len(r.kept)-1 {
			return nil, intact, errors.New("no spare name for another ipset")
		}
	}
	preparedAt := time.Now()
	prepared := make(map[uint8]string, len(r.families))
	var swapped []ipsetFamily
	for _, f := range r.families {
		name := r.ipsetName + f.suffix
		if r.linked.Load() || !r.destroyLive(name) {
			name = r.ipsetName + f.spare(spare)
			if err := r.nh.destroyIPSet(name); err != nil {
				return nil, intact, err
			}
			defer func() {
				if !r.kept[spare] {
					_ = r.nh.destroyIPSet(name)
				}
			}()
			swapped = append(swapped, f)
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
			return nil, intact, err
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
			return nil, intact, fmt.Errorf("prepare set %s%s: %w", r.ipsetName, f.suffix, err)
		}
	}
	if undone, err := r.swap(spare, swapped); err != nil {
		return nil, intact && undone, err
	}
	if keep && r.linked.Load() {
		r.kept[spare] = true
		former = &FormerIPSet{spare, r.deadlines}
	}
	r.deadlines = make(map[netip.Prefix]time.Time)
	for prefix, ttl := range entries {
		if ttl != nil && *ttl != 0 && r.familyOf(prefix) != nil {
			r.deadlines[prefix] = preparedAt.Add(time.Duration(*ttl) * time.Second)
		}
	}
	return former, true, nil
}

// swap exchanges the live sets with spare ones. After an error the first result
// tells whether the live ones are the same as before.
func (r *IPSet) swap(spare int, families []ipsetFamily) (undone bool, err error) {
	for i, f := range families {
		if err = ipsetSwap(r.ipsetName+f.spare(spare), r.ipsetName+f.suffix); err == nil {
			continue
		}
		undone = true
		for _, f := range families[:i] {
			if undo := ipsetSwap(r.ipsetName+f.spare(spare), r.ipsetName+f.suffix); undo != nil {
				undone, err = false, errors.Join(err, undo)
			}
		}
		return undone, err
	}
	return true, nil
}

// ListFormer returns the entries that a former content still has.
func (r *IPSet) ListFormer(former *FormerIPSet) (map[netip.Prefix]IPSetTimeout, error) {
	r.locker.Lock()
	defer r.locker.Unlock()
	return r.list(func(f ipsetFamily) string { return f.spare(former.spare) }, former.deadlines)
}

// AddFormer adds an entry to a former content.
func (r *IPSet) AddFormer(former *FormerIPSet, prefix netip.Prefix, timeout IPSetTimeout) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	f := r.familyOf(prefix)
	if f == nil {
		return nil
	}
	return addEntry(r.ipsetName+f.spare(former.spare), &former.deadlines, prefix, timeout)
}

// Recall replaces the content by a former one, which the kernel still has, and
// discards the present one. After an error the former content remains available.
func (r *IPSet) Recall(former *FormerIPSet) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	if _, err := r.swap(former.spare, r.families); err != nil {
		return fmt.Errorf("failed to restore the former ipset: %w", err)
	}
	r.deadlines = former.deadlines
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
		errs = append(errs, r.nh.destroyIPSet(r.ipsetName+f.suffix))
		for i := range r.kept {
			errs = append(errs, r.nh.destroyIPSet(r.ipsetName+f.spare(i)))
		}
	}
	r.kept = [len(spareNames)]bool{}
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
