package token

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/groupname"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

type Handler struct {
	tenantName string
	logger     *logger.Logger
	// usesSubject tells whether the subject claim identifies external OIDC users
	// (see WithIdentityMode).
	usesSubject func() (bool, error)
}

func NewHandler(log *logger.Logger, tenantName string) *Handler {
	if log == nil {
		log = logger.Production()
	}
	return &Handler{
		tenantName: tenantName,
		logger:     log,
	}
}

// WithIdentityMode sets how to find out whether the tenant identifies external
// OIDC users by the subject claim instead of the login name. It is needed for a
// verified identity that comes without a user name. Without it, such a request
// fails.
func (h *Handler) WithIdentityMode(usesSubject func() (bool, error)) *Handler {
	h.usesSubject = usesSubject
	return h
}

// ParseGroupsHeader parses the group header which may arrive as a JSON array
// (e.g., ["ai-eng"]) or as an Authorino bracket-wrapped format (e.g., [ai-eng]).
func ParseGroupsHeader(header string) ([]string, error) {
	if header == "" {
		return nil, errors.New("header is empty")
	}
	trimmed := strings.TrimSpace(header)
	if trimmed == "[]" {
		return []string{}, nil
	}

	var parsedGroups []string

	// Try JSON array first (e.g., ["ai-eng", "platform"])
	if err := json.Unmarshal([]byte(header), &parsedGroups); err != nil {
		// Fall back to bracket-wrapped space-separated format (e.g., [ai-eng platform]).
		// Authorino's plain selector serializes arrays this way.
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inner := trimmed[1 : len(trimmed)-1]
			parsedGroups = strings.Fields(inner)
		} else {
			return nil, fmt.Errorf("unsupported group header format: %s", header)
		}
	}

	var validGroups []string
	for _, g := range parsedGroups {
		if g != "" {
			validGroups = append(validGroups, g)
		}
	}

	if len(validGroups) == 0 {
		return nil, errors.New("no groups found in header")
	}

	return validGroups, nil
}

// ExtractUserInfo extracts user information from headers set by the auth policy.
func (h *Handler) ExtractUserInfo() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestLogger := h.logger.WithContext(c.Request.Context())
		if value, exists := c.Get("verified_identity"); exists {
			user, ok := h.verifiedUser(c, value)
			if !ok {
				return
			}
			c.Set("user", user)
			c.Next()
			return
		}

		// Keep the name as the gateway sent it, which is the one it uses itself.
		username := c.GetHeader(constant.HeaderUsername)
		groupHeader := c.GetHeader(constant.HeaderGroup)
		organizationID := strings.TrimSpace(c.GetHeader(constant.HeaderOrganizationID))

		// Validate required headers exist and are not empty
		// Missing headers indicate a configuration issue with the auth policy (internal error)
		if strings.TrimSpace(username) == "" {
			requestLogger.Error("Missing or empty username header",
				"header", constant.HeaderUsername,
			)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":         "Exception thrown while generating token",
				"exceptionCode": "AUTH_FAILURE",
				"refId":         "001",
			})
			c.Abort()
			return
		}

		if groupHeader == "" {
			requestLogger.Error("Missing group header",
				"header", constant.HeaderGroup,
				"username", logger.RedactValue(username),
			)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":         "Exception thrown while generating token",
				"exceptionCode": "AUTH_FAILURE",
				"refId":         "002",
			})
			c.Abort()
			return
		}

		// Parse groups from header - format: "[group1 group2 group3]"
		// Parsing errors also indicate configuration issues
		groups, err := ParseGroupsHeader(groupHeader)
		if err != nil {
			requestLogger.Error("Failed to parse group header",
				"header", constant.HeaderGroup,
				"header_value", groupHeader,
				"error", err,
			)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":         "Exception thrown while generating token",
				"exceptionCode": "AUTH_FAILURE",
				"refId":         "003",
			})
			c.Abort()
			return
		}

		// Create UserContext from headers and handler config.
		// Tenant comes from TENANT_NAME env var set during maas-api deployment.
		userContext := &UserContext{
			Username:       username,
			Groups:         groups,
			Tenant:         h.tenantName,
			OrganizationID: organizationID,
			DisplayName:    c.GetHeader(constant.HeaderDisplayName),
			Issuer:         c.GetHeader(constant.HeaderIssuer),
		}

		logFields := []any{
			"username", logger.RedactValue(username),
			"groups", groups,
		}
		if organizationID != "" {
			logFields = append(logFields, "organization_id", organizationID)
		}
		requestLogger.Debug("Extracted user info from headers", logFields...)

		c.Set("user", userContext)
		c.Next()
	}
}

