package api_keys_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/config"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
)

type serviceTestSubSelector struct{}

func (serviceTestSubSelector) Select(_ []string, _ string, requested string, _ string) (*subscription.SelectResponse, error) {
	if requested != "" {
		return &subscription.SelectResponse{Name: requested, Phase: "Active"}, nil
	}
	return &subscription.SelectResponse{Name: "default-sub", Phase: "Active"}, nil
}

func (serviceTestSubSelector) SelectHighestPriority(_ []string, _ string) (*subscription.SelectResponse, error) {
	return &subscription.SelectResponse{Name: "default-sub", Phase: "Active"}, nil
}

func (serviceTestSubSelector) LookupSubscription(namespace, name string) (*subscription.SelectResponse, error) {
	return &subscription.SelectResponse{Name: name, Namespace: namespace, Phase: "Active"}, nil
}

func createTestService(t *testing.T) (*api_keys.Service, *api_keys.MockStore) {
	t.Helper()
	store := api_keys.NewMockStore()
	cfg := &config.Config{}
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())
	return svc, store
}

// ============================================================
// VALIDATE API KEY TESTS (CRITICAL - Security Function)
// ============================================================

func TestValidateAPIKey_ValidKey(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create a valid API key with UUID (matches production database behavior)
	keyID := "550e8400-e29b-41d4-a716-446655440000"
	plainKey, hash := createTestAPIKey(t)
	username := "alice"
	groups := []string{"tier-premium", "system:authenticated"}

	err := store.AddKey(ctx, username, keyID, hash, "Test Key", "", groups, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Validate the key
	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.True(t, result.Valid)
	assert.Equal(t, keyID, result.UserID) // UserID is the database-assigned key ID (UUID)
	assert.Equal(t, username, result.Username)
	assert.Equal(t, keyID, result.KeyID)
	assert.Equal(t, groups, result.Groups)
	assert.Equal(t, "default-sub", result.Subscription)
}

func TestValidateAPIKey_InvalidFormat(t *testing.T) {
	ctx := context.Background()
	svc, _ := createTestService(t)

	// Test various invalid formats
	invalidKeys := []string{
		"invalid-key",
		"maas_short",
		"wrong_prefix_1234567890abcdefghij",
		"",
		"just-random-text",
	}

	for _, invalidKey := range invalidKeys {
		result, err := svc.ValidateAPIKey(ctx, invalidKey)
		require.NoError(t, err)
		require.NotNil(t, result)

		assert.False(t, result.Valid, "Key should be invalid: %s", invalidKey)
		assert.Equal(t, "invalid key format", result.Reason)
	}
}

func TestValidateAPIKey_KeyNotFound(t *testing.T) {
	ctx := context.Background()
	svc, _ := createTestService(t)

	// Generate a valid-format key that doesn't exist in the database
	plainKey, _ := createTestAPIKey(t)

	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.False(t, result.Valid)
	assert.Equal(t, "key not found", result.Reason)
}

func TestValidateAPIKey_RevokedKey(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create and immediately revoke a key
	keyID := "550e8400-e29b-41d4-a716-446655440001"
	plainKey, hash := createTestAPIKey(t)
	username := "bob"
	groups := []string{"tier-free"}

	err := store.AddKey(ctx, username, keyID, hash, "Revoked Key", "", groups, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Revoke the key
	err = store.Revoke(ctx, keyID)
	require.NoError(t, err)

	// Validate the revoked key
	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.False(t, result.Valid)
	assert.Equal(t, "key revoked or expired", result.Reason)
}

func TestValidateAPIKey_ReturnsExpiry(t *testing.T) {
	ctx := t.Context()
	svc, store := createTestService(t)

	expiresAt := time.Now().Add(time.Hour)
	expiringKey, expiringHash := createTestAPIKey(t)
	require.NoError(t, store.AddKey(ctx, "alice", "550e8400-e29b-41d4-a716-446655440010", expiringHash,
		"Expiring Key", "", []string{"tier-basic"}, "default-sub", "", &expiresAt, false, nil, api_keys.KeyOrigin{}))
	permanentKey, permanentHash := createTestAPIKey(t)
	require.NoError(t, store.AddKey(ctx, "alice", "550e8400-e29b-41d4-a716-446655440011", permanentHash,
		"Permanent Key", "", []string{"tier-basic"}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{}))

	result, err := svc.ValidateAPIKey(ctx, expiringKey)
	require.NoError(t, err)
	require.True(t, result.Valid)
	expiresAtResult, err := time.Parse(time.RFC3339, result.ExpiresAt)
	require.NoError(t, err, "expiresAt %q", result.ExpiresAt)
	assert.False(t, expiresAtResult.After(expiresAt), "expiresAt %s is after the key's expiry %s", expiresAtResult, expiresAt)
	assert.Less(t, expiresAt.Sub(expiresAtResult), time.Second)

	result, err = svc.ValidateAPIKey(ctx, permanentKey)
	require.NoError(t, err)
	require.True(t, result.Valid)
	assert.Empty(t, result.ExpiresAt)
}

func TestValidateAPIKey_ExpiredKey(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create a key that's already expired
	keyID := "550e8400-e29b-41d4-a716-446655440002"
	plainKey, hash := createTestAPIKey(t)
	username := "charlie"
	groups := []string{"tier-basic"}
	expiresAt := time.Now().Add(-24 * time.Hour) // Expired 1 day ago

	err := store.AddKey(ctx, username, keyID, hash, "Expired Key", "", groups, "default-sub", "", &expiresAt, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Validate the expired key
	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.False(t, result.Valid)
	assert.Equal(t, "key revoked or expired", result.Reason)
}

func TestValidateAPIKey_EmptyGroups(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create a key with no groups (nil)
	keyID := "550e8400-e29b-41d4-a716-446655440003"
	plainKey, hash := createTestAPIKey(t)
	username := "dave"

	err := store.AddKey(ctx, username, keyID, hash, "No Groups Key", "", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Validate the key
	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.True(t, result.Valid)
	assert.Equal(t, keyID, result.UserID) // UserID is the database-assigned key ID (UUID)
	assert.NotNil(t, result.Groups, "Groups should be empty array, not nil")
	assert.Empty(t, result.Groups, "Groups should be empty")
}

// TestValidateAPIKey_EmptyGroupsJSON verifies that the JSON wire format of
// ValidationResult always includes "groups":[] when the stored groups are nil
// or an empty slice. With omitempty on Groups the field is dropped entirely,
// causing the gateway's CEL expression to fail with "no such key" → 403.
func TestValidateAPIKey_EmptyGroupsJSON(t *testing.T) {
	t.Run("NilStoredGroups", func(t *testing.T) {
		ctx := t.Context()
		svc, store := createTestService(t)

		keyID := "550e8400-e29b-41d4-a716-446655440030"
		plainKey, hash := createTestAPIKey(t)

		err := store.AddKey(ctx, "dave", keyID, hash, "Nil Groups Key", "", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
		require.NoError(t, err)

		result, err := svc.ValidateAPIKey(ctx, plainKey)
		require.NoError(t, err)
		require.True(t, result.Valid)

		data, err := json.Marshal(result)
		require.NoError(t, err)
		assert.Contains(t, string(data), `"groups":[]`, "JSON must include groups key even when stored groups are nil")
	})

	t.Run("EmptySliceStoredGroups", func(t *testing.T) {
		ctx := t.Context()
		svc, store := createTestService(t)

		keyID := "550e8400-e29b-41d4-a716-446655440031"
		plainKey, hash := createTestAPIKey(t)

		err := store.AddKey(ctx, "dave", keyID, hash, "Empty Slice Groups Key", "", []string{}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
		require.NoError(t, err)

		result, err := svc.ValidateAPIKey(ctx, plainKey)
		require.NoError(t, err)
		require.True(t, result.Valid)

		data, err := json.Marshal(result)
		require.NoError(t, err)
		assert.Contains(t, string(data), `"groups":[]`, "JSON must include groups key even when stored groups are empty slice")
	})
}

func TestValidateAPIKey_UpdatesLastUsed(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create a valid API key
	keyID := "550e8400-e29b-41d4-a716-446655440004"
	plainKey, hash := createTestAPIKey(t)
	username := "eve"
	groups := []string{"tier-enterprise"}

	err := store.AddKey(ctx, username, keyID, hash, "Last Used Test", "", groups, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Get initial metadata (last_used_at should be empty/nil)
	metaBefore, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Empty(t, metaBefore.LastUsedAt, "LastUsedAt should be empty initially")

	// Validate the key
	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	assert.True(t, result.Valid)

	// Give the async goroutine time to update last_used_at
	time.Sleep(50 * time.Millisecond)

	// Get metadata again - last_used_at should now be set
	metaAfter, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.NotEmpty(t, metaAfter.LastUsedAt, "LastUsedAt should be updated after validation")
}

// TestValidateAPIKey_DebounceSuppressesExtraWrites verifies that rapid concurrent
// validations of the same key only trigger one last_used_at DB write within the
// debounce window (simulating a high-concurrency single-key scenario).
func TestValidateAPIKey_DebounceSuppressesExtraWrites(t *testing.T) {
	ctx := context.Background()

	store := api_keys.NewMockStore()
	// 1-second debounce window — long enough for the test to stay within it.
	cfg := &config.Config{LastUsedDebounceSecs: 1}
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	keyID := "550e8400-e29b-41d4-a716-446655440020"
	plainKey, hash := createTestAPIKey(t)
	err := store.AddKey(ctx, "frank", keyID, hash, "Debounce Test", "", []string{"tier-basic"}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	const concurrentRequests = 10
	var wg sync.WaitGroup
	for range concurrentRequests {
		wg.Go(func() {
			result, validateErr := svc.ValidateAPIKey(ctx, plainKey)
			require.NoError(t, validateErr)
			assert.True(t, result.Valid)
		})
	}
	wg.Wait()

	// Poll instead of a fixed sleep: wait until the single debounced write completes.
	require.Eventually(t, func() bool {
		return store.GetUpdateLastUsedCount() == 1
	}, time.Second, 10*time.Millisecond,
		"debounce should collapse %d concurrent validations into a single DB write", concurrentRequests)
}

// TestValidateAPIKey_DebounceDisabled_WritesEveryTime verifies that when
// LAST_USED_DEBOUNCE_SECS=0 every validation issues a last_used_at write.
func TestValidateAPIKey_DebounceDisabled_WritesEveryTime(t *testing.T) {
	ctx := context.Background()

	store := api_keys.NewMockStore()
	cfg := &config.Config{LastUsedDebounceSecs: 0} // 0 == disabled, always write
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	keyID := "550e8400-e29b-41d4-a716-446655440021"
	plainKey, hash := createTestAPIKey(t)
	err := store.AddKey(ctx, "grace", keyID, hash, "Debounce Disabled Test", "", []string{"tier-basic"}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	const calls = 3
	for range calls {
		result, validateErr := svc.ValidateAPIKey(ctx, plainKey)
		require.NoError(t, validateErr)
		assert.True(t, result.Valid)
	}

	require.Eventually(t, func() bool {
		return store.GetUpdateLastUsedCount() == calls
	}, time.Second, 10*time.Millisecond,
		"with debounce disabled all %d validations should write to the DB", calls)
}

// TestValidateAPIKey_DebounceWritesAfterTTLExpiry verifies that after the debounce
// TTL expires a second validation issues a fresh last_used_at write.
func TestValidateAPIKey_DebounceWritesAfterTTLExpiry(t *testing.T) {
	ctx := context.Background()

	store := api_keys.NewMockStore()
	cfg := &config.Config{LastUsedDebounceSecs: 1} // 1-second TTL
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	keyID := "550e8400-e29b-41d4-a716-446655440022"
	plainKey, hash := createTestAPIKey(t)
	err := store.AddKey(ctx, "henry", keyID, hash, "TTL Expiry Test", "", []string{"tier-basic"}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// First validation triggers a write.
	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	assert.True(t, result.Valid)
	require.Eventually(t, func() bool {
		return store.GetUpdateLastUsedCount() == 1
	}, time.Second, 10*time.Millisecond, "first write should complete")

	// Second validation within the TTL window should NOT trigger a write.
	result, err = svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	assert.True(t, result.Valid)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1, store.GetUpdateLastUsedCount(), "no write should occur within debounce window")

	// Wait for the TTL to expire.
	time.Sleep(1100 * time.Millisecond)

	// Third validation — TTL has expired, a new write should be issued.
	result, err = svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	assert.True(t, result.Valid)
	require.Eventually(t, func() bool {
		return store.GetUpdateLastUsedCount() == 2
	}, time.Second, 10*time.Millisecond, "write should happen after TTL expiry")
}

// TestValidateAPIKey_ReturnsTenant verifies that a valid key's tenant is included
// in the ValidationResult returned to Authorino.
func TestValidateAPIKey_ReturnsTenant(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	keyID := "550e8400-e29b-41d4-a716-446655440010"
	plainKey, hash := createTestAPIKey(t)

	err := store.AddKey(ctx, "alice", keyID, hash, "Tenant Key", "", []string{"users"}, "default-sub", "acme-corp", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	require.True(t, result.Valid)
	assert.Equal(t, "acme-corp", result.Tenant, "ValidationResult should include tenant from stored key")
}

// TestValidateAPIKey_EmptyTenantReturnsEmpty verifies that legacy keys created
// with an empty tenant still validate successfully and return an empty tenant string.
func TestValidateAPIKey_EmptyTenantReturnsEmpty(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	keyID := "550e8400-e29b-41d4-a716-446655440011"
	plainKey, hash := createTestAPIKey(t)

	// Legacy key with empty tenant
	err := store.AddKey(ctx, "alice", keyID, hash, "Legacy Key", "", []string{"users"}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.True(t, result.Valid, "legacy key with empty tenant should still be valid")
	assert.Empty(t, result.Tenant, "tenant should be empty string for legacy keys")
}

// TestValidateAPIKey_TenantNotExposedOnInvalid verifies that tenant information
// is not leaked in validation responses for revoked or non-existent keys.
func TestValidateAPIKey_TenantNotExposedOnInvalid(t *testing.T) {
	t.Run("RevokedKey", func(t *testing.T) {
		ctx := context.Background()
		svc, store := createTestService(t)

		keyID := "550e8400-e29b-41d4-a716-446655440012"
		plainKey, hash := createTestAPIKey(t)

		err := store.AddKey(ctx, "alice", keyID, hash, "Tenant Revoked", "", []string{"users"}, "default-sub", "acme-corp", nil, false, nil, api_keys.KeyOrigin{})
		require.NoError(t, err)

		err = store.Revoke(ctx, keyID)
		require.NoError(t, err)

		result, err := svc.ValidateAPIKey(ctx, plainKey)
		require.NoError(t, err)
		require.NotNil(t, result)

		assert.False(t, result.Valid)
		assert.Empty(t, result.Tenant, "tenant must not leak in validation response for revoked key")
	})

	t.Run("NonExistentKey", func(t *testing.T) {
		ctx := context.Background()
		svc, _ := createTestService(t)

		plainKey, _ := createTestAPIKey(t)

		result, err := svc.ValidateAPIKey(ctx, plainKey)
		require.NoError(t, err)
		require.NotNil(t, result)

		assert.False(t, result.Valid)
		assert.Empty(t, result.Tenant, "tenant must not leak in validation response for missing key")
	})
}

// TestBulkRevokeAPIKeys_TenantScopedCount verifies that bulk revoke count is
// scoped to the specified tenant, not all keys for the user across tenants.
func TestBulkRevokeAPIKeys_TenantScopedCount(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create 3 keys for alice in tenant-a
	for i := range 3 {
		_, hash := createTestAPIKey(t)
		id := "tenant-a-key-" + string(rune('a'+i))
		err := store.AddKey(ctx, "alice", id, hash, "Key "+id, "", []string{"users"}, "default-sub", "tenant-a", nil, false, nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
	}

	// Create 2 keys for alice in tenant-b
	tenantBIDs := make([]string, 2)
	for i := range 2 {
		_, hash := createTestAPIKey(t)
		id := "tenant-b-key-" + string(rune('a'+i))
		tenantBIDs[i] = id
		err := store.AddKey(ctx, "alice", id, hash, "Key "+id, "", []string{"users"}, "default-sub", "tenant-b", nil, false, nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
	}

	// Bulk revoke only tenant-a keys
	count, err := svc.BulkRevokeAPIKeys(ctx, "alice", "", "tenant-a", false)
	require.NoError(t, err)
	assert.Equal(t, 3, count, "should revoke exactly the 3 keys in tenant-a")

	// Verify tenant-b keys are still active
	for _, id := range tenantBIDs {
		meta, err := store.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, api_keys.StatusActive, meta.Status, "key %s in tenant-b should remain active", id)
	}
}

func TestRevokeTenantAPIKeys(t *testing.T) {
	ctx := context.Background()

	t.Run("RevokesOnlyRequestedTenant", func(t *testing.T) {
		svc, store := createTestService(t)

		tenantAIDs := []string{"tenant-revoke-a1", "tenant-revoke-a2", "tenant-revoke-a3"}
		for _, id := range tenantAIDs {
			_, hash := createTestAPIKey(t)
			err := store.AddKey(ctx, "alice", id, hash, "Key "+id, "", []string{"users"}, "default-sub", "tenant-a", nil, false, nil, api_keys.KeyOrigin{})
			require.NoError(t, err)
		}

		_, hash := createTestAPIKey(t)
		require.NoError(t, store.AddKey(ctx, "bob", "tenant-revoke-b1", hash, "Tenant B", "", []string{"users"}, "default-sub", "tenant-b", nil, false, nil, api_keys.KeyOrigin{}))

		count, err := svc.RevokeTenantAPIKeys(ctx, "tenant-a")
		require.NoError(t, err)
		assert.Equal(t, 3, count)

		for _, id := range tenantAIDs {
			meta, err := store.Get(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, api_keys.StatusRevoked, meta.Status, "key %s should be revoked", id)
		}

		meta, err := store.Get(ctx, "tenant-revoke-b1")
		require.NoError(t, err)
		assert.Equal(t, api_keys.StatusActive, meta.Status, "tenant-b key should remain active")
	})

	t.Run("Idempotent", func(t *testing.T) {
		svc, store := createTestService(t)

		_, hash := createTestAPIKey(t)
		require.NoError(t, store.AddKey(ctx, "alice", "tenant-revoke-idem", hash, "Idempotent", "", []string{"users"}, "default-sub", "tenant-a", nil, false, nil, api_keys.KeyOrigin{}))

		count, err := svc.RevokeTenantAPIKeys(ctx, "tenant-a")
		require.NoError(t, err)
		assert.Equal(t, 1, count)

		count, err = svc.RevokeTenantAPIKeys(ctx, "tenant-a")
		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	t.Run("ConfiguredTenantMismatch", func(t *testing.T) {
		store := api_keys.NewMockStore()
		cfg := &config.Config{TenantName: "tenant-a"}
		svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

		_, err := svc.RevokeTenantAPIKeys(ctx, "tenant-b")
		require.Error(t, err)
		require.ErrorIs(t, err, api_keys.ErrTenantMismatch)
		assert.Contains(t, err.Error(), "tenant mismatch")
	})

	t.Run("EmptyTenant", func(t *testing.T) {
		svc, _ := createTestService(t)

		_, err := svc.RevokeTenantAPIKeys(ctx, " ")
		require.Error(t, err)
		require.ErrorIs(t, err, api_keys.ErrTenantRequired)
		assert.Contains(t, err.Error(), "tenant is required")
	})
}

// ============================================================
// SERVICE LAYER PASS-THROUGH TESTS
// ============================================================

func TestGetAPIKey(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create a key
	keyID := "550e8400-e29b-41d4-a716-446655440005"
	_, hash := createTestAPIKey(t)
	username := "alice"
	keyName := "Alice's Key"

	err := store.AddKey(ctx, username, keyID, hash, keyName, "Test description", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Get via service layer
	meta, err := svc.GetAPIKey(ctx, keyID)
	require.NoError(t, err)
	require.NotNil(t, meta)

	assert.Equal(t, keyID, meta.ID)
	assert.Equal(t, keyName, meta.Name)
	assert.Equal(t, username, meta.Username)
}

func TestGetAPIKey_NotFound(t *testing.T) {
	ctx := context.Background()
	svc, _ := createTestService(t)

	// Get non-existent key
	_, err := svc.GetAPIKey(ctx, "nonexistent-key")
	require.Error(t, err)
	assert.Equal(t, api_keys.ErrKeyNotFound, err)
}

func TestRevokeAPIKey(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create a key
	keyID := "550e8400-e29b-41d4-a716-446655440006"
	_, hash := createTestAPIKey(t)
	username := "bob"

	err := store.AddKey(ctx, username, keyID, hash, "Revoke Test", "", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Verify it's active
	meta, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Equal(t, api_keys.StatusActive, meta.Status)

	// Revoke via service layer
	err = svc.RevokeAPIKey(ctx, keyID)
	require.NoError(t, err)

	// Verify it's revoked
	meta, err = store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Equal(t, api_keys.StatusRevoked, meta.Status)
}

// ============================================================
// REVOKE API KEY - ERROR PATHS
// ============================================================

// TestRevokeAPIKey_NotFound verifies that revoking a non-existent key
// propagates ErrKeyNotFound from the store through the service layer.
func TestRevokeAPIKey_NotFound(t *testing.T) {
	ctx := context.Background()
	svc, _ := createTestService(t)

	err := svc.RevokeAPIKey(ctx, "nonexistent-key-id")
	require.ErrorIs(t, err, api_keys.ErrKeyNotFound)
}

// TestRevokeAPIKey_AlreadyRevoked verifies that revoking a key twice
// returns ErrKeyNotFound on the second attempt (matches PostgreSQL behavior:
// UPDATE ... WHERE status='active' affects 0 rows).
func TestRevokeAPIKey_AlreadyRevoked(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	keyID := "double-revoke-key"
	_, hash := createTestAPIKey(t)
	require.NoError(t, store.AddKey(ctx, "alice", keyID, hash, "Double Revoke", "", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{}))

	// First revoke succeeds
	require.NoError(t, svc.RevokeAPIKey(ctx, keyID))

	// Second revoke returns not found (key is no longer active)
	err := svc.RevokeAPIKey(ctx, keyID)
	require.ErrorIs(t, err, api_keys.ErrKeyNotFound)
}

// TestRevokeAPIKey_ThenValidate verifies the full revoke-then-validate flow:
// after revoking via the service layer, ValidateAPIKey should return invalid
// with reason "key revoked or expired".
func TestRevokeAPIKey_ThenValidate(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	keyID := "revoke-validate-key"
	plainKey, hash := createTestAPIKey(t)
	require.NoError(t, store.AddKey(ctx, "eve", keyID, hash, "Revoke Then Validate", "", []string{"users"}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{}))

	// Revoke via service
	require.NoError(t, svc.RevokeAPIKey(ctx, keyID))

	// Validate should report the key as invalid
	result, err := svc.ValidateAPIKey(ctx, plainKey)
	require.NoError(t, err)
	assert.False(t, result.Valid)
	assert.Equal(t, "key revoked or expired", result.Reason)
}

// ============================================================
// BULK REVOKE API KEYS (SERVICE LAYER)
// ============================================================

// TestBulkRevokeAPIKeys tests the service-level BulkRevokeAPIKeys function
// which revokes all active keys for a given username.
func TestBulkRevokeAPIKeys(t *testing.T) {
	// Verify that bulk revoke revokes all active keys for the target user
	// and returns the correct count.
	t.Run("HappyPath", func(t *testing.T) {
		ctx := context.Background()
		svc, store := createTestService(t)

		// Create 3 keys for alice
		for i := range 3 {
			_, hash := createTestAPIKey(t)
			id := "bulk-key-" + string(rune('a'+i))
			require.NoError(t, store.AddKey(ctx, "alice", id, hash, "Key "+id, "", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{}))
		}

		count, err := svc.BulkRevokeAPIKeys(ctx, "alice", "", "", false)
		require.NoError(t, err)
		assert.Equal(t, 3, count)

		// Verify all keys are revoked
		for i := range 3 {
			id := "bulk-key-" + string(rune('a'+i))
			meta, err := store.Get(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, api_keys.StatusRevoked, meta.Status, "key %s should be revoked", id)
		}
	})

	// Verify that bulk revoke for a user with no keys returns count=0 and no error.
	t.Run("NoKeysToRevoke", func(t *testing.T) {
		ctx := context.Background()
		svc, _ := createTestService(t)

		count, err := svc.BulkRevokeAPIKeys(ctx, "nobody", "", "", false)
		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	// Verify that calling bulk revoke twice is idempotent:
	// the second call returns count=0 because all keys are already revoked.
	t.Run("Idempotent", func(t *testing.T) {
		ctx := context.Background()
		svc, store := createTestService(t)

		_, hash := createTestAPIKey(t)
		require.NoError(t, store.AddKey(ctx, "bob", "idem-key", hash, "Idempotent Key", "", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{}))

		count, err := svc.BulkRevokeAPIKeys(ctx, "bob", "", "", false)
		require.NoError(t, err)
		assert.Equal(t, 1, count)

		// Second call: no active keys left
		count, err = svc.BulkRevokeAPIKeys(ctx, "bob", "", "", false)
		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	// Verify that empty username and subscription is rejected with an error.
	t.Run("EmptyUsernameAndSubscription", func(t *testing.T) {
		ctx := context.Background()
		svc, _ := createTestService(t)

		_, err := svc.BulkRevokeAPIKeys(ctx, "", "", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at least one of username or subscription is required")
	})
}

// TestBulkRevokeAPIKeys_ThenValidateAll verifies that after bulk revoking,
// all previously valid keys are rejected by ValidateAPIKey.
func TestBulkRevokeAPIKeys_ThenValidateAll(t *testing.T) {
	ctx := context.Background()
	svc, store := createTestService(t)

	// Create 3 keys, keep their plaintext for validation
	plainKeys := make([]string, 3)
	for i := range 3 {
		plain, hash := createTestAPIKey(t)
		plainKeys[i] = plain
		id := "bulk-validate-" + string(rune('a'+i))
		require.NoError(t, store.AddKey(ctx, "carol", id, hash, "Key "+id, "", []string{"users"}, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{}))
	}

	// Bulk revoke all of carol's keys
	count, err := svc.BulkRevokeAPIKeys(ctx, "carol", "", "", false)
	require.NoError(t, err)
	assert.Equal(t, 3, count)

	// Validate each key — all should be rejected
	for i, plain := range plainKeys {
		result, err := svc.ValidateAPIKey(ctx, plain)
		require.NoError(t, err)
		assert.False(t, result.Valid, "key %d should be invalid after bulk revoke", i)
		assert.Equal(t, "key revoked or expired", result.Reason)
	}
}

// ============================================================
// MAX EXPIRATION VALIDATION TESTS
// ============================================================

func TestCreateAPIKey_MaxExpirationLimit(t *testing.T) {
	ctx := context.Background()

	t.Run("WithinLimit", func(t *testing.T) {
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			APIKeyMaxExpirationDays: 30, // 30 days max
		}
		svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

		// Request 7 days - should succeed
		expiresIn := 7 * 24 * time.Hour
		result, err := svc.CreateAPIKey(ctx, "alice", []string{"users"}, "Test Key", "", &expiresIn, false, "", "", nil, api_keys.KeyOrigin{})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.NotEmpty(t, result.Key)
	})

	t.Run("ExceedsLimit", func(t *testing.T) {
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			APIKeyMaxExpirationDays: 30, // 30 days max
		}
		svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

		// Request 60 days - should fail
		expiresIn := 60 * 24 * time.Hour
		result, err := svc.CreateAPIKey(ctx, "alice", []string{"users"}, "Test Key", "", &expiresIn, false, "", "", nil, api_keys.KeyOrigin{})

		require.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "exceeds maximum allowed")
		assert.Contains(t, err.Error(), "30 days")
	})

	t.Run("ExactlyAtLimit", func(t *testing.T) {
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			APIKeyMaxExpirationDays: 30, // 30 days max
		}
		svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

		// Request exactly 30 days - should succeed
		expiresIn := 30 * 24 * time.Hour
		result, err := svc.CreateAPIKey(ctx, "alice", []string{"users"}, "Test Key", "", &expiresIn, false, "", "", nil, api_keys.KeyOrigin{})

		require.NoError(t, err)
		require.NotNil(t, result)
	})

	t.Run("NoExpirationRequested", func(t *testing.T) {
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			APIKeyMaxExpirationDays: 30, // 30 days max
		}
		svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

		// No expiration requested - should default to APIKeyMaxExpirationDays (30 days)
		result, err := svc.CreateAPIKey(ctx, "alice", []string{"users"}, "Test Key", "", nil, false, "", "", nil, api_keys.KeyOrigin{})

		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.ExpiresAt, "should default to max expiration when not provided")
	})

	// Regression test for CWE-613: ensure default max is enforced when config is nil/zero
	t.Run("DefaultConfigEnforcesMaxExpiration", func(t *testing.T) {
		store := api_keys.NewMockStore()
		// nil config or zero APIKeyMaxExpirationDays should fall back to DefaultAPIKeyMaxExpirationDays (90 days)
		svc := api_keys.NewServiceWithLogger(store, nil, serviceTestSubSelector{}, logger.Development())

		// Request 365 days - should fail because default max is 90 days
		expiresIn := 365 * 24 * time.Hour
		result, err := svc.CreateAPIKey(ctx, "alice", []string{"users"}, "Test Key", "", &expiresIn, false, "", "", nil, api_keys.KeyOrigin{})

		require.Error(t, err, "should reject expiration exceeding default max (90 days)")
		assert.Nil(t, result)
		require.ErrorIs(t, err, api_keys.ErrExpirationExceedsMax)
		assert.Contains(t, err.Error(), fmt.Sprintf("%d days", constant.DefaultAPIKeyMaxExpirationDays))
	})

	t.Run("ZeroConfigEnforcesDefaultMax", func(t *testing.T) {
		store := api_keys.NewMockStore()
		// Config with APIKeyMaxExpirationDays=0 should fall back to default
		cfg := &config.Config{
			APIKeyMaxExpirationDays: 0,
		}
		svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

		// Request 365 days - should fail because default max is 90 days
		expiresIn := 365 * 24 * time.Hour
		result, err := svc.CreateAPIKey(ctx, "alice", []string{"users"}, "Test Key", "", &expiresIn, false, "", "", nil, api_keys.KeyOrigin{})

		require.Error(t, err, "should reject expiration exceeding default max (90 days)")
		assert.Nil(t, result)
		require.ErrorIs(t, err, api_keys.ErrExpirationExceedsMax)
	})
}

// ============================================================
// EPHEMERAL KEY EXPIRATION TESTS
// ============================================================

// assertExpirationWithinTolerance verifies that expiresAt is within tolerance of expectedDuration from now.
func assertExpirationWithinTolerance(t *testing.T, expiresAtStr string, expectedDuration time.Duration, now time.Time) {
	t.Helper()
	expiresAt, err := time.Parse(time.RFC3339, expiresAtStr)
	require.NoError(t, err)

	expectedExpiry := now.Add(expectedDuration)
	diff := expiresAt.Sub(expectedExpiry).Abs()
	assert.LessOrEqual(t, diff, 5*time.Second,
		"expiration should be ~%v from now, got diff: %v", expectedDuration, diff)
}

func TestEphemeralKeyExpiration(t *testing.T) {
	ctx := context.Background()

	t.Run("DefaultExpirationIsOneHour", func(t *testing.T) {
		svc := api_keys.NewServiceWithLogger(api_keys.NewMockStore(), &config.Config{}, serviceTestSubSelector{}, logger.Development())
		now := time.Now().UTC()

		result, err := svc.CreateAPIKey(ctx, "user", []string{"users"}, "ephemeral-test", "", nil, true, "", "", nil, api_keys.KeyOrigin{})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.True(t, result.Ephemeral)
		require.NotNil(t, result.ExpiresAt)
		assertExpirationWithinTolerance(t, *result.ExpiresAt, 1*time.Hour, now)
	})

	t.Run("CustomExpirationWithinLimit", func(t *testing.T) {
		svc := api_keys.NewServiceWithLogger(api_keys.NewMockStore(), &config.Config{}, serviceTestSubSelector{}, logger.Development())
		expiresIn := 30 * time.Minute
		now := time.Now().UTC()

		result, err := svc.CreateAPIKey(ctx, "user", []string{"users"}, "short-lived", "", &expiresIn, true, "", "", nil, api_keys.KeyOrigin{})

		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.ExpiresAt)
		assertExpirationWithinTolerance(t, *result.ExpiresAt, 30*time.Minute, now)
	})

	t.Run("ExactlyOneHour", func(t *testing.T) {
		svc := api_keys.NewServiceWithLogger(api_keys.NewMockStore(), &config.Config{}, serviceTestSubSelector{}, logger.Development())
		expiresIn := 1 * time.Hour

		result, err := svc.CreateAPIKey(ctx, "user", []string{"users"}, "exactly-one-hour", "", &expiresIn, true, "", "", nil, api_keys.KeyOrigin{})

		require.NoError(t, err)
		require.NotNil(t, result)
		assert.True(t, result.Ephemeral)
	})

	// Table-driven tests for invalid expiration cases
	invalidExpirationTests := []struct {
		name        string
		expiresIn   time.Duration
		expectedErr error
		errContains string
	}{
		{
			name:        "ExceedsOneHourLimit",
			expiresIn:   2 * time.Hour,
			expectedErr: api_keys.ErrExpirationExceedsMax,
			errContains: "cannot exceed 1h0m0s",
		},
		{
			name:        "ZeroExpiration",
			expiresIn:   0,
			expectedErr: api_keys.ErrExpirationNotPositive,
			errContains: "must be positive",
		},
		{
			name:        "NegativeExpiration",
			expiresIn:   -1 * time.Hour,
			expectedErr: api_keys.ErrExpirationNotPositive,
			errContains: "must be positive",
		},
	}

	for _, tt := range invalidExpirationTests {
		t.Run(tt.name, func(t *testing.T) {
			svc := api_keys.NewServiceWithLogger(api_keys.NewMockStore(), &config.Config{}, serviceTestSubSelector{}, logger.Development())
			expiresIn := tt.expiresIn

			result, err := svc.CreateAPIKey(ctx, "user", []string{"users"}, "test-key", "", &expiresIn, true, "", "", nil, api_keys.KeyOrigin{})

			require.Error(t, err)
			assert.Nil(t, result)
			require.ErrorIs(t, err, tt.expectedErr)
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

// subSelectorStub implements api_keys.SubscriptionSelector for CreateAPIKey subscription tests.
type subSelectorStub struct {
	selectErr          error
	highestPriorityErr error
	// highestName is returned by SelectHighestPriority on success; empty defaults to "from-priority".
	highestName string
	// identityID and namespace are returned when set to exercise identity-aware minting.
	identityID string
	namespace  string
	// lookupIdentityID overrides the identity returned by local status lookup.
	lookupIdentityID string
	lookupErr        error
}

func (s subSelectorStub) Select(_ []string, _ string, requested string, _ string) (*subscription.SelectResponse, error) {
	if s.selectErr != nil {
		return nil, s.selectErr
	}
	return &subscription.SelectResponse{Name: requested, Phase: "Active", SubscriptionIdentityID: s.identityID, Namespace: s.namespace}, nil
}

func (s subSelectorStub) SelectHighestPriority(_ []string, _ string) (*subscription.SelectResponse, error) {
	if s.highestPriorityErr != nil {
		return nil, s.highestPriorityErr
	}
	name := s.highestName
	if name == "" {
		name = "from-priority"
	}
	return &subscription.SelectResponse{Name: name, Phase: "Active", SubscriptionIdentityID: s.identityID, Namespace: s.namespace}, nil
}

func (s subSelectorStub) LookupSubscription(namespace, name string) (*subscription.SelectResponse, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	identityID := s.lookupIdentityID
	if identityID == "" {
		identityID = s.identityID
	}
	return &subscription.SelectResponse{Name: name, Namespace: namespace, Phase: "Active", SubscriptionIdentityID: identityID}, nil
}

func TestCreateAPIKey_Subscription(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{}
	user := "u"
	groups := []string{"g"}

	t.Run("stores_explicit_subscription_name", func(t *testing.T) {
		store := api_keys.NewMockStore()
		svc := api_keys.NewServiceWithLogger(store, cfg, subSelectorStub{}, logger.Development())

		result, err := svc.CreateAPIKey(ctx, user, groups, "key", "", nil, false, "team-a", "", nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
		require.Equal(t, "team-a", result.Subscription)

		meta, err := store.Get(ctx, result.ID)
		require.NoError(t, err)
		require.Equal(t, "team-a", meta.Subscription)
	})

	t.Run("defaults_to_highest_priority_when_omitted", func(t *testing.T) {
		store := api_keys.NewMockStore()
		svc := api_keys.NewServiceWithLogger(store, cfg, subSelectorStub{}, logger.Development())

		result, err := svc.CreateAPIKey(ctx, user, groups, "key", "", nil, false, "", "", nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
		require.Equal(t, "from-priority", result.Subscription)
	})
}

func TestCreateAPIKey_MigrateSubscriptionIdentity(t *testing.T) {
	ctx := context.Background()
	user := "u"
	groups := []string{"g"}

	t.Run("migrate_mode_binds_subscription_identity", func(t *testing.T) {
		identityID := "6a44ab55-2aa3-47c7-a7e8-80fd58d82fc8"
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			SubscriptionIdentityMode:             config.SubscriptionIdentityModeMigrate,
			SubscriptionObservationMaxAgeSeconds: 180,
		}
		selector := subSelectorStub{identityID: identityID, namespace: "test-ns"}
		svc := api_keys.NewServiceWithLogger(store, cfg, selector, logger.Development())

		result, err := svc.CreateAPIKey(ctx, user, groups, "migrate-key", "", nil, false, "identity-sub", "", nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
		require.Equal(t, identityID, result.SubscriptionIdentityID)

		meta, err := store.Get(ctx, result.ID)
		require.NoError(t, err)
		assert.Equal(t, identityID, meta.SubscriptionIdentityID)
		assert.Equal(t, "test-ns", meta.SubscriptionNamespace)
	})

	t.Run("migrate_mode_allows_unbound_legacy_key", func(t *testing.T) {
		identityID := "6a44ab55-2aa3-47c7-a7e8-80fd58d82fc8"
		store := api_keys.NewMockStore()
		cfg := &config.Config{}
		selector := subSelectorStub{identityID: identityID, namespace: "test-ns"}
		svc := api_keys.NewServiceWithLogger(store, cfg, selector, logger.Development())

		result, err := svc.CreateAPIKey(ctx, user, groups, "legacy-key", "", nil, false, "identity-sub", "", nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
		cfg.SubscriptionIdentityMode = config.SubscriptionIdentityModeMigrate

		validation, err := svc.ValidateAPIKey(ctx, result.Key)
		require.NoError(t, err)
		assert.True(t, validation.Valid)
	})

	t.Run("migrate_mode_rejects_bound_identity_mismatch", func(t *testing.T) {
		identityID := "0b6fe901-7b52-4a78-9cbf-e398728ef67e"
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			SubscriptionIdentityMode:             config.SubscriptionIdentityModeMigrate,
			SubscriptionObservationMaxAgeSeconds: 180,
		}
		selector := subSelectorStub{
			identityID:       identityID,
			namespace:        "test-ns",
			lookupIdentityID: "6a44ab55-2aa3-47c7-a7e8-80fd58d82fc8",
		}
		svc := api_keys.NewServiceWithLogger(store, cfg, selector, logger.Development())

		result, err := svc.CreateAPIKey(ctx, user, groups, "migrate-mismatch-key", "", nil, false, "identity-sub", "", nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
		validation, err := svc.ValidateAPIKey(ctx, result.Key)
		require.NoError(t, err)
		assert.False(t, validation.Valid)
		assert.Equal(t, "key subscription identity does not match local subscription", validation.Reason)
	})
}

func TestCreateAPIKey_StrictSubscriptionIdentity(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{}
	user := "u"
	groups := []string{"g"}

	t.Run("strict_mode_binds_subscription_identity", func(t *testing.T) {
		identityID := "0b6fe901-7b52-4a78-9cbf-e398728ef67e"
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			SubscriptionIdentityMode:             config.SubscriptionIdentityModeStrict,
			SubscriptionObservationMaxAgeSeconds: 180,
		}
		selector := subSelectorStub{identityID: identityID, namespace: "test-ns"}
		svc := api_keys.NewServiceWithLogger(store, cfg, selector, logger.Development())

		origin := api_keys.KeyOrigin{DisplayName: "Alice", Issuer: "https://keycloak.example.com/realms/test"}
		result, err := svc.CreateAPIKey(ctx, user, groups, "identity-key", "", nil, false, "identity-sub", "", nil, origin)
		require.NoError(t, err)
		require.Equal(t, identityID, result.SubscriptionIdentityID)

		meta, err := store.Get(ctx, result.ID)
		require.NoError(t, err)
		assert.Equal(t, identityID, meta.SubscriptionIdentityID)
		assert.Equal(t, "test-ns", meta.SubscriptionNamespace)
		assert.Equal(t, origin.DisplayName, meta.DisplayName)
		assert.Equal(t, origin.Issuer, meta.Issuer)

		validation, err := svc.ValidateAPIKey(ctx, result.Key)
		require.NoError(t, err)
		assert.True(t, validation.Valid)
		assert.Equal(t, identityID, validation.SubscriptionIdentityID)
		assert.Equal(t, "test-ns", validation.SubscriptionNamespace)
	})

	t.Run("strict_mode_rejects_unresolved_identity", func(t *testing.T) {
		store := api_keys.NewMockStore()
		cfg := &config.Config{SubscriptionIdentityMode: config.SubscriptionIdentityModeStrict}
		svc := api_keys.NewServiceWithLogger(store, cfg, subSelectorStub{}, logger.Development())

		result, err := svc.CreateAPIKey(ctx, user, groups, "unresolved-key", "", nil, false, "team-a", "", nil, api_keys.KeyOrigin{})
		require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityRequired)
		assert.Nil(t, result)
	})

	t.Run("strict_mode_rejects_local_identity_mismatch", func(t *testing.T) {
		identityID := "0b6fe901-7b52-4a78-9cbf-e398728ef67e"
		store := api_keys.NewMockStore()
		cfg := &config.Config{
			SubscriptionIdentityMode:             config.SubscriptionIdentityModeStrict,
			SubscriptionObservationMaxAgeSeconds: 180,
		}
		selector := subSelectorStub{
			identityID:       identityID,
			namespace:        "test-ns",
			lookupIdentityID: "6a44ab55-2aa3-47c7-a7e8-80fd58d82fc8",
		}
		svc := api_keys.NewServiceWithLogger(store, cfg, selector, logger.Development())

		result, err := svc.CreateAPIKey(ctx, user, groups, "mismatch-key", "", nil, false, "identity-sub", "", nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
		validation, err := svc.ValidateAPIKey(ctx, result.Key)
		require.NoError(t, err)
		assert.False(t, validation.Valid)
		assert.Equal(t, "key subscription identity does not match local subscription", validation.Reason)
	})

	t.Run("strict_mode_returns_local_lookup_errors", func(t *testing.T) {
		identityID := "0b6fe901-7b52-4a78-9cbf-e398728ef67e"
		store := api_keys.NewMockStore()
		cfg := &config.Config{SubscriptionIdentityMode: config.SubscriptionIdentityModeStrict}
		lookupErr := errors.New("local subscription cache unavailable")
		svc := api_keys.NewServiceWithLogger(
			store,
			cfg,
			subSelectorStub{identityID: identityID, namespace: "test-ns", lookupErr: lookupErr},
			logger.Development(),
		)

		result, err := svc.CreateAPIKey(ctx, user, groups, "lookup-error-key", "", nil, false, "identity-sub", "", nil, api_keys.KeyOrigin{})
		require.NoError(t, err)
		validation, err := svc.ValidateAPIKey(ctx, result.Key)
		require.ErrorIs(t, err, lookupErr)
		assert.Nil(t, validation)
	})

	t.Run("selector_errors_do_not_persist_key", func(t *testing.T) {
		errTests := []struct {
			name      string
			stub      subSelectorStub
			requested string
			assertErr func(*testing.T, error)
		}{
			{
				name: "subscription_not_found",
				stub: subSelectorStub{
					selectErr: &subscription.SubscriptionNotFoundError{Subscription: "missing-sub"},
				},
				requested: "missing-sub",
				assertErr: func(t *testing.T, err error) {
					t.Helper()
					var target *subscription.SubscriptionNotFoundError
					require.ErrorAs(t, err, &target)
				},
			},
			{
				name: "subscription_access_denied",
				stub: subSelectorStub{
					selectErr: &subscription.AccessDeniedError{Subscription: "denied-sub"},
				},
				requested: "denied-sub",
				assertErr: func(t *testing.T, err error) {
					t.Helper()
					var target *subscription.AccessDeniedError
					require.ErrorAs(t, err, &target)
				},
			},
			{
				name: "no_accessible_subscription",
				stub: subSelectorStub{
					highestPriorityErr: &subscription.NoSubscriptionError{},
				},
				requested: "",
				assertErr: func(t *testing.T, err error) {
					t.Helper()
					var target *subscription.NoSubscriptionError
					require.ErrorAs(t, err, &target)
				},
			},
		}

		for _, tt := range errTests {
			t.Run(tt.name, func(t *testing.T) {
				store := api_keys.NewMockStore()
				svc := api_keys.NewServiceWithLogger(store, cfg, tt.stub, logger.Development())

				result, err := svc.CreateAPIKey(ctx, user, groups, "key", "", nil, false, tt.requested, "", nil, api_keys.KeyOrigin{})
				require.Error(t, err)
				require.Nil(t, result)
				tt.assertErr(t, err)

				res, sErr := store.Search(ctx, user, "", &api_keys.SearchFilters{}, &api_keys.SortParams{By: api_keys.DefaultSortBy, Order: api_keys.DefaultSortOrder},
					&api_keys.PaginationParams{Limit: 10, Offset: 0})
				require.NoError(t, sErr)
				assert.Empty(t, res.Keys)
			})
		}
	})
}

func TestRevokeSubscriptionAPIKeysStrictModeRejectsNameBasedCleanup(t *testing.T) {
	ctx := context.Background()
	store := api_keys.NewMockStore()
	cfg := &config.Config{
		TenantName:               "test-tenant",
		SubscriptionIdentityMode: config.SubscriptionIdentityModeStrict,
	}
	svc := api_keys.NewServiceWithLogger(store, cfg, subSelectorStub{}, logger.Development())

	count, err := svc.RevokeSubscriptionAPIKeys(ctx, "test-tenant", "team-a")
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityRequired)
	assert.Zero(t, count)
}

func TestRevokeSubscriptionAPIKeysMigrateModeOnlyRevokesUnboundKeys(t *testing.T) {
	ctx := context.Background()
	store := api_keys.NewMockStore()
	cfg := &config.Config{
		TenantName:               "test-tenant",
		SubscriptionIdentityMode: config.SubscriptionIdentityModeMigrate,
	}
	svc := api_keys.NewServiceWithLogger(store, cfg, subSelectorStub{}, logger.Development())

	require.NoError(t, store.AddKey(
		ctx, "alice", "unbound-key", "unbound-key-hash", "Unbound", "", nil, "team-a", "test-tenant", nil, false, nil, api_keys.KeyOrigin{},
	))
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", "bound-key", "bound-key-hash", "Bound", "", nil,
		"team-a", "identity-id", "subscriptions", "test-tenant", nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	count, err := svc.RevokeSubscriptionAPIKeys(ctx, "test-tenant", "team-a")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	unbound, err := store.Get(ctx, "unbound-key")
	require.NoError(t, err)
	assert.Equal(t, api_keys.StatusRevoked, unbound.Status)

	bound, err := store.Get(ctx, "bound-key")
	require.NoError(t, err)
	assert.Equal(t, api_keys.StatusActive, bound.Status)
}

// ============================================================
// CLEANUP EXPIRED EPHEMERAL KEYS TESTS
// ============================================================

func TestCleanupExpiredEphemeral(t *testing.T) {
	ctx := context.Background()

	t.Run("DeletesExpiredEphemeralKeys", func(t *testing.T) {
		svc, store := createTestService(t)

		// Add active regular key
		err := store.AddKey(ctx, "alice", "regular-1", "hash-1", "Regular", "", nil, "default-sub", "", nil, false, nil, api_keys.KeyOrigin{})
		require.NoError(t, err)

		// Add expired ephemeral key
		pastExpiry := time.Now().Add(-1 * time.Hour)
		err = store.AddKey(ctx, "alice", "ephemeral-1", "hash-2", "Ephemeral", "", nil, "default-sub", "", &pastExpiry, true, nil, api_keys.KeyOrigin{})
		require.NoError(t, err)

		count, err := svc.CleanupExpiredEphemeral(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(1), count)

		// Ephemeral key should be gone
		_, err = store.Get(ctx, "ephemeral-1")
		require.ErrorIs(t, err, api_keys.ErrKeyNotFound)

		// Regular key should still exist
		_, err = store.Get(ctx, "regular-1")
		require.NoError(t, err)
	})

	t.Run("ReturnsZeroWhenNoExpiredKeys", func(t *testing.T) {
		svc, _ := createTestService(t)

		count, err := svc.CleanupExpiredEphemeral(ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(0), count)
	})
}

// ============================================================
// TEST HELPERS
// ============================================================

// createTestAPIKey generates a valid API key and its hash for testing.
func createTestAPIKey(t *testing.T) (string, string) {
	t.Helper()
	plainKey, hash, _, err := api_keys.GenerateAPIKey()
	require.NoError(t, err)
	return plainKey, hash
}

func TestCreateAPIKey_ValidatesSubscriptionPhase(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{}
	user := "testuser"
	groups := []string{"g1"}

	tests := []struct {
		name        string
		phase       string
		deleting    bool
		expectError bool
		errorMsg    string
	}{
		{
			name:        "rejects Failed subscription (prevents key spam)",
			phase:       "Failed",
			deleting:    false,
			expectError: true,
			errorMsg:    "Failed phase",
		},
		{
			name:        "allows Pending subscription (enforcement at inference time)",
			phase:       "Pending",
			deleting:    false,
			expectError: false,
		},
		{
			name:        "allows Degraded subscription (enforcement at inference time)",
			phase:       "Degraded",
			deleting:    false,
			expectError: false,
		},
		{
			name:        "rejects unreconciled subscription (empty phase)",
			phase:       "",
			deleting:    false,
			expectError: true,
			errorMsg:    "unreconciled",
		},
		{
			name:        "allows Active subscription",
			phase:       "Active",
			deleting:    false,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock selector that returns subscription with specific health status
			selector := &mockHealthSelector{
				phase:    tt.phase,
				deleting: tt.deleting,
			}

			store := api_keys.NewMockStore()
			svc := api_keys.NewServiceWithLogger(store, cfg, selector, logger.Development())

			_, err := svc.CreateAPIKey(ctx, user, groups, "test-key", "", nil, false, "test-sub", "", nil, api_keys.KeyOrigin{})

			if tt.expectError {
				require.Error(t, err, "Expected error for %s", tt.name)
				var modelErr *subscription.ModelUnhealthyError
				require.ErrorAs(t, err, &modelErr, "Expected ModelUnhealthyError")
				require.Contains(t, modelErr.Message, tt.errorMsg, "Error message should contain: %s", tt.errorMsg)
			} else {
				require.NoError(t, err, "Expected no error for %s", tt.name)
			}
		})
	}
}

// ============================================================
// GET MAX EXPIRATION DAYS TESTS (NIL SAFETY)
// ============================================================

func TestGetMaxExpirationDays_NilConfig(t *testing.T) {
	// Service with nil config should not panic and should return default
	store := api_keys.NewMockStore()
	svc := api_keys.NewServiceWithLogger(store, nil, serviceTestSubSelector{}, logger.Development())

	result := svc.GetMaxExpirationDays()

	assert.Equal(t, constant.DefaultAPIKeyMaxExpirationDays, result, "Should return default when config is nil")
}

func TestGetMaxExpirationDays_ZeroValue(t *testing.T) {
	// Config with zero APIKeyMaxExpirationDays should return default
	store := api_keys.NewMockStore()
	cfg := &config.Config{APIKeyMaxExpirationDays: 0}
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	result := svc.GetMaxExpirationDays()

	assert.Equal(t, constant.DefaultAPIKeyMaxExpirationDays, result, "Should return default when config value is 0")
}

func TestGetMaxExpirationDays_CustomValue(t *testing.T) {
	// Config with custom value should return that value
	store := api_keys.NewMockStore()
	cfg := &config.Config{APIKeyMaxExpirationDays: 30}
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	result := svc.GetMaxExpirationDays()

	assert.Equal(t, 30, result, "Should return custom config value")
}

func TestGetMaxExpirationDays_NegativeValue(t *testing.T) {
	// Config with negative value should return default (treated as invalid)
	store := api_keys.NewMockStore()
	cfg := &config.Config{APIKeyMaxExpirationDays: -10}
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	result := svc.GetMaxExpirationDays()

	assert.Equal(t, constant.DefaultAPIKeyMaxExpirationDays, result, "Should return default when config value is negative")
}

func TestGetMaxExpirationDays_UsedByCreateAPIKey(t *testing.T) {
	// Verify that CreateAPIKey uses GetMaxExpirationDays (integration test)
	ctx := context.Background()
	store := api_keys.NewMockStore()

	// Test with custom max expiration days
	cfg := &config.Config{APIKeyMaxExpirationDays: 15}
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	// Try to create a key that exceeds the custom limit (should fail)
	expiresIn := 20 * 24 * time.Hour // 20 days
	_, err := svc.CreateAPIKey(ctx, "alice", []string{}, "Test Key", "", &expiresIn, false, "", "", nil, api_keys.KeyOrigin{})

	require.Error(t, err, "Should reject expiration exceeding custom max")
	assert.Contains(t, err.Error(), "exceeds maximum allowed (15 days)", "Error should reference custom max from GetMaxExpirationDays")

	// Create a key within the custom limit (should succeed)
	expiresIn = 10 * 24 * time.Hour // 10 days
	resp, err := svc.CreateAPIKey(ctx, "alice", []string{}, "Test Key", "", &expiresIn, false, "", "", nil, api_keys.KeyOrigin{})

	require.NoError(t, err, "Should accept expiration within custom max")
	assert.NotNil(t, resp)
}

// mockHealthSelector implements SubscriptionSelector for health testing.
type mockHealthSelector struct {
	phase    string
	deleting bool
}

func (m *mockHealthSelector) Select(_ []string, _ string, _ string, _ string) (*subscription.SelectResponse, error) {
	// Simulate health validation that real selector does for API key creation
	// API key creation path blocks Failed and unreconciled (empty phase)
	if m.phase == "" {
		return nil, &subscription.ModelUnhealthyError{
			Subscription: "test-sub",
			Phase:        "",
			Reason:       "SubscriptionNotReady",
			Message:      "subscription is unreconciled (no Ready condition)",
		}
	}
	if m.phase == "Failed" {
		return nil, &subscription.ModelUnhealthyError{
			Subscription: "test-sub",
			Phase:        "Failed",
			Reason:       "SubscriptionNotReady",
			Message:      "subscription is in Failed phase (cannot create API keys)",
		}
	}

	resp := &subscription.SelectResponse{
		Name:  "test-sub",
		Phase: m.phase,
	}
	if m.deleting {
		resp.DeletionTimestamp = "2026-04-08T12:00:00Z"
	}
	return resp, nil
}

func (m *mockHealthSelector) SelectHighestPriority(_ []string, _ string) (*subscription.SelectResponse, error) {
	return m.Select(nil, "", "", "")
}

func (m *mockHealthSelector) LookupSubscription(_, _ string) (*subscription.SelectResponse, error) {
	return m.Select(nil, "", "", "")
}

func TestCreateAPIKey_GroupNameValidation(t *testing.T) {
	ctx := context.Background()
	store := api_keys.NewMockStore()
	cfg := &config.Config{}
	svc := api_keys.NewServiceWithLogger(store, cfg, serviceTestSubSelector{}, logger.Development())

	// Canonical MaaS group-name examples — keep in sync with
	// maas-controller/pkg/groupname/groupname_test.go.
	validGroups := [][]string{
		{"system:authenticated"},
		{"my-group"},
		{"group with spaces"},
		{"group.with.dots"},
		{"group_with_underscores"},
		{"GROUP123"},
		{"a:b:c"},
		{"mix-of_all.types:123"},
		{"IAM#AccessGroupId-123"},
		{"a#b"},
		{"/Engineering"},      // Keycloak full-path style
		{"dev/team-a"},        // path-style group (Entra ID, Okta, GitHub org/team)
		{"a/b/c:d.e_f-g h i"}, // every allowed character class together
	}

	for _, groups := range validGroups {
		t.Run("valid_"+groups[0], func(t *testing.T) {
			_, err := svc.CreateAPIKey(ctx, "user", groups, "test-key", "", nil, false, "", "tenant", nil, api_keys.KeyOrigin{})
			require.NoError(t, err, "group %q should be valid", groups[0])
		})
	}

	invalidGroups := []struct {
		group  string
		reason string
	}{
		{`group"with"quotes`, "double quotes"},
		{`group\with\backslash`, "backslashes"},
		{"group\nwith\nnewline", "newlines"},
		{"group\twith\ttab", "tabs"},
		{"group;with;semicolon", "semicolons"},
		{"group,with,comma", "commas"},
		{"group[with]brackets", "brackets"},
		{"group{with}braces", "braces"},
		{"group(with)parens", "parentheses"},
		{"group=with=equals", "equals"},
		{"group$with$dollar", "dollar signs"},
		{"group@with@at", "at signs"},
		{"group%with%percent", "percent signs"},
	}

	for _, tc := range invalidGroups {
		t.Run("invalid_"+tc.reason, func(t *testing.T) {
			_, err := svc.CreateAPIKey(ctx, "user", []string{tc.group}, "test-key", "", nil, false, "", "tenant", nil, api_keys.KeyOrigin{})
			require.Error(t, err, "group with %s should be rejected", tc.reason)
			assert.Contains(t, err.Error(), "invalid characters", "error should mention invalid characters")
			// ErrInvalidGroupName must wrap the error so the HTTP handler
			// maps it to 400 instead of a generic 500.
			assert.ErrorIs(t, err, api_keys.ErrInvalidGroupName, "validation errors must wrap ErrInvalidGroupName")
		})
	}
}

func TestCreateAPIKey_PreservesSystemAuthenticated(t *testing.T) {
	ctx := context.Background()
	store := api_keys.NewMockStore()
	selector := &recordingSubSelector{}
	svc := api_keys.NewServiceWithLogger(store, &config.Config{}, selector, logger.Development())

	result, err := svc.CreateAPIKey(
		ctx, "user", []string{"team-a", "system:authenticated"}, "test-key", "", nil, false, "public", "tenant", nil, api_keys.KeyOrigin{},
	)
	require.NoError(t, err)

	metadata, err := store.Get(ctx, result.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"team-a", "system:authenticated"}, metadata.Groups)
	assert.Equal(t, []string{"team-a", "system:authenticated"}, selector.groups)
}

type recordingSubSelector struct {
	groups []string
}

func (selector *recordingSubSelector) Select(groups []string, _ string, requested string, _ string) (*subscription.SelectResponse, error) {
	selector.groups = append([]string(nil), groups...)
	if requested != "" {
		return &subscription.SelectResponse{Name: requested, Phase: "Active"}, nil
	}
	return &subscription.SelectResponse{Name: "default-sub", Phase: "Active"}, nil
}

func (selector *recordingSubSelector) SelectHighestPriority(_ []string, _ string) (*subscription.SelectResponse, error) {
	return &subscription.SelectResponse{Name: "default-sub", Phase: "Active"}, nil
}

func (selector *recordingSubSelector) LookupSubscription(namespace, name string) (*subscription.SelectResponse, error) {
	return &subscription.SelectResponse{Name: name, Namespace: namespace, Phase: "Active"}, nil
}

func TestCreateAPIKey_StoresOrigin(t *testing.T) {
	const issuer = "https://keycloak.example.com/realms/test"
	for name, tc := range map[string]struct {
		displayName string
		want        string
	}{
		"name":          {displayName: "Alice Łąka", want: "Alice Łąka"},
		"no name":       {},
		"spaces around": {displayName: "  Alice  ", want: "Alice"},
		// The last control character is U+0085, two bytes in UTF-8.
		"control characters":      {displayName: "Ali\x00ce\r\n\xc2\x85Lead", want: "AliceLead"},
		"not UTF-8":               {displayName: "Ali\xffce", want: "Alice"},
		"nothing left":            {displayName: "\x00\t", want: ""},
		"as long as allowed":      {displayName: strings.Repeat("Ł", 256), want: strings.Repeat("Ł", 256)},
		"one character too long":  {displayName: strings.Repeat("Ł", 257), want: strings.Repeat("Ł", 256)},
		"cut in front of a space": {displayName: strings.Repeat("a", 255) + " Lead", want: strings.Repeat("a", 255)},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			svc := api_keys.NewServiceWithLogger(api_keys.NewMockStore(), &config.Config{}, serviceTestSubSelector{}, logger.Development())

			result, err := svc.CreateAPIKey(ctx, "user-1", []string{"users"}, "key", "", nil, false, "", "test-tenant", nil,
				api_keys.KeyOrigin{DisplayName: tc.displayName, Issuer: issuer})

			require.NoError(t, err)
			key, err := svc.GetAPIKey(ctx, result.ID)
			require.NoError(t, err)
			assert.Equal(t, "user-1", key.Username)
			assert.Equal(t, tc.want, key.DisplayName)
			assert.Equal(t, issuer, key.Issuer)
		})
	}
}
