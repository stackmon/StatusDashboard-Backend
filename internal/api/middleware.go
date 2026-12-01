package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/stackmon/otc-status-dashboard/internal/api/auth"
	apiErrors "github.com/stackmon/otc-status-dashboard/internal/api/errors"
	"github.com/stackmon/otc-status-dashboard/internal/api/rbac"
	v2 "github.com/stackmon/otc-status-dashboard/internal/api/v2"
	"github.com/stackmon/otc-status-dashboard/internal/db"
)

const (
	eventContextKey = "event"

	// maxLogFieldLen bounds the request-controlled text in a log entry. A path or
	// query string has no length limit, so it would otherwise let a single client
	// flood the log.
	maxLogFieldLen = 512
)

// sanitizeLogString removes the control characters a request can carry into the
// log through its path, query or user agent, and caps the length.
func sanitizeLogString(s string) string {
	s = strings.ToValidUTF8(s, "")

	if len(s) > maxLogFieldLen {
		// The cap can split a rune, so the truncated tail is checked as well.
		s = strings.ToValidUTF8(s[:maxLogFieldLen], "")
	}

	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}

		return r
	}, s)
}

func ValidateComponentsMW(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Info("start to validate given components")
		type Components struct {
			Components []int `json:"components" binding:"required,min=1"`
		}

		var components Components

		if err := c.ShouldBindBodyWithJSON(&components); err != nil {
			apiErrors.RaiseBadRequestErr(c, fmt.Errorf("%w: %w", apiErrors.ErrComponentInvalidFormat, err))
			return
		}

		if err := v2.ValidateEventComponents(components.Components); err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		// TODO: move this list to the memory cache
		// We should check, that all components are presented in our db.
		dbComps, err := dbInst.GetComponentsAsMap(c.Request.Context())
		if err != nil {
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		for _, comp := range components.Components {
			if _, ok := dbComps[comp]; !ok {
				apiErrors.RaiseBadRequestErr(c, apiErrors.NewErrComponentDSNotExist(comp))
				return
			}
		}

		c.Next()
	}
}

// authAudit emits the auth_audit event; the field set is part of the log schema
// consumed by SIEM.
func authAudit(logger *zap.Logger, action, result, idpType, username, reason string) {
	fields := []zap.Field{
		zap.String("event", "auth_audit"),
		zap.String("action", action),
		zap.String("result", result),
	}
	if idpType != "" {
		fields = append(fields, zap.String("idp_type", idpType))
	}
	if username != "" {
		fields = append(fields, zap.String("username", username))
	}
	if reason != "" {
		fields = append(fields, zap.String("reason", reason))
	}

	if result == "success" {
		logger.Info("auth_audit", fields...)
	} else {
		logger.Warn("auth_audit", fields...)
	}
}

func authenticate(authn *auth.Provider, rawToken string, c *gin.Context, logger *zap.Logger) error {
	claims, err := authn.Verify(c.Request.Context(), rawToken)
	if err != nil {
		authAudit(logger, "token_validation", "failure", "", "", err.Error())
		return apiErrors.ErrAuthTokenInvalid
	}

	roles := claims.Roles
	if roles == nil {
		roles = []string{}
	}

	c.Set(v2.UserIDContextKey, claims.Subject)
	c.Set(v2.UserIDRolesContextKey, roles)
	if claims.Email != "" {
		c.Set(v2.UserEmailContextKey, claims.Email)
	}

	logger.Debug("authenticated request",
		zap.String("provider", claims.Provider),
		zap.String("user_id", claims.Subject),
		zap.Strings("roles", roles),
	)
	authAudit(logger, "token_validation", "success", claims.Provider, claims.Username, "")

	return nil
}

// AuthenticationMW rejects requests without a valid bearer token.
func AuthenticationMW(authn *auth.Provider, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			authAudit(logger, "token_validation", "failure", "", "", "missing_authorization_header")
			apiErrors.RaiseNotAuthorizedErr(c, apiErrors.ErrAuthNotAuthenticated)
			return
		}

		rawToken := strings.TrimPrefix(authHeader, "Bearer ")
		if err := authenticate(authn, rawToken, c, logger); err != nil {
			apiErrors.RaiseNotAuthorizedErr(c, err)
			return
		}

		c.Next()
	}
}

// SetJWTClaims performs soft authentication: requests without a token proceed
// anonymously, a token that is present but invalid is rejected.
func SetJWTClaims(authn *auth.Provider, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.Next()
			return
		}

		rawToken := strings.TrimPrefix(authHeader, "Bearer ")
		if err := authenticate(authn, rawToken, c, logger); err != nil {
			apiErrors.RaiseNotAuthorizedErr(c, err)
			return
		}

		c.Next()
	}
}

