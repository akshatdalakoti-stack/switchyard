// Package auth implements authentication (bcrypt passwords, signed JWT access
// tokens) and role-based authorisation for the GoPayCore API.
//
// Authorisation is permission-based: handlers require a Permission, and roles
// are just named sets of permissions. Adding a role, or changing what a role
// may do, is a change to one table here rather than to every handler.
package auth

import "slices"

// Role is a user's role.
type Role string

const (
	// RoleAdmin can do everything, including managing users.
	RoleAdmin Role = "ADMIN"
	// RoleOperator runs day-to-day payment operations: creates payments and
	// refunds, and reads payments and the ledger.
	RoleOperator Role = "OPERATOR"
	// RoleViewer has read-only access, e.g. for a monitoring dashboard.
	RoleViewer Role = "VIEWER"
)

// Roles lists every role.
var Roles = []Role{RoleAdmin, RoleOperator, RoleViewer}

// Valid reports whether r is a known role.
func (r Role) Valid() bool { return slices.Contains(Roles, r) }

// Permission is one capability checked by the API.
type Permission string

const (
	PermPaymentsRead  Permission = "payments:read"
	PermPaymentsWrite Permission = "payments:write"
	PermRefundsWrite  Permission = "refunds:write"
	PermLedgerRead    Permission = "ledger:read"
	PermFraudRead     Permission = "fraud:read"
	PermGatewaysRead  Permission = "gateways:read"
	// PermGatewaysManage allows fault injection on simulated gateways.
	PermGatewaysManage Permission = "gateways:manage"
	PermUsersManage    Permission = "users:manage"
)

var rolePermissions = map[Role][]Permission{
	RoleAdmin: {PermPaymentsRead, PermPaymentsWrite, PermRefundsWrite, PermLedgerRead, PermFraudRead,
		PermGatewaysRead, PermGatewaysManage, PermUsersManage},
	RoleOperator: {PermPaymentsRead, PermPaymentsWrite, PermRefundsWrite, PermLedgerRead, PermFraudRead, PermGatewaysRead},
	RoleViewer:   {PermPaymentsRead, PermLedgerRead, PermFraudRead, PermGatewaysRead},
}

// Can reports whether the role grants permission p. Unknown roles grant
// nothing.
func (r Role) Can(p Permission) bool {
	return slices.Contains(rolePermissions[r], p)
}

// Permissions returns the role's permissions (used by GET /auth/me so a UI can
// hide actions the user cannot take).
func (r Role) Permissions() []Permission {
	return slices.Clone(rolePermissions[r])
}
