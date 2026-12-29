//go:build integration

package api_keys_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

// TestPostgresStore_LabelsRoundTrip tests storing and retrieving labels.
func TestPostgresStore_LabelsRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	store := setupTestPostgresStore(t)
	defer store.Close()

	labels := map[string]string{
		"cmdb_id":     "AST123456",
		"cost_center": "CC-DATA-001",
		"environment": "production",
	}

	keyID := uuid.New().String()
	err := store.AddKey(ctx, "alice", keyID, "hash123",
		"test-key", "test description", []string{"group1"},
		"subscription1", "test-tenant", nil, false, labels, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Retrieve and verify labels
	key, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Equal(t, labels, key.Labels)
}

// TestPostgresStore_SearchByLabels tests JSONB containment queries.
func TestPostgresStore_SearchByLabels(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	store := setupTestPostgresStore(t)
	defer store.Close()

	// Insert keys with different labels
	labels1 := map[string]string{"cmdb_id": "AST123", "env": "prod"}
	labels2 := map[string]string{"cmdb_id": "AST456", "env": "dev"}
	labels3 := map[string]string{"cost_center": "CC-001"}

	require.NoError(t, store.AddKey(ctx, "alice", uuid.New().String(), "hash1",
		"key1", "", []string{}, "sub1", "test-tenant", nil, false, labels1, api_keys.KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "alice", uuid.New().String(), "hash2",
		"key2", "", []string{}, "sub1", "test-tenant", nil, false, labels2, api_keys.KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "alice", uuid.New().String(), "hash3",
		"key3", "", []string{}, "sub1", "test-tenant", nil, false, labels3, api_keys.KeyOrigin{}))

	// Search by exact match
	result, err := store.Search(ctx, "alice", "test-tenant",
		&api_keys.SearchFilters{LabelsContain: map[string]string{"cmdb_id": "AST123"}},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0})

	require.NoError(t, err)
	assert.Len(t, result.Keys, 1)
	assert.Equal(t, "AST123", result.Keys[0].Labels["cmdb_id"])

	// Search by partial match (JSONB @> supports subset matching)
	result, err = store.Search(ctx, "alice", "test-tenant",
		&api_keys.SearchFilters{LabelsContain: map[string]string{"env": "prod"}},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0})

	require.NoError(t, err)
	assert.Len(t, result.Keys, 1)
	assert.Equal(t, "prod", result.Keys[0].Labels["env"])
}

// TestPostgresStore_KeyOrigin tests storing the origin of a key and filtering by it.
func TestPostgresStore_KeyOrigin(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := t.Context()
	store := setupTestPostgresStore(t)
	defer store.Close()

	user := "origin-" + uuid.New().String()
	origins := map[string]api_keys.KeyOrigin{
		"sub":  {DisplayName: "Alice Łąka", Issuer: "https://keycloak.example.com/realms/test"},
		"name": {DisplayName: "Alice Łąka"},
	}
	for format, origin := range origins {
		require.NoError(t, store.AddKey(ctx, user, uuid.New().String(), uuid.New().String(),
			format, "", []string{"group1"}, "subscription1", "test-tenant", nil, false, nil, origin))
	}

	for format, origin := range origins {
		result, err := store.Search(ctx, user, "test-tenant",
			&api_keys.SearchFilters{IdentityFormat: &format},
			&api_keys.SortParams{By: "created_at", Order: "desc"},
			&api_keys.PaginationParams{Limit: 10, Offset: 0})
		require.NoError(t, err)
		require.Len(t, result.Keys, 1)
		found := result.Keys[0]
		assert.Equal(t, format, found.Name)
		assert.Equal(t, origin, api_keys.KeyOrigin{DisplayName: found.DisplayName, Issuer: found.Issuer})

		key, err := store.Get(ctx, found.ID)
		require.NoError(t, err)
		assert.Equal(t, origin, api_keys.KeyOrigin{DisplayName: key.DisplayName, Issuer: key.Issuer})
	}
}

