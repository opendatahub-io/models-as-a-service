package api_keys

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/config"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
)

// maxDisplayNameLength is the number of characters stored of a display name.
const maxDisplayNameLength = 256

var (
	ErrTenantRequired = errors.New("tenant is required")
	ErrTenantMismatch = errors.New("tenant mismatch")
)

// SubscriptionSelector resolves which MaaSSubscription to bind when minting an API key.
type SubscriptionSelector interface {
	Select(groups []string, username string, requestedSubscription string, requestedModel string) (*subscription.SelectResponse, error)
	SelectHighestPriority(groups []string, username string) (*subscription.SelectResponse, error)
	LookupSubscription(namespace, name string) (*subscription.SelectResponse, error)
}

type Service struct {
	store       MetadataStore
	logger      *logger.Logger
	config      *config.Config
	subSelector SubscriptionSelector

	// lastUsedDebounce throttles last_used_at writes per key.
	// Maps key ID (string) → time.Time of last successful DB write.
	// Prevents Postgres row-lock storms when many requests share one key.
	lastUsedDebounce    sync.Map
	lastUsedDebounceTTL time.Duration
}

func (s *Service) GetTenantName() string {
	if s.config != nil {
		return s.config.TenantName
	}
	return ""
}

func (s *Service) GetMaxExpirationDays() int {
	if s.config != nil && s.config.APIKeyMaxExpirationDays > 0 {
		return s.config.APIKeyMaxExpirationDays
	}
	return constant.DefaultAPIKeyMaxExpirationDays
}

func (s *Service) subscriptionIdentityMode() string {
	if s.config != nil && s.config.SubscriptionIdentityMode != "" {
		return s.config.SubscriptionIdentityMode
	}
	return config.SubscriptionIdentityModeOff
}

func NewService(store MetadataStore, cfg *config.Config, sub SubscriptionSelector) *Service {
	return NewServiceWithLogger(store, cfg, sub, logger.Production())
}

// NewServiceWithLogger creates a new service with a custom logger (for testing).
func NewServiceWithLogger(store MetadataStore, cfg *config.Config, sub SubscriptionSelector, log *logger.Logger) *Service {
	if log == nil {
		log = logger.Production()
	}

	debounceTTL := 60 * time.Second
	if cfg != nil && cfg.LastUsedDebounceSecs >= 0 {
		debounceTTL = time.Duration(cfg.LastUsedDebounceSecs) * time.Second
	}

	return &Service{
		store:               store,
		logger:              log,
		config:              cfg,
		subSelector:         sub,
		lastUsedDebounceTTL: debounceTTL,
	}
}

// CreateAPIKeyResponse is returned when creating an API key.
// Per Feature Refinement "Keys Shown Only Once": plaintext key is ONLY returned at creation time.
type CreateAPIKeyResponse struct {
	Key          string `json:"key"`       // Plaintext key - SHOWN ONCE, NEVER STORED
	KeyPrefix    string `json:"keyPrefix"` // Display prefix for UI
	ID           string `json:"id"`
	Name         string `json:"name"`
	Subscription string `json:"subscription"` // MaaSSubscription name bound to this key
	// SubscriptionIdentityID is the database incarnation bound to this key.
	SubscriptionIdentityID string            `json:"subscriptionIdentityId,omitempty"`
	CreatedAt              string            `json:"createdAt"`
	ExpiresAt              *string           `json:"expiresAt,omitempty"` // RFC3339 timestamp
	Ephemeral              bool              `json:"ephemeral"`           // Short-lived programmatic key
	Labels                 map[string]string `json:"labels,omitempty"`    // Structured key-value pairs for API key metadata
}