// ExtractUserInfoOptional is a lenient variant of ExtractUserInfo for endpoints
// that must remain accessible when no auth policy is active (e.g. no
// LLMInferenceService deployed). When the identity headers are entirely absent
// the middleware continues without setting a user context, letting the handler
// decide what to return. A verified identity takes precedence over legacy
// headers and always has a user, or the request is aborted. Otherwise, if
// headers ARE present but malformed, it still aborts so that real configuration
// errors are surfaced.
func (h *Handler) ExtractUserInfoOptional() gin.HandlerFunc {
	return func(c *gin.Context) {
		if value, exists := c.Get("verified_identity"); exists {
			user, ok := h.verifiedUser(c, value)
			if !ok {
				return
			}
			c.Set("user", user)
			c.Next()
			return
		}

		requestLogger := h.logger.WithContext(c.Request.Context())

		username := c.GetHeader(constant.HeaderUsername)
		groupHeader := c.GetHeader(constant.HeaderGroup)
		organizationID := strings.TrimSpace(c.GetHeader(constant.HeaderOrganizationID))

		// Incomplete legacy identity headers are treated as absent. This keeps
		// a verified identity, when present, authoritative and lets handlers
		// reject requests that have no usable identity.
		if strings.TrimSpace(username) == "" || groupHeader == "" {
			requestLogger.Debug("Auth identity headers not present or incomplete, continuing without user context")
			c.Next()
			return
		}

		// Parse groups — malformed headers are still an error.
		groups, err := ParseGroupsHeader(groupHeader)
		if err != nil {
			requestLogger.Error("Failed to parse group header",
				"header", constant.HeaderGroup,
				"header_value", groupHeader,
				"error", err,
			)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":         "Exception thrown while generating token",
				"exceptionCode": "AUTH_FAILURE",
				"refId":         "003",
			})
			c.Abort()
			return
		}

		userContext := &UserContext{
			Username:       username,
			Groups:         groups,
			Tenant:         h.tenantName,
			OrganizationID: organizationID,
			DisplayName:    c.GetHeader(constant.HeaderDisplayName),
			Issuer:         c.GetHeader(constant.HeaderIssuer),
		}

		logFields := []any{
			"username", logger.RedactValue(username),
			"groups", groups,
		}
		if organizationID != "" {
			logFields = append(logFields, "organization_id", organizationID)
		}
		requestLogger.Debug("Extracted user info from headers", logFields...)

		c.Set("user", userContext)
		c.Next()
	}
}

// ExtractUserInfoForMe is ExtractUserInfoOptional for GET /v1/me. That route
// answers a verified identity from its claims, so it does not need to know which
// of them is the user name.
func (h *Handler) ExtractUserInfoForMe() gin.HandlerFunc {
	extractUserInfo := h.ExtractUserInfoOptional()
	return func(c *gin.Context) {
		value, exists := c.Get("verified_identity")
		if !exists {
			extractUserInfo(c)
			return
		}
		if identity, ok := value.(*VerifiedIdentity); ok && identity != nil {
			SetOrganizationID(c, identity.Claims.OrgID)
		}
		c.Next()
	}
}

