package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
)

// User is an account that can sign in to the API or dashboard.
type User struct {
	ID          uuid.UUID
	Email       string
	Role        Role
	Active      bool
	CreatedAt   time.Time
	LastLoginAt *time.Time
	// TokenVersion is stamped into every token issued to the user; raising
	// it ends all of the user's sessions.
	TokenVersion int
}

// SessionState is what the database says about a token's user and the token.
type SessionState struct {
	Active  bool
	Role    Role
	Version int
	// Revoked reports that this token was signed out.
	Revoked bool
}

// UserChanges is a partial update of a user; nil fields are left alone.
type UserChanges struct {
	Role   *Role
	Active *bool
}

// Store persists users.
type Store interface {
	CreateUser(ctx context.Context, u User, passwordHash string) (User, error)
	// UserByEmail returns the user and its password hash, or ErrUserNotFound.
	UserByEmail(ctx context.Context, email string) (User, string, error)
	ListUsers(ctx context.Context) ([]User, error)
	CountUsers(ctx context.Context) (int, error)
	TouchLogin(ctx context.Context, id uuid.UUID) error

	// SessionState reports the user's state and whether token jti was
	// revoked, or ErrUserNotFound.
	SessionState(ctx context.Context, userID, jti uuid.UUID) (SessionState, error)
	// RevokeToken records token jti as signed out until expiresAt.
	RevokeToken(ctx context.Context, jti, userID uuid.UUID, expiresAt time.Time) error
	// UpdateUser applies ch and raises the token version if the role or
	// active flag actually changed. ErrUserNotFound if there is no such user.
	UpdateUser(ctx context.Context, id uuid.UUID, ch UserChanges) (User, error)
	// BumpTokenVersion ends every session of the user (ErrUserNotFound).
	BumpTokenVersion(ctx context.Context, id uuid.UUID) error
}

// Store errors.
var (
	ErrUserNotFound = errors.New("user not found")
	ErrEmailTaken   = errors.New("email already registered")
)

// Service handles sign-in and user management.
type Service struct {
	store  Store
	tokens *Tokens
	cost   int
	// dummyHash is compared against when a login names an unknown email, so
	// "no such user" and "wrong password" take the same time. Without it the
	// fast path for unknown users would let an attacker enumerate valid emails
	// by timing the login endpoint.
	dummyHash string
}

// NewService builds the auth service. bcryptCost is normally
// DefaultBcryptCost; tests pass bcrypt.MinCost to stay fast.
func NewService(store Store, tokens *Tokens, bcryptCost int) (*Service, error) {
	dummy, err := hashPassword("gopaycore-timing-equaliser", bcryptCost)
	if err != nil {
		return nil, err
	}
	return &Service{store: store, tokens: tokens, cost: bcryptCost, dummyHash: dummy}, nil
}

// Tokens exposes the token verifier for the HTTP middleware.
func (s *Service) Tokens() *Tokens { return s.tokens }

// LoginResult is a successful sign-in.
type LoginResult struct {
	AccessToken string
	ExpiresAt   time.Time
	User        User
}

var errBadCredentials = apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized, "invalid email or password")

// Login verifies credentials and issues an access token. Every failure
// (unknown email, wrong password, deactivated account) returns the same
// error, so the endpoint cannot be used to discover which emails exist.
func (s *Service) Login(ctx context.Context, email, password string) (LoginResult, error) {
	email = normalizeEmail(email)

	u, hash, err := s.store.UserByEmail(ctx, email)
	switch {
	case errors.Is(err, ErrUserNotFound):
		checkPassword(s.dummyHash, password) // equalise timing
		return LoginResult{}, errBadCredentials
	case err != nil:
		return LoginResult{}, apperror.Internal(fmt.Errorf("load user: %w", err))
	}

	if !checkPassword(hash, password) || !u.Active {
		return LoginResult{}, errBadCredentials
	}

	token, exp, err := s.tokens.Issue(Principal{UserID: u.ID, Email: u.Email, Role: u.Role}, u.TokenVersion)
	if err != nil {
		return LoginResult{}, apperror.Internal(err)
	}
	// Best effort: a failed timestamp update must not block sign-in.
	_ = s.store.TouchLogin(ctx, u.ID)
	return LoginResult{AccessToken: token, ExpiresAt: exp, User: u}, nil
}

// Authenticate verifies a bearer token and checks, against the database,
// that its session is still valid: the user exists and is active, the token
// was issued under the user's current token version and role, and it has
// not been signed out. Any failure of those is ErrInvalidToken; a database
// failure is a 503 (fail closed: an unverifiable token is never accepted).
//
// This is one primary-key lookup per request, the price of revocation that
// takes effect immediately instead of when the token expires.
func (s *Service) Authenticate(ctx context.Context, raw string) (Session, error) {
	sess, err := s.tokens.VerifySession(raw)
	if err != nil {
		return Session{}, err
	}
	st, err := s.store.SessionState(ctx, sess.UserID, sess.TokenID)
	switch {
	case errors.Is(err, ErrUserNotFound):
		return Session{}, ErrInvalidToken
	case err != nil:
		return Session{}, apperror.Unavailable("cannot verify the session right now; retry shortly",
			fmt.Errorf("session state: %w", err))
	}
	if !st.Active || st.Revoked || st.Version != sess.Version || st.Role != sess.Role {
		return Session{}, ErrInvalidToken
	}
	return sess, nil
}

