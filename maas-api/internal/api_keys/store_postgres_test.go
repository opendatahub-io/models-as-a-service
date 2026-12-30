//go:build integration

package api_keys_test

import (
	"context"
	"database/sql"
	"fmt"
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

func TestPostgresStore_InvalidateSubscriptionWithoutIdentity(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-unbound-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()

	observerID := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "identity-sub",
		ObjectUID: "object-uid",
	})
	require.NoError(t, err)
	require.NotEmpty(t, identityID)
	require.NoError(t, session.Commit())

	require.NoError(t, store.AddKey(
		ctx, "alice", uuid.NewString(), uuid.NewString(), "Unbound", "", nil, "identity-sub", tenant, nil, false, nil, api_keys.KeyOrigin{},
	))
	boundKeyID := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", boundKeyID, uuid.NewString(), "Bound", "", nil,
		"identity-sub", identityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	count, err := store.InvalidateSubscriptionWithoutIdentity(ctx, tenant, "identity-sub")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	bound, err := store.Get(ctx, boundKeyID)
	require.NoError(t, err)
	assert.Equal(t, api_keys.StatusActive, bound.Status)
}

func TestPostgresStore_SubscriptionIdentityRotationRevokesKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()

	observerID := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "identity-sub",
		ObjectUID: "uid-1",
	})
	require.NoError(t, err)
	require.NotEmpty(t, identityID)
	require.NoError(t, session.Commit())

	keyID := uuid.NewString()
	keyHash := uuid.NewString()
	origin := api_keys.KeyOrigin{DisplayName: "Alice", Issuer: "https://keycloak.example.com/realms/test"}
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", keyID, keyHash, "identity key", "", []string{"users"},
		"identity-sub", identityID, "subscriptions", tenant, nil, false, nil, origin, time.Minute,
	))

	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	assert.Equal(t, identityID, key.SubscriptionIdentityID)
	assert.Equal(t, "subscriptions", key.SubscriptionNamespace)

	stored, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Equal(t, identityID, stored.SubscriptionIdentityID)
	assert.Equal(t, origin.DisplayName, stored.DisplayName)
	assert.Equal(t, origin.Issuer, stored.Issuer)

	rotationSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, rotationSession.Heartbeat(ctx))
	_, err = rotationSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "identity-sub",
		ObjectUID: "uid-2",
	})
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityPending)
	require.NoError(t, rotationSession.Commit())

	_, err = store.GetByHash(ctx, keyHash)
	require.ErrorIs(t, err, api_keys.ErrInvalidKey)

	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(ctx, `
		UPDATE subscription_identities
		SET rotation_pending_at = NOW() - INTERVAL '2 seconds'
		WHERE id = $1
	`, identityID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 seconds',
		    observed_at = NOW() - INTERVAL '2 seconds'
		WHERE subscription_id = $1
	`, identityID)
	require.NoError(t, err)

	recoverySession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	replacementID, err := recoverySession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "identity-sub",
		ObjectUID: "uid-2",
		Settle:    time.Second,
	})
	require.NoError(t, err)
	require.NotEqual(t, identityID, replacementID)
	require.NoError(t, recoverySession.Commit())

	replacementKeyID := uuid.NewString()
	replacementKeyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", replacementKeyID, replacementKeyHash, "replacement identity key", "", []string{"users"},
		"identity-sub", replacementID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))
	replacementKey, err := store.GetByHash(ctx, replacementKeyHash)
	require.NoError(t, err)
	assert.Equal(t, replacementID, replacementKey.SubscriptionIdentityID)
}

func TestPostgresStore_SubscriptionIdentityRotationMarksPeerObservationAbsent(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-peer-rotation-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	observerOne := uuid.NewString()
	observerTwo := uuid.NewString()
	sessionOne, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, sessionOne.Heartbeat(ctx))
	identityID, err := sessionOne.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "peer-rotation-sub",
		ObjectUID: "old-uid",
	})
	require.NoError(t, err)
	require.NoError(t, sessionOne.Commit())

	sessionTwo, err := store.BeginSubscriptionObservation(ctx, observerTwo, tenant)
	require.NoError(t, err)
	require.NoError(t, sessionTwo.Heartbeat(ctx))
	_, err = sessionTwo.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace:        "subscriptions",
		Name:             "peer-rotation-sub",
		ObjectUID:        "old-uid",
		StatusIdentityID: identityID,
	})
	require.NoError(t, err)
	_, err = sessionTwo.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "peer-rotation-sub",
		ObjectUID: "new-uid",
	})
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityPending)
	require.NoError(t, sessionTwo.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_identities
		SET rotation_pending_at = NOW() - INTERVAL '2 seconds'
		WHERE id = $1
	`, identityID)
	require.NoError(t, err)

	recoverySession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, recoverySession.Heartbeat(ctx))
	_, err = recoverySession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "peer-rotation-sub",
		ObjectUID: "new-uid",
		Settle:    time.Second,
	})
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityPending)
	require.NoError(t, recoverySession.Commit())

	var absentAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT absent_at
		FROM subscription_observations
		WHERE subscription_id = $1 AND observer_id = $2
	`, identityID, observerOne).Scan(&absentAt)
	require.NoError(t, err)
	require.True(t, absentAt.Valid, "superseded peer observation must be marked absent")

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 seconds',
		    observed_at = NOW() - INTERVAL '2 seconds'
		WHERE subscription_id = $1
	`, identityID)
	require.NoError(t, err)

	replacementSession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, replacementSession.Heartbeat(ctx))
	replacementID, err := replacementSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "peer-rotation-sub",
		ObjectUID: "new-uid",
		Settle:    time.Second,
	})
	require.NoError(t, err)
	require.NotEqual(t, identityID, replacementID)
	require.NoError(t, replacementSession.Commit())
}