// TestPostgresStore_Owner checks the query form of Owner.Owns in a search and in a bulk
// revoke, with owners that share a user name.
func TestPostgresStore_Owner(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := t.Context()
	store := setupTestPostgresStore(t)
	defer store.Close()

	// given two keys each of a login name, of two subjects with the same text, and of another user
	const issuer, otherIssuer = "https://issuer.example.com/realms/a", "https://issuer.example.com/realms/b"
	name := "owner-" + uuid.New().String()
	owners := []api_keys.Owner{
		{Username: name},
		{Username: name, Issuer: issuer},
		{Username: name, Issuer: otherIssuer},
		{Username: name + "-other", Issuer: issuer},
	}
	keyOwners := map[string]api_keys.Owner{}
	for _, owner := range owners {
		for range 2 {
			id := uuid.New().String()
			require.NoError(t, store.AddKey(ctx, owner.Username, id, uuid.New().String(), "key", "", []string{"group1"},
				"subscription1", "test-tenant", nil, false, nil, api_keys.KeyOrigin{Issuer: owner.Issuer}))
			keyOwners[id] = owner
		}
	}
	search := func(owner api_keys.Owner, limit int) *api_keys.PaginatedResult {
		result, err := store.Search(ctx, owner.Username, "test-tenant", &api_keys.SearchFilters{Owner: &owner},
			&api_keys.SortParams{By: "created_at", Order: "desc"}, &api_keys.PaginationParams{Limit: limit})
		require.NoError(t, err)
		return result
	}

	for _, owner := range owners {
		// when
		found := search(owner, 2)
		firstPage := search(owner, 1)
		count, err := store.BulkRevokeOwned(ctx, owner, "test-tenant", true)

		// then the query covers the keys of the owner, and the pages count no other
		require.NoError(t, err)
		require.Len(t, found.Keys, 2)
		for _, key := range found.Keys {
			assert.Equal(t, owner, keyOwners[key.ID])
			assert.True(t, owner.Owns(&key))
		}
		assert.False(t, found.HasMore)
		assert.Len(t, firstPage.Keys, 1)
		assert.True(t, firstPage.HasMore)
		assert.Equal(t, 2, count)
	}

	// when one of the owners revokes their keys
	subject := owners[1]
	count, err := store.BulkRevokeOwned(ctx, subject, "test-tenant", false)

	// then
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	for id, owner := range keyOwners {
		key, err := store.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, owner == subject, key.Status == api_keys.StatusRevoked, "key of %+v", owner)
	}

	// and the user name alone still covers the keys of every owner with that name
	count, err = store.BulkRevoke(ctx, name, "", "test-tenant", true)
	require.NoError(t, err)
	assert.Equal(t, 4, count)
}

// TestPostgresStore_BackwardCompatibility_NullLabels tests NULL handling.
func TestPostgresStore_BackwardCompatibility_NullLabels(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	store := setupTestPostgresStore(t)
	defer store.Close()

	// Create key without labels (nil/NULL)
	keyID := uuid.New().String()
	keyHash := uuid.New().String() // Unique hash to allow multiple runs without dropping table.
	err := store.AddKey(ctx, "alice", keyID, keyHash,
		"legacy-key", "no labels", []string{"group1"},
		"subscription1", "test-tenant", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Retrieve and verify labels is nil (not empty map)
	key, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Nil(t, key.Labels) // Important: should be nil, not empty map
}

func TestAddKeyAndGetByHashStorePlainGroups(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "plain-groups-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()

	userGroups := []string{"team-a", uuid.NewString() + "/admins"}
	keyID := uuid.NewString()
	keyHash := uuid.NewString()
	require.NoError(t, store.AddKey(ctx, "plain-user", keyID, keyHash,
		"plain groups key", "", userGroups, "plain-subscription", tenant, nil, false, nil, api_keys.KeyOrigin{}))

	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	assert.Equal(t, userGroups, key.Groups)
}

// TestPostgresStore_LifecycleInvalidation verifies that lifecycle cleanup
// soft-deletes keys, prevents validation, and preserves subscription scope.
func TestPostgresStore_LifecycleInvalidation(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "test-tenant-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()

	keyIDs := []string{uuid.New().String(), uuid.New().String(), uuid.New().String()}
	keyHashes := []string{uuid.New().String(), uuid.New().String(), uuid.New().String()}
	subscriptions := []string{"sub-delete", "sub-delete", "sub-keep"}
	for i, id := range keyIDs {
		require.NoError(t, store.AddKey(ctx, "lifecycle-user", id, keyHashes[i],
			"lifecycle-key", "", nil, subscriptions[i],
			tenant, nil, false, nil, api_keys.KeyOrigin{}))
	}

	count, err := store.InvalidateSubscription(ctx, tenant, "sub-delete")
	require.NoError(t, err)
	assert.Equal(t, 2, count)

	retainedID := uuid.NewString()
	retainedHash := uuid.NewString()
	require.NoError(t, store.AddKey(ctx, "lifecycle-user", retainedID, retainedHash,
		"retained-key", "", nil, "sub-keep", tenant, nil, false, nil, api_keys.KeyOrigin{}))
	require.NoError(t, store.Revoke(ctx, retainedID))

	deletedSubscription := "sub-delete"
	singleSubscriptionResult, err := store.Search(
		ctx,
		"lifecycle-user",
		tenant,
		&api_keys.SearchFilters{
			Subscription: &deletedSubscription,
			Status:       []string{string(api_keys.StatusRevoked)},
		},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0},
	)
	require.NoError(t, err)
	assert.Empty(t, singleSubscriptionResult.Keys)

	subscriptionNamesResult, err := store.Search(
		ctx,
		"lifecycle-user",
		tenant,
		&api_keys.SearchFilters{
			SubscriptionNames: []string{"sub-delete", "sub-keep"},
			Status:            []string{string(api_keys.StatusRevoked)},
		},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0},
	)
	require.NoError(t, err)
	require.Len(t, subscriptionNamesResult.Keys, 1)
	assert.Equal(t, retainedID, subscriptionNamesResult.Keys[0].ID)

	for i, id := range keyIDs[:2] {
		key, err := store.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, api_keys.StatusRevoked, key.Status)
		_, err = store.GetByHash(ctx, keyHashes[i])
		assert.ErrorIs(t, err, api_keys.ErrKeyNotFound)
	}
	kept, err := store.Get(ctx, keyIDs[2])
	require.NoError(t, err)
	assert.Equal(t, api_keys.StatusActive, kept.Status)

	count, err = store.InvalidateTenant(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, 2, count, "tenant cleanup should only newly invalidate remaining live rows")

	// Move one soft-deleted row beyond retention and verify physical cleanup is
	// still restricted to this store's tenant.
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(ctx, "UPDATE api_keys SET deleted_at = NOW() - INTERVAL '91 days' WHERE id = $1", keyIDs[0])
	require.NoError(t, err)
	deleted, err := store.DeleteSoftDeleted(ctx, 90*24*time.Hour)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, deleted, int64(1))
}

