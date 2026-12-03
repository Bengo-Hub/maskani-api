package rbac

import (
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/maskani-api/internal/rolesync"
)

// Every seeded role is pushed under a maskani_* code that MapSSORole maps straight back to it in any
// tenant, scope maskani, with its permissions and Maskani's own customer flag.
func TestSSOCatalogueRoundTrips(t *testing.T) {
	cat := SSOCatalogue()
	if len(cat) != len(Roles) {
		t.Fatalf("%d roles pushed, %d seeded", len(cat), len(Roles))
	}
	for i, r := range cat {
		local := Roles[i]
		if len(r.Code) < 9 || r.Code[:8] != "maskani_" || r.Scope != "maskani" || r.Name == "" {
			t.Errorf("pushed %+v", r)
		}
		if r.Customer != local.Customer || len(r.Permissions) != len(local.Permissions) {
			t.Errorf("%s: customer %v, %d permissions", r.Code, r.Customer, len(r.Permissions))
		}
		for _, propertyTenant := range []bool{false, true} {
			if got := MapSSORole(r.Code, propertyTenant); got != local.Code {
				t.Errorf("SSO %s (property tenant %v) maps to %q, want %s", r.Code, propertyTenant, got, local.Code)
			}
		}
	}
	if _, err := rolesync.Payload("maskani", cat); err != nil {
		t.Fatal(err)
	}
}

func TestUnusedViews(t *testing.T) {
	free := uuid.New()
	got := unusedViews([]RoleView{
		{ID: uuid.New(), Code: RoleViewer, System: true},
		{ID: uuid.New(), Code: "estate_clerk", Custom: true, Holders: 3},
		{ID: free, Code: "night_shift", Custom: true},
	})
	if len(got) != 1 || got[0].ID != free {
		t.Fatalf("unused = %+v", got)
	}
}
