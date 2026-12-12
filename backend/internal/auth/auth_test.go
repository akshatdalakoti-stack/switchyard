package auth_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/testutil/testdb"
)

var secret = []byte("test-secret-that-is-at-least-32-bytes-long!!")

func newTokens(t *testing.T) *auth.Tokens {
	t.Helper()
	tok, err := auth.NewTokens(secret, "gopaycore", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestRolePermissions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		role auth.Role
		perm auth.Permission
		want bool
	}{
		{auth.RoleAdmin, auth.PermUsersManage, true},
		{auth.RoleAdmin, auth.PermPaymentsWrite, true},
		{auth.RoleOperator, auth.PermPaymentsWrite, true},
		{auth.RoleOperator, auth.PermUsersManage, false},
		{auth.RoleViewer, auth.PermPaymentsRead, true},
		{auth.RoleViewer, auth.PermPaymentsWrite, false},
		{auth.Role("ROOT"), auth.PermPaymentsRead, false},
	}
	for _, c := range cases {
		if got := c.role.Can(c.perm); got != c.want {
			t.Errorf("%s can %s = %v, want %v", c.role, c.perm, got, c.want)
		}
	}
}

func TestTokenRoundTrip(t *testing.T) {
	t.Parallel()
	tok := newTokens(t)

	want := auth.Principal{UserID: uuid.New(), Email: "ops@example.com", Role: auth.RoleOperator}
	raw, exp, err := tok.Issue(want, 1)
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(exp) < 59*time.Minute {
		t.Errorf("expiry %s is not ~1h away", exp)
	}
	got, err := tok.Verify(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestTokenRejections(t *testing.T) {
	t.Parallel()
	tok := newTokens(t)
	p := auth.Principal{UserID: uuid.New(), Email: "v@example.com", Role: auth.RoleViewer}
	valid, _, _ := tok.Issue(p, 1)

	other, _ := auth.NewTokens([]byte("a-completely-different-secret-of-32+-bytes"), "gopaycore", time.Hour)
	foreign, _, _ := other.Issue(p, 1)

	otherIssuer, _ := auth.NewTokens(secret, "someone-else", time.Hour)
	wrongIss, _, _ := otherIssuer.Issue(p, 1)

	// Correctly signed, but expired an hour ago (beyond the 30s leeway).
	expired, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": p.UserID.String(), "role": "VIEWER", "iss": "gopaycore", "aud": "gopaycore-api",
		"exp": time.Now().Add(-time.Hour).Unix(), "iat": time.Now().Add(-2 * time.Hour).Unix(),
	}).SignedString(secret)

	// Correctly signed but with no expiry at all: must not be a forever-token.
	noExp, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": p.UserID.String(), "role": "VIEWER", "iss": "gopaycore", "aud": "gopaycore-api",
	}).SignedString(secret)

	// Privilege escalation attempt: edit the payload to claim ADMIN while
	// keeping the original signature.
	parts := strings.Split(valid, ".")
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	escalated := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(payload), `"VIEWER"`, `"ADMIN"`, 1))) + "." + parts[2]

	// "alg: none" token with the same claims.
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": p.UserID.String(), "role": "ADMIN", "iss": "gopaycore", "aud": "gopaycore-api",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)

	for name, raw := range map[string]string{
		"wrong secret":        foreign,
		"wrong issuer":        wrongIss,
		"tampered role claim": escalated,
		"alg none":            none,
		"expired":             expired,
		"no expiry":           noExp,
		"garbage":             "not.a.jwt",
		"empty":               "",
	} {
		if _, err := tok.Verify(raw); !errors.Is(err, auth.ErrInvalidToken) {
			t.Errorf("%s: err = %v, want ErrInvalidToken", name, err)
		}
	}
}

func TestNewTokensRejectsShortSecret(t *testing.T) {
	t.Parallel()
	if _, err := auth.NewTokens([]byte("short"), "gopaycore", time.Hour); err == nil {
		t.Fatal("a short HMAC secret must be rejected")
	}
}

