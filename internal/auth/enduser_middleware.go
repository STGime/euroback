package auth

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/eurobase/euroback/internal/query"
	"github.com/golang-jwt/jwt/v5"
)

type endUserClaimsKey struct{}

// EndUserClaims holds the authenticated end-user's identity from a JWT.
type EndUserClaims struct {
	UserID    string
	Email     string
	ProjectID string
}

// ContextWithEndUserClaims stores end-user claims in the context.
func ContextWithEndUserClaims(ctx context.Context, c *EndUserClaims) context.Context {
	return context.WithValue(ctx, endUserClaimsKey{}, c)
}

// EndUserClaimsFromContext retrieves end-user claims from the context.
func EndUserClaimsFromContext(ctx context.Context) (*EndUserClaims, bool) {
	c, ok := ctx.Value(endUserClaimsKey{}).(*EndUserClaims)
	return c, ok
}

// BanChecker reports whether an end-user is suspended (banned_at set) or no
// longer exists. Satisfied by *enduser.AuthService; kept as an interface
// here to avoid an auth→enduser import cycle. A nil checker disables the
// recheck (pre-existing behaviour).
type BanChecker interface {
	IsBanned(ctx context.Context, schemaName, userID string) (bool, error)
}

// EndUserMiddleware validates end-user JWTs using the project's JWT secret.
// It is optional: if no Authorization header is present, the request proceeds
// without end-user context (anonymous access).
type EndUserMiddleware struct {
	// banChecker, when set, re-checks suspension on every authenticated
	// request. The JWT only proves who signed in and when; it can't reflect
	// a suspend that happened after it was issued, so the data plane
	// (/v1/db, /v1/storage, …) would otherwise keep serving a banned user
	// until their token expired.
	banChecker BanChecker
}

// NewEndUserMiddleware creates a new end-user auth middleware.
func NewEndUserMiddleware() *EndUserMiddleware {
	return &EndUserMiddleware{}
}

// WithBanChecker wires the per-request suspension recheck and returns the
// middleware for chaining.
func (m *EndUserMiddleware) WithBanChecker(c BanChecker) *EndUserMiddleware {
	m.banChecker = c
	return m
}

// Handler is the chi-compatible middleware func.
// It requires ProjectContext to already be set by APIKeyMiddleware.
func (m *EndUserMiddleware) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			// Anonymous access — proceed without end-user context.
			next.ServeHTTP(w, r)
			return
		}

		tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
		if tokenStr == authHeader {
			http.Error(w, `{"error":"malformed authorization header"}`, http.StatusUnauthorized)
			return
		}

		pc, ok := ProjectFromContext(r.Context())
		if !ok {
			http.Error(w, `{"error":"missing project context"}`, http.StatusUnauthorized)
			return
		}

		claims, err := ValidateEndUserJWT(tokenStr, pc.JWTSecret)
		if err != nil {
			slog.Warn("invalid end-user JWT", "error", err, "project_id", pc.ProjectID)
			http.Error(w, `{"error":"invalid or expired token"}`, http.StatusUnauthorized)
			return
		}

		// Re-check suspension: a valid signature only means the token was
		// issued to this user, not that the account is still active.
		if m.banChecker != nil {
			banned, berr := m.banChecker.IsBanned(r.Context(), pc.SchemaName, claims.UserID)
			if berr != nil {
				// Fail open but log: a DB blip must not take down all
				// authenticated traffic. Exposure stays bounded — suspend
				// revokes refresh tokens and access tokens are short-lived.
				slog.Warn("end-user ban check failed; allowing", "error", berr, "project_id", pc.ProjectID)
			} else if banned {
				http.Error(w, `{"error":"account_suspended","code":"account_suspended"}`, http.StatusForbidden)
				return
			}
		}

		ctx := ContextWithEndUserClaims(r.Context(), claims)
		// Also store in query context for RLS.
		ctx = query.ContextWithEndUserID(ctx, claims.UserID)
		ctx = query.ContextWithEndUserEmail(ctx, claims.Email)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ValidateEndUserJWT verifies the JWT against the project's secret and
// returns the parsed claims. Exported so non-middleware code (the
// realtime WebSocket authorize callback in #62) can validate without
// duplicating the parse logic.
func ValidateEndUserJWT(tokenStr, secret string) (*EndUserClaims, error) {
	// HS256 (signed with the project's jwt_secret) and ES256 (signed with
	// the key derived from it, #809) are both accepted, whichever
	// algorithm new tokens are currently signed with.
	token, err := jwt.Parse(tokenStr, endUserVerifyKey(secret), jwt.WithValidMethods([]string{"HS256", "ES256"}))
	if err != nil || !token.Valid {
		return nil, fmt.Errorf("invalid token: %w", err)
	}

	mapClaims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, fmt.Errorf("invalid claims type")
	}

	tokenType, _ := mapClaims["type"].(string)
	if tokenType != "enduser" {
		return nil, fmt.Errorf("not an end-user token")
	}

	sub, _ := mapClaims.GetSubject()
	email, _ := mapClaims["email"].(string)
	projectID, _ := mapClaims["project_id"].(string)

	if sub == "" {
		return nil, fmt.Errorf("token missing subject")
	}

	return &EndUserClaims{
		UserID:    sub,
		Email:     email,
		ProjectID: projectID,
	}, nil
}
