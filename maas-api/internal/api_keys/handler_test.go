package api_keys //nolint:testpackage // Testing private helper methods requires same package

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/config"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
)

const testSubscriptionName = "test-subscription"

// fixedSubSelector satisfies SubscriptionSelector for handler tests (no cluster subscriptions).
type fixedSubSelector struct{}

func (fixedSubSelector) Select(_ []string, _ string, requested string, _ string) (*subscription.SelectResponse, error) {
	if requested != "" {
		return &subscription.SelectResponse{Name: requested, Phase: "Active"}, nil
	}
	return &subscription.SelectResponse{Name: testSubscriptionName, Phase: "Active"}, nil
}

func (fixedSubSelector) SelectHighestPriority(_ []string, _ string) (*subscription.SelectResponse, error) {
	return &subscription.SelectResponse{Name: testSubscriptionName, Phase: "Active"}, nil
}

// errSubSelector returns fixed errors from Select / SelectHighestPriority (for handler HTTP mapping tests).
type errSubSelector struct {
	selectErr          error
	highestPriorityErr error
}

func (e errSubSelector) Select(_ []string, _ string, _ string, _ string) (*subscription.SelectResponse, error) {
	if e.selectErr != nil {
		return nil, e.selectErr
	}
	return &subscription.SelectResponse{Name: "stub-sub", Phase: "Active"}, nil
}

func (e errSubSelector) SelectHighestPriority(_ []string, _ string) (*subscription.SelectResponse, error) {
	if e.highestPriorityErr != nil {
		return nil, e.highestPriorityErr
	}
	return &subscription.SelectResponse{Name: testSubscriptionName, Phase: "Active"}, nil
}

type failingInvalidateTenantStore struct {
	*MockStore

	err error
}

func (s failingInvalidateTenantStore) InvalidateTenant(_ context.Context, _ string) (int, error) {
	return 0, s.err
}

type failingSearchStore struct {
	*MockStore

	err error
}

func (s failingSearchStore) Search(
	_ context.Context,
	_ string,
	_ string,
	_ *SearchFilters,
	_ *SortParams,
	_ *PaginationParams,
) (*PaginatedResult, error) {
	return nil, s.err
}

type emptySearchResultStore struct {
	*MockStore
}

func (s emptySearchResultStore) Search(
	context.Context,
	string,
	string,
	*SearchFilters,
	*SortParams,
	*PaginationParams,
) (*PaginatedResult, error) {
	return &PaginatedResult{}, nil
}

type failingBulkRevokeStore struct {
	*MockStore

	err error
}

func (s failingBulkRevokeStore) BulkRevoke(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	_ bool,
) (int, error) {
	return 0, s.err
}

type failingRevokedMetadataStore struct {
	*MockStore

	err     error
	revoked bool
}

func (s *failingRevokedMetadataStore) Get(ctx context.Context, jti string) (*ApiKey, error) {
	if s.revoked {
		return nil, s.err
	}
	return s.MockStore.Get(ctx, jti)
}

func (s *failingRevokedMetadataStore) Revoke(ctx context.Context, jti string) error {
	if err := s.MockStore.Revoke(ctx, jti); err != nil {
		return err
	}
	s.revoked = true
	return nil
}

// Test constants.
const (
	testBulkRevokeAliceJSON = `{"username": "alice"}`
)

// mockAdminChecker is a simple mock for testing that checks if user has "admin-users" group.
// This simulates the SAR check by checking group membership (for test simplicity).
type mockAdminChecker struct {
	adminGroups []string
}

func newMockAdminChecker() *mockAdminChecker {
	return &mockAdminChecker{
		adminGroups: []string{"admin-users"},
	}
}

func (m *mockAdminChecker) IsAdmin(_ context.Context, user *token.UserContext) (bool, error) {
	if user == nil {
		return false, nil
	}
	for _, userGroup := range user.Groups {
		if slices.Contains(m.adminGroups, userGroup) {
			return true, nil
		}
	}
	return false, nil
}

// executeSearchRequest is a test helper that executes a search request and returns the parsed response.
func executeSearchRequest(t *testing.T, handler *Handler, requestBody string, user *token.UserContext) SearchAPIKeysResponse {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
	c.Set("user", user)

	handler.SearchAPIKeys(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	return response
}

// executeBulkRevokeRequest returns the status of a bulk revoke and the number of keys it covers.
func executeBulkRevokeRequest(t *testing.T, handler *Handler, user *token.UserContext, request BulkRevokeRequest) (int, int) {
	t.Helper()
	body, err := json.Marshal(request)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", user)
	handler.BulkRevokeAPIKeys(c)
	var response BulkRevokeResponse
	if w.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	}
	return w.Code, response.RevokedCount
}

type metricsCall struct {
	tenant, result string
}

type spyMetricsRecorder struct {
	keyValidations []metricsCall
	tokenMints     []metricsCall
	rejections     []string
}

func (s *spyMetricsRecorder) RecordKeyValidation(tenant, result string) {
	s.keyValidations = append(s.keyValidations, metricsCall{tenant, result})
}

func (s *spyMetricsRecorder) RecordTokenMint(tenant, result string) {
	s.tokenMints = append(s.tokenMints, metricsCall{tenant, result})
}

func (s *spyMetricsRecorder) RecordRejection(reason string) {
	s.rejections = append(s.rejections, reason)
}

// TestCreateAPIKey_TokenMintMetrics verifies that the token mint counter records
// the correct result label for successful and rejected key creation.
func TestCreateAPIKey_TokenMintMetrics(t *testing.T) {
	tests := []struct {
		name           string
		body           string
		expectedStatus int
		expectedResult string
	}{
		{"success", `{"name": "metric-test-key"}`, http.StatusCreated, "success"},
		{"rejected", `{"name": "bad-key", "expiresIn": "-1h"}`, http.StatusBadRequest, "rejected"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			spy := &spyMetricsRecorder{}
			store := NewMockStore()
			svc := NewServiceWithLogger(store, &config.Config{}, fixedSubSelector{}, logger.Development())
			h := NewHandler(logger.Development(), svc, newMockAdminChecker(), spy, noopSubscriptionAdminResolver{})

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Body = io.NopCloser(strings.NewReader(tt.body))
			c.Set("user", &token.UserContext{
				Username: "alice",
				Groups:   []string{"system:authenticated"},
				Tenant:   "redteam",
			})

			h.CreateAPIKey(c)

			assert.Equal(t, tt.expectedStatus, w.Code)
			require.Len(t, spy.tokenMints, 1)
			assert.Equal(t, "redteam", spy.tokenMints[0].tenant)
			assert.Equal(t, tt.expectedResult, spy.tokenMints[0].result)
		})
	}
}

func TestCreateAPIKey_RejectsAPIKeyAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{TenantName: "redteam"}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	spy := &spyMetricsRecorder{}
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), spy, noopSubscriptionAdminResolver{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", strings.NewReader(`{"name":"escalation-attempt","subscription":"other-sub"}`))
	c.Request.Header.Set("Authorization", "Bearer "+KeyPrefix+"caller_secret")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"system:authenticated"},
		Tenant:   "redteam",
	})

	handler.CreateAPIKey(c)

	require.Equal(t, http.StatusForbidden, w.Code)
	assert.JSONEq(t, `{"error":"API keys cannot create API keys"}`, w.Body.String())
	assert.Empty(t, store.keys, "rejected requests must not persist a child key")
	require.Len(t, spy.tokenMints, 1)
	assert.Equal(t, metricsCall{tenant: "redteam", result: "rejected"}, spy.tokenMints[0])
}

func TestAPIKeyManagementRejectsAPIKeyCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	resolver := &subscriptionAdminResolverStub{scope: &subscription.AdminScope{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	tests := []struct {
		name      string
		method    string
		path      string
		body      string
		message   string
		invoke    func(*Handler, *gin.Context)
		withKeyID bool
	}{
		{
			name:    "get configuration",
			method:  http.MethodGet,
			path:    "/v1/api-keys/config",
			message: "API keys cannot manage API keys",
			invoke:  func(handler *Handler, c *gin.Context) { handler.GetAPIKeyConfig(c) },
		},
		{
			name:    "create",
			method:  http.MethodPost,
			path:    "/v1/api-keys",
			body:    `{"name":"escalation-attempt"}`,
			message: "API keys cannot create API keys",
			invoke:  func(handler *Handler, c *gin.Context) { handler.CreateAPIKey(c) },
		},
		{
			name:    "search",
			method:  http.MethodPost,
			path:    "/v1/api-keys/search",
			body:    `{"filters":{"subscription":"test-ns/subscription-a"}}`,
			message: "API keys cannot manage API keys",
			invoke:  func(handler *Handler, c *gin.Context) { handler.SearchAPIKeys(c) },
		},
		{
			name:      "inspect",
			method:    http.MethodGet,
			path:      "/v1/api-keys/bob-a",
			message:   "API keys cannot manage API keys",
			invoke:    func(handler *Handler, c *gin.Context) { handler.GetAPIKey(c) },
			withKeyID: true,
		},
		{
			name:      "revoke",
			method:    http.MethodDelete,
			path:      "/v1/api-keys/bob-a",
			message:   "API keys cannot manage API keys",
			invoke:    func(handler *Handler, c *gin.Context) { handler.RevokeAPIKey(c) },
			withKeyID: true,
		},
		{
			name:    "bulk revoke",
			method:  http.MethodPost,
			path:    "/v1/api-keys/bulk-revoke",
			body:    `{"subscription":"test-ns/subscription-a"}`,
			message: "API keys cannot manage API keys",
			invoke:  func(handler *Handler, c *gin.Context) { handler.BulkRevokeAPIKeys(c) },
		},
	}

	credentials := []struct {
		name string
		set  func(header http.Header)
	}{
		{
			name: "authorization bearer",
			set:  func(header http.Header) { header.Set("Authorization", "Bearer "+KeyPrefix+"caller") },
		},
		{
			name: "x-api-key",
			set:  func(header http.Header) { header.Set("X-Api-Key", KeyPrefix+"caller") },
		},
	}

	for _, credential := range credentials {
		for _, test := range tests {
			t.Run(credential.name+" "+test.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
				credential.set(c.Request.Header)
				if test.body != "" {
					c.Request.Header.Set("Content-Type", "application/json")
				}
				if test.withKeyID {
					c.Params = gin.Params{{Key: "id", Value: "bob-a"}}
				}
				c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
				c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

				test.invoke(handler, c)

				require.Equal(t, http.StatusForbidden, w.Code)
				assert.JSONEq(t, fmt.Sprintf(`{"error":%q}`, test.message), w.Body.String())
			})
		}
	}

	assert.Equal(t, 0, resolver.calls, "API-key credentials must not reach delegated-admin resolution")
	key, err := store.Get(context.Background(), "bob-a")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status)
}

// TestCreateAPIKey_InvalidGroupNameIs400 verifies that group-name validation
// failures surface as 400 with a helpful message, not as a generic 500.
// Group names come from identity headers minted by the gateway, so this is
// a validation outcome, not a server error.
func TestCreateAPIKey_InvalidGroupNameIs400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	svc := NewServiceWithLogger(store, &config.Config{}, fixedSubSelector{}, logger.Development())
	spy := &spyMetricsRecorder{}
	h := NewHandler(logger.Development(), svc, newMockAdminChecker(), spy, noopSubscriptionAdminResolver{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", strings.NewReader(`{"name":"slash-key"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"/Engineering", "unsafe;group"},
		Tenant:   "redteam",
	})

	h.CreateAPIKey(c)

	require.Equal(t, http.StatusBadRequest, w.Code)
	// Assert the functional contract only: the offending group is echoed in
	// the response. The exact wording of the message is free to change.
	assert.Contains(t, w.Body.String(), "unsafe;group", "response should identify the offending group")
	assert.Empty(t, store.keys, "rejected requests must not persist a key")
	require.Len(t, spy.tokenMints, 1)
	assert.Equal(t, metricsCall{tenant: "redteam", result: "rejected"}, spy.tokenMints[0])
}

func TestValidateAPIKey_RecordsValidationMetric(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	spy := &spyMetricsRecorder{}
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), spy, noopSubscriptionAdminResolver{})

	// Create a key via service so hash and subscription are correct
	resp, err := service.CreateAPIKey(
		context.Background(), "alice", []string{"system:authenticated"},
		"Val Key", "", nil, false, "", "redteam", nil,
		KeyOrigin{},
	)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/api-keys/validate", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(
		fmt.Sprintf(`{"key": "%s"}`, resp.Key)))

	handler.ValidateAPIKeyHandler(c)

	assert.Equal(t, http.StatusOK, w.Code)
	require.Len(t, spy.keyValidations, 1)
	assert.Equal(t, "redteam", spy.keyValidations[0].tenant)
	assert.Equal(t, "valid", spy.keyValidations[0].result)
}

func TestValidateAPIKey_RecordsUnauthorizedRejection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	spy := &spyMetricsRecorder{}
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), spy, noopSubscriptionAdminResolver{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/api-keys/validate", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(`{"key": "invalid-key"}`))

	handler.ValidateAPIKeyHandler(c)

	assert.Equal(t, http.StatusOK, w.Code)
	require.Len(t, spy.rejections, 1)
	assert.Equal(t, "unauthorized", spy.rejections[0])
}

// TestValidateAPIKeyHandler_EmptyGroupsInResponse verifies that the HTTP
// response body from ValidateAPIKeyHandler includes "groups":[] when the
// key was created with no groups. With omitempty the field would be dropped,
// causing the gateway CEL expression to fail with "no such key" → 403.
func TestValidateAPIKeyHandler_EmptyGroupsInResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	spy := &spyMetricsRecorder{}
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), spy, noopSubscriptionAdminResolver{})

	// Create a key with no groups (nil)
	resp, err := service.CreateAPIKey(
		t.Context(), "alice", nil,
		"Empty Groups Key", "", nil, false, "", "redteam", nil,
		KeyOrigin{},
	)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/api-keys/validate", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(
		fmt.Sprintf(`{"key": "%s"}`, resp.Key)))

	handler.ValidateAPIKeyHandler(c)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"groups":[]`,
		"HTTP response body must include groups key even when empty")
}

func TestIsAuthorizedForKey(t *testing.T) {
	store := NewMockStore()
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		noopSubscriptionAdminResolver{},
	)
	ctx := context.Background()
	authorize := func(t *testing.T, user *token.UserContext, key ApiKey) bool {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/"+key.ID, nil)

		authorized, _, err := handler.isAuthorizedForKey(ctx, user, nil, &key, "api-key-get")
		require.NoError(t, err)
		return authorized
	}

	t.Run("OwnerCanAccess", func(t *testing.T) {
		user := &token.UserContext{Username: "alice", Groups: []string{"users"}, Tenant: "test-tenant"}
		key := ApiKey{ID: "key-1", Username: "alice", Tenant: "test-tenant"}
		assert.True(t, authorize(t, user, key))
	})

	t.Run("NonOwnerCannotAccess", func(t *testing.T) {
		user := &token.UserContext{Username: "bob", Groups: []string{"users"}, Tenant: "test-tenant"}
		key := ApiKey{ID: "key-1", Username: "alice", Tenant: "test-tenant"}
		assert.False(t, authorize(t, user, key))
	})

	t.Run("AdminCanAccessAnyKey", func(t *testing.T) {
		admin := &token.UserContext{Username: "admin", Groups: []string{"admin-users"}, Tenant: "test-tenant"}
		key := ApiKey{ID: "key-1", Username: "alice", Tenant: "test-tenant"}
		assert.True(t, authorize(t, admin, key))
	})

	t.Run("CrossTenantOwnerDenied", func(t *testing.T) {
		user := &token.UserContext{Username: "alice", Groups: []string{"users"}, Tenant: "tenant-b"}
		key := ApiKey{ID: "key-1", Username: "alice", Tenant: "tenant-a"}
		assert.False(t, authorize(t, user, key), "same username but different tenant should be denied")
	})

	t.Run("CrossTenantAdminDenied", func(t *testing.T) {
		admin := &token.UserContext{Username: "admin", Groups: []string{"admin-users"}, Tenant: "tenant-b"}
		key := ApiKey{ID: "key-1", Username: "alice", Tenant: "tenant-a"}
		assert.False(t, authorize(t, admin, key), "admin from different tenant should be denied")
	})
}

func TestNewHandlerRequiresSubscriptionAdminResolver(t *testing.T) {
	assert.PanicsWithValue(t, "adminResolver cannot be nil", func() {
		NewHandler(logger.Development(), nil, newMockAdminChecker(), nil, nil)
	})
}

func TestResolveSubscriptionAdminFailsClosedWithoutResolver(t *testing.T) {
	handler := &Handler{}
	user := &token.UserContext{Username: "alice", Tenant: "test-tenant"}

	scope, adminErr, err := handler.resolveSubscriptionAdmin(
		verifiedIdentityForSubscriptionAdmin(),
		"test-ns/subscription-a",
		user,
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "subscription admin resolver is not configured")
	assert.Nil(t, scope)
	assert.Nil(t, adminErr)
}

// ============================================================
// SEARCH API TESTS (POST /v1/api-keys/search)
// ============================================================

func TestSearchAPIKeys_EmptyRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	// Create test keys
	ctx := context.Background()
	err := store.AddKey(ctx, testUser.Username, "key-1", "hash-1", "Key 1", "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, testUser.Username, "key-2", "hash-2", "Key 2", "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	// Create a revoked key
	err = store.AddKey(ctx, testUser.Username, "key-3", "hash-3", "Key 3", "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.Revoke(ctx, "key-3")
	require.NoError(t, err)

	// Empty request should use defaults: all statuses, created_at desc, limit 50
	requestBody := `{}`

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
	c.Set("user", testUser)

	handler.SearchAPIKeys(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)

	assert.Equal(t, "list", response.Object)
	assert.Len(t, response.Data, 3, "should return all keys (all statuses) by default")
	assert.False(t, response.HasMore)
}

func TestSearchAPIKeys_Pagination(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	// Add 75 keys to test pagination
	ctx := context.Background()
	for i := 1; i <= 75; i++ {
		keyID := fmt.Sprintf("key-%d", i)
		keyHash := fmt.Sprintf("hash-%d", i)
		name := fmt.Sprintf("Key %d", i)
		err := store.AddKey(ctx, testUser.Username, keyID, keyHash, name, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
		require.NoError(t, err)
	}

	t.Run("DefaultPagination", func(t *testing.T) {
		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, "list", response.Object)
		assert.Len(t, response.Data, 50, "should use default limit of 50")
		assert.True(t, response.HasMore, "should indicate more pages exist")
	})

	t.Run("CustomPagination", func(t *testing.T) {
		requestBody := `{"pagination": {"limit": 10, "offset": 0}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Len(t, response.Data, 10)
		assert.True(t, response.HasMore)
	})

	t.Run("InvalidLimit", func(t *testing.T) {
		requestBody := `{"pagination": {"limit": 0}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"], "limit must be at least 1")
	})

	t.Run("NegativeOffset", func(t *testing.T) {
		requestBody := `{"pagination": {"limit": 10, "offset": -1}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"], "offset must be non-negative")
	})
}