// CreateAPIKey creates a new API key (sk-oai-* format).
// If expiresIn is not provided, defaults to APIKeyMaxExpirationDays (or 1hr for ephemeral).
// Per Feature Refinement "Key Format & Security":
// - Generates cryptographically secure key with sk-oai-* prefix
// - Stores ONLY the SHA-256 hash (plaintext never stored)
// - Returns plaintext ONCE at creation ("show-once" pattern)
// - Stores user groups for subscription-based authorization.
// Admins can create keys for other users by specifying a different username.
func (s *Service) CreateAPIKey(
	ctx context.Context, username string, userGroups []string, name, description string,
	expiresIn *time.Duration, ephemeral bool, requestedSubscription string, tenant string, labels map[string]string, origin KeyOrigin,
) (*CreateAPIKeyResponse, error) {
	origin.DisplayName = storableDisplayName(origin.DisplayName)

	// Validate group names against the canonical allowlist (CWE-116/CWE-74 mitigation).
	// AuthPolicy uses CEL to build JSON arrays from groups, and CEL lacks JSON escaping
	// functions, so we reject any characters outside the safe allowlist on write.
	// See groupname.go for the shared rule and its copies in maas-controller.
	if err := validateGroupNames(userGroups); err != nil {
		return nil, err
	}

	// Compute max expiration days once from config-or-default (CWE-613 mitigation).
	maxDays := s.GetMaxExpirationDays()
	maxRegularDuration := time.Duration(maxDays) * 24 * time.Hour

	// Default expiration if not provided
	if expiresIn == nil {
		if ephemeral {
			d := constant.DefaultEphemeralKeyMaxExpiration
			expiresIn = &d
		} else {
			// Regular keys default to max expiration days
			expiresIn = &maxRegularDuration
		}
	}

	if *expiresIn <= 0 {
		return nil, ErrExpirationNotPositive
	}

	// Validate against maximum expiration limit (always enforced)
	if ephemeral {
		if *expiresIn > constant.DefaultEphemeralKeyMaxExpiration {
			return nil, fmt.Errorf("ephemeral key expiration (%v) cannot exceed %v: %w", *expiresIn, constant.DefaultEphemeralKeyMaxExpiration, ErrExpirationExceedsMax)
		}
	} else if *expiresIn > maxRegularDuration {
		// Regular keys always enforce max expiration (config or default)
		return nil, fmt.Errorf("requested expiration (%v) exceeds maximum allowed (%d days): %w",
			*expiresIn, maxDays, ErrExpirationExceedsMax)
	}

	// Calculate absolute expiration timestamp (always set since we default to max)
	expiresAt := time.Now().UTC().Add(*expiresIn)

	// Generate the API key with embedded key_id (used as per-key salt).
	// Format: sk-oai-{key_id}_{secret}
	// Hash: SHA-256(key_id + "\x00" + secret) - null delimiter prevents length-ambiguity
	// Note: key_id here is the embedded salt in the API key, distinct from keyID (DB UUID) below.
	plaintext, hash, prefix, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	var subResp *subscription.SelectResponse
	var selectErr error
	if requestedSubscription != "" {
		//nolint:unqueryvet,nolintlint // Select is subscription resolution, not a SQL query
		subResp, selectErr = s.subSelector.Select(userGroups, username, requestedSubscription, "")
	} else {
		subResp, selectErr = s.subSelector.SelectHighestPriority(userGroups, username)
	}
	if selectErr != nil {
		s.logger.WithContext(ctx).Warn("Subscription selection failed when creating API key",
			"user", logger.RedactValue(username),
			"requestedSubscription", requestedSubscription,
			"error", selectErr,
		)
		return nil, selectErr
	}
	subscriptionName := subResp.Name
	subscriptionIdentityID := subResp.SubscriptionIdentityID
	bindIdentity := s.subscriptionIdentityMode() == config.SubscriptionIdentityModeStrict ||
		s.subscriptionIdentityMode() == config.SubscriptionIdentityModeMigrate
	if bindIdentity && subscriptionIdentityID == "" {
		return nil, ErrSubscriptionIdentityRequired
	}
	if !bindIdentity {
		subscriptionIdentityID = ""
	}

	// Generate unique ID for this key
	keyID := uuid.New().String()

	// Store in database (hash only, plaintext NEVER stored)
	// Note: prefix is NOT stored (security - reduces brute-force attack surface)
	// userGroups stored as PostgreSQL TEXT[] array (no JSON marshaling needed)
	// Hash is SHA-256(key_id + secret) where key_id is embedded in the API key as per-key salt
	if bindIdentity {
		maxObservationAge := time.Duration(constant.DefaultSubscriptionObservationMaxAgeSeconds) * time.Second
		if s.config != nil && s.config.SubscriptionObservationMaxAgeSeconds > 0 {
			maxObservationAge = time.Duration(s.config.SubscriptionObservationMaxAgeSeconds) * time.Second
		}
		if err := s.store.AddKeyWithSubscriptionIdentity(
			ctx, username, keyID, hash, name, description, userGroups, subscriptionName,
			subscriptionIdentityID, subResp.Namespace, tenant, &expiresAt, ephemeral, labels, origin,
			maxObservationAge,
		); err != nil {
			return nil, fmt.Errorf("failed to store identity-bound API key: %w", err)
		}
	} else if err := s.store.AddKey(ctx, username, keyID, hash, name, description, userGroups, subscriptionName, tenant, &expiresAt, ephemeral, labels, origin); err != nil {
		return nil, fmt.Errorf("failed to store API key: %w", err)
	}

	s.logger.WithContext(ctx).Info("Created API key", "user", logger.RedactValue(username), "groups", userGroups, "id", keyID, "ephemeral", ephemeral)

	// Return plaintext to user - THIS IS THE ONLY TIME IT'S AVAILABLE
	formatted := expiresAt.Format(time.RFC3339)
	response := &CreateAPIKeyResponse{
		Key:                    plaintext, // SHOWN ONCE, NEVER AGAIN
		KeyPrefix:              prefix,
		ID:                     keyID,
		Name:                   name,
		Subscription:           subscriptionName,
		SubscriptionIdentityID: subscriptionIdentityID,
		CreatedAt:              time.Now().UTC().Format(time.RFC3339),
		ExpiresAt:              &formatted,
		Ephemeral:              ephemeral,
		Labels:                 labels,
	}

	return response, nil
}

