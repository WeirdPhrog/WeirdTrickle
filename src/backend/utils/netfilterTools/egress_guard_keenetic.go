//go:build entware_kn

package netfilterTools

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"

	"magitrickle/utils/iptables"

	"github.com/rs/zerolog/log"
)

// The firmware's own table for outgoing packets. Its firewall rebuilds replace
// filter, mangle and nat, but not this one.
const egressGuardTable = "raw_out"

// loadGuardModule loads the firmware's module that provides the table and
// reports whether it is worth checking for the table again.
func loadGuardModule(proto iptables.Protocol) bool {
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return false
	}
	name := "iptable_raw.ko"
	if proto == iptables.ProtocolIPv6 {
		name = "ip6table_raw.ko"
	}
	module := filepath.Join("/lib/modules", string(bytes.TrimSpace(release)), name)
	if _, err := os.Stat(module); err != nil {
		return false
	}
	if out, err := exec.Command("insmod", module).CombinedOutput(); err != nil {
		log.Debug().Err(err).Str("module", module).Bytes("output", bytes.TrimSpace(out)).Msg("failed to load kernel module")
		return false
	}
	return true
}
