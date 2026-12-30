package magitrickle

import (
	"slices"

	"magitrickle/models"
	"magitrickle/rulesets"
)

// A conservative, immutable filter lets unrelated DNS answers bypass stateMu
// while a large routing update is in progress. Matching answers wait for its end,
// so they cannot escape before their routes are installed.
type dnsRuleSnapshot struct {
	indexes []models.DomainIndex
}

func (a *App) beginConfigDNSRulesLocked(pending []rulesets.Spec) {
	a.configDNSRules = append([]rulesets.Spec(nil), pending...)
	// A first stage can commit before a later stage fails. Keep old domains too,
	// so answers cannot bypass the lock before those old rules are rolled back.
	for _, current := range a.ruleSetSnapshotLocked() {
		a.configDNSRules = append(a.configDNSRules, rulesets.Spec{Model: current.Model()})
	}
	a.publishDNSRulesLocked(nil)
}

// concernsRouting reports whether an answer has to wait for a running edit: its
// domain has a rule, or some set may not be able to route its addresses.
func (a *App) concernsRouting(routes []dnsRoute) bool {
	snapshot := a.dnsRules.Load()
	return snapshot == nil || a.routingRestoresPending.Load() || a.routingOrderPending.Load() ||
		slices.ContainsFunc(routes, func(route dnsRoute) bool { return snapshot.matches(route.names) })
}

func (s *dnsRuleSnapshot) matches(names []string) bool {
	for _, d := range s.indexes {
		if d.Matches(names) {
			return true
		}
	}
	return false
}

// Caller holds stateMu. Include both the old and proposed rules until the
// transaction (or rollback) finishes, including new groups and subscriptions.
func (a *App) publishDNSRulesLocked(pending []rulesets.Spec) {
	snapshot := &dnsRuleSnapshot{}
	for _, group := range a.ruleSetSnapshotLocked() {
		snapshot.indexes = append(snapshot.indexes, group.model.Load().domains)
	}
	for _, spec := range pending {
		snapshot.indexes = append(snapshot.indexes, models.IndexDomains(modelFromSpec(spec)))
	}
	for _, spec := range a.configDNSRules {
		snapshot.indexes = append(snapshot.indexes, models.IndexDomains(modelFromSpec(spec)))
	}
	a.dnsRules.Store(snapshot)
}