func TestSearchAPIKeys_StatusFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()
	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	// Create active and revoked keys
	err := store.AddKey(ctx, testUser.Username, "active-key", "active-hash", "Active Key", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, testUser.Username, "revoked-key", "revoked-hash", "Revoked Key", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.Revoke(ctx, "revoked-key")
	require.NoError(t, err)

	t.Run("DefaultAllStatuses", func(t *testing.T) {
		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 2, "should return all keys (all statuses) by default")
		// Verify we got both active and revoked keys
		statuses := make(map[Status]int)
		for _, key := range response.Data {
			statuses[key.Status]++
		}
		assert.Equal(t, 1, statuses[StatusActive], "should have 1 active key")
		assert.Equal(t, 1, statuses[StatusRevoked], "should have 1 revoked key")
	})

	t.Run("ExplicitActiveFilter", func(t *testing.T) {
		requestBody := `{"filters": {"status": ["active"]}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 1)
		assert.Equal(t, StatusActive, response.Data[0].Status)
	})

	t.Run("RevokedFilter", func(t *testing.T) {
		requestBody := `{"filters": {"status": ["revoked"]}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 1)
		assert.Equal(t, StatusRevoked, response.Data[0].Status)
	})

	t.Run("AllStatuses", func(t *testing.T) {
		requestBody := `{"filters": {"status": ["active", "revoked", "expired"]}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 2, "should return all keys")
	})

	t.Run("InvalidStatusReturnsError", func(t *testing.T) {
		requestBody := `{"filters": {"status": ["invalid"]}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"], "invalid status")
	})
}

func TestSearchAPIKeys_SubscriptionFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()
	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	err := store.AddKey(ctx, testUser.Username, "key-sub-a", "hash-a", "Key A", "", []string{"system:authenticated"}, "subscription-a", "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, testUser.Username, "key-sub-b", "hash-b", "Key B", "", []string{"system:authenticated"}, "subscription-b", "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("FilterBySubscription", func(t *testing.T) {
		requestBody := `{"filters": {"subscription": "subscription-a"}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 1)
		assert.Equal(t, "subscription-a", response.Data[0].Subscription)
	})

	t.Run("NoFilterReturnsAll", func(t *testing.T) {
		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 2, "should return all keys when no subscription filter")
	})
}

func TestSearchAPIKeys_Sorting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()
	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	// Create keys with different names
	err := store.AddKey(ctx, testUser.Username, "key-1", "hash-1", "Charlie", "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, testUser.Username, "key-2", "hash-2", "Alice", "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, testUser.Username, "key-3", "hash-3", "Bob", "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("DefaultSort_CreatedAtDesc", func(t *testing.T) {
		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		// Should be sorted by created_at desc (all 3 keys present)
		assert.Len(t, response.Data, 3)
		// Don't check exact order as timing may vary, just verify all keys are returned
		names := []string{response.Data[0].Name, response.Data[1].Name, response.Data[2].Name}
		assert.Contains(t, names, "Alice")
		assert.Contains(t, names, "Bob")
		assert.Contains(t, names, "Charlie")
	})

	t.Run("SortByNameAsc", func(t *testing.T) {
		requestBody := `{"sort": {"by": "name", "order": "asc"}}`
		response := executeSearchRequest(t, handler, requestBody, testUser)

		assert.Len(t, response.Data, 3)
		assert.Equal(t, "Alice", response.Data[0].Name)
		assert.Equal(t, "Bob", response.Data[1].Name)
		assert.Equal(t, "Charlie", response.Data[2].Name)
	})

	t.Run("SortByNameDesc", func(t *testing.T) {
		requestBody := `{"sort": {"by": "name", "order": "desc"}}`
		response := executeSearchRequest(t, handler, requestBody, testUser)

		assert.Len(t, response.Data, 3)
		assert.Equal(t, "Charlie", response.Data[0].Name)
		assert.Equal(t, "Bob", response.Data[1].Name)
		assert.Equal(t, "Alice", response.Data[2].Name)
	})

	t.Run("CaseInsensitiveOrder", func(t *testing.T) {
		requestBody := `{"sort": {"by": "name", "order": "ASC"}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 3)
	})

	t.Run("InvalidSortField", func(t *testing.T) {
		requestBody := `{"sort": {"by": "invalid_field"}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"], "invalid sort.by")
	})

	t.Run("InvalidSortOrder", func(t *testing.T) {
		requestBody := `{"sort": {"order": "invalid"}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"], "invalid sort.order")
	})
}

func TestSearchAPIKeys_AdminVsRegularUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create keys for multiple users
	users := []string{"alice", "bob"}
	for _, username := range users {
		for i := 1; i <= 2; i++ {
			keyID := fmt.Sprintf("%s-key-%d", username, i)
			keyHash := fmt.Sprintf("%s-hash-%d", username, i)
			name := fmt.Sprintf("%s Key %d", username, i)
			err := store.AddKey(ctx, username, keyID, keyHash, name, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
			require.NoError(t, err)
		}
	}

	t.Run("AdminSeesAllKeys", func(t *testing.T) {
		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users"},
			Tenant:   "test-tenant",
		}

		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", adminUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 4, "admin should see all 4 keys")
	})

	t.Run("RegularUserOnlySeesOwnKeys", func(t *testing.T) {
		regularUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"system:authenticated"},
			Tenant:   "test-tenant",
		}

		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", regularUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 2, "regular user should only see own keys")
		for _, key := range response.Data {
			assert.Equal(t, "alice", key.Username)
		}
	})

	t.Run("RegularUserCannotFilterOtherUser", func(t *testing.T) {
		regularUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"system:authenticated"},
			Tenant:   "test-tenant",
		}

		requestBody := `{"filters": {"username": "bob"}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", regularUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("AdminCanFilterByUsername", func(t *testing.T) {
		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users"},
			Tenant:   "test-tenant",
		}

		requestBody := `{"filters": {"username": "alice"}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", adminUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 2)
		for _, key := range response.Data {
			assert.Equal(t, "alice", key.Username)
		}
	})
}

func TestSearchAPIKeys_AdminFiltersByUsernameAndStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create 6 keys total: alice (2 active, 1 revoked), bob (2 active, 1 revoked)
	users := []string{"alice", "bob"}
	for _, username := range users {
		// Create 2 active keys
		for i := 1; i <= 2; i++ {
			keyID := fmt.Sprintf("%s-active-%d", username, i)
			keyHash := fmt.Sprintf("%s-hash-active-%d", username, i)
			name := fmt.Sprintf("%s Active Key %d", username, i)
			err := store.AddKey(ctx, username, keyID, keyHash, name, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
			require.NoError(t, err)
		}
		// Create 1 revoked key
		keyID := fmt.Sprintf("%s-revoked", username)
		keyHash := fmt.Sprintf("%s-hash-revoked", username)
		name := fmt.Sprintf("%s Revoked Key", username)
		err := store.AddKey(ctx, username, keyID, keyHash, name, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
		require.NoError(t, err)
		err = store.Revoke(ctx, keyID)
		require.NoError(t, err)
	}

	adminUser := &token.UserContext{
		Username: "admin",
		Groups:   []string{"admin-users"},
		Tenant:   "test-tenant",
	}

	t.Run("AliceActiveKeys", func(t *testing.T) {
		requestBody := `{"filters": {"username": "alice", "status": ["active"]}}`
		response := executeSearchRequest(t, handler, requestBody, adminUser)

		assert.Len(t, response.Data, 2, "alice should have 2 active keys")
		for _, key := range response.Data {
			assert.Equal(t, "alice", key.Username)
			assert.Equal(t, StatusActive, key.Status)
		}
	})

	t.Run("AliceRevokedKeys", func(t *testing.T) {
		requestBody := `{"filters": {"username": "alice", "status": ["revoked"]}}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", adminUser)

		handler.SearchAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Len(t, response.Data, 1, "alice should have 1 revoked key")
		assert.Equal(t, "alice", response.Data[0].Username)
		assert.Equal(t, StatusRevoked, response.Data[0].Status)
	})

	t.Run("BobActiveKeys", func(t *testing.T) {
		requestBody := `{"filters": {"username": "bob", "status": ["active"]}}`
		response := executeSearchRequest(t, handler, requestBody, adminUser)

		assert.Len(t, response.Data, 2, "bob should have 2 active keys")
		for _, key := range response.Data {
			assert.Equal(t, "bob", key.Username)
			assert.Equal(t, StatusActive, key.Status)
		}
	})
}

// ============================================================
// BULK REVOKE TESTS (POST /v1/api-keys/bulk-revoke)
// ============================================================

func TestBulkRevokeAPIKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create keys for alice and bob
	for i := 1; i <= 3; i++ {
		keyID := fmt.Sprintf("alice-key-%d", i)
		keyHash := fmt.Sprintf("alice-hash-%d", i)
		name := fmt.Sprintf("Alice Key %d", i)
		err := store.AddKey(ctx, "alice", keyID, keyHash, name, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
		require.NoError(t, err)
	}

	for i := 1; i <= 2; i++ {
		keyID := fmt.Sprintf("bob-key-%d", i)
		keyHash := fmt.Sprintf("bob-hash-%d", i)
		name := fmt.Sprintf("Bob Key %d", i)
		err := store.AddKey(ctx, "bob", keyID, keyHash, name, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
		require.NoError(t, err)
	}

	t.Run("UserCanRevokeOwnKeys", func(t *testing.T) {
		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"system:authenticated"},
			Tenant:   "test-tenant",
		}

		requestBody := testBulkRevokeAliceJSON

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", aliceUser)

		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response BulkRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 3, response.RevokedCount)
		assert.Contains(t, response.Message, "Successfully revoked 3")
	})

	t.Run("UserCannotRevokeOtherKeys", func(t *testing.T) {
		bobUser := &token.UserContext{
			Username: "bob",
			Groups:   []string{"system:authenticated"},
			Tenant:   "test-tenant",
		}

		requestBody := testBulkRevokeAliceJSON

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", bobUser)

		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("AdminCanRevokeAnyUserKeys", func(t *testing.T) {
		// Re-add alice keys (they were revoked in first test)
		for i := 4; i <= 6; i++ {
			keyID := fmt.Sprintf("alice-key-%d", i)
			keyHash := fmt.Sprintf("alice-hash-%d", i)
			name := fmt.Sprintf("Alice Key %d", i)
			err := store.AddKey(ctx, "alice", keyID, keyHash, name, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
			require.NoError(t, err)
		}

		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users"},
			Tenant:   "test-tenant",
		}

		requestBody := testBulkRevokeAliceJSON

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", adminUser)

		//nolint:contextcheck // Gin handlers receive *gin.Context which contains the context.
		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response BulkRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 3, response.RevokedCount)
	})

	t.Run("RevokeAlreadyRevokedReturnsZero", func(t *testing.T) {
		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"system:authenticated"},
			Tenant:   "test-tenant",
		}

		requestBody := testBulkRevokeAliceJSON

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", aliceUser)

		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response BulkRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 0, response.RevokedCount, "no active keys to revoke")
	})

	t.Run("MissingUsernameReturnsError", func(t *testing.T) {
		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"system:authenticated"},
			Tenant:   "test-tenant",
		}

		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", aliceUser)

		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

// ============================================================
// CREATE API KEY TESTS
// ============================================================

func TestUserCanCreateOwnKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	regularUser := &token.UserContext{
		Username: "alice",
		Groups:   []string{"tier-free", "system:authenticated"},
		Tenant:   "test-tenant",
	}

	requestBody := `{"name": "my-key"}`

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
	c.Set("user", regularUser)

	handler.CreateAPIKey(c)

	assert.Equal(t, http.StatusCreated, w.Code)
	var response CreateAPIKeyResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)

	assert.Equal(t, testSubscriptionName, response.Subscription)

	// Verify key is owned by alice with her actual groups
	meta, err := store.Get(context.Background(), response.ID)
	require.NoError(t, err)
	assert.Equal(t, "alice", meta.Username)
	assert.Equal(t, []string{"tier-free", "system:authenticated"}, meta.Groups)
	assert.Equal(t, testSubscriptionName, meta.Subscription)
}

func TestCreateAPIKey_WithExplicitSubscription(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	user := &token.UserContext{Username: "alice", Groups: []string{"system:authenticated"}, Tenant: "test-tenant"}
	body := `{"name": "k1", "subscription": "custom-sub"}`

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(body))
	c.Set("user", user)

	handler.CreateAPIKey(c)
	require.Equal(t, http.StatusCreated, w.Code)

	var response CreateAPIKeyResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, "custom-sub", response.Subscription)

	meta, err := store.Get(context.Background(), response.ID)
	require.NoError(t, err)
	assert.Equal(t, "custom-sub", meta.Subscription)
}

func TestCreateAPIKey_SubscriptionSelectErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	user := &token.UserContext{Username: "alice", Groups: []string{"system:authenticated"}, Tenant: "test-tenant"}

	tests := []struct {
		name string
		sel  errSubSelector
		body string
	}{
		{
			name: "explicit subscription not found",
			sel: errSubSelector{
				selectErr: &subscription.SubscriptionNotFoundError{Subscription: "missing-sub"},
			},
			body: `{"name": "k1", "subscription": "missing-sub"}`,
		},
		{
			name: "explicit subscription access denied",
			sel: errSubSelector{
				selectErr: &subscription.AccessDeniedError{Subscription: "other-sub"},
			},
			body: `{"name": "k1", "subscription": "other-sub"}`,
		},
		{
			name: "no accessible subscription when omitting field",
			sel: errSubSelector{
				highestPriorityErr: &subscription.NoSubscriptionError{},
			},
			body: `{"name": "k1"}`,
		},
		{
			name: "multiple accessible subscriptions when omitting field",
			sel: errSubSelector{
				highestPriorityErr: &subscription.MultipleSubscriptionsError{
					Subscriptions: []string{"sub-a", "sub-b"},
				},
			},
			body: `{"name": "k1"}`,
		},
		{
			name: "requested model not in explicit subscription",
			sel: errSubSelector{
				selectErr: &subscription.ModelNotInSubscriptionError{
					Subscription: "custom-sub",
					Model:        "llm/missing-model",
				},
			},
			body: `{"name": "k1", "subscription": "custom-sub"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewMockStore()
			cfg := &config.Config{}
			service := NewServiceWithLogger(store, cfg, tt.sel, logger.Development())
			h := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Body = io.NopCloser(strings.NewReader(tt.body))
			c.Set("user", user)

			h.CreateAPIKey(c)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, apiKeySubscriptionResolutionErrCode, resp["code"])
			assert.Equal(t, apiKeySubscriptionResolutionErrMsg, resp["error"])

			res, err := store.Search(context.Background(), user.Username, user.Tenant,
				&SearchFilters{}, &SortParams{By: DefaultSortBy, Order: DefaultSortOrder},
				&PaginationParams{Limit: 10, Offset: 0})
			require.NoError(t, err)
			assert.Empty(t, res.Keys, "no key should be persisted on subscription resolution failure")
		})
	}
}

