package api

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/apperror"
	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/httpx"
	"github.com/akshatdalakoti-stack/switchyard/internal/logger"
)

// AuthService is the subset of auth.Service the handlers use.
type AuthService interface {
	Login(ctx context.Context, email, password string) (auth.LoginResult, error)
	CreateUser(ctx context.Context, in auth.CreateUserInput) (auth.User, error)
	ListUsers(ctx context.Context) ([]auth.User, error)
	Logout(ctx context.Context, s auth.Session) error
	UpdateUser(ctx context.Context, actor auth.Principal, id uuid.UUID, ch auth.UserChanges) (auth.User, error)
	RevokeSessions(ctx context.Context, id uuid.UUID) error
}

type authHandler struct {
	svc   AuthService
	guard LoginGuard
}

// LoginGuard throttles password guessing. *redisx.LoginGuard implements it.
type LoginGuard interface {
	Check(ctx context.Context, email, ip string) (allowed bool, retryAfter time.Duration, err error)
	Failed(ctx context.Context, email, ip string) error
	Succeeded(ctx context.Context, email, ip string) error
}

// LoginRequest is the body of POST /api/v1/auth/login.
type LoginRequest struct {
	Email    string `json:"email" example:"admin@gopaycore.local"`
	Password string `json:"password" example:"a-long-password"`
} // @name LoginRequest

// LoginResponse carries a bearer access token.
type LoginResponse struct {
	AccessToken string       `json:"access_token"`
	TokenType   string       `json:"token_type" example:"Bearer"`
	ExpiresAt   time.Time    `json:"expires_at"`
	ExpiresIn   int64        `json:"expires_in" example:"3600"`
	User        UserResponse `json:"user"`
} // @name LoginResponse

// UserResponse is the public representation of a user. It never includes the
// password hash.
type UserResponse struct {
	ID          string     `json:"id"`
	Email       string     `json:"email"`
	Role        auth.Role  `json:"role" enums:"ADMIN,OPERATOR,VIEWER"`
	Active      bool       `json:"active"`
	CreatedAt   time.Time  `json:"created_at"`
	LastLoginAt *time.Time `json:"last_login_at,omitempty"`
} // @name User

// MeResponse describes the caller.
type MeResponse struct {
	UserID      string            `json:"user_id"`
	Email       string            `json:"email"`
	Role        auth.Role         `json:"role"`
	Permissions []auth.Permission `json:"permissions"`
} // @name Me

// CreateUserRequest is the body of POST /api/v1/users.
type CreateUserRequest struct {
	Email    string `json:"email" example:"operator@gopaycore.local"`
	Password string `json:"password" example:"at-least-12-characters"`
	Role     string `json:"role" example:"OPERATOR" enums:"ADMIN,OPERATOR,VIEWER"`
} // @name CreateUserRequest

// UpdateUserRequest is the body of PATCH /api/v1/users/{id}. Omitted fields
// are left unchanged.
type UpdateUserRequest struct {
	Role   *string `json:"role,omitempty" example:"VIEWER" enums:"ADMIN,OPERATOR,VIEWER"`
	Active *bool   `json:"active,omitempty" example:"false"`
} // @name UpdateUserRequest

// UserListResponse lists users.
type UserListResponse struct {
	Data []UserResponse `json:"data"`
} // @name UserList

func toUserResponse(u auth.User) UserResponse {
	return UserResponse{
		ID: u.ID.String(), Email: u.Email, Role: u.Role, Active: u.Active,
		CreatedAt: u.CreatedAt, LastLoginAt: u.LastLoginAt,
	}
}

