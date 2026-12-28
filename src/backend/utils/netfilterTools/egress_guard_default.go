//go:build !entware_kn

package netfilterTools

import (
	"io/fs"

	"magitrickle/utils/iptables"
)

const egressGuardTable = ""

func loadGuardModule(iptables.Protocol) error { return fs.ErrNotExist }
