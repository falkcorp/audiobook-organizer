// file: internal/server/fix_groups_route_test.go
// guid: 9fca491b-ca09-4c40-a2d6-ac75bef17147

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/fixgroups"
)

// TestListFixGroups_ServesTheTable: the route answers every group of
// internal/fixgroups with its kind and its members in run order.
func TestListFixGroups_ServesTheTable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/maintenance/fix-groups", nil)
	(&Server{}).listFixGroups(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	var body struct {
		Groups []struct {
			ID      string `json:"id"`
			Kind    string `json:"kind"`
			Members []struct {
				Kind   string `json:"kind"`
				FixOff string `json:"fix_off"`
			} `json:"members"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := fixgroups.Groups()
	if len(body.Groups) != len(want) {
		t.Fatalf("%d groups, want %d", len(body.Groups), len(want))
	}
	for i, g := range want {
		got := body.Groups[i]
		if got.ID != string(g.ID) || got.Kind != g.Kind() || len(got.Members) != len(g.Members) {
			t.Fatalf("group %d = %+v", i, got)
		}
		for j, m := range g.Members {
			if got.Members[j].Kind != m.Kind || got.Members[j].FixOff != m.FixOff {
				t.Errorf("%s member %d = %+v, want %s", g.ID, j, got.Members[j], m.Kind)
			}
		}
	}
}