// storableDisplayName drops control characters and invalid UTF-8 from a display
// name and shortens it to maxDisplayNameLength. The name is only shown, so this
// is no reason to refuse the key. It does not make every name work: a name claim
// over 256 bytes is refused earlier, with the identity envelope.
func storableDisplayName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
	if runes := []rune(name); len(runes) > maxDisplayNameLength {
		name = strings.TrimSpace(string(runes[:maxDisplayNameLength]))
	}
	return name
}

func (s *Service) GetAPIKey(ctx context.Context, id string) (*ApiKey, error) {
	return s.store.Get(ctx, id)
}

// ValidateAPIKey validates an API key (called by Authorino HTTP callback).
// Per Feature Refinement "Gateway Integration (Inference Flow)":
// - Parses the key to extract key_id and secret
// - Computes SHA-256(key_id + secret) - key_id acts as per-key salt
// - Looks up by hash (O(1) indexed lookup)
// - Returns user identity if valid, rejection reason if invalid.
func (s *Service) ValidateAPIKey(ctx context.Context, key string) (*ValidationResult, error) {
	// Check key format
	if !IsValidKeyFormat(key) {
		return &ValidationResult{
			Valid:  false,
			Reason: "invalid key format",
		}, nil
	}

	// Compute salted hash: SHA-256(key_id + secret)
	// key_id is embedded in the API key and serves as per-key salt
	hash := HashAPIKey(key)
	if hash == "" {
		return &ValidationResult{
			Valid:  false,
			Reason: "invalid key format",
		}, nil
	}

	// Lookup by hash (O(1) indexed lookup)
	metadata, err := s.store.GetByHash(ctx, hash)
	if err != nil {
		if errors.Is(err, ErrKeyNotFound) {
			return &ValidationResult{
				Valid:  false,
				Reason: "key not found",
			}, nil
		}
		if errors.Is(err, ErrInvalidKey) {
			return &ValidationResult{
				Valid:  false,
				Reason: "key revoked or expired",
			}, nil
		}
		return nil, fmt.Errorf("validation lookup failed: %w", err)
	}

	// Update last_used_at asynchronously (don't block validation response).
	// Debounce: skip the DB write if we already wrote within lastUsedDebounceTTL for
	// this key. Under high concurrency with a shared key (e.g. load tests) this
	// prevents hundreds of goroutines from racing to UPDATE the same row in Postgres,
	// which causes row-lock contention and "context deadline exceeded" errors.
	//nolint:contextcheck // Intentionally using background context - original may be cancelled.
	if proceed, slot := s.shouldUpdateLastUsed(metadata.ID); proceed {
		go func() {
			// Recover from panics to prevent crashing the entire process
			defer func() {
				if r := recover(); r != nil {
					s.logger.WithContext(ctx).Error("Panic in UpdateLastUsed goroutine", "panic", r, "key_id", metadata.ID)
				}
			}()

			// Use background context with timeout since original may be cancelled
			updateCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			if err := s.store.UpdateLastUsed(updateCtx, metadata.ID); err != nil {
				// Clear only the slot this goroutine reserved (CWE-362/CWE-667 mitigation).
				// A bare Delete would remove any newer slot written by a CAS refresh
				// if this goroutine was delayed by the scheduler after its context expired.
				s.clearDebounceSlot(metadata.ID, slot)
				// Log warning but don't fail validation - this is best-effort tracking
				s.logger.WithContext(ctx).Warn("Failed to update last_used_at", "key_id", metadata.ID, "error", err)
			}
		}()
	}

	// Return the user's groups (stored at key creation time)
	// These groups are used directly by subscription-based authorization
	// Note: Groups are immutable - they reflect user's group membership at creation time
	groups := metadata.Groups
	if groups == nil {
		groups = []string{} // Return empty array if no groups stored
	}
	groupsJSON, err := json.Marshal(groups)
	if err != nil {
		return nil, fmt.Errorf("failed to encode API key groups: %w", err)
	}

	// Fail closed: reject keys with no bound subscription (CWE-284)
	// This prevents legacy keys, bad migrations, or manual writes with empty subscription
	// from bypassing the "subscription bound at mint" access control invariant
	if strings.TrimSpace(metadata.Subscription) == "" {
		s.logger.WithContext(ctx).Warn("API key missing bound subscription", "key_id", metadata.ID)
		return &ValidationResult{
			Valid:  false,
			Reason: "key has no subscription bound",
		}, nil
	}

	enforceBoundIdentity := s.subscriptionIdentityMode() == config.SubscriptionIdentityModeMigrate ||
		s.subscriptionIdentityMode() == config.SubscriptionIdentityModeStrict
	hasIdentityBinding := metadata.SubscriptionIdentityID != "" || metadata.SubscriptionNamespace != ""
	if hasIdentityBinding && enforceBoundIdentity {
		if strings.TrimSpace(metadata.SubscriptionIdentityID) == "" || strings.TrimSpace(metadata.SubscriptionNamespace) == "" {
			return &ValidationResult{
				Valid:  false,
				Reason: "key has an incomplete subscription identity binding",
			}, nil
		}
		localSubscription, lookupErr := s.subSelector.LookupSubscription(metadata.SubscriptionNamespace, metadata.Subscription)
		if lookupErr != nil {
			s.logger.WithContext(ctx).Warn("Failed to look up local subscription for API-key validation",
				"key_id", metadata.ID, "error", lookupErr)
			return nil, fmt.Errorf("lookup local subscription %s/%s: %w", metadata.SubscriptionNamespace, metadata.Subscription, lookupErr)
		}
		if localSubscription == nil ||
			localSubscription.DeletionTimestamp != "" ||
			localSubscription.Namespace != metadata.SubscriptionNamespace ||
			localSubscription.SubscriptionIdentityID != metadata.SubscriptionIdentityID {
			return &ValidationResult{
				Valid:  false,
				Reason: "key subscription identity does not match local subscription",
			}, nil
		}
	}

	if s.subscriptionIdentityMode() == config.SubscriptionIdentityModeStrict {
		if !hasIdentityBinding {
			return &ValidationResult{
				Valid:  false,
				Reason: "key has no subscription identity bound",
			}, nil
		}
	}

	// Validate metadata.ID is a syntactically valid UUID (fail-closed defense-in-depth)
	// Database should always return valid UUIDs, but verify to prevent malformed IDs
	// from being used in cache keys or authorization decisions
	if _, err := uuid.Parse(metadata.ID); err != nil {
		s.logger.WithContext(ctx).Error("API key has invalid UUID format", "key_id", metadata.ID, "error", err)
		return nil, fmt.Errorf("database integrity error: invalid key ID format: %w", err)
	}

	// Success - return user identity and groups for Authorino
	return &ValidationResult{
		Valid:                  true,
		UserID:                 metadata.ID, // Database-assigned UUID (immutable, collision-resistant)
		Username:               metadata.Username,
		KeyID:                  metadata.ID,
		KeyName:                metadata.Name,
		Groups:                 groups, // Original user groups for subscription-based authorization
		GroupsJSON:             string(groupsJSON),
		Subscription:           metadata.Subscription,
		SubscriptionIdentityID: metadata.SubscriptionIdentityID,
		SubscriptionNamespace:  metadata.SubscriptionNamespace,
		Tenant:                 metadata.Tenant,
		ExpiresAt:              metadata.ExpirationDate,
	}, nil
}