// Logout signs out one session: the token is refused from now on, while the
// user's other sessions continue.
func (s *Service) Logout(ctx context.Context, sess Session) error {
	if err := s.store.RevokeToken(ctx, sess.TokenID, sess.UserID, sess.ExpiresAt); err != nil {
		return apperror.Internal(fmt.Errorf("revoke token: %w", err))
	}
	return nil
}

var errSelfChange = apperror.Conflict("you cannot change your own role or active status; ask another admin")

// UpdateUser changes a user's role or active flag on behalf of actor. Any
// actual change ends every session the user has, so a demotion or
// deactivation is effective on the user's next request. Admins cannot
// change their own account, which also guarantees an active admin remains.
func (s *Service) UpdateUser(ctx context.Context, actor Principal, id uuid.UUID, ch UserChanges) (User, error) {
	var errs []apperror.FieldError
	if ch.Role == nil && ch.Active == nil {
		errs = append(errs, apperror.FieldError{Field: "role", Issue: "give role, active or both"})
	}
	if ch.Role != nil {
		r := Role(strings.ToUpper(strings.TrimSpace(string(*ch.Role))))
		if !r.Valid() {
			errs = append(errs, apperror.FieldError{Field: "role", Issue: "must be one of ADMIN, OPERATOR, VIEWER"})
		}
		ch.Role = &r
	}
	if len(errs) > 0 {
		return User{}, apperror.Validation(errs...)
	}
	if id == actor.UserID {
		return User{}, errSelfChange
	}

	u, err := s.store.UpdateUser(ctx, id, ch)
	if errors.Is(err, ErrUserNotFound) {
		return User{}, apperror.NotFound("user")
	}
	if err != nil {
		return User{}, apperror.Internal(fmt.Errorf("update user: %w", err))
	}
	return u, nil
}

// RevokeSessions ends every session of user id without otherwise changing
// the account, for example after a token may have leaked.
func (s *Service) RevokeSessions(ctx context.Context, id uuid.UUID) error {
	err := s.store.BumpTokenVersion(ctx, id)
	if errors.Is(err, ErrUserNotFound) {
		return apperror.NotFound("user")
	}
	if err != nil {
		return apperror.Internal(fmt.Errorf("revoke sessions: %w", err))
	}
	return nil
}

// CreateUserInput is a request to create a user.
type CreateUserInput struct {
	Email    string
	Password string
	Role     Role
}

var emailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

func normalizeEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

// CreateUser validates and creates a user.
func (s *Service) CreateUser(ctx context.Context, in CreateUserInput) (User, error) {
	in.Email = normalizeEmail(in.Email)
	in.Role = Role(strings.ToUpper(strings.TrimSpace(string(in.Role))))

	var errs []apperror.FieldError
	if !emailPattern.MatchString(in.Email) || len(in.Email) > 254 {
		errs = append(errs, apperror.FieldError{Field: "email", Issue: "must be a valid email address"})
	}
	if issue := ValidatePassword(in.Password); issue != "" {
		errs = append(errs, apperror.FieldError{Field: "password", Issue: issue})
	}
	if !in.Role.Valid() {
		errs = append(errs, apperror.FieldError{Field: "role", Issue: "must be one of ADMIN, OPERATOR, VIEWER"})
	}
	if len(errs) > 0 {
		return User{}, apperror.Validation(errs...)
	}

	hash, err := hashPassword(in.Password, s.cost)
	if err != nil {
		return User{}, apperror.Internal(err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return User{}, apperror.Internal(err)
	}

	u, err := s.store.CreateUser(ctx, User{ID: id, Email: in.Email, Role: in.Role, Active: true}, hash)
	if errors.Is(err, ErrEmailTaken) {
		return User{}, apperror.Conflict("a user with this email already exists")
	}
	if err != nil {
		return User{}, apperror.Internal(fmt.Errorf("create user: %w", err))
	}
	return u, nil
}

// ListUsers returns all users.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return nil, apperror.Internal(fmt.Errorf("list users: %w", err))
	}
	return users, nil
}

// Bootstrap creates the first admin account when the users table is empty,
// so a fresh deployment can be signed into without a hardcoded default
// password. It does nothing once any user exists.
func (s *Service) Bootstrap(ctx context.Context, email, password string) (bool, error) {
	n, err := s.store.CountUsers(ctx)
	if err != nil {
		return false, fmt.Errorf("bootstrap: count users: %w", err)
	}
	if n > 0 {
		return false, nil
	}
	if _, err := s.CreateUser(ctx, CreateUserInput{Email: email, Password: password, Role: RoleAdmin}); err != nil {
		// Two instances bootstrapping at once: the loser sees the email taken.
		if ae := apperror.From(err); ae.Code == apperror.CodeConflict {
			return false, nil
		}
		return false, fmt.Errorf("bootstrap admin: %w", err)
	}
	return true, nil
}