func TestCreateAPIKey_SubscriptionNotReady(t *testing.T) {
	gin.SetMode(gin.TestMode)
	user := &token.UserContext{Username: "alice", Groups: []string{"system:authenticated"}, Tenant: "test-tenant"}

	for _, tt := range []struct {
		name       string
		phase      string
		wantStatus int
	}{
		{name: "Failed", phase: "Failed", wantStatus: http.StatusForbidden},
		{name: "unreconciled", phase: "", wantStatus: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := NewMockStore()
			selector := errSubSelector{selectErr: &subscription.ModelUnhealthyError{
				Subscription: "custom-sub",
				Phase:        tt.phase,
				Reason:       "SubscriptionNotReady",
				Message:      "selector message",
			}}
			service := NewServiceWithLogger(store, &config.Config{}, selector, logger.Development())
			h := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/api-keys",
				strings.NewReader(`{"name": "k1", "subscription": "custom-sub"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("user", user)

			h.CreateAPIKey(c)

			assert.Equal(t, tt.wantStatus, w.Code)
			assert.JSONEq(t, `{"error":"selector message","code":"subscription_not_ready"}`, w.Body.String())

			res, err := store.Search(t.Context(), user.Username, user.Tenant,
				&SearchFilters{}, &SortParams{By: DefaultSortBy, Order: DefaultSortOrder},
				&PaginationParams{Limit: 10, Offset: 0})
			require.NoError(t, err)
			assert.Empty(t, res.Keys, "no key should be persisted for a subscription that is not ready")
		})
	}
}

func TestIsAPIKeyBearerTrimsCredentialWhitespace(t *testing.T) {
	assert.True(t, isAPIKeyBearer("Bearer   "+KeyPrefix+"caller"))
	assert.True(t, isAPIKeyBearer("Bearer\t"+KeyPrefix+"caller"))
	assert.False(t, isAPIKeyBearer("Bearer  "+KeyPrefix[:len(KeyPrefix)-1]+"caller"))
}

// ============================================================
// GET API KEY HANDLER TESTS (GET /v1/api-keys/:id)
// ============================================================

func TestGetAPIKeyHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	// Create test keys for alice and bob
	aliceKey := &ApiKey{
		ID:           "alice-key-1",
		Username:     "alice",
		Groups:       []string{"tier-free"},
		Name:         "Alice's Key",
		Status:       StatusActive,
		CreationDate: "2025-01-15T10:00:00Z",
	}
	bobKey := &ApiKey{
		ID:           "bob-key-1",
		Username:     "bob",
		Groups:       []string{"tier-premium"},
		Name:         "Bob's Key",
		Status:       StatusActive,
		CreationDate: "2025-01-16T10:00:00Z",
	}

	// Add keys to store
	err := store.AddKey(context.Background(), aliceKey.Username, aliceKey.ID, "hash1", aliceKey.Name, "", aliceKey.Groups, testSubscriptionName,
		"test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(context.Background(), bobKey.Username, bobKey.ID, "hash2", bobKey.Name, "", bobKey.Groups, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Helper function to test successful key retrieval
	testSuccessfulGetKey := func(t *testing.T, user *token.UserContext, keyID string) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/"+keyID, nil)
		c.Set("user", user)
		c.Params = gin.Params{{Key: "id", Value: keyID}}

		handler.GetAPIKey(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response ApiKey
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, keyID, response.ID)
		assert.Equal(t, "alice", response.Username)
		assert.Equal(t, testSubscriptionName, response.Subscription)
	}

	t.Run("OwnerCanGetOwnKey", func(t *testing.T) {
		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"tier-free"},
			Tenant:   "test-tenant",
		}
		testSuccessfulGetKey(t, aliceUser, "alice-key-1")
	})

	t.Run("RegularUserCannotGetOthersKey_IDOR_Protection", func(t *testing.T) {
		// Bob trying to access Alice's key
		bobUser := &token.UserContext{
			Username: "bob",
			Groups:   []string{"tier-premium"},
			Tenant:   "test-tenant",
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/alice-key-1", nil)
		c.Set("user", bobUser)
		c.Params = gin.Params{{Key: "id", Value: "alice-key-1"}}

		handler.GetAPIKey(c)

		// IDOR Protection: Return 404 instead of 403 to prevent key enumeration
		assert.Equal(t, http.StatusNotFound, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "API key not found", response["error"])
	})

	t.Run("AdminCanGetAnyKey", func(t *testing.T) {
		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users"},
			Tenant:   "test-tenant",
		}
		testSuccessfulGetKey(t, adminUser, "alice-key-1")
	})

	t.Run("NonExistentKeyReturns404", func(t *testing.T) {
		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"tier-free"},
			Tenant:   "test-tenant",
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/non-existent", nil)
		c.Set("user", aliceUser)
		c.Params = gin.Params{{Key: "id", Value: "non-existent"}}

		handler.GetAPIKey(c)

		assert.Equal(t, http.StatusNotFound, w.Code)
	})
}

// ============================================================
// REVOKE API KEY HANDLER TESTS (DELETE /v1/api-keys/:id)
// ============================================================

// testRevokeKeySuccess is a helper to test successful key revocation.
func testRevokeKeySuccess(t *testing.T, user *token.UserContext) {
	t.Helper()
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	// Create alice's key
	err := store.AddKey(context.Background(), "alice", "alice-key-1", "hash1", "Alice's Key", "", []string{"tier-free"}, testSubscriptionName,
		"test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodDelete, "/v1/api-keys/alice-key-1", nil)
	c.Set("user", user)
	c.Params = gin.Params{{Key: "id", Value: "alice-key-1"}}

	handler.RevokeAPIKey(c)

	// Per OpenAPI spec: returns 200 with revoked key metadata
	assert.Equal(t, http.StatusOK, w.Code)
	var response ApiKey
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	assert.Equal(t, "alice-key-1", response.ID)
	assert.Equal(t, StatusRevoked, response.Status)

	// Verify key is revoked in store
	key, err := store.Get(context.Background(), "alice-key-1")
	require.NoError(t, err)
	assert.Equal(t, StatusRevoked, key.Status)
}

func TestRevokeAPIKeyHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("OwnerCanRevokeOwnKey", func(t *testing.T) {
		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"tier-free"},
			Tenant:   "test-tenant",
		}
		testRevokeKeySuccess(t, aliceUser)
	})

	t.Run("RegularUserCannotRevokeOthersKey_IDOR_Protection", func(t *testing.T) {
		store := NewMockStore()
		cfg := &config.Config{}
		service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
		handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

		// Create alice's key
		err := store.AddKey(context.Background(), "alice", "alice-key-1", "hash1", "Alice's Key", "", []string{"tier-free"}, testSubscriptionName,
			"test-tenant", nil, false, nil, KeyOrigin{})
		require.NoError(t, err)

		// Bob trying to revoke Alice's key
		bobUser := &token.UserContext{
			Username: "bob",
			Groups:   []string{"tier-premium"},
			Tenant:   "test-tenant",
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodDelete, "/v1/api-keys/alice-key-1", nil)
		c.Set("user", bobUser)
		c.Params = gin.Params{{Key: "id", Value: "alice-key-1"}}

		handler.RevokeAPIKey(c)

		// IDOR Protection: Return 404 instead of 403 to prevent key enumeration
		assert.Equal(t, http.StatusNotFound, w.Code)
		var response map[string]string
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "API key not found", response["error"])

		// Verify key was NOT revoked
		key, err := store.Get(context.Background(), "alice-key-1")
		require.NoError(t, err)
		assert.Equal(t, StatusActive, key.Status)
	})

	t.Run("AdminCanRevokeAnyKey", func(t *testing.T) {
		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users"},
			Tenant:   "test-tenant",
		}
		testRevokeKeySuccess(t, adminUser)
	})

	t.Run("NonExistentKeyReturns404", func(t *testing.T) {
		store := NewMockStore()
		cfg := &config.Config{}
		service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
		handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"tier-free"},
			Tenant:   "test-tenant",
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodDelete, "/v1/api-keys/non-existent", nil)
		c.Set("user", aliceUser)
		c.Params = gin.Params{{Key: "id", Value: "non-existent"}}

		handler.RevokeAPIKey(c)

		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("CannotRevokeAlreadyRevokedKey", func(t *testing.T) {
		store := NewMockStore()
		cfg := &config.Config{}
		service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
		handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

		// Create and immediately revoke alice's key
		err := store.AddKey(context.Background(), "alice", "alice-key-1", "hash1", "Alice's Key", "", []string{"tier-free"}, testSubscriptionName,
			"test-tenant", nil, false, nil, KeyOrigin{})
		require.NoError(t, err)
		err = store.Revoke(context.Background(), "alice-key-1")
		require.NoError(t, err)

		aliceUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"tier-free"},
			Tenant:   "test-tenant",
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodDelete, "/v1/api-keys/alice-key-1", nil)
		c.Set("user", aliceUser)
		c.Params = gin.Params{{Key: "id", Value: "alice-key-1"}}

		handler.RevokeAPIKey(c)

		// Already revoked key returns 404 (not found among active keys)
		assert.Equal(t, http.StatusNotFound, w.Code)
	})
}

// ============================================================
// EPHEMERAL API KEY TESTS
// ============================================================

func TestCreateEphemeralAPIKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	testUser := &token.UserContext{
		Username: "playground-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	t.Run("EphemeralKeyBindsSubscriptionAtMint", func(t *testing.T) {
		requestBody := `{"ephemeral": true}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.CreateAPIKey(c)

		require.Equal(t, http.StatusCreated, w.Code)
		var response CreateAPIKeyResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))

		assert.Equal(t, testSubscriptionName, response.Subscription,
			"ephemeral mint response should include bound subscription")

		meta, err := store.Get(context.Background(), response.ID)
		require.NoError(t, err)
		assert.Equal(t, testSubscriptionName, meta.Subscription,
			"stored key metadata should include subscription")

		valResult, err := service.ValidateAPIKey(context.Background(), response.Key)
		require.NoError(t, err)
		require.True(t, valResult.Valid, "ephemeral key should validate")
		assert.Equal(t, testSubscriptionName, valResult.Subscription,
			"validation result should echo subscription for Authorino")
	})

	t.Run("EphemeralKeyWithoutName", func(t *testing.T) {
		requestBody := `{"ephemeral": true}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.CreateAPIKey(c)

		assert.Equal(t, http.StatusCreated, w.Code)
		var response CreateAPIKeyResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		// Name should be auto-generated
		assert.Contains(t, response.Name, "ephemeral-")
		// Expiration should be set (1hr default)
		assert.NotNil(t, response.ExpiresAt)
		// Ephemeral flag should be true in response
		assert.True(t, response.Ephemeral, "ephemeral should be true in response")
	})

	t.Run("EphemeralKeyWithName", func(t *testing.T) {
		requestBody := `{"ephemeral": true, "name": "my-playground-key"}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.CreateAPIKey(c)

		assert.Equal(t, http.StatusCreated, w.Code)
		var response CreateAPIKeyResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, "my-playground-key", response.Name)
		// Ephemeral flag should be true in response
		assert.True(t, response.Ephemeral, "ephemeral should be true in response")
	})

	t.Run("NonEphemeralRequiresName", func(t *testing.T) {
		requestBody := `{}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.CreateAPIKey(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"], "name is required")
	})

	t.Run("EphemeralKeyExceedsMaxExpiration", func(t *testing.T) {
		// Try to create ephemeral key with 2hr expiration (exceeds 1hr max)
		requestBody := `{"ephemeral": true, "expiresIn": "2h"}`

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
		c.Set("user", testUser)

		handler.CreateAPIKey(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]string
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"], "cannot exceed 1h0m0s")
	})
}

// ============================================================
// CLEANUP EXPIRED EPHEMERAL KEYS TESTS (POST /internal/v1/api-keys/cleanup)
// ============================================================

func TestCleanupExpiredEphemeralKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create regular active key (should NOT be deleted)
	err := store.AddKey(ctx, "alice", "regular-key", "hash-1", "Regular Key", "", []string{"users"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create active ephemeral key with future expiration (should NOT be deleted)
	futureExpiry := time.Now().Add(30 * time.Minute)
	err = store.AddKey(ctx, "alice", "active-ephemeral", "hash-2", "Active Ephemeral", "", []string{"users"}, testSubscriptionName,
		"test-tenant", &futureExpiry, true, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create expired ephemeral key (should be deleted)
	pastExpiry := time.Now().Add(-1 * time.Hour)
	err = store.AddKey(ctx, "alice", "expired-ephemeral", "hash-3", "Expired Ephemeral", "", []string{"users"}, testSubscriptionName,
		"test-tenant", &pastExpiry, true, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create another expired ephemeral key (should be deleted)
	pastExpiry2 := time.Now().Add(-2 * time.Hour)
	err = store.AddKey(ctx, "bob", "expired-ephemeral-2", "hash-4", "Expired Ephemeral 2", "", []string{"users"}, testSubscriptionName,
		"test-tenant", &pastExpiry2, true, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create expired ephemeral key within 30-minute grace period (should NOT be deleted)
	recentExpiry := time.Now().Add(-10 * time.Minute)
	err = store.AddKey(ctx, "alice", "recently-expired-ephemeral", "hash-5", "Recently Expired Ephemeral", "", []string{"users"}, testSubscriptionName,
		"test-tenant", &recentExpiry, true, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("DeletesExpiredEphemeralKeys", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/api-keys/cleanup", nil)

		//nolint:contextcheck // Gin handlers receive *gin.Context which contains the context.
		handler.CleanupExpiredEphemeralKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response CleanupResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, int64(2), response.DeletedCount)
		assert.Contains(t, response.Message, "2 expired ephemeral key(s)")

		// Verify expired keys are gone
		_, err = store.Get(ctx, "expired-ephemeral")
		require.ErrorIs(t, err, ErrKeyNotFound)
		_, err = store.Get(ctx, "expired-ephemeral-2")
		require.ErrorIs(t, err, ErrKeyNotFound)

		// Verify regular, active ephemeral, and recently-expired (within grace period) keys still exist
		_, err = store.Get(ctx, "regular-key")
		require.NoError(t, err)
		_, err = store.Get(ctx, "active-ephemeral")
		require.NoError(t, err)
		_, err = store.Get(ctx, "recently-expired-ephemeral")
		require.NoError(t, err)
	})

	t.Run("NoExpiredKeysReturnsZero", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/api-keys/cleanup", nil)

		handler.CleanupExpiredEphemeralKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response CleanupResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, int64(0), response.DeletedCount)
	})
}

func TestRevokeTenantAPIKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()

	t.Run("RevokesTenantKeys", func(t *testing.T) {
		store := NewMockStore()
		cfg := &config.Config{TenantName: "test-tenant"}
		service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
		handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

		require.NoError(t, store.AddKey(ctx, "alice", "tenant-delete-1", "tenant-delete-hash-1", "Key 1", "", []string{"users"}, testSubscriptionName,
			"test-tenant", nil, false, nil, KeyOrigin{}))
		require.NoError(t, store.AddKey(ctx, "bob", "tenant-delete-2", "tenant-delete-hash-2", "Key 2", "", []string{"users"}, testSubscriptionName,
			"test-tenant", nil, false, nil, KeyOrigin{}))
		require.NoError(t, store.AddKey(ctx, "carol", "other-tenant-key", "other-tenant-hash", "Other", "", []string{"users"}, testSubscriptionName,
			"other-tenant", nil, false, nil, KeyOrigin{}))

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodDelete, "/internal/v1/tenants/test-tenant/api-keys", nil)
		c.Params = gin.Params{{Key: "tenant", Value: "test-tenant"}}

		//nolint:contextcheck // Gin handlers receive *gin.Context which contains the context.
		handler.RevokeTenantAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response TenantRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 2, response.RevokedCount)
		assert.Equal(t, 2, response.DeletedCount)

		key, err := store.Get(ctx, "tenant-delete-1")
		require.NoError(t, err)
		assert.Equal(t, StatusRevoked, key.Status)
		key, err = store.Get(ctx, "tenant-delete-2")
		require.NoError(t, err)
		assert.Equal(t, StatusRevoked, key.Status)
		key, err = store.Get(ctx, "other-tenant-key")
		require.NoError(t, err)
		assert.Equal(t, StatusActive, key.Status)
	})

	t.Run("TenantMismatchReturnsBadRequest", func(t *testing.T) {
		store := NewMockStore()
		cfg := &config.Config{TenantName: "test-tenant"}
		service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
		handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodDelete, "/internal/v1/tenants/other-tenant/api-keys", nil)
		c.Params = gin.Params{{Key: "tenant", Value: "other-tenant"}}

		handler.RevokeTenantAPIKeys(c)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "tenant mismatch")
		assert.NotContains(t, w.Body.String(), "other-tenant")
	})

	t.Run("StoreFailureReturnsInternalServerError", func(t *testing.T) {
		store := failingInvalidateTenantStore{
			MockStore: NewMockStore(),
			err:       errors.New("database unavailable: internal dsn details"),
		}
		cfg := &config.Config{TenantName: "test-tenant"}
		service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
		handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodDelete, "/internal/v1/tenants/test-tenant/api-keys", nil)
		c.Params = gin.Params{{Key: "tenant", Value: "test-tenant"}}

		handler.RevokeTenantAPIKeys(c)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), "Failed to revoke tenant API keys")
		assert.NotContains(t, w.Body.String(), "database unavailable")
		assert.NotContains(t, w.Body.String(), "internal dsn details")
	})
}

func TestRevokeSubscriptionAPIKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	store := NewMockStore()
	cfg := &config.Config{TenantName: "test-tenant"}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	for _, key := range []struct {
		id           string
		subscription string
		tenant       string
	}{
		{id: "subscription-delete-1", subscription: "sub-delete", tenant: "test-tenant"},
		{id: "subscription-delete-2", subscription: "sub-delete", tenant: "test-tenant"},
		{id: "other-subscription", subscription: "sub-keep", tenant: "test-tenant"},
		{id: "other-tenant", subscription: "sub-delete", tenant: "other-tenant"},
	} {
		require.NoError(t, store.AddKey(ctx, "alice", key.id, key.id+"-hash", key.id, "", []string{"users"}, key.subscription, key.tenant, nil, false, nil, KeyOrigin{}))
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodDelete, "/internal/v1/tenants/test-tenant/subscriptions/sub-delete/api-keys", nil)
	c.Params = gin.Params{{Key: "tenant", Value: "test-tenant"}, {Key: "subscription", Value: "sub-delete"}}
	handler.RevokeSubscriptionAPIKeys(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var response SubscriptionRevokeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, 2, response.RevokedCount)
	assert.Equal(t, 2, response.DeletedCount)
	assert.False(t, response.DeletedAt.IsZero())

	for _, id := range []string{"subscription-delete-1", "subscription-delete-2"} {
		key, err := store.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, StatusRevoked, key.Status)
	}
	key, err := store.Get(ctx, "other-subscription")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status)
	key, err = store.Get(ctx, "other-tenant")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status)

	_, err = store.GetByHash(ctx, "subscription-delete-1-hash")
	assert.ErrorIs(t, err, ErrKeyNotFound, "soft-deleted keys must not validate")
}

func TestSearchExcludesEphemeralByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()
	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	// Create regular keys
	err := store.AddKey(ctx, testUser.Username, "regular-key-1", "hash-1", "Regular Key 1", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, testUser.Username, "regular-key-2", "hash-2", "Regular Key 2", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create ephemeral keys
	futureExpiry := time.Now().Add(1 * time.Hour)
	err = store.AddKey(ctx, testUser.Username, "ephemeral-key-1", "hash-3", "Ephemeral Key 1", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", &futureExpiry, true, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, testUser.Username, "ephemeral-key-2", "hash-4", "Ephemeral Key 2", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", &futureExpiry, true, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("DefaultSearchExcludesEphemeral", func(t *testing.T) {
		requestBody := `{}`
		response := executeSearchRequest(t, handler, requestBody, testUser)

		assert.Len(t, response.Data, 2, "should only return regular keys")
		for _, key := range response.Data {
			assert.False(t, key.Ephemeral, "should not include ephemeral keys")
		}
	})

	t.Run("IncludeEphemeralFilter", func(t *testing.T) {
		requestBody := `{"filters": {"includeEphemeral": true}}`
		response := executeSearchRequest(t, handler, requestBody, testUser)

		assert.Len(t, response.Data, 4, "should return all keys including ephemeral")

		ephemeralCount := 0
		for _, key := range response.Data {
			if key.Ephemeral {
				ephemeralCount++
			}
		}
		assert.Equal(t, 2, ephemeralCount, "should have 2 ephemeral keys")
	})
}

// TestSearchAPIKeys_ExpiredStatusComputation verifies that keys past their expiration
// date show "expired" status in search results, even if stored as "active" in the database.
func TestSearchAPIKeys_ExpiredStatusComputation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()
	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	// Create a key that expired yesterday (stored as active, but past expiration)
	pastExpiry := time.Now().Add(-24 * time.Hour)
	err := store.AddKey(ctx, testUser.Username, "expired-key", "expired-hash", "Expired Key", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", &pastExpiry, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create an active key with future expiration
	futureExpiry := time.Now().Add(24 * time.Hour)
	err = store.AddKey(ctx, testUser.Username, "active-key", "active-hash", "Active Key", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", &futureExpiry, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create an active key with no expiration
	err = store.AddKey(ctx, testUser.Username, "permanent-key", "permanent-hash", "Permanent Key", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("SearchReturnsExpiredStatusForPastExpirationKeys", func(t *testing.T) {
		response := executeSearchRequest(t, handler, `{}`, testUser)
		assert.Len(t, response.Data, 3)

		statusByID := make(map[string]Status)
		for _, key := range response.Data {
			statusByID[key.ID] = key.Status
		}

		assert.Equal(t, StatusExpired, statusByID["expired-key"], "key past expiration should show expired status")
		assert.Equal(t, StatusActive, statusByID["active-key"], "key with future expiration should show active status")
		assert.Equal(t, StatusActive, statusByID["permanent-key"], "key with no expiration should show active status")
	})

	t.Run("ExpiredFilterIncludesComputedExpiredKeys", func(t *testing.T) {
		response := executeSearchRequest(t, handler, `{"filters": {"status": ["expired"]}}`, testUser)
		assert.Len(t, response.Data, 1, "should return only the expired key")
		assert.Equal(t, "expired-key", response.Data[0].ID)
		assert.Equal(t, StatusExpired, response.Data[0].Status)
	})

	t.Run("ActiveFilterExcludesExpiredKeys", func(t *testing.T) {
		response := executeSearchRequest(t, handler, `{"filters": {"status": ["active"]}}`, testUser)
		assert.Len(t, response.Data, 2, "should return only active keys (not the expired one)")

		for _, key := range response.Data {
			assert.Equal(t, StatusActive, key.Status)
			assert.NotEqual(t, "expired-key", key.ID, "expired key should not appear in active filter")
		}
	})
}

// TestGetAPIKey_ExpiredStatusComputation verifies that getting a single key
// returns "expired" status if the key is past its expiration date.
func TestGetAPIKey_ExpiredStatusComputation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()
	testUser := &token.UserContext{
		Username: "test-user",
		Groups:   []string{"system:authenticated"},
		Tenant:   "test-tenant",
	}

	// Create a key that expired yesterday
	pastExpiry := time.Now().Add(-24 * time.Hour)
	err := store.AddKey(ctx, testUser.Username, "expired-key", "expired-hash", "Expired Key", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", &pastExpiry, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create an active key with future expiration
	futureExpiry := time.Now().Add(24 * time.Hour)
	err = store.AddKey(ctx, testUser.Username, "active-key", "active-hash", "Active Key", "", []string{"system:authenticated"}, testSubscriptionName,
		"test-tenant", &futureExpiry, false, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("GetExpiredKeyReturnsExpiredStatus", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/expired-key", nil)
		c.Set("user", testUser)
		c.Params = gin.Params{{Key: "id", Value: "expired-key"}}

		handler.GetAPIKey(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response ApiKey
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "expired-key", response.ID)
		assert.Equal(t, StatusExpired, response.Status, "key past expiration should return expired status")
	})

	t.Run("GetActiveKeyReturnsActiveStatus", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/active-key", nil)
		c.Set("user", testUser)
		c.Params = gin.Params{{Key: "id", Value: "active-key"}}

		handler.GetAPIKey(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response ApiKey
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "active-key", response.ID)
		assert.Equal(t, StatusActive, response.Status, "key with future expiration should return active status")
	})
}

// TestCrossTenantAccessRejected verifies tenant isolation across get and revoke
// operations for both regular users and admins.
func TestCrossTenantAccessRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name   string
		method string
		user   *token.UserContext
		action func(*Handler, *gin.Context)
	}{
		{
			name:   "GetByRegularUser",
			method: http.MethodGet,
			user: &token.UserContext{
				Username: "alice",
				Groups:   []string{"system:authenticated"},
				Tenant:   "tenant-b",
			},
			action: func(h *Handler, c *gin.Context) { h.GetAPIKey(c) },
		},
		{
			name:   "GetByAdmin",
			method: http.MethodGet,
			user: &token.UserContext{
				Username: "admin",
				Groups:   []string{"admin-users"},
				Tenant:   "tenant-b",
			},
			action: func(h *Handler, c *gin.Context) { h.GetAPIKey(c) },
		},
		{
			name:   "RevokeByRegularUser",
			method: http.MethodDelete,
			user: &token.UserContext{
				Username: "alice",
				Groups:   []string{"system:authenticated"},
				Tenant:   "tenant-b",
			},
			action: func(h *Handler, c *gin.Context) { h.RevokeAPIKey(c) },
		},
		{
			name:   "RevokeByAdmin",
			method: http.MethodDelete,
			user: &token.UserContext{
				Username: "admin",
				Groups:   []string{"admin-users"},
				Tenant:   "tenant-b",
			},
			action: func(h *Handler, c *gin.Context) { h.RevokeAPIKey(c) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewMockStore()
			cfg := &config.Config{}
			svc := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
			h := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

			ctx := context.Background()
			err := store.AddKey(ctx, "alice", "ta-key-1", "hash-ta1", "TA Key", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
			require.NoError(t, err)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(tt.method, "/v1/api-keys/ta-key-1", nil)
			c.Set("user", tt.user)
			c.Params = gin.Params{{Key: "id", Value: "ta-key-1"}}

			tt.action(h, c)

			assert.Equal(t, http.StatusNotFound, w.Code,
				"cross-tenant %s should return 404", tt.name)

			key, err := store.Get(ctx, "ta-key-1")
			require.NoError(t, err)
			assert.Equal(t, StatusActive, key.Status,
				"key should remain active after cross-tenant attempt")
		})
	}
}

// TestSearchAPIKeys_TenantIsolation verifies that search only returns keys
// from the caller's tenant.
func TestSearchAPIKeys_TenantIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create keys for two tenants under same username
	err := store.AddKey(ctx, "alice", "key-ta-1", "hash-ta1", "TA Key 1", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, "alice", "key-ta-2", "hash-ta2", "TA Key 2", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, "alice", "key-tb-1", "hash-tb1", "TB Key 1", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-b", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Tenant-A user should only see tenant-A keys
	tenantAUser := &token.UserContext{
		Username: "alice",
		Groups:   []string{"system:authenticated"},
		Tenant:   "tenant-a",
	}

	response := executeSearchRequest(t, handler, `{}`, tenantAUser)
	assert.Len(t, response.Data, 2, "tenant-A user should only see 2 tenant-A keys")
	for _, key := range response.Data {
		assert.Equal(t, "tenant-a", key.Tenant)
	}

	// Tenant-B user should only see tenant-B keys
	tenantBUser := &token.UserContext{
		Username: "alice",
		Groups:   []string{"system:authenticated"},
		Tenant:   "tenant-b",
	}

	response = executeSearchRequest(t, handler, `{}`, tenantBUser)
	assert.Len(t, response.Data, 1, "tenant-B user should only see 1 tenant-B key")
	assert.Equal(t, "tenant-b", response.Data[0].Tenant)
}

// TestCreateAPIKey_StoresTenant verifies that creating a key stores the caller's tenant.
func TestCreateAPIKey_StoresTenant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	user := &token.UserContext{
		Username: "alice",
		Groups:   []string{"system:authenticated"},
		Tenant:   "my-tenant",
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(`{"name": "tenant-key"}`))
	c.Set("user", user)

	handler.CreateAPIKey(c)

	require.Equal(t, http.StatusCreated, w.Code)
	var response CreateAPIKeyResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))

	meta, err := store.Get(context.Background(), response.ID)
	require.NoError(t, err)
	assert.Equal(t, "my-tenant", meta.Tenant, "key should be stored with caller's tenant")
}

// ============================================================
// TENANT SCOPING EDGE CASE TESTS
// ============================================================

// TestBulkRevokeAPIKeys_TenantIsolation verifies that bulk revoke only affects
// keys within the caller's tenant, leaving keys in other tenants untouched.
func TestBulkRevokeAPIKeys_TenantIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create 2 keys for "alice" in tenant-a
	err := store.AddKey(ctx, "alice", "ta-key-1", "hash-ta1", "TA Key 1", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, "alice", "ta-key-2", "hash-ta2", "TA Key 2", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Create 2 keys for "alice" in tenant-b
	err = store.AddKey(ctx, "alice", "tb-key-1", "hash-tb1", "TB Key 1", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-b", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, "alice", "tb-key-2", "hash-tb2", "TB Key 2", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-b", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// Admin from tenant-a bulk revokes "alice"
	tenantAAdmin := &token.UserContext{
		Username: "admin",
		Groups:   []string{"admin-users"},
		Tenant:   "tenant-a",
	}

	requestBody := testBulkRevokeAliceJSON

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
	c.Set("user", tenantAAdmin)

	handler.BulkRevokeAPIKeys(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var response BulkRevokeResponse
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	assert.Equal(t, 2, response.RevokedCount, "should only revoke tenant-a keys")

	// Verify tenant-a keys are revoked
	key, err := store.Get(ctx, "ta-key-1")
	require.NoError(t, err)
	assert.Equal(t, StatusRevoked, key.Status, "tenant-a key 1 should be revoked")
	key, err = store.Get(ctx, "ta-key-2")
	require.NoError(t, err)
	assert.Equal(t, StatusRevoked, key.Status, "tenant-a key 2 should be revoked")

	// Verify tenant-b keys remain active
	key, err = store.Get(ctx, "tb-key-1")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status, "tenant-b key 1 should remain active")
	key, err = store.Get(ctx, "tb-key-2")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status, "tenant-b key 2 should remain active")
}

func TestBulkRevokeAPIKeys_BySubscription(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	require.NoError(t, store.AddKey(ctx, "alice", "sub-a-key-1", "h1", "Key 1", "", nil, "sub-alpha", "test-tenant", nil, false, nil, KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "bob", "sub-a-key-2", "h2", "Key 2", "", nil, "sub-alpha", "test-tenant", nil, false, nil, KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "alice", "sub-b-key-1", "h3", "Key 3", "", nil, "sub-beta", "test-tenant", nil, false, nil, KeyOrigin{}))

	t.Run("AdminCanRevokeBySubscription", func(t *testing.T) {
		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users", "system:authenticated"},
			Tenant:   "test-tenant",
		}

		body := `{"subscription": "sub-alpha"}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(body))
		c.Set("user", adminUser)

		//nolint:contextcheck // gin handler receives context via *gin.Context
		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response BulkRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 2, response.RevokedCount, "should revoke both sub-alpha keys")

		key, err := store.Get(ctx, "sub-b-key-1")
		require.NoError(t, err)
		assert.Equal(t, StatusActive, key.Status, "sub-beta key should remain active")
	})

	t.Run("NonAdminCannotRevokeBySubscription", func(t *testing.T) {
		regularUser := &token.UserContext{
			Username: "alice",
			Groups:   []string{"system:authenticated"},
			Tenant:   "test-tenant",
		}

		body := `{"subscription": "sub-beta"}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(body))
		c.Set("user", regularUser)

		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("AdminCanRevokeByUserAndSubscription", func(t *testing.T) {
		store2 := NewMockStore()
		service2 := NewServiceWithLogger(store2, cfg, fixedSubSelector{}, logger.Development())
		handler2 := NewHandler(logger.Development(), service2, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

		require.NoError(t, store2.AddKey(ctx, "alice", "combo-1", "ch1", "K1", "", nil, "sub-x", "test-tenant", nil, false, nil, KeyOrigin{}))
		require.NoError(t, store2.AddKey(ctx, "alice", "combo-2", "ch2", "K2", "", nil, "sub-y", "test-tenant", nil, false, nil, KeyOrigin{}))
		require.NoError(t, store2.AddKey(ctx, "bob", "combo-3", "ch3", "K3", "", nil, "sub-x", "test-tenant", nil, false, nil, KeyOrigin{}))

		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users", "system:authenticated"},
			Tenant:   "test-tenant",
		}

		body := `{"username": "alice", "subscription": "sub-x"}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(body))
		c.Set("user", adminUser)

		//nolint:contextcheck // gin handler receives context via *gin.Context
		handler2.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response BulkRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 1, response.RevokedCount, "should only revoke alice's sub-x key")

		key, _ := store2.Get(ctx, "combo-2")
		assert.Equal(t, StatusActive, key.Status, "alice sub-y key should remain active")
		key, _ = store2.Get(ctx, "combo-3")
		assert.Equal(t, StatusActive, key.Status, "bob sub-x key should remain active")
	})
}