// RevokeAPIKey revokes a specific permanent API key.
func (s *Service) RevokeAPIKey(ctx context.Context, keyID string) error {
	return s.store.Revoke(ctx, keyID)
}

// Search searches API keys with flexible filtering, sorting, and pagination.
func (s *Service) Search(
	ctx context.Context,
	username string,
	tenant string,
	filters *SearchFilters,
	sort *SortParams,
	pagination *PaginationParams,
) (*PaginatedResult, error) {
	return s.store.Search(ctx, username, tenant, filters, sort, pagination)
}

// BulkRevokeAPIKeys revokes all active keys matching the scope (username and/or subscription),
// or performs a dry-run count when dryRun is true.
// At least one of username or subscription must be provided.
func (s *Service) BulkRevokeAPIKeys(ctx context.Context, username, subscription, tenant string, dryRun bool) (int, error) {
	if username == "" && subscription == "" {
		return 0, errors.New("at least one of username or subscription is required")
	}
	return s.store.BulkRevoke(ctx, username, subscription, tenant, dryRun)
}

// BulkRevokeOwnAPIKeys revokes all active keys of one owner, or counts them when
// dryRun is true.
func (s *Service) BulkRevokeOwnAPIKeys(ctx context.Context, owner Owner, tenant string, dryRun bool) (int, error) {
	return s.store.BulkRevokeOwned(ctx, owner, tenant, dryRun)
}

