package rbac

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/maskani-api/internal/rolesync"
)

// SSO role codes: what the Maskani roles are called in auth-api, where a role code is global across
// every service. Generic names (tenant_admin, viewer, owner, guard) mean other things there, so every
// Maskani role is pushed under the maskani_* alias MapSSORole already understands.
const (
	SSORoleAdmin            = "maskani_admin"
	SSORolePropertyManager  = "maskani_manager"
	SSORoleFinanceOfficer   = "maskani_finance"
	SSORoleSalesOfficer     = "maskani_sales"
	SSORoleCaretaker        = "maskani_caretaker"
	SSORoleSecurityManager  = "maskani_security"
	SSORoleViewer           = "maskani_viewer"
	SSORoleOwner            = "maskani_owner"
	SSORoleOccupant         = "maskani_occupant"
	SSORoleVendorSupervisor = "maskani_vendor"
	SSORoleGuard            = "maskani_guard"
)

var ssoCodes = map[string]string{
	RoleTenantAdmin:      SSORoleAdmin,
	RolePropertyManager:  SSORolePropertyManager,
	RoleFinanceOfficer:   SSORoleFinanceOfficer,
	RoleSalesOfficer:     SSORoleSalesOfficer,
	RoleCaretaker:        SSORoleCaretaker,
	RoleSecurityManager:  SSORoleSecurityManager,
	RoleViewer:           SSORoleViewer,
	RoleOwner:            SSORoleOwner,
	RoleOccupant:         SSORoleOccupant,
	RoleVendorSupervisor: SSORoleVendorSupervisor,
	RoleGuard:            SSORoleGuard,
}

// SSOCatalogue is the role catalogue pushed to auth-api (internal/rolesync): every seeded role under
// its SSO code, scope maskani, with its permission codes; the portal roles (owner, occupant, vendor
// supervisor, guard) are flagged customer-facing, as Maskani marks them. Tenant custom roles and
// customised copies stay in Maskani, since auth role codes are global. The seeded roles change only
// with a deploy, so the startup sync keeps auth current.
func SSOCatalogue() []rolesync.Role {
	out := make([]rolesync.Role, 0, len(Roles))
	for _, r := range Roles {
		code, ok := ssoCodes[r.Code]
		if !ok {
			continue
		}
		out = append(out, rolesync.Role{
			Code: code, Name: "Maskani " + r.Name, Description: r.Description, Scope: "maskani",
			Permissions: append([]string(nil), r.Permissions...), Customer: r.Customer,
		})
	}
	return out
}

// UnusedRoles is a read-only clean-up report: the tenant's own roles (custom roles and customised
// copies) that nobody in the tenant holds. The seeded roles are never listed; nothing is deleted.
func (s *Service) UnusedRoles(ctx context.Context, tenantID uuid.UUID) ([]RoleView, error) {
	views, err := s.RoleViews(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return unusedViews(views), nil
}

func unusedViews(views []RoleView) []RoleView {
	out := []RoleView{}
	for _, v := range views {
		if v.System || v.Holders > 0 {
			continue
		}
		out = append(out, v)
	}
	return out
}