func TestPostgresStore_RecordAbsenceRecognizesTombstonedIdentityWithoutID(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-tombstone-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	observerID := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "tombstone-sub",
		ObjectUID: "old-uid",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	absenceSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, absenceSession.Heartbeat(ctx))
	result, _, err := absenceSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace: "subscriptions",
			Name:      "tombstone-sub",
			ObjectUID: "old-uid",
		},
		time.Second,
		time.Hour,
	)
	require.NoError(t, err)
	require.Equal(t, api_keys.SubscriptionCleanupBlockedBarrier, result)
	require.NoError(t, absenceSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 seconds',
		    observed_at = NOW() - INTERVAL '2 seconds'
		WHERE subscription_id = $1
	`, identityID)
	require.NoError(t, err)

	cleanupSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, cleanupSession.Heartbeat(ctx))
	result, _, err = cleanupSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace: "subscriptions",
			Name:      "tombstone-sub",
			ObjectUID: "old-uid",
		},
		time.Second,
		time.Hour,
	)
	require.NoError(t, err)
	require.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	require.NoError(t, cleanupSession.Commit())

	replacementSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, replacementSession.Heartbeat(ctx))
	replacementID, err := replacementSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "tombstone-sub",
		ObjectUID: "new-uid",
	})
	require.NoError(t, err)
	require.NotEqual(t, identityID, replacementID)
	require.NoError(t, replacementSession.Commit())

	tombstoneSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, tombstoneSession.Heartbeat(ctx))
	result, _, err = tombstoneSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace: "subscriptions",
			Name:      "tombstone-sub",
			ObjectUID: "old-uid",
		},
		time.Second,
		time.Hour,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	require.NoError(t, tombstoneSession.Commit())
}

func TestPostgresStore_RecordAbsenceAndCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-cleanup-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	observerOne := uuid.NewString()
	observerTwo := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "cleanup-sub",
		ObjectUID: "uid-1",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	err = store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), uuid.NewString(), "wrong identity", "", []string{"users"},
		"cleanup-sub", uuid.NewString(), "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	)
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityMismatch)

	keyID := uuid.NewString()
	keyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", keyID, keyHash, "identity key", "", []string{"users"},
		"cleanup-sub", identityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	peerSession, err := store.BeginSubscriptionObservation(ctx, observerTwo, tenant)
	require.NoError(t, err)
	require.NoError(t, peerSession.Heartbeat(ctx))
	_, err = peerSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace:        "subscriptions",
		Name:             "cleanup-sub",
		ObjectUID:        "uid-1",
		StatusIdentityID: identityID,
	})
	require.NoError(t, err)
	require.NoError(t, peerSession.Commit())

	absenceSession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, absenceSession.Heartbeat(ctx))
	result, revoked, err := absenceSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "cleanup-sub",
			ObjectUID:              "uid-1",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupRetained, result)
	assert.Zero(t, revoked)
	require.NoError(t, absenceSession.Commit())

	peerAbsenceSession, err := store.BeginSubscriptionObservation(ctx, observerTwo, tenant)
	require.NoError(t, err)
	require.NoError(t, peerAbsenceSession.Heartbeat(ctx))
	result, revoked, err = peerAbsenceSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "cleanup-sub",
			ObjectUID:              "uid-1",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedBarrier, result)
	assert.Zero(t, revoked)
	require.NoError(t, peerAbsenceSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 hours', observed_at = NOW()
		WHERE subscription_id = $1 AND observer_id = $2
	`, identityID, observerOne)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '30 minutes', observed_at = NOW()
		WHERE subscription_id = $1 AND observer_id = $2
	`, identityID, observerTwo)
	require.NoError(t, err)

	finalSession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, finalSession.Heartbeat(ctx))
	result, revoked, err = finalSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "cleanup-sub",
			ObjectUID:              "uid-1",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedStale, result)
	assert.Zero(t, revoked)
	require.NoError(t, finalSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 hours', observed_at = NOW()
		WHERE subscription_id = $1 AND observer_id = $2
	`, identityID, observerTwo)
	require.NoError(t, err)

	settledSession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, settledSession.Heartbeat(ctx))
	result, revoked, err = settledSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "cleanup-sub",
			ObjectUID:              "uid-1",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	assert.Equal(t, 1, revoked)
	require.NoError(t, settledSession.Commit())

	_, err = store.GetByHash(ctx, keyHash)
	require.ErrorIs(t, err, api_keys.ErrInvalidKey)

	replacementSession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, replacementSession.Heartbeat(ctx))
	replacementID, err := replacementSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "cleanup-sub",
		ObjectUID: "uid-2",
	})
	require.NoError(t, err)
	require.NotEqual(t, identityID, replacementID)
	require.NoError(t, replacementSession.Commit())

	replacementKeyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), replacementKeyHash, "replacement key", "", []string{"users"},
		"cleanup-sub", replacementID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))
	replacementKey, err := store.GetByHash(ctx, replacementKeyHash)
	require.NoError(t, err)
	assert.Equal(t, replacementID, replacementKey.SubscriptionIdentityID)
}

