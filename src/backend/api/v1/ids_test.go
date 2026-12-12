package v1

import (
	"magitrickle/utils/intID"
	"testing"
)

func TestGeneratedIDsAreReserved(t *testing.T) {
	old := intID.ID{1}
	ids := map[intID.ID]bool{old: true}
	generated := claimRuleID(nil, ids)
	if generated.IsZero() || generated == old || claimRuleID(&generated, ids) == generated || claimRuleID(&old, ids) != old || claimRuleID(&old, ids) == old || len(ids) != 4 {
		t.Fatal("rule IDs must be unique, even on a collision with a later ID")
	}
}