func TestBulkRevokeAPIKeys_DryRun(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	require.NoError(t, store.AddKey(ctx, "alice", "dr-key-1", "dh1", "DK1", "", nil, "sub-a", "test-tenant", nil, false, nil, KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "alice", "dr-key-2", "dh2", "DK2", "", nil, "sub-a", "test-tenant", nil, false, nil, KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "alice", "dr-key-3", "dh3", "DK3", "", nil, "sub-b", "test-tenant", nil, false, nil, KeyOrigin{}))

	t.Run("DryRunDoesNotMutate", func(t *testing.T) {
		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users", "system:authenticated"},
			Tenant:   "test-tenant",
		}

		body := `{"username": "alice", "dryRun": true}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(body))
		c.Set("user", adminUser)

		//nolint:contextcheck // gin handler receives context via *gin.Context
		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response BulkRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 3, response.RevokedCount, "dry run should report 3 keys")
		assert.True(t, response.DryRun, "should indicate dry run")

		// Verify keys are still active
		for _, id := range []string{"dr-key-1", "dr-key-2", "dr-key-3"} {
			key, err := store.Get(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, StatusActive, key.Status, "key %s should remain active after dry run", id)
		}
	})

	t.Run("DryRunBySubscription", func(t *testing.T) {
		adminUser := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users", "system:authenticated"},
			Tenant:   "test-tenant",
		}

		body := `{"subscription": "sub-a", "dryRun": true}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Body = io.NopCloser(strings.NewReader(body))
		c.Set("user", adminUser)

		handler.BulkRevokeAPIKeys(c)

		assert.Equal(t, http.StatusOK, w.Code)
		var response BulkRevokeResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, 2, response.RevokedCount, "dry run should find 2 sub-a keys")
		assert.True(t, response.DryRun)
	})
}

