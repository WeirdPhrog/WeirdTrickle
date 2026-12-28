//go:build !entware_kn

package netfilterTools

import "magitrickle/utils/iptables"

const egressGuardTable = ""

func loadGuardModule(iptables.Protocol) bool { return false }