// verifiedUser returns the user of a verified identity. Without one it aborts the
// request and returns false: a handler takes a missing user for a deployment
// without an auth policy, and would answer a verified caller with empty results.
func (h *Handler) verifiedUser(c *gin.Context, value any) (*UserContext, bool) {
	requestLogger := h.logger.WithContext(c.Request.Context())
	identity, ok := value.(*VerifiedIdentity)
	if !ok || identity == nil {
		requestLogger.Error("Invalid verified identity context type")
		abortAuthFailure(c, "004")
		return nil, false
	}

	groups, err := QualifiedGroups(identity)
	if err != nil {
		h.rejectIdentity(c, err)
		return nil, false
	}
	if !groupname.AllValid(identity.Claims.Groups) {
		groups = nil
	}
	username, err := h.verifiedUsername(c.Request.Header, identity.Claims)
	if err != nil {
		requestLogger.Error("Failed to determine the user name of a verified identity", "error", err)
		abortAuthFailure(c, "005")
		return nil, false
	}

	return &UserContext{
		Username:       username.name,
		Groups:         append([]string{"system:authenticated"}, groups...),
		Tenant:         h.tenantName,
		OrganizationID: identity.Claims.OrgID,
		DisplayName:    c.GetHeader(constant.HeaderDisplayName),
		Issuer:         username.issuer,
	}, true
}

// tenantUsername is the claim that names the user of a verified identity in this
// tenant.
type tenantUsername struct {
	name string
	// issuer is the issuer of the token when the tenant identifies the user by the
	// subject claim. A login name has none, and neither has a subject that stands
	// in for a missing login name.
	issuer string
}

// verifiedUsername returns the claim that is the user name in this tenant, as it
// is in the token. Names that differ in white space only are different users.
//
// The gateway sends its choice in X-MaaS-Username, which it also uses for the
// subscriptions and rate limits of the request. The consumer portal sends the
// identity without it. The setting of the tenant decides there.
func (h *Handler) verifiedUsername(header http.Header, claims VerifiedClaims) (tenantUsername, error) {
	// HTTP drops spaces and tabs around a header value, and nothing else.
	sent := textproto.TrimString(header.Get(constant.HeaderUsername))
	if sent == "" {
		return h.usernameOfTenant(claims)
	}
	isLoginName := textproto.TrimString(claims.PreferredUsername) == sent
	isSubject := textproto.TrimString(claims.Subject) == sent
	switch {
	case isLoginName && isSubject && claims.PreferredUsername != claims.Subject:
		// The claims differ in outer spaces only, which the header has lost.
		return h.usernameOfTenant(claims)
	case isSubject:
		username := tenantUsername{name: claims.Subject}
		// A gateway that goes by the subject passes over the login name of the token
		// and sends the issuer. One that goes by the login name sends the subject of
		// a token without a login name, and no issuer.
		if (!isLoginName && claims.PreferredUsername != "") || header.Get(constant.HeaderIssuer) == claims.Issuer {
			username.issuer = claims.Issuer
		}
		return username, nil
	case isLoginName:
		return tenantUsername{name: claims.PreferredUsername}, nil
	default:
		return tenantUsername{}, fmt.Errorf("%s matches no claim of the verified identity", constant.HeaderUsername)
	}
}

// usernameOfTenant returns the claim that the setting of the tenant selects.
func (h *Handler) usernameOfTenant(claims VerifiedClaims) (tenantUsername, error) {
	if h.usesSubject == nil {
		return tenantUsername{}, errors.New("the identity mode of the tenant is not configured")
	}
	usesSubject, err := h.usesSubject()
	if err != nil {
		return tenantUsername{}, fmt.Errorf("get the identity mode of the tenant: %w", err)
	}
	switch {
	case usesSubject:
		return tenantUsername{name: claims.Subject, issuer: claims.Issuer}, nil
	case claims.PreferredUsername == "":
		return tenantUsername{name: claims.Subject}, nil
	default:
		return tenantUsername{name: claims.PreferredUsername}, nil
	}
}

func abortAuthFailure(c *gin.Context, refID string) {
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
		"error":         "Exception thrown while generating token",
		"exceptionCode": "AUTH_FAILURE",
		"refId":         refID,
	})
}
