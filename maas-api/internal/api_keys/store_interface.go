package api_keys

import (
	"context"
	"errors"
	"time"
)

var (
	ErrTokenNotFound = errors.New("token not found")
	ErrKeyNotFound   = errors.New("api key not found")
	ErrInvalidKey    = errors.New("api key is invalid or revoked")
	ErrEmptyJTI      = errors.New("key ID is required and cannot be empty")
	ErrEmptyName     = errors.New("key name is required and cannot be empty")

	// Expiration validation errors.
	ErrExpirationNotPositive = errors.New("expiration must be positive")
	ErrExpirationExceedsMax  = errors.New("expiration exceeds maximum allowed")

	ErrSubscriptionIdentityRequired    = errors.New("subscription identity is required")
	ErrSubscriptionIdentityMismatch    = errors.New("subscription identity mismatch")
	ErrSubscriptionIdentityNotObserved = errors.New("subscription identity is not actively observed")
	ErrObserverRetired                 = errors.New("subscription observer is retired")
	ErrObserverRejoinBlocked           = errors.New("subscription observer rejoin is blocked")
)

// Legacy constants for backward compatibility with database operations.
// Prefer using Status enum constants in new code.
const (
	TokenStatusActive  = "active"
	TokenStatusExpired = "expired"
	TokenStatusRevoked = "revoked"
)

//nolint:interfacebloat // The store intentionally groups the complete API-key lifecycle contract.
type MetadataStore interface {
	// AddKey stores an API key with hash-only storage (no plaintext).
	// Keys can be permanent (expiresAt=nil) or expiring (expiresAt set).
	//
	// Parameters:
	//   - keyID: Database UUID/JTI (primary key), distinct from the embedded salt in the API key
	//   - keyHash: SHA-256(embedded_key_id + "\x00" + secret), where embedded_key_id is the
	//     per-key salt encoded in the API key format (sk-oai-{embedded_key_id}_{secret})
	//   - userGroups: array of user's groups (used for authorization)
	//   - ephemeral: marks the key as short-lived for programmatic use
	//   - labels: caller-validated key/value metadata; this layer does not re-validate or enforce limits.
	//   - origin: the display name of the user and the issuer of the token that created the key
	//
	// Note: keyPrefix is NOT stored (security - reduces brute-force attack surface).
	AddKey(ctx context.Context,
		username string,
		keyID,
		keyHash,
		name,
		description string,
		userGroups []string,
		subscription,
		tenant string,
		expiresAt *time.Time,
		ephemeral bool,
		labels map[string]string,
		origin KeyOrigin) error

	// AddKeyWithSubscriptionIdentity atomically validates an active identity and
	// inserts a key bound to that incarnation and namespace.
	AddKeyWithSubscriptionIdentity(
		ctx context.Context,
		username, keyID, keyHash, name, description string,
		userGroups []string,
		subscription string,
		subscriptionIdentityID, subscriptionNamespace, tenant string,
		expiresAt *time.Time,
		ephemeral bool,
		labels map[string]string,
		origin KeyOrigin,
		maxObservationAge time.Duration,
	) error

	// Search returns API keys matching the search criteria.
	// Supports filtering, sorting, and pagination.
	// Tenant scoping is mandatory — results are always filtered by tenant.
	Search(
		ctx context.Context,
		username string,
		tenant string,
		filters *SearchFilters,
		sort *SortParams,
		pagination *PaginationParams,
	) (*PaginatedResult, error)

	Get(ctx context.Context, jti string) (*ApiKey, error)

	// GetByHash looks up an API key by its SHA-256 hash (for Authorino validation).
	// Hash is computed as SHA-256(embedded_key_id + "\x00" + secret) where embedded_key_id
	// is the per-key salt encoded in the API key format (sk-oai-{embedded_key_id}_{secret}).
	// Returns ErrKeyNotFound if key doesn't exist, ErrInvalidKey if revoked or expired.
	GetByHash(ctx context.Context, keyHash string) (*ApiKey, error)

	// BulkRevoke handles both actual revocation and dry-run counting in a single
	// method. When dryRun is false, it marks all active, non-expired keys matching
	// the scope as revoked in a single atomic UPDATE and returns the revoked count.
	// When dryRun is true, it returns the count of keys that would be revoked
	// without mutating any data. At least one of username or subscription must be
	// non-empty.
	BulkRevoke(ctx context.Context, username, subscription, tenant string, dryRun bool) (int, error)

	// BulkRevokeOwned is BulkRevoke for the keys of one owner. A user name alone
	// also covers the keys of an owner of the other kind with the same name.
	BulkRevokeOwned(ctx context.Context, owner Owner, tenant string, dryRun bool) (int, error)

	// BulkRevokeBySubscriptions revokes or counts active keys for one user across
	// the supplied subscriptions. The subscription list is an internal delegated
	// administrator scope and must not be client-controlled.
	BulkRevokeBySubscriptions(
		ctx context.Context,
		username string,
		subscriptions []string,
		tenant string,
		dryRun bool,
	) (int, error)

	// InvalidateTenant marks all active tokens within a tenant as revoked.
	// All matching keys are soft-deleted for retention; active keys are revoked.
	// Returns the count of rows newly soft-deleted.
	InvalidateTenant(ctx context.Context, tenant string) (int, error)

	// InvalidateSubscription soft-deletes all keys for one subscription within a
	// tenant. It must not affect keys belonging to other subscriptions or tenants.
	InvalidateSubscription(ctx context.Context, tenant, subscription string) (int, error)

	// InvalidateSubscriptionWithoutIdentity soft-deletes only legacy keys that
	// have no subscription identity binding. Identity-bound keys must be cleaned
	// up through identity-aware absence handling.
	InvalidateSubscriptionWithoutIdentity(ctx context.Context, tenant, subscription string) (int, error)

	// Revoke marks a specific API key as revoked (status transition: active → revoked).
	Revoke(ctx context.Context, keyID string) error

	// UpdateLastUsed updates the last_used_at timestamp for an API key.
	// Called after successful validation to track key usage.
	UpdateLastUsed(ctx context.Context, keyID string) error

	// DeleteExpiredEphemeral removes expired ephemeral API keys from storage.
	// Deletes keys where ephemeral=TRUE AND (status='expired' OR expires_at < NOW()).
	// Returns the count of deleted keys.
	DeleteExpiredEphemeral(ctx context.Context) (int64, error)

	// DeleteSoftDeleted removes lifecycle-invalidated keys for this store's
	// tenant after the retention period.
	DeleteSoftDeleted(ctx context.Context, retention time.Duration) (int64, error)

	Close() error
}
