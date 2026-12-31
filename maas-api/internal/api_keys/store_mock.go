package api_keys

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// MockStore implements MetadataStore for testing purposes.
// It stores data in memory and is safe for concurrent use.
type MockStore struct {
	mu   sync.RWMutex
	keys map[string]*storedKey // keyed by ID

	// UpdateLastUsedCount tracks how many times UpdateLastUsed has been called.
	// Useful for asserting debounce behavior in tests.
	UpdateLastUsedCount int
}

type storedKey struct {
	metadata   ApiKey
	groups     []string
	username   string
	keyHash    string
	expiresAt  time.Time
	lastUsedAt *time.Time
	deletedAt  *time.Time
	ephemeral  bool
}

// NewMockStore creates a new in-memory mock store for testing.
func NewMockStore() *MockStore {
	return &MockStore{
		keys: make(map[string]*storedKey),
	}
}

// Compile-time check that MockStore implements MetadataStore.
var _ MetadataStore = (*MockStore)(nil)

// AddKey stores an API key with hash-only storage (no plaintext).
// Keys can be permanent (expiresAt=nil) or expiring (expiresAt set).
// ephemeral marks the key as short-lived for programmatic use.
// Note: keyPrefix is NOT stored (security - reduces brute-force attack surface).
func (m *MockStore) AddKey(
	ctx context.Context,
	username,
	keyID,
	keyHash,
	name,
	description string,
	userGroups []string,
	subscription string,
	tenant string,
	expiresAt *time.Time,
	ephemeral bool,
	labels map[string]string,
	origin KeyOrigin,
) error {
	if keyID == "" {
		return ErrEmptyJTI
	}
	if name == "" {
		return ErrEmptyName
	}
	if subscription == "" {
		return errors.New("subscription is required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	var expiresAtTime time.Time
	if expiresAt != nil {
		expiresAtTime = *expiresAt
	}

	if len(labels) == 0 {
		labels = nil
	}

	// userGroups is already []string - no parsing needed
	m.keys[keyID] = &storedKey{
		metadata: ApiKey{
			ID:           keyID,
			Name:         name,
			Description:  description,
			DisplayName:  origin.DisplayName,
			Issuer:       origin.Issuer,
			Subscription: subscription,
			Tenant:       tenant,
			Groups:       userGroups,
			Status:       StatusActive,
			CreationDate: time.Now().UTC().Format(time.RFC3339),
			Ephemeral:    ephemeral,
			Labels:       labels,
		},
		username:  username,
		keyHash:   keyHash,
		groups:    userGroups,
		expiresAt: expiresAtTime,
		ephemeral: ephemeral,
	}

	return nil
}

func (m *MockStore) AddKeyWithSubscriptionIdentity(
	ctx context.Context,
	username,
	keyID,
	keyHash,
	name,
	description string,
	userGroups []string,
	subscription string,
	subscriptionIdentityID,
	subscriptionNamespace,
	tenant string,
	expiresAt *time.Time,
	ephemeral bool,
	labels map[string]string,
	origin KeyOrigin,
	maxObservationAge time.Duration,
) error {
	if subscriptionIdentityID == "" || subscriptionNamespace == "" {
		return ErrSubscriptionIdentityRequired
	}
	if maxObservationAge <= 0 {
		return errors.New("max observation age must be positive")
	}

	m.mu.Lock()
	if existing, ok := m.keys[keyID]; ok {
		existing.metadata.SubscriptionIdentityID = subscriptionIdentityID
		existing.metadata.SubscriptionNamespace = subscriptionNamespace
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	if err := m.AddKey(ctx, username, keyID, keyHash, name, description, userGroups, subscription, tenant, expiresAt, ephemeral, labels, origin); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if key, ok := m.keys[keyID]; ok {
		key.metadata.SubscriptionIdentityID = subscriptionIdentityID
		key.metadata.SubscriptionNamespace = subscriptionNamespace
	}
	return nil
}

// List returns a paginated list of API keys with optional filtering.
// Pagination is mandatory - no unbounded queries allowed.
// username can be empty (all users) or specific username.
// statuses can filter by status - empty means all statuses.
// Note: Ephemeral keys are excluded by default (use Search with IncludeEphemeral for full control).
func (m *MockStore) List(ctx context.Context, username string, params PaginationParams, statuses []string) (*PaginatedResult, error) {
	// Validate params (same as PostgresStore)
	if params.Limit < 1 || params.Limit > 100 {
		return nil, errors.New("limit must be between 1 and 100")
	}
	if params.Offset < 0 {
		return nil, errors.New("offset must be non-negative")
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	// Get all keys matching filters
	allKeys := make([]ApiKey, 0)
	now := time.Now().UTC()

	for _, k := range m.keys {
		// Exclude ephemeral keys by default
		if k.ephemeral {
			continue
		}

		// Filter by username (empty = all users)
		if username != "" && k.username != username {
			continue
		}

		meta := k.metadata
		meta.Username = k.username // Set username field

		// Auto-expire logic
		if meta.Status == StatusActive && !k.expiresAt.IsZero() && k.expiresAt.Before(now) {
			meta.Status = StatusExpired
		}

		// Filter by status
		if len(statuses) > 0 && !slices.Contains(statuses, string(meta.Status)) {
			continue
		}

		if !k.expiresAt.IsZero() {
			meta.ExpirationDate = k.expiresAt.Format(time.RFC3339)
		}
		if k.lastUsedAt != nil {
			meta.LastUsedAt = k.lastUsedAt.Format(time.RFC3339)
		}
		allKeys = append(allKeys, meta)
	}

	// Apply pagination
	start := params.Offset
	end := start + params.Limit + 1 // Fetch limit+1 for hasMore check

	if start >= len(allKeys) {
		return &PaginatedResult{
			Keys:    []ApiKey{},
			HasMore: false,
		}, nil
	}

	if end > len(allKeys) {
		end = len(allKeys)
	}

	pagedKeys := allKeys[start:end]
	hasMore := len(pagedKeys) > params.Limit

	if hasMore {
		pagedKeys = pagedKeys[:params.Limit]
	}

	return &PaginatedResult{
		Keys:    pagedKeys,
		HasMore: hasMore,
	}, nil
}

// filterKeys applies tenant, username, status, and ephemeral filters to API keys.
func (m *MockStore) filterKeys(username string, tenant string, statusFilters []string, includeEphemeral bool, now time.Time) []ApiKey {
	filtered := make([]ApiKey, 0, len(m.keys))

	for _, k := range m.keys {
		// Tenant scoping is mandatory
		if k.metadata.Tenant != tenant {
			continue
		}

		// Filter ephemeral keys unless explicitly included
		if !includeEphemeral && k.ephemeral {
			continue
		}

		// Filter by username
		if username != "" && k.username != username {
			continue
		}

		meta := k.metadata
		meta.Username = k.username

		// Auto-expire logic
		if meta.Status == StatusActive && !k.expiresAt.IsZero() && k.expiresAt.Before(now) {
			meta.Status = StatusExpired
		}

		// Filter by status
		if len(statusFilters) > 0 {
			found := false
			for _, status := range statusFilters {
				if strings.TrimSpace(status) == string(meta.Status) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}

		// Set expiration and last used timestamps
		if !k.expiresAt.IsZero() {
			meta.ExpirationDate = k.expiresAt.Format(time.RFC3339)
		}
		if k.lastUsedAt != nil {
			meta.LastUsedAt = k.lastUsedAt.Format(time.RFC3339)
		}

		filtered = append(filtered, meta)
	}

	return filtered
}

// compareTimestampFields compares two timestamp strings with NULL handling.
// Returns: comparison result (-1, 0, 1) and a boolean indicating if NULL sorting should apply.
func compareTimestampFields(val1, val2 string) (int, bool) {
	// Both NULL - equal
	if val1 == "" && val2 == "" {
		return 0, false
	}
	// NULL values sort last
	if val1 == "" {
		return 0, true // Caller should return (order == SortOrderDesc)
	}
	if val2 == "" {
		return 0, true // Caller should return (order == SortOrderAsc)
	}

	// Both non-NULL, parse and compare
	t1, err1 := time.Parse(time.RFC3339, val1)
	t2, err2 := time.Parse(time.RFC3339, val2)
	if err1 != nil || err2 != nil {
		// Fallback to string comparison
		return strings.Compare(val1, val2), false
	}
	return t1.Compare(t2), false
}

// compareKeys compares two API keys based on the sort field and order.
func compareKeys(key1, key2 ApiKey, sortBy, order string) bool {
	var cmp int

	switch sortBy {
	case "created_at":
		// Both fields are always populated, safe to parse
		t1, err1 := time.Parse(time.RFC3339, key1.CreationDate)
		t2, err2 := time.Parse(time.RFC3339, key2.CreationDate)
		if err1 != nil || err2 != nil {
			cmp = strings.Compare(key1.CreationDate, key2.CreationDate)
		} else {
			cmp = t1.Compare(t2)
		}

	case "expires_at":
		var handleNull bool
		cmp, handleNull = compareTimestampFields(key1.ExpirationDate, key2.ExpirationDate)
		if handleNull {
			// NULL sorting logic
			if key1.ExpirationDate == "" {
				return order == SortOrderDesc
			}
			return order == SortOrderAsc
		}

	case "last_used_at":
		var handleNull bool
		cmp, handleNull = compareTimestampFields(key1.LastUsedAt, key2.LastUsedAt)
		if handleNull {
			// NULL sorting logic
			if key1.LastUsedAt == "" {
				return order == SortOrderDesc
			}
			return order == SortOrderAsc
		}

	case "name":
		cmp = strings.Compare(key1.Name, key2.Name)
	}

	// Apply sort order
	if order == SortOrderDesc {
		return cmp > 0
	}
	return cmp < 0
}

// applyPagination applies offset and limit to the result set.
func applyPagination(keys []ApiKey, offset, limit int) ([]ApiKey, bool) {
	// Handle offset out of bounds
	if offset >= len(keys) {
		return []ApiKey{}, false
	}

	// Apply offset
	keys = keys[offset:]

	// Check for more results and apply limit
	hasMore := len(keys) > limit
	if hasMore {
		keys = keys[:limit]
	}

	return keys, hasMore
}

// Search implements flexible API key search with filtering, sorting, pagination.
// Ephemeral keys are excluded by default unless IncludeEphemeral filter is set to true.
func (m *MockStore) Search(
	ctx context.Context,
	username string,
	tenant string,
	filters *SearchFilters,
	sortParams *SortParams,
	pagination *PaginationParams,
) (*PaginatedResult, error) {
	// Validate pagination
	if pagination.Limit < 1 || pagination.Limit > MaxLimit {
		return nil, errors.New("limit must be between 1 and 100")
	}
	if pagination.Offset < 0 {
		return nil, errors.New("offset must be non-negative")
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	// Determine if ephemeral keys should be included
	includeEphemeral := filters.IncludeEphemeral != nil && *filters.IncludeEphemeral

	// Filter keys by tenant, username, status, and ephemeral
	now := time.Now().UTC()
	allKeys := m.filterKeys(username, tenant, filters.Status, includeEphemeral, now)

	// Filter by subscription
	if filters.Subscription != nil && *filters.Subscription != "" {
		sub := strings.TrimSpace(*filters.Subscription)
		filtered := allKeys[:0]
		for _, k := range allKeys {
			if k.Subscription == sub {
				filtered = append(filtered, k)
			}
		}
		allKeys = filtered
	}
	if len(filters.SubscriptionNames) > 0 {
		allowedSubscriptions := make(map[string]struct{}, len(filters.SubscriptionNames))
		for _, subscription := range filters.SubscriptionNames {
			allowedSubscriptions[strings.TrimSpace(subscription)] = struct{}{}
		}
		filtered := allKeys[:0]
		for _, key := range allKeys {
			if _, allowed := allowedSubscriptions[key.Subscription]; allowed {
				filtered = append(filtered, key)
			}
		}
		allKeys = filtered
	}

	if len(filters.LabelsContain) > 0 {
		filtered := allKeys[:0]
		for _, k := range allKeys {
			if labelsContain(k.Labels, filters.LabelsContain) {
				filtered = append(filtered, k)
			}
		}
		allKeys = filtered
	}

	if filters.Owner != nil {
		allKeys = slices.DeleteFunc(allKeys, func(k ApiKey) bool { return !filters.Owner.Owns(&k) })
	}

	if filters.IdentityFormat != nil && *filters.IdentityFormat != "" {
		hasSubject := *filters.IdentityFormat == IdentityFormatSub
		allKeys = slices.DeleteFunc(allKeys, func(k ApiKey) bool { return (k.Issuer != "") != hasSubject })
	}

	// Sort keys
	sort.Slice(allKeys, func(i, j int) bool {
		return compareKeys(allKeys[i], allKeys[j], sortParams.By, sortParams.Order)
	})

	// Apply pagination
	keys, hasMore := applyPagination(allKeys, pagination.Offset, pagination.Limit)

	return &PaginatedResult{
		Keys:    keys,
		HasMore: hasMore,
	}, nil
}

// Helper function to check if the have map contains all the keys and values in the want map.
func labelsContain(have, want map[string]string) bool {
	if len(want) == 0 {
		return true
	}
	if have == nil {
		return false
	}
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func (m *MockStore) Get(ctx context.Context, keyID string) (*ApiKey, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	k, ok := m.keys[keyID]
	if !ok {
		return nil, ErrKeyNotFound
	}

	meta := k.metadata
	meta.Username = k.username
	meta.Groups = k.groups

	// Compute status
	now := time.Now().UTC()
	if meta.Status == StatusActive && !k.expiresAt.IsZero() && k.expiresAt.Before(now) {
		meta.Status = StatusExpired
	}
	if !k.expiresAt.IsZero() {
		meta.ExpirationDate = k.expiresAt.Format(time.RFC3339)
	}
	if k.lastUsedAt != nil {
		meta.LastUsedAt = k.lastUsedAt.Format(time.RFC3339)
	}

	return &meta, nil
}

func (m *MockStore) GetByHash(ctx context.Context, keyHash string) (*ApiKey, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, k := range m.keys {
		if k.keyHash == keyHash && k.deletedAt == nil {
			// Check expiration and auto-update status if expired
			now := time.Now().UTC()
			if !k.expiresAt.IsZero() && k.expiresAt.Before(now) {
				if k.metadata.Status == StatusActive {
					k.metadata.Status = StatusExpired
				}
			}

			// Reject revoked/expired keys
			if k.metadata.Status == StatusRevoked || k.metadata.Status == StatusExpired {
				return nil, ErrInvalidKey
			}

			meta := k.metadata
			meta.Username = k.username
			meta.Groups = k.groups
			if !k.expiresAt.IsZero() {
				meta.ExpirationDate = k.expiresAt.UTC().Format(time.RFC3339)
			}
			if k.lastUsedAt != nil {
				meta.LastUsedAt = k.lastUsedAt.Format(time.RFC3339)
			}
			return &meta, nil
		}
	}

	return nil, ErrKeyNotFound
}

// bulkRevokeMatch returns true if the key matches the bulk revoke scope.
// Keys with a past expiresAt are treated as expired even when the persisted
// status is still "active", consistent with the Get/Search auto-expire logic.
func bulkRevokeMatch(k *storedKey, username, subscription, tenant string) bool {
	if k.deletedAt != nil || k.metadata.Status != StatusActive || k.metadata.Tenant != tenant {
		return false
	}
	if !k.expiresAt.IsZero() && k.expiresAt.Before(time.Now().UTC()) {
		return false
	}
	if username != "" && k.username != username {
		return false
	}
	if subscription != "" && k.metadata.Subscription != subscription {
		return false
	}
	return true
}

func (m *MockStore) BulkRevoke(ctx context.Context, username, subscription, tenant string, dryRun bool) (int, error) {
	if username == "" && subscription == "" {
		return 0, errors.New("at least one of username or subscription is required")
	}

	if dryRun {
		m.mu.RLock()
		defer m.mu.RUnlock()

		count := 0
		for _, k := range m.keys {
			if bulkRevokeMatch(k, username, subscription, tenant) {
				count++
			}
		}
		return count, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	count := 0
	for _, k := range m.keys {
		if bulkRevokeMatch(k, username, subscription, tenant) {
			k.metadata.Status = StatusRevoked
			count++
		}
	}
	return count, nil
}

func (m *MockStore) BulkRevokeOwned(ctx context.Context, owner Owner, tenant string, dryRun bool) (int, error) {
	if owner.Username == "" {
		return 0, errors.New("the owner needs a user name")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	count := 0
	for _, k := range m.keys {
		if !bulkRevokeMatch(k, "", "", tenant) || !owner.Owns(&ApiKey{Username: k.username, Issuer: k.metadata.Issuer}) {
			continue
		}
		if !dryRun {
			k.metadata.Status = StatusRevoked
		}
		count++
	}
	return count, nil
}

func (m *MockStore) BulkRevokeBySubscriptions(
	ctx context.Context,
	username string,
	subscriptions []string,
	tenant string,
	dryRun bool,
) (int, error) {
	if username == "" || len(subscriptions) == 0 {
		return 0, errors.New("username and at least one subscription are required")
	}

	subscriptionSet := make(map[string]struct{}, len(subscriptions))
	for _, subscription := range subscriptions {
		subscriptionSet[subscription] = struct{}{}
	}

	revoke := func(k *storedKey) bool {
		if !bulkRevokeMatch(k, username, "", tenant) {
			return false
		}
		_, allowed := subscriptionSet[k.metadata.Subscription]
		return allowed
	}

	if dryRun {
		m.mu.RLock()
		defer m.mu.RUnlock()

		count := 0
		for _, k := range m.keys {
			if revoke(k) {
				count++
			}
		}
		return count, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	count := 0
	for _, k := range m.keys {
		if revoke(k) {
			k.metadata.Status = StatusRevoked
			count++
		}
	}
	return count, nil
}

func (m *MockStore) InvalidateTenant(ctx context.Context, tenant string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	count := 0
	for _, k := range m.keys {
		if k.metadata.Tenant == tenant && k.deletedAt == nil {
			now := time.Now().UTC()
			k.deletedAt = &now
			if k.metadata.Status == StatusActive {
				k.metadata.Status = StatusRevoked
			}
			count++
		}
	}

	return count, nil
}

func (m *MockStore) InvalidateSubscription(ctx context.Context, tenant, subscription string) (int, error) {
	if strings.TrimSpace(subscription) == "" {
		return 0, errors.New("subscription is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	count := 0
	for _, k := range m.keys {
		if k.metadata.Tenant == tenant && k.metadata.Subscription == subscription && k.deletedAt == nil {
			now := time.Now().UTC()
			k.deletedAt = &now
			if k.metadata.Status == StatusActive {
				k.metadata.Status = StatusRevoked
			}
			count++
		}
	}
	return count, nil
}

func (m *MockStore) InvalidateSubscriptionWithoutIdentity(ctx context.Context, tenant, subscription string) (int, error) {
	if strings.TrimSpace(subscription) == "" {
		return 0, errors.New("subscription is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	count := 0
	for _, k := range m.keys {
		if k.metadata.Tenant == tenant &&
			k.metadata.Subscription == subscription &&
			k.metadata.SubscriptionIdentityID == "" &&
			k.metadata.SubscriptionNamespace == "" &&
			k.deletedAt == nil {
			now := time.Now().UTC()
			k.deletedAt = &now
			if k.metadata.Status == StatusActive {
				k.metadata.Status = StatusRevoked
			}
			count++
		}
	}
	return count, nil
}

func (m *MockStore) Revoke(ctx context.Context, keyID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	k, ok := m.keys[keyID]
	if !ok {
		return ErrKeyNotFound
	}

	// Match PostgreSQL behavior: only revoke keys with status 'active'
	if k.metadata.Status != StatusActive {
		return ErrKeyNotFound
	}

	k.metadata.Status = StatusRevoked
	return nil
}

func (m *MockStore) UpdateLastUsed(ctx context.Context, keyID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	k, ok := m.keys[keyID]
	if !ok {
		return ErrKeyNotFound
	}

	now := time.Now().UTC()
	k.lastUsedAt = &now
	m.UpdateLastUsedCount++
	return nil
}

// GetUpdateLastUsedCount returns the current call count under the store's read lock,
// safe for concurrent use with in-flight UpdateLastUsed calls.
func (m *MockStore) GetUpdateLastUsedCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.UpdateLastUsedCount
}

// DeleteExpiredEphemeral removes expired ephemeral keys from the mock store.
// Mirrors PostgresStore: only deletes keys expired for at least 30 minutes.
func (m *MockStore) DeleteExpiredEphemeral(ctx context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	graceThreshold := now.Add(-30 * time.Minute)
	var count int64

	for id, k := range m.keys {
		if !k.ephemeral {
			continue
		}
		if k.expiresAt.IsZero() {
			continue // skip keys without expiration
		}
		if (k.metadata.Status == StatusExpired || k.expiresAt.Before(now)) && k.expiresAt.Before(graceThreshold) {
			delete(m.keys, id)
			count++
		}
	}

	return count, nil
}

func (m *MockStore) DeleteSoftDeleted(ctx context.Context, retention time.Duration) (int64, error) {
	if retention < 0 {
		return 0, errors.New("retention must not be negative")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	cutoff := time.Now().UTC().Add(-retention)
	var count int64
	for id, k := range m.keys {
		if k.deletedAt != nil && k.deletedAt.Before(cutoff) {
			delete(m.keys, id)
			count++
		}
	}
	return count, nil
}

func (m *MockStore) Close() error {
	return nil
}