func TestPostgresStore_RecordAbsenceAndCleanupIsIdempotent(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-idempotent-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	neverObservedSession, err := store.BeginSubscriptionObservation(ctx, uuid.NewString(), tenant)
	require.NoError(t, err)
	require.NoError(t, neverObservedSession.Heartbeat(ctx))
	result, revoked, err := neverObservedSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace: "subscriptions",
			Name:      "never-observed-sub",
			ObjectUID: "never-observed-uid",
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	assert.Zero(t, revoked)
	require.NoError(t, neverObservedSession.Commit())

	ownerSession, err := store.BeginSubscriptionObservation(ctx, uuid.NewString(), tenant)
	require.NoError(t, err)
	require.NoError(t, ownerSession.Heartbeat(ctx))
	identityID, err := ownerSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "status-without-observation-sub",
		ObjectUID: "status-uid",
	})
	require.NoError(t, err)
	require.NoError(t, ownerSession.MarkAbsent(ctx, identityID, false))
	require.NoError(t, ownerSession.Commit())

	unverifiedSession, err := store.BeginSubscriptionObservation(ctx, uuid.NewString(), tenant)
	require.NoError(t, err)
	require.NoError(t, unverifiedSession.Heartbeat(ctx))
	result, revoked, err = unverifiedSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace: "subscriptions",
			Name:      "status-without-observation-sub",
			ObjectUID: "status-uid",
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedUnverified, result)
	assert.Zero(t, revoked)
	require.NoError(t, unverifiedSession.Commit())

	absenceObserver := uuid.NewString()
	absenceSession, err := store.BeginSubscriptionObservation(ctx, absenceObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, absenceSession.Heartbeat(ctx))
	result, revoked, err = absenceSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "status-without-observation-sub",
			ObjectUID:              "status-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedBarrier, result)
	assert.Zero(t, revoked)
	require.NoError(t, absenceSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 hours', observed_at = NOW()
		WHERE subscription_id = $1
	`, identityID)
	require.NoError(t, err)

	finalSession, err := store.BeginSubscriptionObservation(ctx, absenceObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, finalSession.Heartbeat(ctx))
	result, revoked, err = finalSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "status-without-observation-sub",
			ObjectUID:              "status-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	assert.Zero(t, revoked)
	require.NoError(t, finalSession.Commit())

	retrySession, err := store.BeginSubscriptionObservation(ctx, absenceObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, retrySession.Heartbeat(ctx))
	result, revoked, err = retrySession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "status-without-observation-sub",
			ObjectUID:              "status-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	assert.Zero(t, revoked)
	require.NoError(t, retrySession.Commit())
}

func TestPostgresStore_RecordAbsenceBlocksForStaleAndEmptyObservers(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-blocked-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	currentObserver := uuid.NewString()
	staleObserver := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "blocked-sub",
		ObjectUID: "uid-1",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	_, err = db.ExecContext(ctx, `
		INSERT INTO subscription_observers (observer_id, tenant, observed_at)
		VALUES ($1, $2, NOW() - INTERVAL '1 hour')
	`, staleObserver, tenant)
	require.NoError(t, err)

	staleBlockSession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, staleBlockSession.Heartbeat(ctx))
	result, _, err := staleBlockSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "blocked-sub",
			ObjectUID:              "uid-1",
			SubscriptionIdentityID: identityID,
		},
		time.Second,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedStale, result)
	require.NoError(t, staleBlockSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET retired_at = NOW()
		WHERE observer_id IN ($1, $2)
	`, currentObserver, staleObserver)
	require.NoError(t, err)

	emptyBlockSession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	result, _, err = emptyBlockSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "blocked-sub",
			ObjectUID:              "uid-1",
			SubscriptionIdentityID: identityID,
		},
		time.Second,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedEmpty, result)
	require.NoError(t, emptyBlockSession.Commit())
}

func TestPostgresStore_RetireStaleObservers(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-retirement-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	staleObserver := uuid.NewString()
	staleSession, err := store.BeginSubscriptionObservation(ctx, staleObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, staleSession.Heartbeat(ctx))
	cleanupIdentityID, err := staleSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "retirement-cleanup-sub",
		ObjectUID: "cleanup-uid",
	})
	require.NoError(t, err)
	sharedIdentityID, err := staleSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "retirement-shared-sub",
		ObjectUID: "shared-uid",
	})
	require.NoError(t, err)
	require.NoError(t, staleSession.Commit())

	currentObserver := uuid.NewString()
	currentSession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, currentSession.Heartbeat(ctx))
	_, err = currentSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace:        "subscriptions",
		Name:             "retirement-shared-sub",
		ObjectUID:        "shared-uid",
		StatusIdentityID: sharedIdentityID,
	})
	require.NoError(t, err)
	require.NoError(t, currentSession.Commit())

	cleanupKeyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), cleanupKeyHash, "cleanup key", "", []string{"users"},
		"retirement-cleanup-sub", cleanupIdentityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))
	sharedKeyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), sharedKeyHash, "shared key", "", []string{"users"},
		"retirement-shared-sub", sharedIdentityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW() - INTERVAL '1 hour'
		WHERE observer_id = $1
	`, staleObserver)
	require.NoError(t, err)

	youngSession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, youngSession.Heartbeat(ctx))
	retirements, err := youngSession.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	assert.Empty(t, retirements)
	require.NoError(t, youngSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW() - INTERVAL '8 days'
		WHERE observer_id = $1
	`, staleObserver)
	require.NoError(t, err)

	retireSession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, retireSession.Heartbeat(ctx))
	retirements, err = retireSession.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	require.Len(t, retirements, 1)
	assert.Equal(t, staleObserver, retirements[0].ObserverID)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, retirements[0].Result)
	assert.Equal(t, 1, retirements[0].RevokedAPIKeys)
	require.NoError(t, retireSession.Commit())

	var currentRetiredAt, staleRetiredAt, cleanupDeletedAt, sharedDeletedAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT
			MAX(retired_at) FILTER (WHERE observer_id = $1),
			MAX(retired_at) FILTER (WHERE observer_id = $2)
		FROM subscription_observers
		WHERE tenant = $3
	`, currentObserver, staleObserver, tenant).Scan(&currentRetiredAt, &staleRetiredAt)
	require.NoError(t, err)
	assert.False(t, currentRetiredAt.Valid, "the current fresh observer must never be retired")
	assert.True(t, staleRetiredAt.Valid)

	err = db.QueryRowContext(ctx, `
		SELECT
			MAX(deleted_at) FILTER (WHERE id = $1),
			MAX(deleted_at) FILTER (WHERE id = $2)
		FROM subscription_identities
		WHERE tenant = $3
	`, cleanupIdentityID, sharedIdentityID, tenant).Scan(&cleanupDeletedAt, &sharedDeletedAt)
	require.NoError(t, err)
	assert.True(t, cleanupDeletedAt.Valid)
	assert.False(t, sharedDeletedAt.Valid)

	_, err = store.GetByHash(ctx, cleanupKeyHash)
	assert.ErrorIs(t, err, api_keys.ErrKeyNotFound)
	sharedKey, err := store.GetByHash(ctx, sharedKeyHash)
	require.NoError(t, err)
	assert.Equal(t, sharedIdentityID, sharedKey.SubscriptionIdentityID)

	retiredHeartbeatSession, err := store.BeginSubscriptionObservation(ctx, staleObserver, tenant)
	require.NoError(t, err)
	err = retiredHeartbeatSession.Heartbeat(ctx)
	assert.ErrorIs(t, err, api_keys.ErrObserverRetired)
	require.NoError(t, retiredHeartbeatSession.Rollback())
}

func TestPostgresStore_RetireStaleObserversRequiresFreshPeer(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-retirement-no-peer-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	staleObserver := uuid.NewString()
	_, err = db.ExecContext(ctx, `
		INSERT INTO subscription_observers (observer_id, tenant, observed_at)
		VALUES ($1, $2, NOW() - INTERVAL '8 days')
	`, staleObserver, tenant)
	require.NoError(t, err)

	currentObserver := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	retirements, err := session.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	assert.Empty(t, retirements)
	require.NoError(t, session.Rollback())

	var retiredAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT retired_at FROM subscription_observers WHERE observer_id = $1
	`, staleObserver).Scan(&retiredAt)
	require.NoError(t, err)
	assert.False(t, retiredAt.Valid)
}