// TestPostgresStore_ConcurrentIndexesCreated verifies that all indexes registered
// in concurrentMigrations are created during store initialization.
func TestPostgresStore_ConcurrentIndexesCreated(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	// Ensure migrations have run by initializing the store.
	store := setupTestPostgresStore(t)
	defer store.Close()

	// Use a separate connection to query pg_indexes directly,
	// avoiding the need to expose *sql.DB on PostgresStore.
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	// The db_driver.go file contains a list of concurrent migrations that are applied to the database.
	// This test verifies that all of these indexes are created in the database.
	for _, name := range api_keys.ConcurrentMigrationNames() {
		t.Run(name, func(t *testing.T) {
			var indexName string
			err := db.QueryRow(
				"SELECT indexname FROM pg_indexes WHERE tablename = 'api_keys' AND indexname = $1",
				name,
			).Scan(&indexName)

			require.NoError(t, err, "expected index %q to exist", name)
			assert.Equal(t, name, indexName)
		})
	}
}

func TestPostgresStore_FailedMigrationIsMarked(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	tests := []struct {
		name      string
		statement string
		want      string
	}{
		{
			name:      "interrupted migration that this build doesn't contain",
			statement: "UPDATE schema_migrations SET version = 9999, dirty = true",
			want:      "Dirty database version 9999",
		},
		{
			name:      "concurrent index on a missing table",
			statement: "DROP TABLE api_keys",
			want:      "concurrent migration",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// given
			dbURL := newTestDatabase(t)
			openStore(t, dbURL, "test-tenant")
			_, err := openDB(t, dbURL).ExecContext(t.Context(), tt.statement)
			require.NoError(t, err)

			// when
			_, err = api_keys.NewPostgresStoreFromURL(t.Context(), logger.Development(), dbURL, "test-tenant")

			// then
			require.ErrorIs(t, err, api_keys.ErrSchemaMigration)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// setupTestPostgresStore creates a PostgreSQL store for testing.
// Requires TEST_DATABASE_URL environment variable (e.g., "postgres://user:pass@localhost:5432/testdb").
func setupTestPostgresStore(t *testing.T) *api_keys.PostgresStore {
	return setupTestPostgresStoreForTenant(t, "test-tenant")
}

func setupTestPostgresStoreForTenant(t *testing.T, tenant string) *api_keys.PostgresStore {
	t.Helper()

	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Fatal("TEST_DATABASE_URL environment variable not set")
	}

	testLogger := logger.Development()
	store, err := api_keys.NewPostgresStoreFromURL(context.Background(), testLogger, dbURL, tenant)
	if err != nil {
		t.Fatalf("Failed to create PostgreSQL store: %v", err)
	}

	return store
}