// TestSearchAPIKeys_AdminCrossTenantIsolation verifies that admin privileges
// do not bypass tenant isolation — an admin from tenant-B cannot see keys in tenant-A.
func TestSearchAPIKeys_AdminCrossTenantIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create keys for "alice" in tenant-a
	err := store.AddKey(ctx, "alice", "ta-key-1", "hash-ta1", "TA Key 1", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, "alice", "ta-key-2", "hash-ta2", "TA Key 2", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("AdminFromTenantBSeesNoKeys", func(t *testing.T) {
		tenantBAdmin := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users"},
			Tenant:   "tenant-b",
		}

		response := executeSearchRequest(t, handler, `{}`, tenantBAdmin)
		assert.Empty(t, response.Data, "admin from tenant-b should see no tenant-a keys")
	})

	t.Run("AdminFromTenantASeesAllKeys", func(t *testing.T) {
		tenantAAdmin := &token.UserContext{
			Username: "admin",
			Groups:   []string{"admin-users"},
			Tenant:   "tenant-a",
		}

		response := executeSearchRequest(t, handler, `{}`, tenantAAdmin)
		assert.Len(t, response.Data, 2, "admin from tenant-a should see all tenant-a keys")
		for _, key := range response.Data {
			assert.Equal(t, "tenant-a", key.Tenant)
		}
	})
}

// TestSearchAPIKeys_EmptyTenantNoResults verifies that a user whose tenant has
// no keys gets an empty list (200 OK), not an error.
func TestSearchAPIKeys_EmptyTenantNoResults(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	ctx := context.Background()

	// Create keys in tenant-a
	err := store.AddKey(ctx, "alice", "ta-key-1", "hash-ta1", "TA Key 1", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)
	err = store.AddKey(ctx, "alice", "ta-key-2", "hash-ta2", "TA Key 2", "", []string{"system:authenticated"}, testSubscriptionName, "tenant-a", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	// User from tenant-c (no keys exist) searches
	tenantCUser := &token.UserContext{
		Username: "alice",
		Groups:   []string{"system:authenticated"},
		Tenant:   "tenant-c",
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Body = io.NopCloser(strings.NewReader(`{}`))
	c.Set("user", tenantCUser)

	handler.SearchAPIKeys(c)

	assert.Equal(t, http.StatusOK, w.Code, "should return 200 OK even with no results")
	var response SearchAPIKeysResponse
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)
	assert.Equal(t, "list", response.Object)
	assert.Empty(t, response.Data, "tenant-c user should see no keys")
	assert.False(t, response.HasMore)
}

// ============================================================
// NO AUTH CONTEXT TESTS (optional auth for /v1/api-keys)
// ============================================================

// TestSearchAPIKeys_NoAuthContext verifies that POST /v1/api-keys/search returns
// an empty list when no user context is present (ExtractUserInfoOptional did not
// set one). This covers the case where no LLMInferenceService is deployed.
func TestSearchAPIKeys_NoAuthContext(t *testing.T) {
	gin.SetMode(gin.TestMode)

	log := logger.Development()
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, log)
	handler := NewHandler(log, service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	tokenHandler := token.NewHandler(log, "test-tenant")

	// Wire up with ExtractUserInfoOptional — same as production wiring.
	router := gin.New()
	router.POST("/v1/api-keys/search", tokenHandler.ExtractUserInfoOptional(), handler.SearchAPIKeys)

	// Seed data so we can verify no keys leak when there is no auth context.
	ctx := context.Background()
	err := store.AddKey(ctx, "alice", "key-1", "hash-1", "Key 1", "",
		[]string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{})
	require.NoError(t, err)

	t.Run("returns empty list when no auth headers at all", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "list", response.Object)
		assert.Empty(t, response.Data, "should return empty list when no auth context")
		assert.False(t, response.HasMore)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"),
			"expected Cache-Control: no-store to prevent caching of personalized listings")
	})

	t.Run("returns empty list when Authorization present but no identity headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer some-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "list", response.Object)
		assert.Empty(t, response.Data, "should return empty list when no identity headers")
		assert.False(t, response.HasMore)
	})

	t.Run("returns normal response when all auth headers present", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Maas-Username", "alice")
		req.Header.Set("X-Maas-Group", `["system:authenticated"]`)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		var response SearchAPIKeysResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "list", response.Object)
		assert.Len(t, response.Data, 1, "should return keys when auth context is present")
	})
}

func TestCreateAPIKey_NameValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	cfg := &config.Config{}
	service := NewServiceWithLogger(store, cfg, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	user := &token.UserContext{
		Username: "user",
		Groups:   []string{"test-group"},
		Tenant:   "tenant",
	}

	validNames := []struct {
		name        string
		description string
	}{
		{"simple-key", "ASCII alphanumeric with dash"},
		{"test_key_123", "ASCII with underscores and numbers"},
		{"My API Key", "ASCII with spaces"},
		{"café", "Latin-1 accented characters"},
		{"🔑 api-key", "Emoji with ASCII"},
		{"ключ", "Cyrillic characters"},
		{"مفتاح", "Arabic characters"},
		{"κλειδί", "Greek characters"},
		{"a", "Single character"},
		{strings.Repeat("a", 128), "Exactly 128 characters"},
		{"key.with.dots", "Dots"},
		{"key:with:colons", "Colons"},
		{"key-with_mixed.chars:123", "Mixed valid punctuation"},
	}

	for _, tc := range validNames {
		t.Run("valid_"+tc.description, func(t *testing.T) {
			requestBody := fmt.Sprintf(`{"name": %q}`, tc.name)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
			c.Set("user", user)

			handler.CreateAPIKey(c)

			assert.Equal(t, http.StatusCreated, w.Code, "key name %q should be valid: %s", tc.name, tc.description)
			var response CreateAPIKeyResponse
			err := json.Unmarshal(w.Body.Bytes(), &response)
			require.NoError(t, err)
			// Verify the name is stored (trimmed if had whitespace)
			assert.Equal(t, strings.TrimSpace(tc.name), response.Name)
		})
	}

	invalidNames := []struct {
		name   string
		reason string
		errMsg string
	}{
		{"   ", "whitespace only", "whitespace only"},
		{"\t\t", "tabs only", "whitespace only"},
		{"\n\n", "newlines only", "whitespace only"},
		{"key\nwith\nnewline", "newline character", "control characters"},
		{"key\twith\ttab", "tab character", "control characters"},
		{"key\rwith\rcarriage", "carriage return", "control characters"},
		{strings.Repeat("a", 129), "129 characters (over limit)", "exceed 128"},
		{strings.Repeat("x", 200), "200 characters (way over limit)", "exceed 128"},
		{"line1\nline2\nline3", "multiple newlines", "control characters"},
	}

	for _, tc := range invalidNames {
		t.Run("invalid_"+tc.reason, func(t *testing.T) {
			requestBody := fmt.Sprintf(`{"name": %q}`, tc.name)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", nil)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Body = io.NopCloser(strings.NewReader(requestBody))
			c.Set("user", user)

			handler.CreateAPIKey(c)

			assert.Equal(t, http.StatusBadRequest, w.Code, "key name should be rejected: %s", tc.reason)
			var response map[string]any
			err := json.Unmarshal(w.Body.Bytes(), &response)
			require.NoError(t, err)
			assert.Contains(t, response["error"], tc.errMsg, "error message should mention %s for %s", tc.errMsg, tc.reason)
		})
	}
}

// TestValidateLabels_Success tests valid label configurations.
func TestValidateLabels_Success(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
	}{
		{
			name:   "nil labels",
			labels: nil,
		},
		{
			name:   "empty labels",
			labels: map[string]string{},
		},
		{
			name: "single label",
			labels: map[string]string{
				"environment": "production",
			},
		},
		{
			name: "multiple valid labels",
			labels: map[string]string{
				"cmdb_id":      "AST123456",
				"cost_center":  "CC-DATA-001",
				"environment":  "production",
				"project_code": "PROJ-ML-2024",
				"owner_email":  "ml-team@company.com",
			},
		},
		{
			name: "kubernetes-style prefixed keys",
			labels: map[string]string{
				"app.kubernetes.io/name":    "maas",
				"app.kubernetes.io/version": "1.0",
				"company.com/project-id":    "PROJ-123",
				"example.org/owner":         "ml-team",
			},
		},
		{
			name: "simple keys with dots underscores hyphens",
			labels: map[string]string{
				"some_underscore_key": "value",
				"some-hyphen-key":     "value",
				"some.dot.key":        "value",
				"mixed.key_with-all":  "value",
			},
		},
		{
			name:   "max entries (50)",
			labels: makeLargeLabels(constant.MaxLabelsEntries),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateLabels(tt.labels)
			assert.NoError(t, err)
		})
	}
}

// TestValidateLabels_Errors tests label validation failures.
func TestValidateLabels_Errors(t *testing.T) {
	tests := []struct {
		name    string
		labels  map[string]string
		wantErr string
	}{
		{
			name:    "too many entries",
			labels:  makeLargeLabels(constant.MaxLabelsEntries + 1),
			wantErr: fmt.Sprintf("cannot exceed %d", constant.MaxLabelsEntries),
		},
		{
			name:    "empty key",
			labels:  map[string]string{"": "value"},
			wantErr: "label keys cannot be empty",
		},
		{
			name:    "key too long",
			labels:  map[string]string{strings.Repeat("a", constant.MaxLabelKeyLength+1): "value"},
			wantErr: fmt.Sprintf("exceeds %d characters", constant.MaxLabelKeyLength),
		},
		{
			name:    "empty value",
			labels:  map[string]string{"key": ""},
			wantErr: "label value for key 'key' cannot be empty",
		},
		{
			name:    "value too long",
			labels:  map[string]string{"key": strings.Repeat("a", constant.MaxLabelValueLength+1)},
			wantErr: fmt.Sprintf("exceeds %d characters", constant.MaxLabelValueLength),
		},
		{
			name:    "invalid key - spaces",
			labels:  map[string]string{"key with spaces": "value"},
			wantErr: "contains invalid characters",
		},
		{
			name:    "invalid key - special chars",
			labels:  map[string]string{"key!@#$": "value"},
			wantErr: "contains invalid characters",
		},
		{
			name:    "invalid key - slash without prefix",
			labels:  map[string]string{"key/slash/invalid": "value"},
			wantErr: "contains invalid characters",
		},
		{
			name:    "invalid key - prefix with underscore",
			labels:  map[string]string{"bad_prefix.com/name": "value"},
			wantErr: "contains invalid characters",
		},
		{
			name:    "invalid key - starts with hyphen",
			labels:  map[string]string{"-starts-with-hyphen": "value"},
			wantErr: "contains invalid characters",
		},
		{
			name:    "invalid key - ends with hyphen",
			labels:  map[string]string{"ends-with-hyphen-": "value"},
			wantErr: "contains invalid characters",
		},
		{
			name:    "invalid key - starts with dot",
			labels:  map[string]string{".starts.with.dot": "value"},
			wantErr: "contains invalid characters",
		},
		{
			name:    "control characters in value - null",
			labels:  map[string]string{"key": "value\x00null"},
			wantErr: "invalid control characters",
		},
		{
			name:    "control characters in value - newline",
			labels:  map[string]string{"key": "value\nwith\nnewlines"},
			wantErr: "invalid control characters",
		},
		{
			name:    "control characters in value - tab",
			labels:  map[string]string{"key": "value\twith\ttabs"},
			wantErr: "invalid control characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateLabels(tt.labels)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// Helper function to create a map with a specific number of entries.
func makeLargeLabels(count int) map[string]string {
	labels := make(map[string]string)
	for i := range count {
		labels[fmt.Sprintf("key_%d", i)] = fmt.Sprintf("value_%d", i)
	}
	return labels
}

// TestCreateAPIKey_WithLabels tests creating an API key with labels.
func TestCreateAPIKey_WithLabels(t *testing.T) {
	store := NewMockStore()
	svc := NewService(store, &config.Config{}, fixedSubSelector{})
	handler := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	labels := map[string]string{
		"cmdb_id":      "AST123456",
		"cost_center":  "CC-DATA-001",
		"environment":  "production",
		"project_code": "PROJ-ML-2024",
	}

	body := `{
		"name": "prod-pipeline",
		"description": "Production data processing",
		"labels": {
			"cmdb_id": "AST123456",
			"cost_center": "CC-DATA-001",
			"environment": "production",
			"project_code": "PROJ-ML-2024"
		}
	}`

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"data-science"},
		Tenant:   "test-tenant",
	})

	handler.CreateAPIKey(c)

	assert.Equal(t, http.StatusCreated, w.Code)

	var resp CreateAPIKeyResponse
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	require.NoError(t, err)

	// Verify labels are in the response
	assert.Equal(t, labels, resp.Labels)

	// Verify labels were stored
	storedKey, err := store.Get(context.Background(), resp.ID)
	require.NoError(t, err)
	assert.Equal(t, labels, storedKey.Labels)
}

// TestCreateAPIKey_WithoutLabels tests backward compatibility.
func TestCreateAPIKey_WithoutLabels(t *testing.T) {
	store := NewMockStore()
	svc := NewService(store, &config.Config{}, fixedSubSelector{})
	handler := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	body := `{
		"name": "legacy-key",
		"description": "Key without labels"
	}`

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"data-science"},
		Tenant:   "test-tenant",
	})

	handler.CreateAPIKey(c)

	assert.Equal(t, http.StatusCreated, w.Code)

	var resp CreateAPIKeyResponse
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	require.NoError(t, err)

	// Labels should be nil (not present in request)
	assert.Nil(t, resp.Labels)

	// Verify stored key also has nil labels
	storedKey, err := store.Get(context.Background(), resp.ID)
	require.NoError(t, err)
	assert.Nil(t, storedKey.Labels)
}

// TestCreateAPIKey_InvalidLabels tests validation error responses.
func TestCreateAPIKey_InvalidLabels(t *testing.T) {
	tests := []struct {
		name       string
		labelsJSON string
		wantStatus int
		wantErr    string
	}{
		{
			name:       "empty key",
			labelsJSON: `{"": "value"}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "label keys cannot be empty",
		},
		{
			name:       "too many labels",
			labelsJSON: makeLargeLabelsJSON(t, constant.MaxLabelsEntries+1),
			wantStatus: http.StatusBadRequest,
			wantErr:    "cannot exceed 50",
		},
		{
			name:       "invalid key characters",
			labelsJSON: `{"invalid key!": "value"}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "invalid characters",
		},
		{
			name:       "key too long",
			labelsJSON: fmt.Sprintf(`{"%s": "value"}`, strings.Repeat("a", constant.MaxLabelKeyLength+1)),
			wantStatus: http.StatusBadRequest,
			wantErr:    fmt.Sprintf("exceeds %d characters", constant.MaxLabelKeyLength),
		},
		{
			name:       "value too long",
			labelsJSON: fmt.Sprintf(`{"key": "%s"}`, strings.Repeat("a", constant.MaxLabelValueLength+1)),
			wantStatus: http.StatusBadRequest,
			wantErr:    fmt.Sprintf("exceeds %d characters", constant.MaxLabelValueLength),
		},
		{
			name:       "control characters in value",
			labelsJSON: `{"k": "val\u0000ue"}`,
			wantStatus: http.StatusBadRequest,
			wantErr:    "contains invalid control characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewMockStore()
			svc := NewService(store, &config.Config{}, fixedSubSelector{})
			handler := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

			body := fmt.Sprintf(`{"name": "test-key", "labels": %s}`, tt.labelsJSON)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("user", &token.UserContext{
				Username: "alice",
				Groups:   []string{"data-science"},
				Tenant:   "test-tenant",
			})

			handler.CreateAPIKey(c)

			assert.Equal(t, tt.wantStatus, w.Code)

			var errResp map[string]any
			err := json.Unmarshal(w.Body.Bytes(), &errResp)
			require.NoError(t, err)
			assert.Contains(t, errResp["error"], tt.wantErr)
		})
	}
}

// TestCreateEphemeralKey_InvalidLabels verifies that label validation
// is enforced for ephemeral keys with auto-generated names.
func TestCreateEphemeralKey_InvalidLabels(t *testing.T) {
	store := NewMockStore()
	svc := NewService(store, &config.Config{}, fixedSubSelector{})
	handler := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	body := fmt.Sprintf(`{"ephemeral": true, "labels": {"%s": "value"}}`, strings.Repeat("a", constant.MaxLabelKeyLength+1))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"data-science"},
		Tenant:   "test-tenant",
	})

	handler.CreateAPIKey(c)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	var errResp map[string]any
	err := json.Unmarshal(w.Body.Bytes(), &errResp)
	require.NoError(t, err)
	assert.Contains(t, errResp["error"], fmt.Sprintf("exceeds %d characters", constant.MaxLabelKeyLength))
}