func TestPostgresStore_RetireStaleObserversRequiresAllActiveObserversFresh(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-retirement-stale-active-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	staleObserver := uuid.NewString()
	staleSession, err := store.BeginSubscriptionObservation(ctx, staleObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, staleSession.Heartbeat(ctx))
	identityID, err := staleSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "stale-active-sub",
		ObjectUID: "stale-active-uid",
	})
	require.NoError(t, err)
	require.NoError(t, staleSession.Commit())

	keyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), keyHash, "stale active key", "", []string{"users"},
		"stale-active-sub", identityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW() - INTERVAL '8 days'
		WHERE observer_id = $1
	`, staleObserver)
	require.NoError(t, err)

	staleActiveObserver := uuid.NewString()
	_, err = db.ExecContext(ctx, `
		INSERT INTO subscription_observers (observer_id, tenant, observed_at)
		VALUES ($1, $2, NOW() - INTERVAL '1 day')
	`, staleActiveObserver, tenant)
	require.NoError(t, err)

	currentObserver := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	retirements, err := session.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	require.Len(t, retirements, 1)
	assert.Equal(t, api_keys.SubscriptionCleanupRetained, retirements[0].Result)
	assert.Zero(t, retirements[0].RevokedAPIKeys)
	require.NoError(t, session.Commit())

	var staleRetiredAt, activeRetiredAt, identityDeletedAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT
			MAX(retired_at) FILTER (WHERE observer_id = $1),
			MAX(retired_at) FILTER (WHERE observer_id = $2)
		FROM subscription_observers
		WHERE tenant = $3
	`, staleObserver, staleActiveObserver, tenant).Scan(&staleRetiredAt, &activeRetiredAt)
	require.NoError(t, err)
	assert.True(t, staleRetiredAt.Valid)
	assert.False(t, activeRetiredAt.Valid)

	err = db.QueryRowContext(ctx, `
		SELECT deleted_at FROM subscription_identities WHERE id = $1
	`, identityID).Scan(&identityDeletedAt)
	require.NoError(t, err)
	assert.False(t, identityDeletedAt.Valid)
	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	assert.Equal(t, identityID, key.SubscriptionIdentityID)

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW()
		WHERE observer_id = $1
	`, staleActiveObserver)
	require.NoError(t, err)

	retrySession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, retrySession.Heartbeat(ctx))
	retryRetirements, err := retrySession.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	require.Len(t, retryRetirements, 1)
	assert.Equal(t, staleObserver, retryRetirements[0].ObserverID)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, retryRetirements[0].Result)
	assert.Equal(t, 1, retryRetirements[0].RevokedAPIKeys)
	require.NoError(t, retrySession.Commit())

	err = db.QueryRowContext(ctx, `
		SELECT deleted_at FROM subscription_identities WHERE id = $1
	`, identityID).Scan(&identityDeletedAt)
	require.NoError(t, err)
	assert.True(t, identityDeletedAt.Valid)
	_, err = store.GetByHash(ctx, keyHash)
	assert.ErrorIs(t, err, api_keys.ErrKeyNotFound)
}

func TestPostgresStore_RetireStaleObserversPreservesAbsenceSettleBarrier(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-retirement-settle-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	staleObserver := uuid.NewString()
	staleSession, err := store.BeginSubscriptionObservation(ctx, staleObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, staleSession.Heartbeat(ctx))
	identityID, err := staleSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "settle-sub",
		ObjectUID: "settle-uid",
	})
	require.NoError(t, err)
	require.NoError(t, staleSession.Commit())

	keyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), keyHash, "settle key", "", []string{"users"},
		"settle-sub", identityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	staleAbsenceSession, err := store.BeginSubscriptionObservation(ctx, staleObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, staleAbsenceSession.Heartbeat(ctx))
	staleResult, _, err := staleAbsenceSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "settle-sub",
			ObjectUID:              "settle-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedBarrier, staleResult)
	require.NoError(t, staleAbsenceSession.Commit())

	currentObserver := uuid.NewString()
	absenceSession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, absenceSession.Heartbeat(ctx))
	result, _, err := absenceSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "settle-sub",
			ObjectUID:              "settle-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedBarrier, result)
	require.NoError(t, absenceSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW() - INTERVAL '8 days'
		WHERE observer_id = $1
	`, staleObserver)
	require.NoError(t, err)

	retireSession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, retireSession.Heartbeat(ctx))
	retirements, err := retireSession.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Hour)
	require.NoError(t, err)
	require.Len(t, retirements, 1)
	assert.Equal(t, api_keys.SubscriptionCleanupRetained, retirements[0].Result)
	assert.Zero(t, retirements[0].RevokedAPIKeys)
	require.NoError(t, retireSession.Commit())

	var identityDeletedAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT deleted_at FROM subscription_identities WHERE id = $1
	`, identityID).Scan(&identityDeletedAt)
	require.NoError(t, err)
	assert.False(t, identityDeletedAt.Valid)
	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	assert.Equal(t, identityID, key.SubscriptionIdentityID)

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 hours',
		    observed_at = NOW()
		WHERE subscription_id = $1
	`, identityID)
	require.NoError(t, err)

	retrySession, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, retrySession.Heartbeat(ctx))
	retryRetirements, err := retrySession.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Hour)
	require.NoError(t, err)
	require.Len(t, retryRetirements, 1)
	assert.Equal(t, staleObserver, retryRetirements[0].ObserverID)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, retryRetirements[0].Result)
	assert.Equal(t, 1, retryRetirements[0].RevokedAPIKeys)
	require.NoError(t, retrySession.Commit())

	err = db.QueryRowContext(ctx, `
		SELECT deleted_at FROM subscription_identities WHERE id = $1
	`, identityID).Scan(&identityDeletedAt)
	require.NoError(t, err)
	assert.True(t, identityDeletedAt.Valid)
	_, err = store.GetByHash(ctx, keyHash)
	assert.ErrorIs(t, err, api_keys.ErrKeyNotFound)
}

