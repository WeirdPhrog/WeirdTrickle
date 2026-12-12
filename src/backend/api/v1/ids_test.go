package v1

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magitrickle/models"
	"magitrickle/utils/intID"

	"github.com/go-chi/chi/v5"
)

func TestGeneratedIDsAreReserved(t *testing.T) {
	old := intID.ID{1}
	ids := map[intID.ID]bool{old: true}
	generated := claimRuleID(nil, ids)
	if generated.IsZero() || generated == old || claimRuleID(&generated, ids) == generated || claimRuleID(&old, ids) != old || claimRuleID(&old, ids) == old || len(ids) != 4 {
		t.Fatal("rule IDs must be unique, even on a collision with a later ID")
	}
}

func TestSubscriptionIDsPreserveFirstAndReplaceDuplicateOrEmpty(t *testing.T) {
	id := intID.ID{1}
	subs := []*models.Subscription{{ID: id}, {ID: id}, {}}
	ensureUniqueSubscriptionIDs(subs)
	if subs[0].ID != id {
		t.Fatal("first subscription ID changed")
	}
	seen := map[intID.ID]bool{}
	for _, sub := range subs {
		if sub.ID.IsZero() || seen[sub.ID] {
			t.Fatalf("missing or duplicate subscription ID: %v", sub.ID)
		}
		seen[sub.ID] = true
	}
}

func TestSubscriptionActionsRejectBadIDs(t *testing.T) {
	h := &Handler{}
	for _, handler := range []http.HandlerFunc{h.SyncSubscription, h.DeleteSubscription} {
		router := chi.NewRouter()
		router.HandleFunc("/", handler)
		router.HandleFunc("/{subscriptionID}", handler)
		for path, message := range map[string]string{
			"/":       "subscription id is required",
			"/bad-id": "invalid subscription id",
		} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), message) {
				t.Fatalf("%s: got %d %s", path, w.Code, w.Body)
			}
		}
	}
}
