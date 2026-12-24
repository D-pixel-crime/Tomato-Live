package middleware

import (
	"net/http"
	"strings"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	contextUserIDKey = "auth_user_id"
	contextRoleKey   = "auth_role"
)

type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}

type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func WriteError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, ErrorResponse{
		Error: ErrorDetail{
			Code:    code,
			Message: message,
		},
	})
}

func Auth(tokens *auth.TokenManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		if header == "" {
			WriteError(c, http.StatusUnauthorized, "unauthorized", "missing authorization header")
			return
		}

		scheme, token, found := strings.Cut(header, " ")
		if !found || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
			WriteError(c, http.StatusUnauthorized, "unauthorized", "invalid authorization header")
			return
		}

		claims, err := tokens.Parse(strings.TrimSpace(token))
		if err != nil {
			WriteError(c, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
			return
		}

		uid, err := uuid.Parse(claims.Subject)
		if err != nil {
			WriteError(c, http.StatusUnauthorized, "unauthorized", "invalid token subject")
			return
		}

		c.Set(contextUserIDKey, uid)
		c.Set(contextRoleKey, claims.Role)
		c.Next()
	}
}

func UserID(c *gin.Context) (uuid.UUID, bool) {
	value, ok := c.Get(contextUserIDKey)
	if !ok {
		return uuid.Nil, false
	}
	uid, ok := value.(uuid.UUID)
	return uid, ok
}

func UserRole(c *gin.Context) (auth.Role, bool) {
	value, ok := c.Get(contextRoleKey)
	if !ok {
		return "", false
	}
	role, ok := value.(auth.Role)
	return role, ok
}

func RequireRoles(allowed ...auth.Role) gin.HandlerFunc {
	allowedSet := make(map[auth.Role]struct{}, len(allowed))
	for _, r := range allowed {
		allowedSet[r] = struct{}{}
	}

	return func(c *gin.Context) {
		role, ok := UserRole(c)
		if !ok {
			WriteError(c, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if _, exists := allowedSet[role]; !exists {
			WriteError(c, http.StatusForbidden, "forbidden", "insufficient permissions")
			return
		}
		c.Next()
	}
}

func RequireCustomer() gin.HandlerFunc   { return RequireRoles(auth.RoleCustomer) }
func RequireRestaurant() gin.HandlerFunc { return RequireRoles(auth.RoleRestaurant) }
func RequireRider() gin.HandlerFunc      { return RequireRoles(auth.RoleRider) }
func RequireAdmin() gin.HandlerFunc      { return RequireRoles(auth.RoleAdmin) }