func TestPostgresStore_RetireStaleObserversPreservesRetainedAPIKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-retirement-retained-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	staleObserver := uuid.NewString()
	staleSession, err := store.BeginSubscriptionObservation(ctx, staleObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, staleSession.Heartbeat(ctx))
	identityID, err := staleSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "retained-sub",
		ObjectUID: "retained-uid",
	})
	require.NoError(t, err)
	require.NoError(t, staleSession.Commit())

	keyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), keyHash, "retained key", "", []string{"users"},
		"retained-sub", identityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	retainedSession, err := store.BeginSubscriptionObservation(ctx, staleObserver, tenant)
	require.NoError(t, err)
	result, _, err := retainedSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "retained-sub",
			ObjectUID:              "retained-uid",
			SubscriptionIdentityID: identityID,
			RetainAPIKeys:          true,
		},
		time.Second,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupRetainedPolicy, result)
	require.NoError(t, retainedSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW() - INTERVAL '8 days'
		WHERE observer_id = $1
	`, staleObserver)
	require.NoError(t, err)

	currentObserver := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, currentObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	retirements, err := session.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	require.Len(t, retirements, 1)
	assert.Equal(t, api_keys.SubscriptionCleanupRetained, retirements[0].Result)
	assert.Zero(t, retirements[0].RevokedAPIKeys)
	require.NoError(t, session.Commit())

	var identityDeletedAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT deleted_at FROM subscription_identities WHERE id = $1
	`, identityID).Scan(&identityDeletedAt)
	require.NoError(t, err)
	assert.False(t, identityDeletedAt.Valid)
	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	assert.Equal(t, identityID, key.SubscriptionIdentityID)
}

func TestPostgresStore_ReactivateRetiredObserverRequiresFreshPeer(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-rejoin-no-peer-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	observerID := uuid.NewString()
	_, err = db.ExecContext(ctx, `
		INSERT INTO subscription_observers (observer_id, tenant, observed_at, retired_at)
		VALUES ($1, $2, NOW() - INTERVAL '8 days', NOW())
	`, observerID, tenant)
	require.NoError(t, err)

	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	err = session.ReactivateRetiredObserver(ctx, time.Minute)
	require.ErrorIs(t, err, api_keys.ErrObserverRejoinBlocked)
	require.NoError(t, session.Rollback())

	var retiredAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT retired_at FROM subscription_observers WHERE observer_id = $1
	`, observerID).Scan(&retiredAt)
	require.NoError(t, err)
	assert.True(t, retiredAt.Valid)
}

func TestPostgresStore_ReactivateRetiredObserverRequiresFreshActivePeer(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-rejoin-stale-active-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	rejoiningObserver := uuid.NewString()
	_, err = db.ExecContext(ctx, `
		INSERT INTO subscription_observers (observer_id, tenant, observed_at, retired_at)
		VALUES ($1, $2, NOW() - INTERVAL '8 days', NOW())
	`, rejoiningObserver, tenant)
	require.NoError(t, err)

	staleActiveObserver := uuid.NewString()
	_, err = db.ExecContext(ctx, `
		INSERT INTO subscription_observers (observer_id, tenant, observed_at)
		VALUES ($1, $2, NOW() - INTERVAL '1 day')
	`, staleActiveObserver, tenant)
	require.NoError(t, err)

	session, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	err = session.ReactivateRetiredObserver(ctx, time.Minute)
	require.ErrorIs(t, err, api_keys.ErrObserverRejoinBlocked)
	require.NoError(t, session.Rollback())

	var rejoiningRetiredAt, activeRetiredAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT
			MAX(retired_at) FILTER (WHERE observer_id = $1),
			MAX(retired_at) FILTER (WHERE observer_id = $2)
		FROM subscription_observers
		WHERE tenant = $3
	`, rejoiningObserver, staleActiveObserver, tenant).Scan(&rejoiningRetiredAt, &activeRetiredAt)
	require.NoError(t, err)
	assert.True(t, rejoiningRetiredAt.Valid)
	assert.False(t, activeRetiredAt.Valid)
}