// login handles POST /api/v1/auth/login.
//
// @Summary      Sign in
// @Description  Exchanges email and password for a short-lived bearer token. Every failure returns the same 401 so the endpoint cannot reveal which emails exist.
// @Tags         auth
// @Accept       json
// @Produce      json
// @Param        request  body      LoginRequest  true  "Credentials"
// @Success      200      {object}  LoginResponse
// @Failure      401      {object}  httpx.ErrorBody
// @Failure      429      {object}  httpx.ErrorBody  "Too many failed attempts for this account and IP"
// @Router       /api/v1/auth/login [post]
func (h *authHandler) login(c *gin.Context) {
	var req LoginRequest
	if err := httpx.DecodeJSON(c, &req); err != nil {
		httpx.Error(c, err)
		return
	}
	if req.Email == "" || req.Password == "" {
		httpx.Error(c, apperror.Validation(apperror.FieldError{Field: "email", Issue: "email and password are required"}))
		return
	}

	ctx := c.Request.Context()
	email, ip := strings.ToLower(strings.TrimSpace(req.Email)), c.ClientIP()
	if h.guard != nil {
		allowed, retry, err := h.guard.Check(ctx, email, ip)
		switch {
		case err != nil:
			// Fail open: a Redis outage must not lock everyone out. Logged so
			// the gap in brute-force protection is visible.
			logger.FromContext(ctx).WarnContext(ctx, "login guard unavailable; not throttling", slog.Any("error", err))
		case !allowed:
			c.Header("Retry-After", strconv.Itoa(int(math.Ceil(retry.Seconds()))))
			httpx.Error(c, apperror.New(http.StatusTooManyRequests, apperror.CodeRateLimited,
				"too many failed sign-in attempts; try again later"))
			return
		}
	}

	res, err := h.svc.Login(ctx, req.Email, req.Password)
	if err != nil {
		if h.guard != nil && apperror.From(err).Code == apperror.CodeUnauthorized {
			_ = h.guard.Failed(ctx, email, ip)
		}
		httpx.Error(c, err)
		return
	}
	if h.guard != nil {
		_ = h.guard.Succeeded(ctx, email, ip)
	}
	httpx.JSON(c, http.StatusOK, LoginResponse{
		AccessToken: res.AccessToken,
		TokenType:   "Bearer",
		ExpiresAt:   res.ExpiresAt.UTC(),
		ExpiresIn:   int64(time.Until(res.ExpiresAt).Seconds()),
		User:        toUserResponse(res.User),
	})
}

// me handles GET /api/v1/auth/me.
//
// @Summary   Who am I
// @Tags      auth
// @Produce   json
// @Security  BearerAuth
// @Success   200  {object}  MeResponse
// @Failure   401  {object}  httpx.ErrorBody
// @Router    /api/v1/auth/me [get]
func me(c *gin.Context) {
	p, ok := auth.FromContext(c.Request.Context())
	if !ok {
		httpx.Error(c, apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized, "not authenticated"))
		return
	}
	httpx.JSON(c, http.StatusOK, MeResponse{
		UserID: p.UserID.String(), Email: p.Email, Role: p.Role, Permissions: p.Role.Permissions(),
	})
}

// createUser handles POST /api/v1/users.
//
// @Summary   Create a user (admin only)
// @Tags      auth
// @Accept    json
// @Produce   json
// @Security  BearerAuth
// @Param     request  body      CreateUserRequest  true  "New user"
// @Success   201      {object}  UserResponse
// @Failure   403      {object}  httpx.ErrorBody
// @Failure   409      {object}  httpx.ErrorBody
// @Failure   422      {object}  httpx.ErrorBody
// @Router    /api/v1/users [post]
func (h *authHandler) createUser(c *gin.Context) {
	var req CreateUserRequest
	if err := httpx.DecodeJSON(c, &req); err != nil {
		httpx.Error(c, err)
		return
	}
	u, err := h.svc.CreateUser(c.Request.Context(), auth.CreateUserInput{
		Email: req.Email, Password: req.Password, Role: auth.Role(req.Role),
	})
	if err != nil {
		httpx.Error(c, err)
		return
	}
	httpx.JSON(c, http.StatusCreated, toUserResponse(u))
}