// BulkRevokeAPIKeysBySubscriptions revokes all active keys for a user within a
// resolved delegated-administrator subscription scope.
func (s *Service) BulkRevokeAPIKeysBySubscriptions(
	ctx context.Context,
	username string,
	subscriptions []string,
	tenant string,
	dryRun bool,
) (int, error) {
	if username == "" || len(subscriptions) == 0 {
		return 0, errors.New("username and at least one subscription are required")
	}
	return s.store.BulkRevokeBySubscriptions(ctx, username, subscriptions, tenant, dryRun)
}

// RevokeTenantAPIKeys revokes all active keys for a tenant.
// Returns count of revoked keys.
func (s *Service) RevokeTenantAPIKeys(ctx context.Context, tenant string) (int, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return 0, ErrTenantRequired
	}
	if configuredTenant := s.GetTenantName(); configuredTenant != "" && tenant != configuredTenant {
		return 0, fmt.Errorf("%w: requested tenant %q but service is scoped to %q", ErrTenantMismatch, tenant, configuredTenant)
	}
	return s.store.InvalidateTenant(ctx, tenant)
}

// RevokeSubscriptionAPIKeys soft-deletes lifecycle-managed keys for one
// subscription within a tenant. Identity-bound keys are excluded in migrate
// mode and cleaned up only through identity-aware absence handling.
func (s *Service) RevokeSubscriptionAPIKeys(ctx context.Context, tenant, subscription string) (int, error) {
	tenant = strings.TrimSpace(tenant)
	subscription = strings.TrimSpace(subscription)
	if tenant == "" {
		return 0, ErrTenantRequired
	}
	if subscription == "" {
		return 0, errors.New("subscription is required")
	}
	if configuredTenant := s.GetTenantName(); configuredTenant != "" && tenant != configuredTenant {
		return 0, fmt.Errorf("%w: requested tenant %q but service is scoped to %q", ErrTenantMismatch, tenant, configuredTenant)
	}

	switch s.subscriptionIdentityMode() {
	case config.SubscriptionIdentityModeStrict:
		return 0, ErrSubscriptionIdentityRequired
	case config.SubscriptionIdentityModeMigrate:
		return s.store.InvalidateSubscriptionWithoutIdentity(ctx, tenant, subscription)
	}
	return s.store.InvalidateSubscription(ctx, tenant, subscription)
}