// RBACAuthorizationMW rejects callers whose token roles grant no application role.
func RBACAuthorizationMW(rbacService *rbac.Service, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		rolesVal, exists := c.Get(v2.UserIDRolesContextKey)
		if !exists {
			authAudit(logger, "authorization", "denied", "", "", "roles_not_in_context")
			apiErrors.RaiseNotAuthorizedErr(c, apiErrors.ErrAuthNotAuthenticated)
			return
		}

		roles, ok := rolesVal.([]string)
		if !ok {
			authAudit(logger, "authorization", "denied", "", "", "roles_invalid_type")
			apiErrors.RaiseNotAuthorizedErr(c, apiErrors.ErrAuthNotAuthenticated)
			return
		}

		userID, _ := c.Get(v2.UserIDContextKey)
		userIDStr, _ := userID.(string)

		if !rbacService.HasAuthorizedRole(roles) {
			authAudit(logger, "authorization", "denied", "", userIDStr, "no_matching_rbac_role")
			apiErrors.RaiseForbiddenErr(c, apiErrors.ErrAuthForbidden)
			return
		}

		role := rbacService.ResolveRole(roles)
		c.Set(v2.RoleContextKey, role)
		authAudit(logger, "authorization", "success", "", userIDStr, fmt.Sprintf("role=%d", int(role)))

		c.Next()
	}
}

// resolveCallerRole returns the highest application role granted by the role
// names stored in the request context, or NoRole when the caller is anonymous.
func resolveCallerRole(c *gin.Context, rbacService *rbac.Service) rbac.Role {
	rolesVal, exists := c.Get(v2.UserIDRolesContextKey)
	if !exists {
		return rbac.NoRole
	}

	roles, ok := rolesVal.([]string)
	if !ok {
		return rbac.NoRole
	}

	return rbacService.ResolveRole(roles)
}

// DenyReporterScopeMW rejects machine reporters on human-facing write endpoints.
// A reporter role only grants POST /v2/events for system incidents; every other
// write route forbids it. Callers holding another role — including role names
// this deployment does not map — keep their previous access.
func DenyReporterScopeMW(rbacService *rbac.Service, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !resolveCallerRole(c, rbacService).IsReporter() {
			c.Next()
			return
		}

		userID, _ := c.Get(v2.UserIDContextKey)
		userIDStr, _ := userID.(string)
		authAudit(logger, "authorization", "denied", "", userIDStr, "reporter_scope_violation")

		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrInsufficientRole)
	}
}

func CheckEventExistenceMW(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("checking event existence")

		var incID v2.IncidentID
		if err := c.ShouldBindUri(&incID); err != nil {
			logger.Debug("event existence check failed: invalid event ID in URI", zap.Error(err))
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		event, err := dbInst.GetIncident(c.Request.Context(), incID.ID)
		if err != nil {
			if errors.Is(err, db.ErrDBIncidentDSNotExist) {
				apiErrors.RaiseStatusNotFoundErr(c, apiErrors.ErrIncidentDSNotExist)
				return
			}
			logger.Error("event existence check failed: database error", zap.Error(err))
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		c.Set(eventContextKey, event)
		c.Next()
	}
}

func ErrorHandle() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if len(c.Errors) == 0 {
			return
		}

		status := c.Writer.Status()

		var err error
		err = c.Errors.Last()
		if status >= http.StatusInternalServerError {
			err = apiErrors.ErrInternalError
		}

		c.JSON(-1, apiErrors.ReturnError(err))
	}
}

func Logger(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now().UTC()
		path := sanitizeLogString(c.Request.URL.Path)
		query := sanitizeLogString(c.Request.URL.RawQuery)

		c.Next()

		end := time.Now().UTC()
		latency := end.Sub(start)

		fields := []zapcore.Field{
			zap.Int("status", c.Writer.Status()),
			zap.String("method", c.Request.Method),
			zap.String("path", path),
			zap.String("ip", c.ClientIP()),
			zap.String("user-agent", sanitizeLogString(c.Request.UserAgent())),
			zap.Duration("latency", latency),
		}

		if query != "" {
			fields = append(fields, zap.String("query", query))
		}

		switch {
		case c.Writer.Status() >= http.StatusInternalServerError:
			msg := fmt.Sprintf("panic was recovered, %s", apiErrors.ErrInternalError)
			if c.Errors.Last() != nil {
				msg = c.Errors.Last().Error()
			}
			log.Error(msg, fields...)
		case c.Writer.Status() >= http.StatusBadRequest:
			for _, e := range c.Errors.Errors() {
				log.Info(e, fields...)
			}
		default:
			log.Info(path, fields...)
		}
	}
}

func SecurityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("X-Frame-Options", "DENY")
		c.Writer.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		c.Next()
	}
}

func CORSMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// The API authenticates with a Bearer token, so credentialed requests are
		// unnecessary; with a wildcard origin the credentials header is invalid.
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set(
			"Access-Control-Allow-Headers",
			"Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, "+
				"Authorization, accept, origin, Cache-Control, X-Requested-With")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS, GET, PUT, PATCH")

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		c.Next()
	}
}
