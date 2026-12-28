//go:build entware_kn

package netfilterTools

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"magitrickle/utils/iptables"
)

// The firmware's own table for outgoing packets. Its firewall rebuilds replace
// filter, mangle and nat, but not this one.
const egressGuardTable = "raw_out"

// loadGuardModule loads the firmware's module that provides the table. It
// returns fs.ErrNotExist if the firmware has no such module.
func loadGuardModule(proto iptables.Protocol) error {
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return err
	}
	name := "iptable_raw.ko"
	if proto == iptables.ProtocolIPv6 {
		name = "ip6table_raw.ko"
	}
	module := filepath.Join("/lib/modules", string(bytes.TrimSpace(release)), name)
	if _, err := os.Stat(module); err != nil {
		return err
	}
	if out, err := exec.Command("insmod", module).CombinedOutput(); err != nil {
		return fmt.Errorf("insmod %s: %w: %s", module, err, bytes.TrimSpace(out))
	}
	return nil
}