// StartDebounceCleanup starts a background goroutine that periodically evicts
// stale entries from the lastUsedDebounce map. Without this the map grows
// indefinitely — one entry per unique key ID that has ever been validated.
// Entries older than lastUsedDebounceTTL are already logically expired (the
// next validation would re-add them), so deleting them is safe and has no
// effect on debounce correctness.
// The goroutine stops when ctx is cancelled (server shutdown). It is a no-op
// when debouncing is disabled (TTL == 0).
func (s *Service) StartDebounceCleanup(ctx context.Context) {
	if s.lastUsedDebounceTTL == 0 {
		return
	}
	go func() {
		// Sweep once per hour regardless of TTL — stale entries are cheap to
		// hold, so high-frequency sweeps are unnecessary.
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cutoff := time.Now().Add(-s.lastUsedDebounceTTL)
				s.lastUsedDebounce.Range(func(key, value any) bool {
					if t, ok := value.(time.Time); ok && t.Before(cutoff) {
						s.lastUsedDebounce.Delete(key)
					}
					return true
				})
			}
		}
	}()
}

// shouldUpdateLastUsed returns (proceed, slot) where proceed is true when a
// last_used_at DB write should be issued for keyID. slot is the timestamp value
// written into the debounce map for this reservation; callers must pass it to
// clearDebounceSlot on write failure so only the reserving goroutine can evict
// its own slot (CWE-362/CWE-667 mitigation).
// When debouncing is disabled (TTL == 0) it always returns (true, zero time).
func (s *Service) shouldUpdateLastUsed(keyID string) (bool, time.Time) {
	if s.lastUsedDebounceTTL == 0 {
		return true, time.Time{}
	}
	now := time.Now()
	// LoadOrStore is atomic: the first caller stores `now` and gets loaded=false,
	// all concurrent callers within the same window get loaded=true and skip.
	actual, loaded := s.lastUsedDebounce.LoadOrStore(keyID, now)
	if !loaded {
		return true, now // we were the first — proceed with the write
	}
	lastTime, ok := actual.(time.Time)
	if ok && now.Sub(lastTime) >= s.lastUsedDebounceTTL {
		// TTL expired. Use CompareAndSwap so only one concurrent caller wins
		// the refresh slot — prevents a TOCTOU storm at every debounce boundary
		// where many goroutines could all observe the same stale timestamp and
		// all return true simultaneously (CWE-362).
		if s.lastUsedDebounce.CompareAndSwap(keyID, actual, now) {
			return true, now
		}
	}
	return false, time.Time{}
}

// clearDebounceSlot removes the debounce entry for keyID only if it still holds
// slotTime — the value this goroutine stored via shouldUpdateLastUsed. Using
// CompareAndDelete instead of bare Delete prevents a delayed goroutine from
// evicting a newer slot written by a concurrent CAS refresh after TTL expiry
// (CWE-362/CWE-667 mitigation). No-op when debouncing is disabled.
func (s *Service) clearDebounceSlot(keyID string, slotTime time.Time) {
	if s.lastUsedDebounceTTL == 0 {
		return
	}
	s.lastUsedDebounce.CompareAndDelete(keyID, slotTime)
}

// CleanupExpiredEphemeral deletes expired ephemeral keys from storage.
// Called by the internal cleanup endpoint (CronJob).
func (s *Service) CleanupExpiredEphemeral(ctx context.Context) (int64, error) {
	count, err := s.store.DeleteExpiredEphemeral(ctx)
	if err != nil {
		return 0, fmt.Errorf("cleanup failed: %w", err)
	}
	s.logger.WithContext(ctx).Info("Ephemeral key cleanup completed", "deletedCount", count)
	return count, nil
}

// CleanupSoftDeleted physically removes lifecycle-invalidated keys after the
// configured retention period. Called by the internal maintenance endpoint.
func (s *Service) CleanupSoftDeleted(ctx context.Context) (int64, error) {
	retentionDays := 90
	if s.config != nil && s.config.APIKeyDeletionRetentionDays > 0 {
		retentionDays = s.config.APIKeyDeletionRetentionDays
	}
	count, err := s.store.DeleteSoftDeleted(ctx, time.Duration(retentionDays)*24*time.Hour)
	if err != nil {
		return 0, fmt.Errorf("retained key cleanup failed: %w", err)
	}
	s.logger.WithContext(ctx).Info("Retained API-key cleanup completed",
		"deletedCount", count, "retentionDays", retentionDays)
	return count, nil
}
