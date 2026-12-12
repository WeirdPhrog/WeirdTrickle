package v1

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magitrickle/app"
	"magitrickle/models"
)

// Capture writes at the API boundary, without touching live routing or config.
type groupWriteProbe struct {
	app.Main
	replaced bool
}

func (p *groupWriteProbe) GroupSnapshot() ([]*models.Group, string) {
	return []*models.Group{{Name: "existing"}}, "current"
}

func (p *groupWriteProbe) ReplaceGroupsIfCurrent([]*models.Group, string) (string, error) {
	p.replaced = true
	return "updated", nil
}

func TestBulkGroupNullEntries(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"missing list", `{}`, http.StatusBadRequest},
		{"null list", `{"groups":null}`, http.StatusBadRequest},
		{"null group", `{"groups":[null]}`, http.StatusBadRequest},
		{"null rule", `{"groups":[{"name":"existing","rules":[null]}]}`, http.StatusBadRequest},
		{"explicit empty list", `{"groups":[]}`, http.StatusOK},
		{"explicit empty rules", `{"groups":[{"name":"existing","rules":[]}]}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &groupWriteProbe{}
			req := httptest.NewRequest(http.MethodPut, "/groups?save=false&revision=current", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			NewRouter(probe).ServeHTTP(rec, req)
			if rec.Code != tc.status || probe.replaced != (tc.status == http.StatusOK) {
				t.Fatalf("want HTTP %d, got %d, list replacement called=%t: %s", tc.status, rec.Code, probe.replaced, rec.Body.String())
			}
		})
	}
}
