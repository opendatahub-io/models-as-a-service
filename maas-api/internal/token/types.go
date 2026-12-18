package token

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// AuthSource identifies which authentication mechanism produced a UserContext.
// Exactly one mechanism is selected per request (see Handler.ExtractUserInfo).
const (
	// AuthSourceOIDC is the gateway-verified OIDC identity envelope
	// (X-MaaS-Identity), parsed by ParseIdentityEnvelope.
	AuthSourceOIDC = "oidc"

	// AuthSourceGateway is the trusted gateway-injected identity headers
	// (X-MaaS-Username / X-MaaS-Group) from the Authorino auth policy.
	AuthSourceGateway = "gateway"

	// AuthSourceK8s is a Kubernetes bearer token validated via TokenReview
	// (the fallback used when the gateway injects no identity headers).
	AuthSourceK8s = "k8s"
)

// UserContext holds user information extracted from the token.
type UserContext struct {
	Username       string   `json:"username"`
	Groups         []string `json:"groups"`
	Tenant         string   `json:"tenant"`
	OrganizationID string   `json:"organizationId,omitempty"`
	// Roles are the organization roles parsed by the auth layer from the
	// verified identity envelope's roles claim (e.g. "admins"); empty for
	// callers authenticated without an organization.
	Roles []string `json:"roles,omitempty"`
	// AuthSource records which mechanism authenticated the caller
	// ("oidc", "gateway", or "k8s"); empty for contexts created before
	// the field existed.
	AuthSource string `json:"authSource,omitempty"`
}

// ParseDurationWithDays extends time.ParseDuration to support "d" (days) suffix
// Supports: "30d", "6h", "90m", "2h30m", "1.5h".
func ParseDurationWithDays(s string) (time.Duration, error) {
	if before, ok := strings.CutSuffix(s, "d"); ok {
		daysStr := before
		days, err := strconv.ParseFloat(daysStr, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid days value: %w", err)
		}
		return time.Duration(days * 24 * float64(time.Hour)), nil
	}
	return time.ParseDuration(s)
}

const organizationIDContextKey = "organization_id"
const inferenceIdentityContextKey = "inference_identity"

// InferenceIdentity carries the authoritative identity fields resolved by
// subscription selection. It is telemetry metadata, not an authorization input.
type InferenceIdentity struct {
	FairnessID                string
	PriorityClass             string
	IdentityResolutionOutcome string
}

// SetOrganizationID stores the resolved subscription organization ID on the
// request context for access logs and tracing.
func SetOrganizationID(c *gin.Context, organizationID string) {
	if strings.TrimSpace(organizationID) == "" {
		return
	}
	c.Set(organizationIDContextKey, strings.TrimSpace(organizationID))
}

// OrganizationIDFromContext returns the authenticated user's organization ID or
// the organization ID resolved during subscription selection.
func OrganizationIDFromContext(c *gin.Context) string {
	if user, ok := c.Get("user"); ok {
		if userContext, ok := user.(*UserContext); ok && userContext.OrganizationID != "" {
			return userContext.OrganizationID
		}
	}
	if value, ok := c.Get(organizationIDContextKey); ok {
		if organizationID, ok := value.(string); ok {
			return organizationID
		}
	}
	return ""
}

// SetInferenceIdentity stores the subscription-derived inference identity for
// access logs and tracing after selection succeeds.
func SetInferenceIdentity(c *gin.Context, identity InferenceIdentity) {
	if identity.FairnessID == "" && identity.PriorityClass == "" && identity.IdentityResolutionOutcome == "" {
		return
	}
	c.Set(inferenceIdentityContextKey, identity)
}

// InferenceIdentityFromContext returns identity fields resolved during this
// request, or false when subscription selection did not succeed.
func InferenceIdentityFromContext(c *gin.Context) (InferenceIdentity, bool) {
	value, ok := c.Get(inferenceIdentityContextKey)
	if !ok {
		return InferenceIdentity{}, false
	}
	identity, ok := value.(InferenceIdentity)
	return identity, ok
}

type Token struct {
	Token      string   `json:"token"`
	Expiration Duration `json:"expiration"`
	ExpiresAt  int64    `json:"expiresAt"`
	IssuedAt   int64    `json:"issuedAt,omitempty"` // JWT iat claim
	JTI        string   `json:"jti,omitempty"`
}

type Duration struct {
	time.Duration
}

func (d *Duration) MarshalJSON() ([]byte, error) {
	if d == nil {
		return []byte("null"), nil
	}
	return json.Marshal(d.String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch value := v.(type) {
	case float64:
		if value == 0 {
			d.Duration = 0
			return nil // Let the caller handle defaulting
		}
		// JSON numbers are unmarshaled as float64.
		d.Duration = time.Duration(value * float64(time.Second))
		return nil
	case string:
		if value == "" {
			d.Duration = 0
			return nil // Let the caller handle defaulting
		}
		var err error
		d.Duration, err = ParseDurationWithDays(value)
		if err != nil {
			return err
		}
		return nil
	default:
		return errors.New("invalid duration")
	}
}

// ValidateExpiration validates that a duration is positive and meets minimum requirements.
// This provides consistent validation across handlers while keeping business rules
// (like minimum duration) in the handlers that use them.
func ValidateExpiration(d time.Duration, minDuration time.Duration) error {
	if d <= 0 {
		return errors.New("expiration must be positive")
	}
	if d < minDuration {
		// Format duration in a user-friendly way
		minutes := int(minDuration.Minutes())
		if minutes > 0 && minDuration == time.Duration(minutes)*time.Minute {
			return errors.New("token expiration must be at least " + fmt.Sprintf("%d minutes", minutes))
		}
		return errors.New("token expiration must be at least " + minDuration.String())
	}
	return nil
}