// Helper to generate JSON for large labels map.
func makeLargeLabelsJSON(t *testing.T, count int) string {
	t.Helper()
	labels := makeLargeLabels(count)
	bytes, err := json.Marshal(labels)
	require.NoError(t, err)
	return string(bytes)
}

// TestSearchAPIKeys_ByLabels tests searching API keys by label filters.
func TestSearchAPIKeys_ByLabels(t *testing.T) {
	ctx := context.Background()
	store := NewMockStore()
	svc := NewService(store, &config.Config{}, fixedSubSelector{})
	handler := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	testUser := &token.UserContext{Username: "alice", Tenant: "test-tenant"}

	// Create keys with different labels
	err := store.AddKey(ctx, testUser.Username, "key-1", "hash-1", "Key 1", "",
		[]string{}, testSubscriptionName, "test-tenant", nil, false,
		map[string]string{"cmdb_id": "AST123", "env": "prod"}, KeyOrigin{})
	require.NoError(t, err)

	err = store.AddKey(ctx, testUser.Username, "key-2", "hash-2", "Key 2", "",
		[]string{}, testSubscriptionName, "test-tenant", nil, false,
		map[string]string{"cmdb_id": "AST456", "env": "dev"}, KeyOrigin{})
	require.NoError(t, err)

	err = store.AddKey(ctx, testUser.Username, "key-3", "hash-3", "Key 3", "",
		[]string{}, testSubscriptionName, "test-tenant", nil, false,
		map[string]string{"cost_center": "CC-001"}, KeyOrigin{})
	require.NoError(t, err)

	err = store.AddKey(ctx, testUser.Username, "key-4", "hash-4", "Key 4", "",
		[]string{}, testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{}) // No labels
	require.NoError(t, err)

	tests := []struct {
		name          string
		labelsContain map[string]string
		wantIDs       []string
	}{
		{
			name:          "search by cmdb_id exact match",
			labelsContain: map[string]string{"cmdb_id": "AST123"},
			wantIDs:       []string{"key-1"},
		},
		{
			name:          "search by env",
			labelsContain: map[string]string{"env": "prod"},
			wantIDs:       []string{"key-1"},
		},
		{
			name:          "search by cost_center",
			labelsContain: map[string]string{"cost_center": "CC-001"},
			wantIDs:       []string{"key-3"},
		},
		{
			name:          "search by multiple labels (AND logic)",
			labelsContain: map[string]string{"cmdb_id": "AST123", "env": "prod"},
			wantIDs:       []string{"key-1"},
		},
		{
			name:          "search with no matches",
			labelsContain: map[string]string{"cmdb_id": "NONEXISTENT"},
			wantIDs:       []string{},
		},
		{
			name:          "search with empty filter returns all",
			labelsContain: nil,
			wantIDs:       []string{"key-1", "key-2", "key-3", "key-4"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := SearchAPIKeysRequest{
				Filters: &SearchFilters{
					LabelsContain: tt.labelsContain,
				},
			}
			body, _ := json.Marshal(reqBody)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(string(body)))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("user", testUser)

			handler.SearchAPIKeys(c)

			assert.Equal(t, http.StatusOK, w.Code)

			var resp SearchAPIKeysResponse
			err := json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)

			gotIDs := make([]string, len(resp.Data))
			for i, key := range resp.Data {
				gotIDs[i] = key.ID
			}

			assert.ElementsMatch(t, tt.wantIDs, gotIDs)
		})
	}
}

// TestGetAPIKey_WithLabels tests retrieving an API key that has labels.
func TestGetAPIKey_WithLabels(t *testing.T) {
	ctx := context.Background()
	store := NewMockStore()
	svc := NewService(store, &config.Config{}, fixedSubSelector{})
	handler := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	testUser := &token.UserContext{Username: "alice", Tenant: "test-tenant"}

	labels := map[string]string{
		"environment": "production",
		"team":        "data-science",
	}

	err := store.AddKey(ctx, testUser.Username, "test-key-id", "hash", "Test Key", "Description",
		[]string{}, testSubscriptionName, "test-tenant", nil, false, labels, KeyOrigin{})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/test-key-id", nil)
	c.Params = gin.Params{{Key: "id", Value: "test-key-id"}}
	c.Set("user", testUser)

	handler.GetAPIKey(c)

	assert.Equal(t, http.StatusOK, w.Code)

	var key ApiKey
	err = json.Unmarshal(w.Body.Bytes(), &key)
	require.NoError(t, err)

	assert.Equal(t, labels, key.Labels)
}

// TestSearchAPIKeys_InvalidLabelsContain verifies that labelsContain filters
// in search requests are validated with the same rules as label creation.
func TestSearchAPIKeys_InvalidLabelsContain(t *testing.T) {
	tests := []struct {
		name          string
		labelsContain map[string]string
		wantErr       string
	}{
		{
			name:          "empty key",
			labelsContain: map[string]string{"": "value"},
			wantErr:       "label keys cannot be empty",
		},
		{
			name:          "empty value",
			labelsContain: map[string]string{"key": ""},
			wantErr:       "cannot be empty",
		},
		{
			name:          "too many labels",
			labelsContain: makeLargeLabels(constant.MaxLabelsEntries + 1),
			wantErr:       fmt.Sprintf("cannot exceed %d", constant.MaxLabelsEntries),
		},
		{
			name:          "invalid key characters",
			labelsContain: map[string]string{"invalid key!": "value"},
			wantErr:       "invalid characters",
		},
		{
			name:          "key too long",
			labelsContain: map[string]string{strings.Repeat("a", constant.MaxLabelKeyLength+1): "value"},
			wantErr:       fmt.Sprintf("exceeds %d characters", constant.MaxLabelKeyLength),
		},
		{
			name:          "value too long",
			labelsContain: map[string]string{"key": strings.Repeat("a", constant.MaxLabelValueLength+1)},
			wantErr:       fmt.Sprintf("exceeds %d characters", constant.MaxLabelValueLength),
		},
		{
			name:          "control characters in value",
			labelsContain: map[string]string{"k": "val\x00ue"},
			wantErr:       "contains invalid control characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewMockStore()
			svc := NewService(store, &config.Config{}, fixedSubSelector{})
			handler := NewHandler(logger.Development(), svc, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

			reqBody := SearchAPIKeysRequest{
				Filters: &SearchFilters{
					LabelsContain: tt.labelsContain,
				},
			}
			body, err := json.Marshal(reqBody)
			require.NoError(t, err)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(string(body)))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("user", &token.UserContext{
				Username: "alice",
				Groups:   []string{"data-science"},
				Tenant:   "test-tenant",
			})

			handler.SearchAPIKeys(c)

			assert.Equal(t, http.StatusBadRequest, w.Code)

			var errResp map[string]any
			err = json.Unmarshal(w.Body.Bytes(), &errResp)
			require.NoError(t, err)
			assert.Contains(t, errResp["error"], tt.wantErr)
		})
	}
}

type noopSubscriptionAdminResolver struct{}

func (noopSubscriptionAdminResolver) ResolveSubscriptionAdmin(
	*token.VerifiedIdentity,
	string,
) (*subscription.AdminScope, error) {
	return nil, nil
}

func (noopSubscriptionAdminResolver) ResolveSubscriptionAdminScopes(
	*token.VerifiedIdentity,
) ([]*subscription.AdminScope, error) {
	return nil, nil
}

func (noopSubscriptionAdminResolver) CanonicalizeSubscription(requestedSubscription string) (string, error) {
	return requestedSubscription, nil
}

type subscriptionAdminResolverStub struct {
	scope          *subscription.AdminScope
	scopes         []*subscription.AdminScope
	err            error
	calls          int
	scopeCalls     int
	canonical      map[string]string
	canonicalErr   error
	canonicalCalls int
}

func (r *subscriptionAdminResolverStub) ResolveSubscriptionAdmin(
	_ *token.VerifiedIdentity,
	requestedSubscription string,
) (*subscription.AdminScope, error) {
	r.calls++
	_ = requestedSubscription
	if r.err != nil {
		return nil, r.err
	}
	return r.scope, nil
}

func (r *subscriptionAdminResolverStub) ResolveSubscriptionAdminScopes(
	*token.VerifiedIdentity,
) ([]*subscription.AdminScope, error) {
	r.scopeCalls++
	if r.err != nil {
		return nil, r.err
	}
	return r.scopes, nil
}

func (r *subscriptionAdminResolverStub) CanonicalizeSubscription(requestedSubscription string) (string, error) {
	r.canonicalCalls++
	if r.canonicalErr != nil {
		return "", r.canonicalErr
	}
	if canonical, found := r.canonical[requestedSubscription]; found {
		return canonical, nil
	}
	return requestedSubscription, nil
}

const subscriptionAdminIdentity = `{
  "source": "oidc",
  "claims": {
    "iss": "https://issuer.example.com",
    "sub": "admin-subject",
    "aud": "maas-api",
    "azp": "maas-client",
    "preferred_username": "alice",
    "org_id": "42c3e46f-2477-44d7-a85b-d3b43f6b31fa",
    "roles": ["admins"]
  }
}`

func verifiedIdentityForSubscriptionAdmin() *token.VerifiedIdentity {
	var identity token.VerifiedIdentity
	if err := json.Unmarshal([]byte(subscriptionAdminIdentity), &identity); err != nil {
		panic(err)
	}
	return &identity
}

func addSubscriptionAdminTestKey(
	t *testing.T,
	store *MockStore,
	id,
	username,
	subscription string,
) {
	t.Helper()
	err := store.AddKey(
		context.Background(),
		username,
		id,
		"hash-"+id,
		"Key "+id,
		"",
		[]string{},
		subscription,
		"test-tenant",
		nil,
		false,
		nil,
		KeyOrigin{},
	)
	require.NoError(t, err)
}

func TestSearchAPIKeys_SubscriptionAdminUsesCanonicalScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "alice-b", "alice", "subscription-b")
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")

	resolver := &subscriptionAdminResolverStub{scope: &subscription.AdminScope{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	requestedSubscription := "test-ns/subscription-a"
	body, err := json.Marshal(SearchAPIKeysRequest{
		Filters: &SearchFilters{Subscription: &requestedSubscription},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	gotIDs := make([]string, 0, len(response.Data))
	for _, key := range response.Data {
		gotIDs = append(gotIDs, key.ID)
	}
	assert.ElementsMatch(t, []string{"alice-a", "bob-a"}, gotIDs)
	require.Equal(t, 1, resolver.calls)
}

func TestSearchAPIKeys_SubscriptionAdminSelfUsernameUsesCanonicalScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "alice-b", "alice", "subscription-b")

	resolver := &subscriptionAdminResolverStub{scope: &subscription.AdminScope{
		Tenant:         "test-tenant",
		Namespace:      "test-ns",
		Subscription:   "subscription-a",
		OrganizationID: "42c3e46f-2477-44d7-a85b-d3b43f6b31fa",
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	requestedSubscription := "test-ns/subscription-a"
	body, err := json.Marshal(SearchAPIKeysRequest{
		Filters: &SearchFilters{
			Username:     "alice",
			Subscription: &requestedSubscription,
		},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response.Data, 1)
	assert.Equal(t, "alice-a", response.Data[0].ID)
	require.Equal(t, 1, resolver.calls)
}

func TestSearchAndBulkRevoke_PlatformAdminCanonicalizesSubscriptionAlias(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")

	resolver := &subscriptionAdminResolverStub{
		canonical: map[string]string{"test-ns/subscription-a": "subscription-a"},
	}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)
	platformAdmin := &token.UserContext{
		Username: "admin",
		Groups:   []string{"admin-users"},
		Tenant:   "test-tenant",
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/search",
		strings.NewReader(`{"filters":{"subscription":"test-ns/subscription-a"}}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", platformAdmin)
	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var searchResponse SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &searchResponse))
	require.Len(t, searchResponse.Data, 1)
	assert.Equal(t, "alice-a", searchResponse.Data[0].ID)

	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/bulk-revoke",
		strings.NewReader(`{"subscription":"test-ns/subscription-a","dryRun":true}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", platformAdmin)
	handler.BulkRevokeAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var revokeResponse BulkRevokeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &revokeResponse))
	assert.Equal(t, 1, revokeResponse.RevokedCount)
	assert.True(t, revokeResponse.DryRun)
	assert.Equal(t, 0, resolver.calls)
	assert.Equal(t, 2, resolver.canonicalCalls)
}

func TestSearchAPIKeys_OwnerSubscriptionResolutionErrorReturnsEmptyResult(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, code := range []string{"not_found", "ambiguous_subscription"} {
		t.Run(code, func(t *testing.T) {
			store := NewMockStore()
			addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
			resolver := &subscriptionAdminResolverStub{
				canonicalErr: &subscription.SubscriptionAdminError{
					Code:    code,
					Message: code,
				},
			}
			handler := NewHandler(
				logger.Development(),
				NewService(store, &config.Config{}, fixedSubSelector{}),
				newMockAdminChecker(),
				nil,
				resolver,
			)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(
				http.MethodPost,
				"/v1/api-keys/search",
				strings.NewReader(`{"filters":{"subscription":"test-ns/unknown"}}`),
			)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})

			handler.SearchAPIKeys(c)

			require.Equal(t, http.StatusOK, w.Code)
			var response SearchAPIKeysResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			assert.Empty(t, response.Data)
			require.Equal(t, 1, resolver.canonicalCalls)
		})
	}
}

func TestDelegatedAdminAuditFieldsIncludeAuthorizationScope(t *testing.T) {
	user := &token.UserContext{Username: "alice", Tenant: "test-tenant"}
	identity := verifiedIdentityForSubscriptionAdmin()
	scope := &subscription.AdminScope{
		Tenant:         "test-tenant",
		Namespace:      "test-ns",
		Subscription:   "subscription-a",
		OrganizationID: "42c3e46f-2477-44d7-a85b-d3b43f6b31fa",
	}

	fields := delegatedAdminAuditFields(delegatedAdminAuditEvent{
		Action:         "api-key-revoke",
		Outcome:        "allowed",
		User:           user,
		Identity:       identity,
		Scope:          scope,
		KeyID:          "bob-a",
		TargetUsername: "bob",
	}, "request-123")

	require.Zero(t, len(fields)%2)
	values := make(map[string]any, len(fields)/2)
	for index := 0; index < len(fields); index += 2 {
		key, ok := fields[index].(string)
		require.True(t, ok)
		values[key] = fields[index+1]
	}

	assert.Equal(t, "api-key-revoke", values["audit.action"])
	assert.Equal(t, "delegated-subscription-admin", values["audit.authorizationPath"])
	assert.Equal(t, "test-tenant", values["audit.tenant"])
	assert.Equal(t, "test-ns", values["audit.namespace"])
	assert.NotEmpty(t, values["audit.targetSubscription"])
	assert.Equal(t, "42c3e46f-2477-44d7-a85b-d3b43f6b31fa", values["audit.organizationId"])
	assert.Equal(t, "allowed", values["audit.outcome"])
	assert.Equal(t, "request-123", values["audit.requestId"])
	assert.Contains(t, values, "audit.actor")
	assert.Equal(t, "https://issuer.example.com", values["audit.actorIssuer"])
	assert.Contains(t, values, "audit.actorSubject")
	assert.Contains(t, values, "audit.targetUser")
	assert.Contains(t, values, "audit.keyId")
}

func TestDelegatedAdminAuditFieldsIncludeFallbackAuthorizationPath(t *testing.T) {
	fields := delegatedAdminAuditFields(delegatedAdminAuditEvent{
		AuthorizationPath:  "platform-admin-fallback",
		Action:             "api-key-get",
		Outcome:            "allowed",
		Reason:             "platform_admin_fallback",
		User:               &token.UserContext{Username: "admin", Tenant: "test-tenant"},
		KeyID:              "bob-a",
		TargetUsername:     "bob",
		TargetSubscription: "subscription-a",
	}, "request-123")

	require.Zero(t, len(fields)%2)
	values := make(map[string]any, len(fields)/2)
	for index := 0; index < len(fields); index += 2 {
		key, ok := fields[index].(string)
		require.True(t, ok)
		values[key] = fields[index+1]
	}

	assert.Equal(t, "platform-admin-fallback", values["audit.authorizationPath"])
	assert.Equal(t, "allowed", values["audit.outcome"])
	assert.Equal(t, "platform_admin_fallback", values["audit.reason"])
	assert.Contains(t, values, "audit.targetUser")
}

func capturedLogger(t *testing.T) (*logger.Logger, func() string) {
	t.Helper()

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	originalStdout := os.Stdout
	os.Stdout = writer
	captured := logger.NewWithFormat(false, logger.FormatZap)
	os.Stdout = originalStdout

	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})

	return captured, func() string {
		require.NoError(t, writer.Close())
		output, err := io.ReadAll(reader)
		require.NoError(t, err)
		return string(output)
	}
}

