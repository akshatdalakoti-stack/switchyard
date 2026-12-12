package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// MinSecretBytes is the minimum HMAC key length. HS256 keys shorter than the
// hash output (32 bytes) weaken the signature.
const MinSecretBytes = 32

// audience names the API the tokens are for, so a token minted for another
// service sharing the secret by mistake is not accepted here.
const audience = "gopaycore-api"

// Tokens issues and verifies HS256-signed JWT access tokens.
//
// Verify checks only what the token itself proves (signature, issuer,
// audience, expiry). Whether the session is still valid — the user active,
// the token not signed out, its version current — is decided by
// Service.Authenticate against the database, so revocation is immediate.
type Tokens struct {
	secret []byte
	issuer string
	ttl    time.Duration
	now    func() time.Time
}

// NewTokens returns a token service. secret must be at least MinSecretBytes.
func NewTokens(secret []byte, issuer string, ttl time.Duration) (*Tokens, error) {
	if len(secret) < MinSecretBytes {
		return nil, fmt.Errorf("auth: JWT secret must be at least %d bytes", MinSecretBytes)
	}
	if ttl <= 0 {
		return nil, errors.New("auth: token TTL must be positive")
	}
	return &Tokens{secret: secret, issuer: issuer, ttl: ttl, now: time.Now}, nil
}

type claims struct {
	Email string `json:"email"`
	Role  Role   `json:"role"`
	// Version is the user's token_version when the token was issued.
	Version int `json:"ver"`
	jwt.RegisteredClaims
}

// Session is a verified access token: who it names, and what is needed to
// check and revoke it.
type Session struct {
	Principal
	// TokenID is the token's jti claim.
	TokenID uuid.UUID
	// Version is the user's token version the token was issued under.
	Version   int
	ExpiresAt time.Time
}

// Issue mints an access token for p, issued under the user's current token
// version.
func (t *Tokens) Issue(p Principal, version int) (token string, expiresAt time.Time, err error) {
	now := t.now()
	expiresAt = now.Add(t.ttl)
	c := claims{
		Email:   p.Email,
		Role:    p.Role,
		Version: version,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    t.issuer,
			Subject:   p.UserID.String(),
			Audience:  jwt.ClaimStrings{audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			ID:        uuid.NewString(),
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(t.secret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: sign token: %w", err)
	}
	return signed, expiresAt, nil
}

// ErrInvalidToken is returned for any token that fails verification. The
// specific reason is deliberately not exposed to clients.
var ErrInvalidToken = errors.New("invalid or expired access token")

// Verify checks a token's signature, algorithm, issuer, audience and expiry
// and returns the principal it asserts.
func (t *Tokens) Verify(raw string) (Principal, error) {
	s, err := t.VerifySession(raw)
	return s.Principal, err
}

// VerifySession is Verify, returning the token's identity and version too.
// It does not consult the database: see Service.Authenticate.
func (t *Tokens) VerifySession(raw string) (Session, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c,
		func(*jwt.Token) (any, error) { return t.secret, nil },
		// Pinning the algorithm blocks the classic "alg: none" and
		// algorithm-confusion attacks.
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(t.issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(30*time.Second),
		jwt.WithTimeFunc(t.now),
	)
	if err != nil {
		return Session{}, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}

	id, err := uuid.Parse(c.Subject)
	if err != nil || !c.Role.Valid() {
		return Session{}, ErrInvalidToken
	}
	jti, err := uuid.Parse(c.ID)
	if err != nil {
		return Session{}, ErrInvalidToken
	}
	// Tokens from before revocation existed carry no version (0) and fail
	// the version check, as intended.
	return Session{
		Principal: Principal{UserID: id, Email: c.Email, Role: c.Role},
		TokenID:   jti,
		Version:   c.Version,
		ExpiresAt: c.ExpiresAt.Time,
	}, nil
}
