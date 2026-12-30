//go:build testing || integration

package netfilterTools

// FakeEgressGuard gives the helper a guard table, as on Keenetic.
func (nh *Helper) FakeEgressGuard(table string) { nh.guard.table = table }