func requireDelegatedAudit(t *testing.T, output string) map[string]any {
	t.Helper()

	for line := range strings.SplitSeq(output, "\n") {
		if !strings.Contains(line, "AUDIT delegated API key administration") {
			continue
		}
		audit := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(line), &audit))
		return audit
	}
	t.Fatal("delegated API key administration audit was not emitted")
	return nil
}

func newSubscriptionAdminAuditHandler(
	log *logger.Logger,
	store MetadataStore,
	resolver *subscriptionAdminResolverStub,
) *Handler {
	return NewHandler(
		log,
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)
}

func executeSubscriptionAdminAuditRequest(
	t *testing.T,
	handler *Handler,
	method string,
	path string,
	body string,
	invoke func(*Handler, *gin.Context),
) *httptest.ResponseRecorder {
	t.Helper()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "id", Value: "key-a"}}
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"admin-users"},
		Tenant:   "test-tenant",
	})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())
	invoke(handler, c)
	return w
}

func TestIsAuthorizedForKey_DeferredAuditAndResolverError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("authorized event is not emitted before the operation", func(t *testing.T) {
		log, output := capturedLogger(t)
		handler := NewHandler(
			log,
			NewService(NewMockStore(), &config.Config{}, fixedSubSelector{}),
			newMockAdminChecker(),
			nil,
			&subscriptionAdminResolverStub{scope: &subscription.AdminScope{
				Tenant:       "test-tenant",
				Namespace:    "test-ns",
				Subscription: "subscription-a",
			}},
		)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/key-a", nil)
		user := &token.UserContext{Username: "alice", Tenant: "test-tenant"}
		key := &ApiKey{ID: "key-a", Username: "bob", Subscription: "subscription-a", Tenant: "test-tenant"}

		authorized, audit, err := handler.isAuthorizedForKey(
			context.Background(),
			user,
			verifiedIdentityForSubscriptionAdmin(),
			key,
			"api-key-get",
		)

		require.NoError(t, err)
		assert.True(t, authorized)
		require.NotNil(t, audit)
		assert.Equal(t, "allowed", audit.Outcome)
		assert.Empty(t, output())
	})

	t.Run("resolver error returns an error outcome without emitting early", func(t *testing.T) {
		log, output := capturedLogger(t)
		resolveErr := errors.New("resolver unavailable")
		handler := NewHandler(
			log,
			NewService(NewMockStore(), &config.Config{}, fixedSubSelector{}),
			newMockAdminChecker(),
			nil,
			&subscriptionAdminResolverStub{err: resolveErr},
		)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/key-a", nil)
		user := &token.UserContext{Username: "alice", Tenant: "test-tenant"}
		key := &ApiKey{ID: "key-a", Username: "bob", Subscription: "subscription-a", Tenant: "test-tenant"}

		authorized, audit, err := handler.isAuthorizedForKey(
			context.Background(),
			user,
			verifiedIdentityForSubscriptionAdmin(),
			key,
			"api-key-get",
		)

		require.ErrorIs(t, err, resolveErr)
		assert.False(t, authorized)
		require.NotNil(t, audit)
		assert.Equal(t, "error", audit.Outcome)
		assert.Equal(t, "resolution_error", audit.Reason)
		assert.Empty(t, output())
	})
}

func TestSearchAPIKeys_SubscriptionAdminServiceFailureAuditsError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	log, output := capturedLogger(t)
	store := failingSearchStore{MockStore: NewMockStore(), err: errors.New("search unavailable")}
	handler := newSubscriptionAdminAuditHandler(log, store, &subscriptionAdminResolverStub{
		scope: &subscription.AdminScope{
			Tenant:       "test-tenant",
			Namespace:    "test-ns",
			Subscription: "subscription-a",
		},
	})

	w := executeSubscriptionAdminAuditRequest(
		t,
		handler,
		http.MethodPost,
		"/v1/api-keys/search",
		`{"filters":{"subscription":"test-ns/subscription-a"}}`,
		func(handler *Handler, c *gin.Context) {
			handler.SearchAPIKeys(c)
		},
	)

	require.Equal(t, http.StatusInternalServerError, w.Code)
	audit := requireDelegatedAudit(t, output())
	assert.Equal(t, "api-key-search", audit["audit.action"])
	assert.Equal(t, "error", audit["audit.outcome"])
	assert.Equal(t, "request_failed", audit["audit.reason"])
}

func TestBulkRevokeAPIKeys_SubscriptionAdminServiceFailureAuditsError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	log, output := capturedLogger(t)
	store := failingBulkRevokeStore{MockStore: NewMockStore(), err: errors.New("bulk revoke unavailable")}
	handler := newSubscriptionAdminAuditHandler(log, store, &subscriptionAdminResolverStub{
		scope: &subscription.AdminScope{
			Tenant:       "test-tenant",
			Namespace:    "test-ns",
			Subscription: "subscription-a",
		},
	})

	w := executeSubscriptionAdminAuditRequest(
		t,
		handler,
		http.MethodPost,
		"/v1/api-keys/bulk-revoke",
		`{"subscription":"test-ns/subscription-a"}`,
		func(handler *Handler, c *gin.Context) {
			handler.BulkRevokeAPIKeys(c)
		},
	)

	require.Equal(t, http.StatusInternalServerError, w.Code)
	audit := requireDelegatedAudit(t, output())
	assert.Equal(t, "api-key-bulk-revoke", audit["audit.action"])
	assert.Equal(t, "error", audit["audit.outcome"])
	assert.Equal(t, "request_failed", audit["audit.reason"])
}

func TestBulkRevokeAPIKeys_DryRunPreservesFallbackReasonAndMarksDryRun(t *testing.T) {
	gin.SetMode(gin.TestMode)
	log, output := capturedLogger(t)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "key-a", "bob", "subscription-a")
	handler := newSubscriptionAdminAuditHandler(log, store, &subscriptionAdminResolverStub{
		canonical: map[string]string{"test-ns/subscription-a": "subscription-a"},
	})

	w := executeSubscriptionAdminAuditRequest(
		t,
		handler,
		http.MethodPost,
		"/v1/api-keys/bulk-revoke",
		`{"subscription":"test-ns/subscription-a","dryRun":true}`,
		func(handler *Handler, c *gin.Context) {
			handler.BulkRevokeAPIKeys(c)
		},
	)

	require.Equal(t, http.StatusOK, w.Code)
	audit := requireDelegatedAudit(t, output())
	assert.Equal(t, "allowed", audit["audit.outcome"])
	assert.Equal(t, "platform_admin_fallback", audit["audit.reason"])
	assert.Equal(t, true, audit["audit.dryRun"])
}

func TestRevokeAPIKeys_MetadataFailurePreservesSuccessfulRevocation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	log, output := capturedLogger(t)
	store := &failingRevokedMetadataStore{
		MockStore: NewMockStore(),
		err:       errors.New("metadata unavailable"),
	}
	addSubscriptionAdminTestKey(t, store.MockStore, "key-a", "bob", "subscription-a")
	handler := newSubscriptionAdminAuditHandler(log, store, &subscriptionAdminResolverStub{
		scope: &subscription.AdminScope{
			Tenant:       "test-tenant",
			Namespace:    "test-ns",
			Subscription: "subscription-a",
		},
	})

	w := executeSubscriptionAdminAuditRequest(
		t,
		handler,
		http.MethodDelete,
		"/v1/api-keys/key-a",
		"",
		func(handler *Handler, c *gin.Context) {
			handler.RevokeAPIKey(c)
		},
	)

	require.Equal(t, http.StatusInternalServerError, w.Code)
	audit := requireDelegatedAudit(t, output())
	assert.Equal(t, "allowed", audit["audit.outcome"])
	assert.Equal(t, "metadata_retrieval_failed", audit["audit.reason"])
	key, err := store.MockStore.Get(context.Background(), "key-a")
	require.NoError(t, err)
	assert.Equal(t, StatusRevoked, key.Status)
}

func TestSearchAPIKeys_SubscriptionAdminWithoutSubscriptionUnionsAdministeredScopes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")
	addSubscriptionAdminTestKey(t, store, "alice-other", "alice", "subscription-other")

	resolver := &subscriptionAdminResolverStub{scopes: []*subscription.AdminScope{
		{
			Tenant:       "test-tenant",
			Namespace:    "test-ns",
			Subscription: "subscription-a",
		},
		{
			Tenant:       "test-tenant",
			Namespace:    "test-ns",
			Subscription: "subscription-b",
		},
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	gotIDs := make([]string, 0, len(response.Data))
	for _, key := range response.Data {
		gotIDs = append(gotIDs, key.ID)
	}
	assert.ElementsMatch(t, []string{"alice-a", "bob-a", "bob-b"}, gotIDs)
	assert.Equal(t, 0, resolver.calls)
	assert.Equal(t, 1, resolver.scopeCalls)
}

func TestSearchAPIKeys_SubscriptionAdminWithoutOrganizationUsesSelfService(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-b")
	resolver := subscription.NewSelector(
		logger.Development(),
		nil,
		nil,
		nil,
		subscription.WithTenantName("test-tenant"),
	)
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)
	identity := verifiedIdentityForSubscriptionAdmin()
	identity.Claims.OrgID = ""

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", identity)

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response.Data, 1)
	assert.Equal(t, "alice-a", response.Data[0].ID)
}

func TestSearchAPIKeys_SubscriptionAdminWithoutSubscriptionFiltersUsername(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")

	resolver := &subscriptionAdminResolverStub{scopes: []*subscription.AdminScope{
		{
			Tenant:       "test-tenant",
			Namespace:    "test-ns",
			Subscription: "subscription-a",
		},
		{
			Tenant:       "test-tenant",
			Namespace:    "test-ns",
			Subscription: "subscription-b",
		},
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/search",
		strings.NewReader(`{"filters":{"username":"bob"}}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	gotIDs := make([]string, 0, len(response.Data))
	for _, key := range response.Data {
		gotIDs = append(gotIDs, key.ID)
	}
	assert.ElementsMatch(t, []string{"bob-a", "bob-b"}, gotIDs)
}

func TestSearchAPIKeys_PlatformAdminWithoutSubscriptionKeepsTenantScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "other-a", "other", "subscription-other")

	resolver := &subscriptionAdminResolverStub{scopes: []*subscription.AdminScope{{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"admin-users"},
		Tenant:   "test-tenant",
	})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	gotIDs := make([]string, 0, len(response.Data))
	for _, key := range response.Data {
		gotIDs = append(gotIDs, key.ID)
	}
	assert.ElementsMatch(t, []string{"alice-a", "bob-a", "other-a"}, gotIDs)
	assert.Equal(t, 0, resolver.scopeCalls)
}

func TestSearchAPIKeys_SubscriptionAdminWhitespaceSubscriptionUsesUnion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")

	resolver := &subscriptionAdminResolverStub{scopes: []*subscription.AdminScope{{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/search",
		strings.NewReader(`{"filters":{"subscription":"   "}}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response SearchAPIKeysResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	gotIDs := make([]string, 0, len(response.Data))
	for _, key := range response.Data {
		gotIDs = append(gotIDs, key.ID)
	}
	assert.ElementsMatch(t, []string{"alice-a", "bob-a"}, gotIDs)
	assert.Equal(t, 0, resolver.calls)
	assert.Equal(t, 1, resolver.scopeCalls)
}

func TestSearchAPIKeys_EmptyResultsSerializeAsArray(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := NewHandler(
		logger.Development(),
		NewService(&emptySearchResultStore{MockStore: NewMockStore()}, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		noopSubscriptionAdminResolver{},
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(`{}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})

	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response struct {
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.NotNil(t, response.Data)
	assert.JSONEq(t, `[]`, string(response.Data))
}

func TestSearchAPIKeys_SubscriptionAdminNotFoundMatchesUnauthorizedSubscription(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name string
		code string
	}{
		{name: "not found", code: "not_found"},
		{name: "unauthorized", code: "access_denied"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adminErr := &subscription.SubscriptionAdminError{
				Code:    test.code,
				Message: "requested subscription was not found",
			}
			log, output := capturedLogger(t)
			handler := newSubscriptionAdminAuditHandler(
				log,
				NewMockStore(),
				&subscriptionAdminResolverStub{err: adminErr, canonicalErr: adminErr},
			)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(
				http.MethodPost,
				"/v1/api-keys/search",
				strings.NewReader(`{"filters":{"subscription":"other-tenant/subscription-a"}}`),
			)
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
			c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())
			handler.SearchAPIKeys(c)

			require.Equal(t, http.StatusOK, w.Code)
			var response SearchAPIKeysResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			assert.Empty(t, response.Data)
			audit := requireDelegatedAudit(t, output())
			assert.Equal(t, test.code, audit["audit.reason"])
		})
	}
}

func TestSearchAPIKeys_SubscriptionAdminNotFoundWithOtherUsernameIsForbidden(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adminErr := &subscription.SubscriptionAdminError{
		Code:    "not_found",
		Message: "requested subscription was not found",
	}
	handler := newSubscriptionAdminAuditHandler(
		logger.Development(),
		NewMockStore(),
		&subscriptionAdminResolverStub{err: adminErr, canonicalErr: adminErr},
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/search",
		strings.NewReader(`{"filters":{"subscription":"other-tenant/subscription-a","username":"bob"}}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())
	handler.SearchAPIKeys(c)

	require.Equal(t, http.StatusForbidden, w.Code)
	assert.JSONEq(t, `{"error":"non-admin users can only search their own API keys"}`, w.Body.String())
}

func TestGetAndRevokeAPIKey_SubscriptionAdminUsesStoredBinding(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")

	resolver := &subscriptionAdminResolverStub{scope: &subscription.AdminScope{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	tests := []struct {
		name       string
		keyID      string
		method     string
		wantStatus int
	}{
		{name: "admin gets authorized key metadata", keyID: "bob-a", method: http.MethodGet, wantStatus: http.StatusOK},
		{name: "admin cannot escape stored subscription binding", keyID: "bob-b", method: http.MethodGet, wantStatus: http.StatusNotFound},
		{name: "admin revokes authorized key", keyID: "bob-a", method: http.MethodDelete, wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(tt.method, "/v1/api-keys/"+tt.keyID, nil)
			c.Params = gin.Params{{Key: "id", Value: tt.keyID}}
			c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
			c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

			if tt.method == http.MethodGet {
				handler.GetAPIKey(c)
			} else {
				handler.RevokeAPIKey(c)
			}

			require.Equal(t, tt.wantStatus, w.Code)
			if tt.method == http.MethodDelete && tt.wantStatus == http.StatusOK {
				key, err := store.Get(context.Background(), tt.keyID)
				require.NoError(t, err)
				assert.Equal(t, StatusRevoked, key.Status)
			}
		})
	}
}

func TestGetAPIKey_APIKeyCallerDoesNotUseSSOOrganizationAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	resolver := &subscriptionAdminResolverStub{scope: &subscription.AdminScope{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/bob-a", nil)
	c.Params = gin.Params{{Key: "id", Value: "bob-a"}}
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"42c3e46f-2477-44d7-a85b-d3b43f6b31fa/admins"},
		Tenant:   "test-tenant",
	})

	handler.GetAPIKey(c)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Zero(t, resolver.calls)
}

func TestGetAPIKey_PlatformAdminFallsBackWhenSubscriptionAdminDenied(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")

	resolver := &subscriptionAdminResolverStub{err: &subscription.SubscriptionAdminError{
		Code:    "access_denied",
		Message: "organization administration is denied",
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/api-keys/bob-a", nil)
	c.Params = gin.Params{{Key: "id", Value: "bob-a"}}
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"admin-users"},
		Tenant:   "test-tenant",
	})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())

	handler.GetAPIKey(c)

	require.Equal(t, http.StatusOK, w.Code)
	var key ApiKey
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &key))
	assert.Equal(t, "bob-a", key.ID)
	assert.Equal(t, 1, resolver.calls)
}

func TestBulkRevokeAPIKeys_SubscriptionAdminScopeIsConsistent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "alice-a", "alice", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")

	resolver := &subscriptionAdminResolverStub{scope: &subscription.AdminScope{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	executeBulkRevoke := func(t *testing.T, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/bulk-revoke", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
		c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())
		handler.BulkRevokeAPIKeys(c)
		return w
	}

	w := executeBulkRevoke(t, `{"subscription":"test-ns/subscription-a","dryRun":true}`)
	require.Equal(t, http.StatusOK, w.Code)
	var dryRun BulkRevokeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &dryRun))
	assert.Equal(t, 2, dryRun.RevokedCount)
	assert.True(t, dryRun.DryRun)

	w = executeBulkRevoke(t, `{"subscription":"test-ns/subscription-a"}`)
	require.Equal(t, http.StatusOK, w.Code)
	var mutation BulkRevokeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &mutation))
	assert.Equal(t, 2, mutation.RevokedCount)

	for _, keyID := range []string{"alice-a", "bob-a"} {
		key, err := store.Get(context.Background(), keyID)
		require.NoError(t, err)
		assert.Equal(t, StatusRevoked, key.Status)
	}
	key, err := store.Get(context.Background(), "bob-b")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status)

	w = executeBulkRevoke(t, `{"username":"bob"}`)
	require.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, 2, resolver.calls)
}

