package api_keys

import (
	"time"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
)

// Status represents the lifecycle state of an API key.
// API keys follow a one-way state transition: active → revoked/expired.
type Status string

const (
	StatusActive  Status = "active"
	StatusRevoked Status = "revoked"
	StatusExpired Status = "expired"
)

// String returns the string representation of the status.
func (s Status) String() string {
	return string(s)
}

// ApiKey represents metadata for a single API key (without the token itself).
// Used for listing and retrieving API key metadata from the database.
// Note: KeyPrefix is NOT included - it's only shown once at creation (show-once pattern).
// Users should identify keys by name/description for security.
type ApiKey struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	Username     string `json:"username,omitempty"`
	DisplayName  string `json:"displayName,omitempty"`  // Name of the user at creation (display only)
	Issuer       string `json:"issuer,omitempty"`       // Identity provider of the user, set only when Username is the subject claim
	Subscription string `json:"subscription,omitempty"` // MaaSSubscription name bound at mint time
	// SubscriptionIdentityID is the database incarnation UUID bound at mint time.
	// It is empty for keys that predate identity-aware minting.
	SubscriptionIdentityID string `json:"subscriptionIdentityId,omitempty"`
	// SubscriptionNamespace is the namespace of the MaaSSubscription bound at
	// mint time. It is empty for legacy keys.
	SubscriptionNamespace string            `json:"subscriptionNamespace,omitempty"`
	Tenant                string            `json:"tenant,omitempty"`
	Groups                []string          `json:"groups,omitempty"` // User's groups at creation (immutable snapshot for authorization)
	CreationDate          string            `json:"creationDate"`
	ExpirationDate        string            `json:"expirationDate,omitempty"` // Empty for permanent keys
	Status                Status            `json:"status"`                   // "active", "expired", "revoked"
	LastUsedAt            string            `json:"lastUsedAt,omitempty"`     // Tracks when key was last used for validation
	Ephemeral             bool              `json:"ephemeral"`                // Short-lived programmatic key
	Labels                map[string]string `json:"labels,omitempty"`         // Structured key-value pairs for API key metadata
}

// KeyOrigin describes the token a key was created with.
type KeyOrigin struct {
	// DisplayName is the name of the user at the identity provider. It is stored
	// for people who look at the key.
	DisplayName string
	// Issuer is the identity provider. It is empty when the key is owned by a
	// login name or by a Kubernetes user. With the user name it is the owner of
	// the key, see Owner.
	Issuer string
}

// Owner is who API keys belong to. A user whom the tenant identifies by the
// subject claim has the issuer of the token. A login name and a Kubernetes user
// have none. The same text can name a user of either kind, so a name alone is
// no owner.
type Owner struct {
	Username string
	Issuer   string
}

// OwnerOf returns the owner that the user of a request is.
func OwnerOf(user *token.UserContext) Owner {
	return Owner{Username: user.Username, Issuer: user.Issuer}
}

// Owns reports whether the key belongs to the owner. appendOwnerFilter is the
// same rule for a query.
func (o Owner) Owns(key *ApiKey) bool {
	return key.Username == o.Username && key.Issuer == o.Issuer
}

// ValidationResult holds the result of API key validation (for Authorino HTTP callback).
type ValidationResult struct {
	Valid        bool     `json:"valid"`
	UserID       string   `json:"userId,omitempty"`
	Username     string   `json:"username,omitempty"`
	KeyID        string   `json:"keyId,omitempty"`
	KeyName      string   `json:"keyName,omitempty"`      // User-provided name for the key
	Groups       []string `json:"groups"`                 // User groups for subscription-based authorization
	GroupsJSON   string   `json:"groupsJSON,omitempty"`   // JSON-encoded group array for trusted header injection
	Subscription string   `json:"subscription,omitempty"` // MaaSSubscription name from DB (Authorino → subscription-info)
	// SubscriptionIdentityID and SubscriptionNamespace carry the key's bound
	// incarnation to the local subscription-selection callback.
	SubscriptionIdentityID string `json:"subscriptionIdentityId,omitempty"`
	SubscriptionNamespace  string `json:"subscriptionNamespace,omitempty"`
	Tenant                 string `json:"tenant"` // Tenant bound at key creation (always present, empty string for legacy keys)
	// ExpiresAt is RFC3339 and empty for keys that never expire. Authorino caches
	// the validation response, so the gateway checks it on every request.
	ExpiresAt string `json:"expiresAt,omitempty"`
	Reason    string `json:"reason,omitempty"` // If invalid: "key not found", "revoked", etc.
}

// PaginationParams holds pagination parameters.
type PaginationParams struct {
	Limit  int `json:"limit"`  // Default 50, max 100
	Offset int `json:"offset"` // Default 0
}

// PaginatedResult holds the result of a paginated query.
type PaginatedResult struct {
	Keys    []ApiKey
	HasMore bool
}

// ============================================================
// SEARCH REQUEST/RESPONSE TYPES
// ============================================================

// SearchAPIKeysRequest for POST /v1/api-keys/search.
type SearchAPIKeysRequest struct {
	Filters    *SearchFilters    `json:"filters,omitempty"`
	Sort       *SortParams       `json:"sort,omitempty"`
	Pagination *PaginationParams `json:"pagination,omitempty"`
}

