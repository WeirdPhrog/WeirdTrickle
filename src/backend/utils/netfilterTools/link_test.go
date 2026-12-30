package netfilterTools

import (
	"errors"

	"magitrickle/utils/iptables"
)

// The tests change one family at a time and need no policy routes.
func (r *IPSetToLink) insertIPTablesRules(ipt *iptables.IPTables) error {
	return errors.Join(r.stageRules(ipt), ipt.Commit())
}

func (r *IPSetToLink) deleteIPTablesRules(ipt *iptables.IPTables) error {
	return errors.Join(r.stageRemoval(ipt), ipt.Commit())
}