func TestPostgresStore_ReactivateRetiredObserverAfterRefreshedObservation(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-rejoin-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	rejoiningObserver := uuid.NewString()
	rejoiningSession, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, rejoiningSession.Heartbeat(ctx))
	identityID, err := rejoiningSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "rejoin-sub",
		ObjectUID: "rejoin-uid",
	})
	require.NoError(t, err)
	require.NoError(t, rejoiningSession.Commit())

	keyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), keyHash, "rejoin key", "", []string{"users"},
		"rejoin-sub", identityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	freshObserver := uuid.NewString()
	freshSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, freshSession.Heartbeat(ctx))
	_, err = freshSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace:        "subscriptions",
		Name:             "rejoin-sub",
		ObjectUID:        "rejoin-uid",
		StatusIdentityID: identityID,
	})
	require.NoError(t, err)
	require.NoError(t, freshSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW() - INTERVAL '8 days'
		WHERE observer_id = $1
	`, rejoiningObserver)
	require.NoError(t, err)

	retireSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, retireSession.Heartbeat(ctx))
	retirements, err := retireSession.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	require.Len(t, retirements, 1)
	assert.Equal(t, api_keys.SubscriptionCleanupRetained, retirements[0].Result)
	require.NoError(t, retireSession.Commit())

	rejoinSession, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	err = rejoinSession.Heartbeat(ctx)
	require.ErrorIs(t, err, api_keys.ErrObserverRetired)
	current, err := rejoinSession.CurrentObservations(ctx)
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.NoError(t, rejoinSession.MarkAbsent(ctx, identityID, false))
	require.NoError(t, rejoinSession.ReactivateRetiredObserver(ctx, time.Minute))
	require.NoError(t, rejoinSession.Commit())

	var retiredAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT retired_at FROM subscription_observers WHERE observer_id = $1
	`, rejoiningObserver).Scan(&retiredAt)
	require.NoError(t, err)
	assert.False(t, retiredAt.Valid)

	heartbeatSession, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, heartbeatSession.Heartbeat(ctx))
	require.NoError(t, heartbeatSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 seconds',
		    observed_at = NOW()
		WHERE subscription_id = $1
		  AND observer_id = $2
	`, identityID, rejoiningObserver)
	require.NoError(t, err)

	cleanupSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, cleanupSession.Heartbeat(ctx))
	result, revoked, err := cleanupSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "rejoin-sub",
			ObjectUID:              "rejoin-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Second,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupBlockedBarrier, result)
	assert.Zero(t, revoked)
	require.NoError(t, cleanupSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 seconds',
		    observed_at = NOW()
		WHERE subscription_id = $1
		  AND observer_id = $2
	`, identityID, freshObserver)
	require.NoError(t, err)

	finalCleanupSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, finalCleanupSession.Heartbeat(ctx))
	result, revoked, err = finalCleanupSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "rejoin-sub",
			ObjectUID:              "rejoin-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Second,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	assert.Equal(t, 1, revoked)
	require.NoError(t, finalCleanupSession.Commit())

	_, err = store.GetByHash(ctx, keyHash)
	assert.ErrorIs(t, err, api_keys.ErrKeyNotFound)
}

func TestPostgresStore_PendingRotationPreservesRetiredObserverRejoinProgress(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "observer-rejoin-rotation-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	rejoiningObserver := uuid.NewString()
	rejoiningSession, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, rejoiningSession.Heartbeat(ctx))
	oldIdentityID, err := rejoiningSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "rotation-rejoin-sub",
		ObjectUID: "old-uid",
	})
	require.NoError(t, err)
	require.NoError(t, rejoiningSession.Commit())

	freshObserver := uuid.NewString()
	freshSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, freshSession.Heartbeat(ctx))
	_, err = freshSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace:        "subscriptions",
		Name:             "rotation-rejoin-sub",
		ObjectUID:        "old-uid",
		StatusIdentityID: oldIdentityID,
	})
	require.NoError(t, err)
	require.NoError(t, freshSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observers
		SET observed_at = NOW() - INTERVAL '8 days'
		WHERE observer_id = $1
	`, rejoiningObserver)
	require.NoError(t, err)

	retireSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, retireSession.Heartbeat(ctx))
	retirements, err := retireSession.RetireStaleObservers(ctx, time.Minute, 7*24*time.Hour, time.Second)
	require.NoError(t, err)
	require.Len(t, retirements, 1)
	assert.Equal(t, api_keys.SubscriptionCleanupRetained, retirements[0].Result)
	require.NoError(t, retireSession.Commit())

	pendingSession, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	require.ErrorIs(t, pendingSession.Heartbeat(ctx), api_keys.ErrObserverRetired)
	_, err = pendingSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "rotation-rejoin-sub",
		ObjectUID: "new-uid",
		Settle:    time.Second,
	})
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityPending)
	require.NoError(t, pendingSession.Commit())

	var rotationPendingAt, rejoiningRetiredAt sql.NullTime
	err = db.QueryRowContext(ctx, `
		SELECT rotation_pending_at
		FROM subscription_identities
		WHERE id = $1
	`, oldIdentityID).Scan(&rotationPendingAt)
	require.NoError(t, err)
	assert.True(t, rotationPendingAt.Valid)
	err = db.QueryRowContext(ctx, `
		SELECT retired_at
		FROM subscription_observers
		WHERE observer_id = $1
	`, rejoiningObserver).Scan(&rejoiningRetiredAt)
	require.NoError(t, err)
	assert.True(t, rejoiningRetiredAt.Valid)

	freshPendingSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, freshPendingSession.Heartbeat(ctx))
	_, err = freshPendingSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "rotation-rejoin-sub",
		ObjectUID: "new-uid",
		Settle:    time.Second,
	})
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityPending)
	require.NoError(t, freshPendingSession.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 seconds',
		    observed_at = NOW()
		WHERE subscription_id = $1
	`, oldIdentityID)
	require.NoError(t, err)

	freshRecoveredSession, err := store.BeginSubscriptionObservation(ctx, freshObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, freshRecoveredSession.Heartbeat(ctx))
	newIdentityID, err := freshRecoveredSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "rotation-rejoin-sub",
		ObjectUID: "new-uid",
		Settle:    time.Second,
	})
	require.NoError(t, err)
	require.NotEqual(t, oldIdentityID, newIdentityID)
	require.NoError(t, freshRecoveredSession.Commit())

	rejoinSession, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	require.ErrorIs(t, rejoinSession.Heartbeat(ctx), api_keys.ErrObserverRetired)
	resolvedIdentityID, err := rejoinSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace:        "subscriptions",
		Name:             "rotation-rejoin-sub",
		ObjectUID:        "new-uid",
		StatusIdentityID: newIdentityID,
		Settle:           time.Second,
	})
	require.NoError(t, err)
	require.Equal(t, newIdentityID, resolvedIdentityID)
	require.NoError(t, rejoinSession.ReactivateRetiredObserver(ctx, time.Minute))
	require.NoError(t, rejoinSession.Commit())

	heartbeatSession, err := store.BeginSubscriptionObservation(ctx, rejoiningObserver, tenant)
	require.NoError(t, err)
	require.NoError(t, heartbeatSession.Heartbeat(ctx))
	require.NoError(t, heartbeatSession.Commit())
}

