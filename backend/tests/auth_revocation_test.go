package tests

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/akshatdalakoti-stack/switchyard/internal/api"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
)

// ---------------------------------------------------------------------------
// Token revocation: sign-out, deactivation, role changes, forced sign-out
// ---------------------------------------------------------------------------

// userID looks a user up by email through the admin API.
func (e *env) userID(email string) string {
	e.t.Helper()
	list := decode[api.UserListResponse](e.t, e.request(http.MethodGet, "/api/v1/users", "", e.token[auth.RoleAdmin], nil))
	for _, u := range list.Data {
		if u.Email == email {
			return u.ID
		}
	}
	e.t.Fatalf("no user %s", email)
	return ""
}

// status is the response code of GET /auth/me with token.
func (e *env) status(token string) int {
	return e.request(http.MethodGet, "/api/v1/auth/me", "", token, nil).Code
}

func (e *env) patchUser(id, body string, role auth.Role) *httptest.ResponseRecorder {
	return e.request(http.MethodPatch, "/api/v1/users/"+id, body, e.token[role], nil)
}

func TestLogoutRevokesOnlyThatToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	first := e.token[auth.RoleOperator]
	second := e.login("operator@e2e.test") // another tab or device

	if rec := e.request(http.MethodPost, "/api/v1/auth/logout", "", first, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("logout: %d %s", rec.Code, rec.Body)
	}
	if got := e.status(first); got != http.StatusUnauthorized {
		t.Fatalf("token used after sign-out: %d, want 401", got)
	}
	if got := e.status(second); got != http.StatusOK {
		t.Fatalf("the user's other session should survive a sign-out elsewhere: %d", got)
	}
	// Signing out twice is harmless, but the token is no longer accepted.
	if rec := e.request(http.MethodPost, "/api/v1/auth/logout", "", first, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("second logout with a revoked token: %d, want 401", rec.Code)
	}
}

func TestDeactivationEndsEverySessionImmediately(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.userID("operator@e2e.test")
	old := e.token[auth.RoleOperator]

	rec := e.patchUser(id, `{"active":false}`, auth.RoleAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("deactivate: %d %s", rec.Code, rec.Body)
	}
	if u := decode[api.UserResponse](t, rec); u.Active {
		t.Fatalf("user still active: %+v", u)
	}
	if got := e.status(old); got != http.StatusUnauthorized {
		t.Fatalf("deactivated user's token: %d, want 401", got)
	}
	if rec := e.do(http.MethodPost, "/api/v1/payments", paymentBody("tok_visa_success", 500)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deactivated user created a payment: %d", rec.Code)
	}
	if rec := e.request(http.MethodPost, "/api/v1/auth/login",
		`{"email":"operator@e2e.test","password":"`+testPassword+`"}`, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deactivated user signed in: %d", rec.Code)
	}

	// Reactivating does not bring the old token back; signing in again works.
	if rec := e.patchUser(id, `{"active":true}`, auth.RoleAdmin); rec.Code != http.StatusOK {
		t.Fatalf("reactivate: %d %s", rec.Code, rec.Body)
	}
	if got := e.status(old); got != http.StatusUnauthorized {
		t.Fatalf("token from before deactivation came back to life: %d", got)
	}
	if got := e.status(e.login("operator@e2e.test")); got != http.StatusOK {
		t.Fatalf("new sign-in after reactivation: %d", got)
	}
}

func TestRoleChangeTakesEffectImmediately(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.userID("operator@e2e.test")
	old := e.token[auth.RoleOperator]

	rec := e.patchUser(id, `{"role":"viewer"}`, auth.RoleAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("demote: %d %s", rec.Code, rec.Body)
	}
	if u := decode[api.UserResponse](t, rec); u.Role != auth.RoleViewer {
		t.Fatalf("role = %s, want VIEWER", u.Role)
	}
	// The old token still claims OPERATOR; it must not keep that power.
	if got := e.status(old); got != http.StatusUnauthorized {
		t.Fatalf("token issued for the old role: %d, want 401", got)
	}
	me := decode[api.MeResponse](t, e.request(http.MethodGet, "/api/v1/auth/me", "", e.login("operator@e2e.test"), nil))
	if me.Role != auth.RoleViewer {
		t.Fatalf("new token role = %s, want VIEWER", me.Role)
	}

	// Setting the same values again changes nothing and revokes nothing.
	current := e.login("operator@e2e.test")
	if rec := e.patchUser(id, `{"role":"VIEWER","active":true}`, auth.RoleAdmin); rec.Code != http.StatusOK {
		t.Fatalf("no-op update: %d %s", rec.Code, rec.Body)
	}
	if got := e.status(current); got != http.StatusOK {
		t.Fatalf("a no-op update signed the user out: %d", got)
	}
}

func TestAdminCanForceSignOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.userID("viewer@e2e.test")
	a, b := e.token[auth.RoleViewer], e.login("viewer@e2e.test")

	rec := e.request(http.MethodPost, "/api/v1/users/"+id+"/revoke-sessions", "", e.token[auth.RoleAdmin], nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke sessions: %d %s", rec.Code, rec.Body)
	}
	if e.status(a) != http.StatusUnauthorized || e.status(b) != http.StatusUnauthorized {
		t.Fatal("every session of the user must end")
	}
	if got := e.status(e.login("viewer@e2e.test")); got != http.StatusOK {
		t.Fatalf("the account itself stays usable: %d", got)
	}
}

func TestUserManagementGuards(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	adminID := e.userID("admin@e2e.test")
	opID := e.userID("operator@e2e.test")

	cases := []struct {
		name       string
		method     string
		path, body string
		role       auth.Role
		want       int
	}{
		{"operator cannot manage users", http.MethodPatch, "/api/v1/users/" + opID, `{"active":false}`, auth.RoleOperator, http.StatusForbidden},
		{"viewer cannot force sign-out", http.MethodPost, "/api/v1/users/" + opID + "/revoke-sessions", "", auth.RoleViewer, http.StatusForbidden},
		{"admin cannot deactivate themself", http.MethodPatch, "/api/v1/users/" + adminID, `{"active":false}`, auth.RoleAdmin, http.StatusConflict},
		{"admin cannot demote themself", http.MethodPatch, "/api/v1/users/" + adminID, `{"role":"VIEWER"}`, auth.RoleAdmin, http.StatusConflict},
		{"unknown role", http.MethodPatch, "/api/v1/users/" + opID, `{"role":"ROOT"}`, auth.RoleAdmin, http.StatusUnprocessableEntity},
		{"nothing to change", http.MethodPatch, "/api/v1/users/" + opID, `{}`, auth.RoleAdmin, http.StatusUnprocessableEntity},
		{"unknown field", http.MethodPatch, "/api/v1/users/" + opID, `{"password":"x"}`, auth.RoleAdmin, http.StatusUnprocessableEntity},
		{"malformed id", http.MethodPatch, "/api/v1/users/not-a-uuid", `{"active":false}`, auth.RoleAdmin, http.StatusNotFound},
		{"no such user", http.MethodPatch, "/api/v1/users/0193c1a2-0000-7000-8000-000000000000", `{"active":false}`, auth.RoleAdmin, http.StatusNotFound},
		{"no such user to sign out", http.MethodPost, "/api/v1/users/0193c1a2-0000-7000-8000-000000000000/revoke-sessions", "", auth.RoleAdmin, http.StatusNotFound},
	}
	for _, c := range cases {
		rec := e.request(c.method, c.path, c.body, e.token[c.role], nil)
		if rec.Code != c.want {
			t.Errorf("%s: %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body)
		}
	}
	// None of the refused requests touched the operator or the admin.
	if e.status(e.token[auth.RoleOperator]) != http.StatusOK || e.status(e.token[auth.RoleAdmin]) != http.StatusOK {
		t.Fatal("a refused request revoked a session")
	}
}

// Concurrent role flips must leave the stored version consistent: every flip
// that changed the role ends the sessions issued before it.
func TestConcurrentRoleChangesNeverResurrectOldTokens(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.userID("viewer@e2e.test")
	old := e.token[auth.RoleViewer]

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			role := "OPERATOR"
			if i%2 == 0 {
				role = "VIEWER"
			}
			if rec := e.patchUser(id, `{"role":"`+role+`"}`, auth.RoleAdmin); rec.Code != http.StatusOK {
				t.Errorf("update: %d %s", rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
	// Even if the role ends where it started, the old token stays dead
	// because at least one flip changed it.
	if got := e.status(old); got != http.StatusUnauthorized {
		t.Fatalf("token from before the role changes: %d, want 401", got)
	}
}
