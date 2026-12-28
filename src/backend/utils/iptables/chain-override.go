package iptables

import (
	"bytes"
	"net/netip"
	"strconv"
	"strings"
	"sync"
)

// Chain where the rules should override the existing ones
type chainOverride struct {
	rules []Rule
	sync  sync.RWMutex
}

func (c *chainOverride) Compile(chainName []byte, existedRules []Rule) ([]command, priority, error) {
	c.sync.RLock()
	defer c.sync.RUnlock()

	if existedRules != nil && len(existedRules) == len(c.rules) {
		match := true
		for idx, r := range c.rules {
			if !ruleEqual(r, existedRules[idx]) && !equivalentMark(r, existedRules[idx]) && !equivalentSource(r, existedRules[idx]) {
				match = false
				break
			}
		}
		if match {
			return nil, 0, nil
		}
	}

	out := make([]command, len(c.rules)+1)
	out[0] = command{Option: optionFlush, Chain: chainName}
	for i, r := range c.rules {
		out[i+1] = command{Option: optionAppend, Chain: chainName, Rule: r}
	}
	return out, -128, nil
}

// iptables-save expands the two forms we emit on Keenetic. Only full
// masks have the same meaning. Keep comparing every other rule literally.
func equivalentMark(want, got Rule) bool {
	if len(want) < 3 || len(got) < 3 || string(want[0]) != "-j" || !ruleEqual(want[:2], got[:2]) {
		return false
	}
	switch string(want[1]) {
	case "MARK":
		if len(want) != 4 || len(got) != 4 || string(want[2]) != "--set-mark" || string(got[2]) != "--set-xmark" {
			return false
		}
		value, full := strings.CutSuffix(string(got[3]), "/0xffffffff")
		n, err := strconv.ParseUint(value, 0, 32)
		return full && err == nil && strconv.FormatUint(n, 10) == string(want[3])
	case "CONNMARK":
		return len(want) == 3 && string(want[2]) == "--save-mark" && len(got) == 7 && string(got[2]) == "--save-mark" &&
			string(got[3]) == "--nfmask" && string(got[4]) == "0xffffffff" && string(got[5]) == "--ctmask" && string(got[6]) == "0xffffffff"
	}
	return false
}

// Whether iptables-save prints the full mask of a host in --ctorigsrc depends
// on its version and the address family.
func equivalentSource(want, got Rule) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if bytes.Equal(want[i], got[i]) {
			continue
		}
		if i == 0 || string(want[i-1]) != "--ctorigsrc" {
			return false
		}
		addr, err := netip.ParseAddr(string(want[i]))
		prefix, prefixErr := netip.ParsePrefix(string(got[i]))
		if err != nil || prefixErr != nil || !prefix.IsSingleIP() || prefix.Addr() != addr {
			return false
		}
	}
	return true
}

func (c *chainOverride) Append(r Rule) error {
	c.sync.Lock()
	defer c.sync.Unlock()

	c.rules = append(c.rules, r)
	return nil
}

func (c *chainOverride) Insert(ruleNum int, r Rule) error {
	c.sync.Lock()
	defer c.sync.Unlock()

	if ruleNum < 1 || ruleNum > len(c.rules)+1 {
		return nil
	}
	insertIdx := ruleNum - 1
	c.rules = append(c.rules, nil)
	copy(c.rules[insertIdx+1:], c.rules[insertIdx:len(c.rules)-1])
	c.rules[insertIdx] = r
	return nil
}

func (c *chainOverride) Delete(r Rule) error {
	c.sync.Lock()
	defer c.sync.Unlock()

	for idx, existing := range c.rules {
		if !ruleEqual(existing, r) {
			continue
		}

		c.rules = append(c.rules[:idx], c.rules[idx+1:]...)
		return nil
	}
	return nil
}
