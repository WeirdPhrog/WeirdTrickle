package v1_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"magitrickle"
	"magitrickle/api/v1"
)

func TestListRevisions(t *testing.T) {
	a := &magitrickle.App{}
	router := v1.NewRouter(a)
	request := func(method, path, data string, status int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(data)))
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		if status != 200 {
			return ""
		}
		var result struct{ Revision string }
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.Revision == "" {
			t.Fatalf("missing revision: %s", rec.Body.String())
		}
		return result.Revision
	}
	const groups = `{"groups":[{"id":"00000001","name":"one","interface":"wg0"}]}`
	first := request("PUT", "/groups?save=false", groups, 200)
	if request("GET", "/groups", "", 200) != first {
		t.Fatal("unstable group revision")
	}
	next := request("PUT", "/groups?save=false&revision="+first, groups, 200)
	request("PUT", "/groups?save=false&revision="+first, `{"groups":[]}`, 409)
	if request("GET", "/groups", "", 200) != next || len(a.UserGroups()) != 1 {
		t.Fatal("stale edit changed groups")
	}
	const sub = `{"id":"00000002","url":"https://example.com","rules":[{"type":"domain","rule":"a.example","enable":true}]}`
	first = request("POST", "/subscriptions?save=false", sub, 200)
	if request("GET", "/subscriptions", "", 200) != first {
		t.Fatal("unstable subscription revision")
	}
	next = request("PUT", "/subscriptions?save=false&revision="+first, `{"subscriptions":[{"id":"00000002","url":"https://example.com","name":"new"}]}`, 200)
	request("PUT", "/subscriptions?save=false&revision="+first, `{"subscriptions":[]}`, 409)
	request("POST", "/subscriptions/00000002/sync?save=false&revision="+first, "{}", 409)
	request("DELETE", "/subscriptions/00000002?save=false&revision="+first, "", 409)
	request("DELETE", "/subscriptions/00000002?save=false&revision="+next, "", 200)
}