// SearchFilters holds all filter criteria for API key search.
type SearchFilters struct {
	// Phase 1: Core filters
	Username string   `json:"username,omitempty"` // Admin-only filter
	Status   []string `json:"status,omitempty"`   // active, revoked, expired

	// Phase 2: Date range filters (future)
	CreatedAfter  *string `json:"createdAfter,omitempty"`  // RFC3339
	CreatedBefore *string `json:"createdBefore,omitempty"` // RFC3339
	ExpiresAfter  *string `json:"expiresAfter,omitempty"`  // RFC3339
	ExpiresBefore *string `json:"expiresBefore,omitempty"` // RFC3339
	LastUsedAfter *string `json:"lastUsedAfter,omitempty"` // RFC3339

	// Phase 3: Text search (future)
	NameContains        *string `json:"nameContains,omitempty"`
	DescriptionContains *string `json:"descriptionContains,omitempty"`

	// Phase 4: Boolean filters (future)
	HasExpiration *bool `json:"hasExpiration,omitempty"` // true = expiring, false = permanent
	HasBeenUsed   *bool `json:"hasBeenUsed,omitempty"`   // true = used, false = never used

	// Subscription filter
	Subscription      *string  `json:"subscription,omitempty"` // Filter by bound subscription name
	SubscriptionNames []string `json:"-"`

	// Owner limits the search to the keys of one owner. It is set for a user who
	// searches their own keys, and is not part of the request.
	Owner *Owner `json:"-"`

	// IdentityFormat selects keys by what Username holds: "sub" for the subject
	// claim, "name" for a login name or a Kubernetes user name. The two are told
	// apart by the stored issuer.
	IdentityFormat *string `json:"identityFormat,omitempty"`

	// Ephemeral key filter
	IncludeEphemeral *bool `json:"includeEphemeral,omitempty"` // Include ephemeral keys in results (default: false)

	// Labels filter
	LabelsContain map[string]string `json:"labelsContain,omitempty"` // Filter by structured key-value pairs for API key metadata
}

// SortParams specifies sorting criteria.
type SortParams struct {
	By    string `json:"by"`    // created_at, expires_at, last_used_at, name
	Order string `json:"order"` // asc, desc
}

// Default values.
const (
	DefaultSortBy    = "created_at"
	DefaultSortOrder = "desc"
	SortOrderAsc     = "asc"
	SortOrderDesc    = "desc"
	DefaultLimit     = 50
	MaxLimit         = 100
)

// ValidSortFields prevents SQL injection via allowlist.
var ValidSortFields = map[string]bool{
	"created_at":   true,
	"expires_at":   true,
	"last_used_at": true,
	"name":         true,
}

// ValidSortOrders allowlist for sort direction.
var ValidSortOrders = map[string]bool{
	"asc":  true,
	"desc": true,
}

// Identity formats for filtering.
const (
	IdentityFormatName = "name"
	IdentityFormatSub  = "sub"
)

// ValidIdentityFormats allowlist for identity format filtering.
var ValidIdentityFormats = map[string]bool{
	IdentityFormatName: true,
	IdentityFormatSub:  true,
}

// ValidStatuses allowlist for status filtering.
var ValidStatuses = map[string]bool{
	"active":  true,
	"revoked": true,
	"expired": true,
}

// SearchAPIKeysResponse is the HTTP response for POST /v1/api-keys/search.
type SearchAPIKeysResponse struct {
	Object  string   `json:"object"` // Always "list"
	Data    []ApiKey `json:"data"`
	HasMore bool     `json:"has_more"`
}

// ============================================================
// BULK REVOKE TYPES
// ============================================================

// BulkRevokeRequest for POST /v1/api-keys/bulk-revoke.
// At least one of Username or Subscription must be provided.
type BulkRevokeRequest struct {
	Username     string `json:"username,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	DryRun       bool   `json:"dryRun,omitempty"`
}

// BulkRevokeResponse returns count of revoked keys.
type BulkRevokeResponse struct {
	RevokedCount int    `json:"revokedCount"`
	Message      string `json:"message"`
	DryRun       bool   `json:"dryRun,omitempty"`
}

// TenantRevokeResponse returns count of revoked keys for tenant-wide cleanup.
type TenantRevokeResponse struct {
	// RevokedCount is retained for compatibility with the original internal
	// endpoint. It is equal to DeletedCount for lifecycle cleanup responses.
	RevokedCount int       `json:"revokedCount"`
	DeletedCount int       `json:"deletedCount"`
	DeletedAt    time.Time `json:"deletedAt"`
	Message      string    `json:"message"`
}

// SubscriptionRevokeResponse returns the result of subscription-scoped cleanup.
type SubscriptionRevokeResponse struct {
	// RevokedCount is retained for consistency with TenantRevokeResponse.
	RevokedCount int       `json:"revokedCount"`
	DeletedCount int       `json:"deletedCount"`
	DeletedAt    time.Time `json:"deletedAt"`
	Message      string    `json:"message"`
}

// ============================================================
// CLEANUP TYPES
// ============================================================

// CleanupResponse is the HTTP response for POST /internal/v1/api-keys/cleanup.
type CleanupResponse struct {
	DeletedCount int64  `json:"deletedCount"`
	Message      string `json:"message"`
}