// listUsers handles GET /api/v1/users.
//
// @Summary   List users (admin only)
// @Tags      auth
// @Produce   json
// @Security  BearerAuth
// @Success   200  {object}  UserListResponse
// @Failure   403  {object}  httpx.ErrorBody
// @Router    /api/v1/users [get]
func (h *authHandler) listUsers(c *gin.Context) {
	users, err := h.svc.ListUsers(c.Request.Context())
	if err != nil {
		httpx.Error(c, err)
		return
	}
	out := UserListResponse{Data: make([]UserResponse, len(users))}
	for i, u := range users {
		out.Data[i] = toUserResponse(u)
	}
	httpx.JSON(c, http.StatusOK, out)
}

// logout handles POST /api/v1/auth/logout.
//
// @Summary      Sign out
// @Description  Revokes the bearer token used for this request. The user's other sessions continue; an admin can end them all with POST /users/{id}/revoke-sessions.
// @Tags         auth
// @Security     BearerAuth
// @Success      204
// @Failure      401  {object}  httpx.ErrorBody
// @Router       /api/v1/auth/logout [post]
func (h *authHandler) logout(c *gin.Context) {
	sess, ok := auth.SessionFromContext(c.Request.Context())
	if !ok {
		httpx.Error(c, apperror.New(http.StatusUnauthorized, apperror.CodeUnauthorized, "not authenticated"))
		return
	}
	if err := h.svc.Logout(c.Request.Context(), sess); err != nil {
		httpx.Error(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// userIDParam parses the :id path parameter. A malformed ID is a 404: no
// user can have it.
func userIDParam(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		httpx.Error(c, apperror.NotFound("user"))
		return uuid.UUID{}, false
	}
	return id, true
}

// updateUser handles PATCH /api/v1/users/{id}.
//
// @Summary      Change a user's role or active status (admin only)
// @Description  Any actual change ends every session the user has, so it applies from their next request. Admins cannot change their own account. Setting the current values again changes nothing.
// @Tags         auth
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        id       path      string             true  "User ID"
// @Param        request  body      UpdateUserRequest  true  "Fields to change"
// @Success      200      {object}  UserResponse
// @Failure      403      {object}  httpx.ErrorBody
// @Failure      404      {object}  httpx.ErrorBody
// @Failure      409      {object}  httpx.ErrorBody  "Changing your own account"
// @Failure      422      {object}  httpx.ErrorBody
// @Router       /api/v1/users/{id} [patch]
func (h *authHandler) updateUser(c *gin.Context) {
	id, ok := userIDParam(c)
	if !ok {
		return
	}
	var req UpdateUserRequest
	if err := httpx.DecodeJSON(c, &req); err != nil {
		httpx.Error(c, err)
		return
	}
	actor, _ := auth.FromContext(c.Request.Context())
	ch := auth.UserChanges{Active: req.Active}
	if req.Role != nil {
		r := auth.Role(*req.Role)
		ch.Role = &r
	}
	u, err := h.svc.UpdateUser(c.Request.Context(), actor, id, ch)
	if err != nil {
		httpx.Error(c, err)
		return
	}
	httpx.JSON(c, http.StatusOK, toUserResponse(u))
}

// revokeSessions handles POST /api/v1/users/{id}/revoke-sessions.
//
// @Summary      Sign a user out everywhere (admin only)
// @Description  Ends every session the user has without otherwise changing the account, for example after a token may have leaked.
// @Tags         auth
// @Security     BearerAuth
// @Param        id   path  string  true  "User ID"
// @Success      204
// @Failure      403  {object}  httpx.ErrorBody
// @Failure      404  {object}  httpx.ErrorBody
// @Router       /api/v1/users/{id}/revoke-sessions [post]
func (h *authHandler) revokeSessions(c *gin.Context) {
	id, ok := userIDParam(c)
	if !ok {
		return
	}
	if err := h.svc.RevokeSessions(c.Request.Context(), id); err != nil {
		httpx.Error(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