func TestBulkRevokeAPIKeys_SubscriptionAdminUsernameScopeIsOrganizationScoped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")
	addSubscriptionAdminTestKey(t, store, "bob-other-tenant", "bob", "subscription-a")
	store.mu.Lock()
	if key, exists := store.keys["bob-other-tenant"]; exists {
		key.metadata.Tenant = "other-tenant"
	}
	store.mu.Unlock()

	resolver := &subscriptionAdminResolverStub{scopes: []*subscription.AdminScope{{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/bulk-revoke",
		strings.NewReader(`{"username":"bob","dryRun":true}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())
	handler.BulkRevokeAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var dryRun BulkRevokeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &dryRun))
	assert.Equal(t, 1, dryRun.RevokedCount)

	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/bulk-revoke",
		strings.NewReader(`{"username":"bob"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{Username: "alice", Tenant: "test-tenant"})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())
	handler.BulkRevokeAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var mutation BulkRevokeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &mutation))
	assert.Equal(t, 1, mutation.RevokedCount)
	assert.Equal(t, 2, resolver.scopeCalls)

	key, err := store.Get(context.Background(), "bob-a")
	require.NoError(t, err)
	assert.Equal(t, StatusRevoked, key.Status)
	key, err = store.Get(context.Background(), "bob-b")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status)
	key, err = store.Get(context.Background(), "bob-other-tenant")
	require.NoError(t, err)
	assert.Equal(t, StatusActive, key.Status)
}

func TestBulkRevokeAPIKeys_PlatformAdminPreservesUsernameOnlyScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	addSubscriptionAdminTestKey(t, store, "bob-a", "bob", "subscription-a")
	addSubscriptionAdminTestKey(t, store, "bob-b", "bob", "subscription-b")

	resolver := &subscriptionAdminResolverStub{scopes: []*subscription.AdminScope{{
		Tenant:       "test-tenant",
		Namespace:    "test-ns",
		Subscription: "subscription-a",
	}}}
	handler := NewHandler(
		logger.Development(),
		NewService(store, &config.Config{}, fixedSubSelector{}),
		newMockAdminChecker(),
		nil,
		resolver,
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/api-keys/bulk-revoke",
		strings.NewReader(`{"username":"bob","dryRun":true}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("user", &token.UserContext{
		Username: "alice",
		Groups:   []string{"admin-users"},
		Tenant:   "test-tenant",
	})
	c.Set("verified_identity", verifiedIdentityForSubscriptionAdmin())
	handler.BulkRevokeAPIKeys(c)

	require.Equal(t, http.StatusOK, w.Code)
	var response BulkRevokeResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, 2, response.RevokedCount)
	assert.Zero(t, resolver.scopeCalls)
}

func TestCreateAPIKey_StoresKeyOriginOfUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMockStore()
	service := NewServiceWithLogger(store, &config.Config{}, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys", strings.NewReader(`{"name":"key"}`))
	c.Set("user", &token.UserContext{
		Username: "user-1", Groups: []string{"users"}, Tenant: "test-tenant",
		DisplayName: "Alice Lead", Issuer: "https://keycloak.example.com/realms/test",
	})
	handler.CreateAPIKey(c)

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var created CreateAPIKeyResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	key, err := store.Get(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, "user-1", key.Username)
	assert.Equal(t, "Alice Lead", key.DisplayName)
	assert.Equal(t, "https://keycloak.example.com/realms/test", key.Issuer)
}

func TestSearchAPIKeys_IdentityFormatFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const issuer = "https://keycloak.example.com/realms/test"
	store := NewMockStore()
	service := NewServiceWithLogger(store, &config.Config{}, fixedSubSelector{}, logger.Development())
	handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})
	// An administrator sees the keys of every owner, and the filter narrows them.
	user := &token.UserContext{Username: "admin", Groups: []string{"admin-users"}, Tenant: "test-tenant"}
	for id, origin := range map[string]KeyOrigin{"key-name": {}, "key-sub": {DisplayName: "Test User", Issuer: issuer}} {
		require.NoError(t, store.AddKey(t.Context(), "test-user", id, "hash-"+id, id, "", []string{"system:authenticated"}, testSubscriptionName, "test-tenant", nil, false, nil, origin))
	}

	for name, tc := range map[string]struct {
		body     string
		wantCode int
		wantIDs  []string
	}{
		"login name":     {body: `{"filters": {"identityFormat": "name"}}`, wantCode: http.StatusOK, wantIDs: []string{"key-name"}},
		"subject":        {body: `{"filters": {"identityFormat": " sub "}}`, wantCode: http.StatusOK, wantIDs: []string{"key-sub"}},
		"empty":          {body: `{"filters": {"identityFormat": ""}}`, wantCode: http.StatusOK, wantIDs: []string{"key-name", "key-sub"}},
		"not set":        {body: `{}`, wantCode: http.StatusOK, wantIDs: []string{"key-name", "key-sub"}},
		"unknown format": {body: `{"filters": {"identityFormat": "email"}}`, wantCode: http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/api-keys/search", strings.NewReader(tc.body))
			c.Set("user", user)

			handler.SearchAPIKeys(c)

			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			if tc.wantCode != http.StatusOK {
				assert.Contains(t, w.Body.String(), "identityFormat")
				return
			}
			var response SearchAPIKeysResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			ids := make([]string, 0, len(response.Data))
			for _, key := range response.Data {
				ids = append(ids, key.ID)
				if key.ID == "key-sub" {
					assert.Equal(t, issuer, key.Issuer)
					assert.Equal(t, "Test User", key.DisplayName)
				}
			}
			assert.ElementsMatch(t, tc.wantIDs, ids)
		})
	}
}

// TestCreateAPIKey_OwnerIsNameOfToken sends requests over HTTP, which drops spaces around a
// header value. The owner has to be the name as it is in the token, because "bob" owns the keys
// of another user.
func TestCreateAPIKey_OwnerIsNameOfToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const nbsp = "\xc2\xa0"

	for name, tc := range map[string]struct {
		username    string // the gateway sends it, and it is the login name or the subject
		usesSubject bool   // the gateway also sends the issuer
		otherClaim  string // the subject or the login name that the tenant does not use
		noEnvelope  bool
	}{
		"login name with U+00A0":              {username: "bob" + nbsp, otherClaim: "user-1"},
		"login name in spaces":                {username: " bob ", otherClaim: "user-1"},
		"subject with U+00A0":                 {username: "bob" + nbsp, usesSubject: true, otherClaim: "alice"},
		"subject in spaces":                   {username: " bob ", usesSubject: true, otherClaim: "alice"},
		"login name with U+00A0, no envelope": {username: "bob" + nbsp, noEnvelope: true},
		// Without the spaces, which HTTP drops, the header fits both claims.
		"login name in spaces around the subject": {username: " bob ", otherClaim: "bob"},
		"subject in spaces around the login name": {username: " bob ", usesSubject: true, otherClaim: "bob"},
	} {
		t.Run(name, func(t *testing.T) {
			// given a key of another user
			store := NewMockStore()
			require.NoError(t, store.AddKey(t.Context(), "bob", "key-of-bob", "hash", "key-of-bob", "", []string{"users"},
				testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{}))
			service := NewServiceWithLogger(store, &config.Config{}, fixedSubSelector{}, logger.Development())
			handler := NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{})
			tokenHandler := token.NewHandler(logger.Development(), "test-tenant")
			router := gin.New()
			router.Use(tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfo())
			router.POST("/v1/api-keys", handler.CreateAPIKey)
			router.POST("/v1/api-keys/search", handler.SearchAPIKeys)
			router.DELETE("/v1/api-keys/:id", handler.RevokeAPIKey)
			server := httptest.NewServer(router)
			defer server.Close()

			subject, loginName := tc.otherClaim, tc.username
			if tc.usesSubject {
				subject, loginName = tc.username, tc.otherClaim
			}
			envelope, err := json.Marshal(map[string]any{"source": "oidc", "claims": map[string]any{
				"iss": "https://issuer.example.com", "sub": subject, "aud": "maas-api", "azp": "maas-client", "preferred_username": loginName,
			}})
			require.NoError(t, err)
			send := func(method, path, body string) (int, string) {
				t.Helper()
				request, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set(constant.HeaderUsername, tc.username)
				request.Header.Set(constant.HeaderGroup, `["users"]`)
				if tc.usesSubject {
					request.Header.Set(constant.HeaderIssuer, "https://issuer.example.com")
				}
				if !tc.noEnvelope {
					request.Header.Set(constant.HeaderIdentity, string(envelope))
				}
				response, err := server.Client().Do(request)
				require.NoError(t, err)
				defer response.Body.Close()
				answer, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				return response.StatusCode, string(answer)
			}

			// when
			status, body := send(http.MethodPost, "/v1/api-keys", `{"name":"key"}`)

			// then the key belongs to the user of the token
			require.Equal(t, http.StatusCreated, status, body)
			var created CreateAPIKeyResponse
			require.NoError(t, json.Unmarshal([]byte(body), &created))
			key, err := store.Get(t.Context(), created.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.username, key.Username)

			// and the keys of bob stay out of reach
			status, body = send(http.MethodPost, "/v1/api-keys/search", "{}")
			require.Equal(t, http.StatusOK, status, body)
			assert.NotContains(t, body, "key-of-bob")
			assert.Contains(t, body, created.ID)
			status, _ = send(http.MethodDelete, "/v1/api-keys/key-of-bob", "")
			assert.Equal(t, http.StatusNotFound, status)
		})
	}
}

// TestOwnerFilterIsExact covers the owner in a search and in a bulk revoke. User names that
// differ in white space only are different users, and "bob" owns the keys of another one.
func TestOwnerFilterIsExact(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const nbsp = "\xc2\xa0"
	admin := &token.UserContext{Username: "admin", Groups: []string{"admin-users"}, Tenant: "test-tenant"}

	newHandler := func(t *testing.T, owners map[string]string) (*Handler, *MockStore) {
		t.Helper()
		store := NewMockStore()
		for id, owner := range owners {
			require.NoError(t, store.AddKey(t.Context(), owner, id, "hash-"+id, id, "", []string{"users"},
				testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{}))
		}
		service := NewServiceWithLogger(store, &config.Config{}, fixedSubSelector{}, logger.Development())
		return NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{}), store
	}
	searchFor := func(t *testing.T, owner string) string {
		t.Helper()
		body, err := json.Marshal(SearchAPIKeysRequest{Filters: &SearchFilters{Username: owner}})
		require.NoError(t, err)
		return string(body)
	}

	for name, owner := range map[string]string{"spaces": " bob ", "U+00A0": "bob" + nbsp} {
		t.Run(name, func(t *testing.T) {
			// given keys of two users whose names differ in white space only
			handler, store := newHandler(t, map[string]string{"key-of-bob": "bob", "key-of-owner": owner})
			callers := map[string]*token.UserContext{
				"administrator": admin,
				"owner":         {Username: owner, Groups: []string{"users"}, Tenant: "test-tenant"},
			}

			for caller, user := range callers {
				// when
				found := executeSearchRequest(t, handler, searchFor(t, owner), user)
				status, count := executeBulkRevokeRequest(t, handler, user, BulkRevokeRequest{Username: owner, DryRun: true})

				// then
				require.Len(t, found.Data, 1, caller)
				assert.Equal(t, "key-of-owner", found.Data[0].ID, caller)
				assert.Equal(t, http.StatusOK, status, caller)
				assert.Equal(t, 1, count, caller)
			}

			// when the administrator revokes the keys of the owner
			status, count := executeBulkRevokeRequest(t, handler, admin, BulkRevokeRequest{Username: owner})

			// then bob keeps his
			require.Equal(t, http.StatusOK, status)
			assert.Equal(t, 1, count)
			key, err := store.Get(t.Context(), "key-of-owner")
			require.NoError(t, err)
			assert.Equal(t, StatusRevoked, key.Status)
			key, err = store.Get(t.Context(), "key-of-bob")
			require.NoError(t, err)
			assert.Equal(t, StatusActive, key.Status)
		})
	}

	t.Run("white space only", func(t *testing.T) {
		// given
		handler, _ := newHandler(t, map[string]string{"key-of-bob": "bob", "key-of-carol": "carol"})

		// when
		found := executeSearchRequest(t, handler, searchFor(t, "   "), admin)
		status, count := executeBulkRevokeRequest(t, handler, admin, BulkRevokeRequest{Username: "   ", Subscription: testSubscriptionName, DryRun: true})

		// then it names an owner without keys, not every owner
		assert.Empty(t, found.Data)
		assert.Equal(t, http.StatusOK, status)
		assert.Zero(t, count)
	})
}

// TestKeysBelongToUserNameAndIssuer covers the operations on keys whose owners have the same
// user name. A login name and a subject with the same text are different users, and so are
// equal subjects of two issuers.
func TestKeysBelongToUserNameAndIssuer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		name        = "7d1f6a52-0b0c-4f43-9b52-4e3c7a0f8d11"
		issuer      = "https://issuer.example.com/realms/a"
		otherIssuer = "https://issuer.example.com/realms/b"
	)
	keyOwners := map[string]Owner{
		"key-of-login-name":    {Username: name},
		"key-of-subject":       {Username: name, Issuer: issuer},
		"key-of-other-subject": {Username: name, Issuer: otherIssuer},
	}
	newHandler := func(t *testing.T) (*Handler, *MockStore) {
		t.Helper()
		store := NewMockStore()
		for id, owner := range keyOwners {
			require.NoError(t, store.AddKey(t.Context(), owner.Username, id, "hash-"+id, id, "", []string{"users"},
				testSubscriptionName, "test-tenant", nil, false, nil, KeyOrigin{Issuer: owner.Issuer}))
		}
		service := NewServiceWithLogger(store, &config.Config{}, fixedSubSelector{}, logger.Development())
		return NewHandler(logger.Development(), service, newMockAdminChecker(), nil, noopSubscriptionAdminResolver{}), store
	}
	// byID calls a handler for one key and returns its status.
	byID := func(handle gin.HandlerFunc, method string, user *token.UserContext, id string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(method, "/v1/api-keys/"+id, nil)
		c.Set("user", user)
		c.Params = gin.Params{{Key: "id", Value: id}}
		handle(c)
		return w.Code
	}
	// revoked returns the keys of the store that are revoked.
	revoked := func(t *testing.T, store *MockStore) []string {
		t.Helper()
		var ids []string
		for id := range keyOwners {
			key, err := store.Get(t.Context(), id)
			require.NoError(t, err)
			if key.Status == StatusRevoked {
				ids = append(ids, id)
			}
		}
		return ids
	}

	for caller, tc := range map[string]struct {
		user *token.UserContext
		want []string // the keys that the caller reaches
	}{
		"login name or Kubernetes user": {
			user: &token.UserContext{Username: name, Groups: []string{"users"}, Tenant: "test-tenant"},
			want: []string{"key-of-login-name"},
		},
		"subject": {
			user: &token.UserContext{Username: name, Groups: []string{"users"}, Tenant: "test-tenant", Issuer: issuer},
			want: []string{"key-of-subject"},
		},
		"subject of another issuer": {
			user: &token.UserContext{Username: name, Groups: []string{"users"}, Tenant: "test-tenant", Issuer: otherIssuer},
			want: []string{"key-of-other-subject"},
		},
		// An administrator names a user by name alone, which covers every owner of that name.
		"administrator": {
			user: &token.UserContext{Username: "admin", Groups: []string{"admin-users"}, Tenant: "test-tenant"},
			want: []string{"key-of-login-name", "key-of-subject", "key-of-other-subject"},
		},
	} {
		t.Run(caller, func(t *testing.T) {
			// given
			handler, store := newHandler(t)
			search, err := json.Marshal(SearchAPIKeysRequest{
				Filters: &SearchFilters{Username: name}, Pagination: &PaginationParams{Limit: len(tc.want)},
			})
			require.NoError(t, err)

			// when the caller lists the keys, reads and revokes each of them
			found := executeSearchRequest(t, handler, string(search), tc.user)
			var listed, read, revokedByID []string
			for _, key := range found.Data {
				listed = append(listed, key.ID)
			}
			for id := range keyOwners {
				if byID(handler.GetAPIKey, http.MethodGet, tc.user, id) == http.StatusOK {
					read = append(read, id)
				}
			}
			status, count := executeBulkRevokeRequest(t, handler, tc.user, BulkRevokeRequest{Username: name, DryRun: true})
			for id := range keyOwners {
				if byID(handler.RevokeAPIKey, http.MethodDelete, tc.user, id) == http.StatusOK {
					revokedByID = append(revokedByID, id)
				}
			}

			// then
			assert.ElementsMatch(t, tc.want, listed)
			assert.False(t, found.HasMore, "the keys of other owners count for the next page")
			assert.ElementsMatch(t, tc.want, read)
			assert.Equal(t, http.StatusOK, status)
			assert.Equal(t, len(tc.want), count)
			assert.ElementsMatch(t, tc.want, revokedByID)
			assert.ElementsMatch(t, tc.want, revoked(t, store))

			// when the caller revokes the keys of the name at once
			handler, store = newHandler(t)
			status, count = executeBulkRevokeRequest(t, handler, tc.user, BulkRevokeRequest{Username: name})

			// then
			assert.Equal(t, http.StatusOK, status)
			assert.Equal(t, len(tc.want), count)
			assert.ElementsMatch(t, tc.want, revoked(t, store))
		})
	}
}