func newService(t *testing.T) *auth.Service {
	t.Helper()
	svc, err := auth.NewService(auth.NewPGStore(testdb.New(t)), newTokens(t), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestLoginFlow(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	ctx := context.Background()

	u, err := svc.CreateUser(ctx, auth.CreateUserInput{Email: "  Ops@Example.com ", Password: "correct horse battery", Role: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if u.Email != "ops@example.com" || u.Role != auth.RoleOperator {
		t.Fatalf("email/role not normalised: %+v", u)
	}

	res, err := svc.Login(ctx, "OPS@example.com", "correct horse battery")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	p, err := svc.Tokens().Verify(res.AccessToken)
	if err != nil || p.UserID != u.ID || p.Role != auth.RoleOperator {
		t.Fatalf("issued token does not identify the user: %+v %v", p, err)
	}

	// Wrong password and unknown email produce the same error.
	_, errWrong := svc.Login(ctx, "ops@example.com", "wrong password!!")
	_, errUnknown := svc.Login(ctx, "nobody@example.com", "correct horse battery")
	for name, err := range map[string]error{"wrong password": errWrong, "unknown email": errUnknown} {
		ae := apperror.From(err)
		if ae == nil || ae.Code != apperror.CodeUnauthorized || ae.Message != "invalid email or password" {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestCreateUserValidationAndDuplicates(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	ctx := context.Background()

	_, err := svc.CreateUser(ctx, auth.CreateUserInput{Email: "not-an-email", Password: "short", Role: "ROOT"})
	ae := apperror.From(err)
	if ae == nil || ae.Code != apperror.CodeValidation || len(ae.Details) != 3 {
		t.Fatalf("want 3 validation errors, got %v", err)
	}

	in := auth.CreateUserInput{Email: "dup@example.com", Password: "long enough password", Role: auth.RoleViewer}
	if _, err := svc.CreateUser(ctx, in); err != nil {
		t.Fatal(err)
	}
	in.Email = "DUP@example.com"
	if _, err := svc.CreateUser(ctx, in); apperror.From(err).Code != apperror.CodeConflict {
		t.Fatalf("duplicate email (case-insensitive) should conflict, got %v", err)
	}

	tooLong := strings.Repeat("x", 73)
	if _, err := svc.CreateUser(ctx, auth.CreateUserInput{Email: "long@example.com", Password: tooLong, Role: auth.RoleViewer}); err == nil {
		t.Fatal("passwords longer than bcrypt's 72-byte limit must be rejected, not truncated")
	}
}

// Five instances booting at once against an empty users table create
// exactly one admin.
func TestBootstrapCreatesOneAdmin(t *testing.T) {
	t.Parallel()
	svc := newService(t)

	var created atomic.Int32
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := svc.Bootstrap(context.Background(), "admin@example.com", "bootstrap password")
			if err != nil {
				t.Error(err)
			}
			if ok {
				created.Add(1)
			}
		}()
	}
	wg.Wait()

	users, _ := svc.ListUsers(context.Background())
	if created.Load() != 1 || len(users) != 1 || users[0].Role != auth.RoleAdmin {
		t.Fatalf("created=%d users=%+v, want exactly one admin", created.Load(), users)
	}

	if ok, _ := svc.Bootstrap(context.Background(), "other@example.com", "bootstrap password"); ok {
		t.Fatal("bootstrap must do nothing once a user exists")
	}
}

func TestAuthenticateChecksTheSession(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	ctx := context.Background()

	u, err := svc.CreateUser(ctx, auth.CreateUserInput{Email: "s@example.com", Password: "correct horse battery", Role: auth.RoleViewer})
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Login(ctx, "s@example.com", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := svc.Authenticate(ctx, res.AccessToken)
	if err != nil || sess.UserID != u.ID || sess.Version != 1 {
		t.Fatalf("fresh token: %+v %v", sess, err)
	}

	// A correctly signed token issued under another version (here 0, as
	// tokens from before revocation existed) is refused.
	stale, _, _ := svc.Tokens().Issue(sess.Principal, 0)
	if _, err := svc.Authenticate(ctx, stale); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("token with a stale version: %v", err)
	}
	// So is a token whose user does not exist.
	ghost, _, _ := svc.Tokens().Issue(auth.Principal{UserID: uuid.New(), Email: "g@example.com", Role: auth.RoleAdmin}, 1)
	if _, err := svc.Authenticate(ctx, ghost); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("token for an unknown user: %v", err)
	}
	// And a token naming a role the user does not have.
	forged, _, _ := svc.Tokens().Issue(auth.Principal{UserID: u.ID, Email: u.Email, Role: auth.RoleAdmin}, 1)
	if _, err := svc.Authenticate(ctx, forged); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("token with the wrong role: %v", err)
	}

	if err := svc.Logout(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := svc.Logout(ctx, sess); err != nil {
		t.Fatalf("signing out twice: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.AccessToken); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("signed-out token: %v", err)
	}
}

// failingStore is a Store whose session lookups fail, as when PostgreSQL is
// unreachable.
type failingStore struct{ auth.Store }

func (failingStore) SessionState(context.Context, uuid.UUID, uuid.UUID) (auth.SessionState, error) {
	return auth.SessionState{}, errors.New("connection refused")
}

func TestAuthenticateFailsClosedWhenTheStoreIsDown(t *testing.T) {
	t.Parallel()
	tok := newTokens(t)
	svc, err := auth.NewService(failingStore{}, tok, bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	raw, _, _ := tok.Issue(auth.Principal{UserID: uuid.New(), Email: "a@example.com", Role: auth.RoleAdmin}, 1)
	_, err = svc.Authenticate(context.Background(), raw)
	if ae := apperror.From(err); ae == nil || ae.Code != apperror.CodeUnavailable {
		t.Fatalf("want a 503 refusal, got %v", err)
	}
	if strings.Contains(apperror.From(err).Message, "connection refused") {
		t.Fatal("the store error leaked into the client message")
	}
}