func TestPostgresStore_TombstonedIdentityDoesNotPoisonReplacement(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-replacement-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	observerOne := uuid.NewString()
	observerTwo := uuid.NewString()
	sessionOne, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, sessionOne.Heartbeat(ctx))
	identityID, err := sessionOne.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "replacement-sub",
		ObjectUID: "old-uid",
	})
	require.NoError(t, err)
	require.NoError(t, sessionOne.Commit())

	sessionTwo, err := store.BeginSubscriptionObservation(ctx, observerTwo, tenant)
	require.NoError(t, err)
	require.NoError(t, sessionTwo.Heartbeat(ctx))
	_, err = sessionTwo.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace:        "subscriptions",
		Name:             "replacement-sub",
		ObjectUID:        "old-uid",
		StatusIdentityID: identityID,
	})
	require.NoError(t, err)
	require.NoError(t, sessionTwo.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_observations
		SET absent_at = NOW() - INTERVAL '2 hours', observed_at = NOW()
		WHERE subscription_id = $1
	`, identityID)
	require.NoError(t, err)

	cleanupSession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, cleanupSession.Heartbeat(ctx))
	result, _, err := cleanupSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "replacement-sub",
			ObjectUID:              "old-uid",
			SubscriptionIdentityID: identityID,
		},
		time.Hour,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupCleaned, result)
	require.NoError(t, cleanupSession.Commit())

	replacementSession, err := store.BeginSubscriptionObservation(ctx, observerOne, tenant)
	require.NoError(t, err)
	require.NoError(t, replacementSession.Heartbeat(ctx))
	replacementID, err := replacementSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "replacement-sub",
		ObjectUID: "new-uid",
	})
	require.NoError(t, err)
	require.NotEqual(t, identityID, replacementID)
	require.NoError(t, replacementSession.Commit())

	peerReplacementSession, err := store.BeginSubscriptionObservation(ctx, observerTwo, tenant)
	require.NoError(t, err)
	require.NoError(t, peerReplacementSession.Heartbeat(ctx))
	peerReplacementID, err := peerReplacementSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "replacement-sub",
		ObjectUID: "new-uid",
	})
	require.NoError(t, err)
	assert.Equal(t, replacementID, peerReplacementID)
	require.NoError(t, peerReplacementSession.Commit())
}

func TestPostgresStore_RecordAbsenceRetainsAPIKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-retained-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	observerID := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "retained-sub",
		ObjectUID: "retained-uid",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	keyHash := uuid.NewString()
	require.NoError(t, store.AddKeyWithSubscriptionIdentity(
		ctx, "alice", uuid.NewString(), keyHash, "retained key", "", []string{"users"},
		"retained-sub", identityID, "subscriptions", tenant, nil, false, nil, api_keys.KeyOrigin{}, time.Minute,
	))

	absenceSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, absenceSession.Heartbeat(ctx))
	result, revoked, err := absenceSession.RecordAbsenceAndCleanup(
		ctx,
		api_keys.SubscriptionAbsenceRequest{
			Namespace:              "subscriptions",
			Name:                   "retained-sub",
			ObjectUID:              "retained-uid",
			SubscriptionIdentityID: identityID,
			RetainAPIKeys:          true,
		},
		time.Nanosecond,
		time.Minute,
	)
	require.NoError(t, err)
	assert.Equal(t, api_keys.SubscriptionCleanupRetainedPolicy, result)
	assert.Zero(t, revoked)
	require.NoError(t, absenceSession.Commit())

	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	assert.Equal(t, identityID, key.SubscriptionIdentityID)
	var deletedAt sql.NullTime
	require.NoError(t, db.QueryRowContext(
		ctx, "SELECT deleted_at FROM subscription_identities WHERE id = $1", identityID,
	).Scan(&deletedAt))
	assert.False(t, deletedAt.Valid)
}

func TestPostgresStore_BackfillSubscriptionKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-backfill-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	observerID := uuid.NewString()

	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "backfill-sub",
		ObjectUID: "backfill-uid",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	keyID := uuid.NewString()
	require.NoError(t, store.AddKey(
		ctx, "alice", keyID, uuid.NewString(), "legacy key", "", []string{"users"},
		"backfill-sub", tenant, nil, false, nil, api_keys.KeyOrigin{},
	))

	backfillSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, backfillSession.Heartbeat(ctx))
	resolvedIdentityID, err := backfillSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "backfill-sub",
		ObjectUID: "backfill-uid",
	})
	require.NoError(t, err)
	require.Equal(t, identityID, resolvedIdentityID)
	backfilled, err := backfillSession.BackfillSubscriptionKeys(ctx, identityID, "subscriptions", "backfill-sub")
	require.NoError(t, err)
	assert.Equal(t, 1, backfilled)
	require.NoError(t, backfillSession.Commit())

	key, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Equal(t, identityID, key.SubscriptionIdentityID)
	assert.Equal(t, "subscriptions", key.SubscriptionNamespace)
}

func TestPostgresStore_BackfillSubscriptionKeysRejectsAmbiguousName(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-backfill-ambiguous-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	observerID := uuid.NewString()

	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	firstIdentityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions-a",
		Name:      "same-name",
		ObjectUID: "first-uid",
	})
	require.NoError(t, err)
	_, err = session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions-b",
		Name:      "same-name",
		ObjectUID: "second-uid",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	require.NoError(t, store.AddKey(
		ctx, "alice", uuid.NewString(), uuid.NewString(), "ambiguous key", "", []string{"users"},
		"same-name", tenant, nil, false, nil, api_keys.KeyOrigin{},
	))

	backfillSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, backfillSession.Heartbeat(ctx))
	_, err = backfillSession.BackfillSubscriptionKeys(ctx, firstIdentityID, "subscriptions-a", "same-name")
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityAmbiguous)
	require.NoError(t, backfillSession.Rollback())
}

func TestPostgresStore_BackfillSubscriptionKeysRejectsRotationPendingName(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-backfill-rotation-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()

	observerID := uuid.NewString()
	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	pendingIdentityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions-a",
		Name:      "same-name",
		ObjectUID: "pending-uid",
	})
	require.NoError(t, err)
	eligibleIdentityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions-b",
		Name:      "same-name",
		ObjectUID: "eligible-uid",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	_, err = db.ExecContext(ctx, `
		UPDATE subscription_identities
		SET rotation_pending_at = NOW()
		WHERE id = $1
	`, pendingIdentityID)
	require.NoError(t, err)

	backfillSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, backfillSession.Heartbeat(ctx))
	_, err = backfillSession.BackfillSubscriptionKeys(ctx, eligibleIdentityID, "subscriptions-b", "same-name")
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityAmbiguous)
	require.NoError(t, backfillSession.Rollback())
}

func TestPostgresStore_SubscriptionNameOperationsUseSharedAdvisoryLock(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-name-lock-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()
	connection, err := db.Conn(ctx)
	require.NoError(t, err)
	defer connection.Close()

	observerID := uuid.NewString()
	setupSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, setupSession.Heartbeat(ctx))
	identityID, err := setupSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "same-name",
		ObjectUID: "same-uid",
	})
	require.NoError(t, err)
	require.NoError(t, setupSession.Commit())

	lockKey := fmt.Sprintf("%d:%s%s", len(tenant), tenant, "same-name")
	resolveSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, resolveSession.Heartbeat(ctx))
	_, err = resolveSession.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "same-name",
		ObjectUID: "same-uid",
	})
	require.NoError(t, err)
	var acquired bool
	require.NoError(t, connection.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", lockKey).Scan(&acquired))
	assert.False(t, acquired, "identity resolution should hold the tenant-name advisory lock")
	require.NoError(t, resolveSession.Rollback())

	backfillSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, backfillSession.Heartbeat(ctx))
	_, err = backfillSession.BackfillSubscriptionKeys(ctx, identityID, "subscriptions", "same-name")
	require.NoError(t, err)
	require.NoError(t, connection.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", lockKey).Scan(&acquired))
	assert.False(t, acquired, "key backfill should hold the tenant-name advisory lock")
	require.NoError(t, backfillSession.Rollback())

	require.NoError(t, connection.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", lockKey).Scan(&acquired))
	require.True(t, acquired)
	_, err = connection.ExecContext(ctx, "SELECT pg_advisory_unlock(hashtext($1))", lockKey)
	require.NoError(t, err)
}

func TestPostgresStore_BackfillSubscriptionKeysRejectsWrongBinding(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenant := "identity-backfill-wrong-" + uuid.NewString()
	store := setupTestPostgresStoreForTenant(t, tenant)
	defer store.Close()
	db, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	defer db.Close()
	observerID := uuid.NewString()

	session, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, session.Heartbeat(ctx))
	identityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "wrong-binding-sub",
		ObjectUID: "wrong-binding-uid",
	})
	require.NoError(t, err)
	otherIdentityID, err := session.ResolveSubscriptionIdentity(ctx, api_keys.ResolveSubscriptionIdentityRequest{
		Namespace: "subscriptions",
		Name:      "other-sub",
		ObjectUID: "other-uid",
	})
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	keyID := uuid.NewString()
	require.NoError(t, store.AddKey(
		ctx, "alice", keyID, uuid.NewString(), "wrong binding", "", []string{"users"},
		"wrong-binding-sub", tenant, nil, false, nil, api_keys.KeyOrigin{},
	))
	_, err = db.ExecContext(ctx, `
		UPDATE api_keys
		SET subscription_id = $1, subscription_namespace = 'subscriptions'
		WHERE id = $2
	`, otherIdentityID, keyID)
	require.NoError(t, err)

	backfillSession, err := store.BeginSubscriptionObservation(ctx, observerID, tenant)
	require.NoError(t, err)
	require.NoError(t, backfillSession.Heartbeat(ctx))
	_, err = backfillSession.BackfillSubscriptionKeys(ctx, identityID, "subscriptions", "wrong-binding-sub")
	require.ErrorIs(t, err, api_keys.ErrSubscriptionIdentityAmbiguous)
	require.NoError(t, backfillSession.Rollback())
}

func TestPostgresStore_ObserverTenantIsImmutable(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	ctx := context.Background()
	tenantA := "observer-tenant-a-" + uuid.NewString()
	tenantB := "observer-tenant-b-" + uuid.NewString()
	observerID := uuid.NewString()

	storeA := setupTestPostgresStoreForTenant(t, tenantA)
	defer storeA.Close()
	sessionA, err := storeA.BeginSubscriptionObservation(ctx, observerID, tenantA)
	require.NoError(t, err)
	require.NoError(t, sessionA.Heartbeat(ctx))
	require.NoError(t, sessionA.Commit())

	storeB := setupTestPostgresStoreForTenant(t, tenantB)
	defer storeB.Close()
	sessionB, err := storeB.BeginSubscriptionObservation(ctx, observerID, tenantB)
	require.NoError(t, err)
	err = sessionB.Heartbeat(ctx)
	require.ErrorIs(t, err, api_keys.ErrTenantMismatch)
	require.NoError(t, sessionB.Rollback())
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
