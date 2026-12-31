package subscription_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/middleware"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/models"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
)

// mockLister implements subscription.Lister for testing.
type mockLister struct {
	subscriptions []*unstructured.Unstructured
}

func (m *mockLister) List() ([]*unstructured.Unstructured, error) {
	return m.subscriptions, nil
}

func createTestSubscription(name string, groups []string, priority int32, orgID, costCenter string) *unstructured.Unstructured {
	groupsSlice := make([]any, len(groups))
	for i, g := range groups {
		groupsSlice[i] = map[string]any{"name": g}
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "maas.opendatahub.io/v1alpha1",
			"kind":       "MaaSSubscription",
			"metadata": map[string]any{
				"name":      name,
				"namespace": "test-ns",
			},
			"spec": map[string]any{
				"owner": map[string]any{
					"groups": groupsSlice,
				},
				"priority": int64(priority),
				"modelRefs": []any{
					map[string]any{
						"name": "test-model",
						"tokenRateLimits": []any{
							map[string]any{
								"limit":  int64(1000),
								"window": "1m",
							},
						},
					},
				},
				"tokenMetadata": map[string]any{
					"organizationId": orgID,
					"costCenter":     costCenter,
					"labels": map[string]any{
						"env": "test",
					},
				},
			},
			"status": map[string]any{
				"phase": "Active",
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "True",
					},
				},
			},
		},
	}
}

type mockMetricsRecorder struct {
	rejections []string
}

func (m *mockMetricsRecorder) RecordRejection(reason string) {
	m.rejections = append(m.rejections, reason)
}

func setupTestRouter(lister subscription.Lister) *gin.Engine {
	return setupTestRouterWithMetrics(lister, nil)
}

func setupTestRouterWithMetrics(lister subscription.Lister, metrics subscription.MetricsRecorder) *gin.Engine {
	return setupTestRouterWithLogger(lister, nil, metrics)
}

func setupTestRouterWithLogger(lister subscription.Lister, log *logger.Logger, metrics subscription.MetricsRecorder) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(middleware.RequestID())

	if log == nil {
		log = logger.New(false)
	}
	selector := subscription.NewSelector(log, lister, nil, nil)
	handler := subscription.NewHandler(log, selector, metrics)
	tokenHandler := token.NewHandler(log, "tenant")

	router.POST("/subscriptions/select", tokenHandler.RejectTrustedIdentityHeaders(), handler.SelectSubscription)
	return router
}

func TestHandler_SelectSubscription_NotFoundIncludesRequestID(t *testing.T) {
	observedCore, observedLogs := observer.New(zapcore.DebugLevel)
	log := logger.New(true)
	log.SugaredLogger = zap.New(observedCore).Sugar()
	router := setupTestRouterWithLogger(&mockLister{}, log, nil)

	body, err := json.Marshal(subscription.SelectRequest{
		Groups:   []string{"other-group"},
		Username: "alice",
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", "gateway-request-not-found")
	recorder := httptest.NewRecorder()

	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response subscription.SelectResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "not_found", response.Error)

	matchingLogs := observedLogs.FilterMessage("No subscription found for user").All()
	require.NotEmpty(t, matchingLogs, "not_found selection was not logged")
	fields := matchingLogs[0].ContextMap()
	assert.Equal(t, "gateway-request-not-found", fields["request_id"])
}

func TestHandler_SelectSubscription_DoesNotLogUnvalidatedRequestID(t *testing.T) {
	observedCore, observedLogs := observer.New(zapcore.DebugLevel)
	log := logger.New(true)
	log.SugaredLogger = zap.New(observedCore).Sugar()
	router := setupTestRouterWithLogger(&mockLister{}, log, nil)

	body, err := json.Marshal(subscription.SelectRequest{
		Groups:   []string{"other-group"},
		Username: "alice",
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-ID", "bad request id")
	recorder := httptest.NewRecorder()

	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	matchingLogs := observedLogs.FilterMessage("No subscription found for user").All()
	require.NotEmpty(t, matchingLogs, "not_found selection was not logged")
	fields := matchingLogs[0].ContextMap()
	assert.NotEqual(t, "bad request id", fields["request_id"])
	assert.Equal(t, recorder.Header().Get("X-Request-ID"), fields["request_id"])
}

func TestHandler_SelectSubscription_Success(t *testing.T) {
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("basic-sub", []string{"basic-users"}, 10, "org-basic", "cc-basic"),
		createTestSubscription("premium-sub", []string{"premium-users"}, 20, "org-premium", "cc-premium"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	tests := []struct {
		name                  string
		groups                []string
		username              string
		requestedSubscription string
		expectedName          string
		expectedOrgID         string
		expectedCode          int
	}{
		{
			name:          "auto-select premium subscription",
			groups:        []string{"premium-users"},
			username:      "alice",
			expectedName:  "premium-sub",
			expectedOrgID: "org-premium",
			expectedCode:  http.StatusOK,
		},
		{
			name:          "auto-select basic subscription",
			groups:        []string{"basic-users"},
			username:      "bob",
			expectedName:  "basic-sub",
			expectedOrgID: "org-basic",
			expectedCode:  http.StatusOK,
		},
		{
			name:                  "explicit selection with access",
			groups:                []string{"basic-users", "premium-users"},
			username:              "charlie",
			requestedSubscription: "basic-sub",
			expectedName:          "basic-sub",
			expectedOrgID:         "org-basic",
			expectedCode:          http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := subscription.SelectRequest{
				Groups:                tt.groups,
				Username:              tt.username,
				RequestedSubscription: tt.requestedSubscription,
			}
			jsonBody, err := json.Marshal(reqBody)
			if err != nil {
				t.Fatalf("failed to marshal request: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Request-ID", "gateway-request-123")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != tt.expectedCode {
				t.Errorf("expected status %d, got %d", tt.expectedCode, w.Code)
			}

			if w.Code == http.StatusOK {
				var response subscription.SelectResponse
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
					t.Fatalf("failed to unmarshal response: %v", err)
				}

				if response.Name != tt.expectedName {
					t.Errorf("expected subscription %q, got %q", tt.expectedName, response.Name)
				}

				if response.OrganizationID != tt.expectedOrgID {
					t.Errorf("expected orgID %q, got %q", tt.expectedOrgID, response.OrganizationID)
				}
				if response.PriorityClass != subscription.InferencePriorityClassCritical {
					t.Errorf("expected critical priority class, got %q", response.PriorityClass)
				}
				if response.IdentityResolutionOutcome != subscription.IdentityResolutionOutcomeSubscription {
					t.Errorf("expected subscription identity outcome, got %q", response.IdentityResolutionOutcome)
				}
				var gatewayResponse map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &gatewayResponse); err != nil {
					t.Fatalf("failed to unmarshal gateway response: %v", err)
				}
				if _, ok := gatewayResponse["requestId"]; ok {
					t.Error("gateway response must not cache the callback request ID")
				}
			}
		})
	}
}

func TestHandler_SelectSubscription_RejectsRequestIDBodyField(t *testing.T) {
	router := setupTestRouter(&mockLister{})
	body := `{"username":"alice","requestID":"gateway-request-123"}`
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(body)))

	require.Equal(t, http.StatusOK, recorder.Code)
	var response subscription.SelectResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "bad_request", response.Error)
	assert.Contains(t, response.Message, "invalid request body")
}

func TestHandler_SelectSubscription_GatewayResponseOmitsUnreadFields(t *testing.T) {
	subscriptionObject := createTestSubscription("large-sub", []string{"basic-users"}, 10, "org-basic", "cc-basic")
	modelRefs := make([]any, 0, 20)
	for index := range 20 {
		modelRefs = append(modelRefs, map[string]any{
			"name":            "model-" + strings.Repeat("x", index),
			"tokenRateLimits": []any{map[string]any{"limit": int64(1000), "window": "1m"}},
		})
	}
	require.NoError(t, unstructured.SetNestedSlice(subscriptionObject.Object, modelRefs, "spec", "modelRefs"))
	subscriptionObject.SetAnnotations(map[string]string{
		constant.AnnotationDisplayName: "Large subscription",
		constant.AnnotationDescription: strings.Repeat("d", 500),
	})

	router := setupTestRouter(&mockLister{subscriptions: []*unstructured.Unstructured{subscriptionObject}})
	body, err := json.Marshal(subscription.SelectRequest{Groups: []string{"basic-users"}, Username: "alice"})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, recorder.Code)

	var response map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "large-sub", response["name"])
	assert.Equal(t, "test-ns", response["namespace"])
	assert.Equal(t, "org-basic", response["organizationId"])
	assert.Equal(t, "cc-basic", response["costCenter"])
	assert.Equal(t, "Active", response["phase"])
	for _, field := range []string{"displayName", "description", "priority", "modelRefs", "labels"} {
		assert.NotContains(t, response, field)
	}
	assert.Less(t, recorder.Body.Len(), 300, "response: %s", recorder.Body.String())
}

func TestHandler_SelectSubscription_NotFound(t *testing.T) {
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("premium-sub", []string{"premium-users"}, 20, "org-premium", "cc-premium"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	reqBody := subscription.SelectRequest{
		Groups:   []string{"other-group"},
		Username: "alice",
	}
	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("failed to marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	var response subscription.SelectResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Error != "not_found" {
		t.Errorf("expected error code 'not_found', got %q", response.Error)
	}
}

func TestHandler_SelectSubscription_AccessDenied(t *testing.T) {
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("premium-sub", []string{"premium-users"}, 20, "org-premium", "cc-premium"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	testAccessDenied := func(t *testing.T, requestedSubscription, expectedError string) {
		t.Helper()
		reqBody := subscription.SelectRequest{
			Groups:                []string{"basic-users"},
			Username:              "alice",
			RequestedSubscription: requestedSubscription,
		}
		jsonBody, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatalf("failed to marshal request: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected status 200, got %d", w.Code)
		}

		var response subscription.SelectResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}

		if response.Error != expectedError {
			t.Errorf("expected error code %q, got %q", expectedError, response.Error)
		}
	}

	t.Run("bare name without access returns access_denied", func(t *testing.T) {
		testAccessDenied(t, "premium-sub", "access_denied")
	})

	t.Run("qualified name without access returns access_denied", func(t *testing.T) {
		testAccessDenied(t, "test-ns/premium-sub", "access_denied")
	})
}

func TestHandler_SelectSubscription_InvalidRequest(t *testing.T) {
	lister := &mockLister{subscriptions: nil}
	router := setupTestRouter(lister)

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString("invalid json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	var response subscription.SelectResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Error != "bad_request" {
		t.Errorf("expected error code 'bad_request', got %q", response.Error)
	}
}

func TestHandler_SelectSubscription_UserWithoutGroups(t *testing.T) {
	// Create a subscription that matches by username instead of groups
	sub := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "maas.opendatahub.io/v1alpha1",
			"kind":       "MaaSSubscription",
			"metadata": map[string]any{
				"name":      "user-specific-sub",
				"namespace": "test-ns",
			},
			"spec": map[string]any{
				"owner": map[string]any{
					"users": []any{"specific-user"},
				},
				"priority": int64(10),
				"modelRefs": []any{
					map[string]any{
						"name": "test-model",
						"tokenRateLimits": []any{
							map[string]any{
								"limit":  int64(1000),
								"window": "1m",
							},
						},
					},
				},
				"tokenMetadata": map[string]any{
					"organizationId": "org-user",
					"costCenter":     "cc-user",
					"labels": map[string]any{
						"env": "test",
					},
				},
			},
			"status": map[string]any{
				"phase": "Active",
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "True",
					},
				},
			},
		},
	}

	lister := &mockLister{subscriptions: []*unstructured.Unstructured{sub}}
	router := setupTestRouter(lister)

	// Test with empty groups array but valid username
	reqBody := subscription.SelectRequest{
		Groups:   []string{}, // Empty groups
		Username: "specific-user",
	}
	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("failed to marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d. Body: %s", w.Code, w.Body.String())
		return
	}

	var response subscription.SelectResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Name != "user-specific-sub" {
		t.Errorf("expected subscription %q, got %q", "user-specific-sub", response.Name)
	}

	if response.OrganizationID != "org-user" {
		t.Errorf("expected orgID %q, got %q", "org-user", response.OrganizationID)
	}
}

func TestHandler_SelectSubscription_SingleSubscriptionAutoSelect(t *testing.T) {
	// Create a scenario where user only has access to one subscription
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("basic-sub", []string{"basic-users"}, 10, "org-basic", "cc-basic"),
		createTestSubscription("premium-sub", []string{"premium-users"}, 20, "org-premium", "cc-premium"),
		createTestSubscription("enterprise-sub", []string{"enterprise-users"}, 30, "org-enterprise", "cc-enterprise"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	tests := []struct {
		name          string
		groups        []string
		username      string
		expectedName  string
		expectedOrgID string
		expectedCode  int
		description   string
	}{
		{
			name:          "auto-select single accessible subscription - basic",
			groups:        []string{"basic-users"},
			username:      "alice",
			expectedName:  "basic-sub",
			expectedOrgID: "org-basic",
			expectedCode:  http.StatusOK,
			description:   "User only has access to basic-sub, should auto-select it",
		},
		{
			name:          "auto-select single accessible subscription - premium",
			groups:        []string{"premium-users"},
			username:      "bob",
			expectedName:  "premium-sub",
			expectedOrgID: "org-premium",
			expectedCode:  http.StatusOK,
			description:   "User only has access to premium-sub, should auto-select it",
		},
		{
			name:          "auto-select single accessible subscription - enterprise",
			groups:        []string{"enterprise-users"},
			username:      "charlie",
			expectedName:  "enterprise-sub",
			expectedOrgID: "org-enterprise",
			expectedCode:  http.StatusOK,
			description:   "User only has access to enterprise-sub, should auto-select it",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := subscription.SelectRequest{
				Groups:   tt.groups,
				Username: tt.username,
			}
			jsonBody, err := json.Marshal(reqBody)
			if err != nil {
				t.Fatalf("failed to marshal request: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != tt.expectedCode {
				t.Errorf("%s: expected status %d, got %d", tt.description, tt.expectedCode, w.Code)
			}

			if w.Code == http.StatusOK {
				var response subscription.SelectResponse
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
					t.Fatalf("failed to unmarshal response: %v", err)
				}

				if response.Name != tt.expectedName {
					t.Errorf("%s: expected subscription %q, got %q", tt.description, tt.expectedName, response.Name)
				}

				if response.OrganizationID != tt.expectedOrgID {
					t.Errorf("%s: expected orgID %q, got %q", tt.description, tt.expectedOrgID, response.OrganizationID)
				}
			}
		})
	}
}

func createTestSubscriptionWithLimit(name string, groups []string, priority int32, tokenLimit int64, orgID, costCenter string) *unstructured.Unstructured {
	groupsSlice := make([]any, len(groups))
	for i, g := range groups {
		groupsSlice[i] = map[string]any{"name": g}
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "maas.opendatahub.io/v1alpha1",
			"kind":       "MaaSSubscription",
			"metadata": map[string]any{
				"name":      name,
				"namespace": "test-ns",
			},
			"spec": map[string]any{
				"owner": map[string]any{
					"groups": groupsSlice,
				},
				"priority": int64(priority),
				"modelRefs": []any{
					map[string]any{
						"name": "test-model",
						"tokenRateLimits": []any{
							map[string]any{
								"limit":  tokenLimit,
								"window": "1m",
							},
						},
					},
				},
				"tokenMetadata": map[string]any{
					"organizationId": orgID,
					"costCenter":     costCenter,
					"labels": map[string]any{
						"env": "test",
					},
				},
			},
			"status": map[string]any{
				"phase": "Active",
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "True",
					},
				},
			},
		},
	}
}

func TestHandler_SelectSubscription_MultipleSubscriptions(t *testing.T) {
	// Create subscriptions with different rate limits that both have the same group
	subscriptions := []*unstructured.Unstructured{
		createTestSubscriptionWithLimit("free-tier", []string{"tier-users"}, 10, 100, "org-free", "cc-free"),
		createTestSubscriptionWithLimit("premium-tier", []string{"tier-users"}, 10, 1000, "org-premium", "cc-premium"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	tests := []struct {
		name                  string
		groups                []string
		username              string
		requestedSubscription string
		expectedName          string
		expectedOrgID         string
		expectedError         string
		description           string
	}{
		{
			name:          "multiple subscriptions without explicit selection",
			groups:        []string{"tier-users"},
			username:      "alice",
			expectedError: "multiple_subscriptions",
			description:   "User has access to both free and premium. Should return error requiring explicit selection.",
		},
		{
			name:                  "explicit selection with multiple available",
			groups:                []string{"tier-users"},
			username:              "bob",
			requestedSubscription: "free-tier",
			expectedName:          "free-tier",
			expectedOrgID:         "org-free",
			description:           "User explicitly requests free tier despite premium being available. Should honor explicit selection.",
		},
		{
			name:                  "explicit selection of premium with multiple available",
			groups:                []string{"tier-users"},
			username:              "charlie",
			requestedSubscription: "premium-tier",
			expectedName:          "premium-tier",
			expectedOrgID:         "org-premium",
			description:           "User explicitly requests premium tier. Should honor explicit selection.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := subscription.SelectRequest{
				Groups:                tt.groups,
				Username:              tt.username,
				RequestedSubscription: tt.requestedSubscription,
			}
			jsonBody, err := json.Marshal(reqBody)
			if err != nil {
				t.Fatalf("failed to marshal request: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Errorf("%s: expected status 200, got %d", tt.description, w.Code)
			}

			var response subscription.SelectResponse
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}

			if tt.expectedError != "" {
				// Expecting an error response
				if response.Error != tt.expectedError {
					t.Errorf("%s: expected error code %q, got %q", tt.description, tt.expectedError, response.Error)
				}
			} else {
				// Expecting a success response
				if response.Name != tt.expectedName {
					t.Errorf("%s: expected subscription %q, got %q", tt.description, tt.expectedName, response.Name)
				}

				if response.OrganizationID != tt.expectedOrgID {
					t.Errorf("%s: expected orgID %q, got %q", tt.description, tt.expectedOrgID, response.OrganizationID)
				}
			}
		})
	}
}

func TestHandler_SelectSubscription_AllowsSystemAuthenticatedOwnerGroup(t *testing.T) {
	subscriptions := []*unstructured.Unstructured{
		createTestSubscriptionWithLimit("public", []string{"system:authenticated"}, 10, 100, "org-public", "cc-public"),
	}
	router := setupTestRouter(&mockLister{subscriptions: subscriptions})

	requestBody, err := json.Marshal(subscription.SelectRequest{
		Groups:   []string{"system:authenticated"},
		Username: "alice",
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(requestBody))
	request.Header.Set("Content-Type", "application/json")
	responseRecorder := httptest.NewRecorder()

	router.ServeHTTP(responseRecorder, request)

	require.Equal(t, http.StatusOK, responseRecorder.Code)
	var response subscription.SelectResponse
	require.NoError(t, json.Unmarshal(responseRecorder.Body.Bytes(), &response))
	assert.Empty(t, response.Error)
	assert.Equal(t, "public", response.Name)
}

// createTestSubscriptionWithModels creates a subscription with specific model references.
// All test subscriptions use "tenant-a" namespace.
func createTestSubscriptionWithModels(
	name string, groups []string,
	models []struct{ ns, name string },
	priority int32, orgID, costCenter string,
) *unstructured.Unstructured {
	groupsSlice := make([]any, len(groups))
	for i, g := range groups {
		groupsSlice[i] = map[string]any{"name": g}
	}

	modelRefsSlice := make([]any, len(models))
	for i, m := range models {
		modelRefsSlice[i] = map[string]any{
			"namespace": m.ns,
			"name":      m.name,
			"tokenRateLimits": []any{
				map[string]any{
					"limit":  int64(1000),
					"window": "1m",
				},
			},
		}
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "maas.opendatahub.io/v1alpha1",
			"kind":       "MaaSSubscription",
			"metadata": map[string]any{
				"name":      name,
				"namespace": "tenant-a",
			},
			"spec": map[string]any{
				"owner": map[string]any{
					"groups": groupsSlice,
				},
				"priority":  int64(priority),
				"modelRefs": modelRefsSlice,
				"tokenMetadata": map[string]any{
					"organizationId": orgID,
					"costCenter":     costCenter,
					"labels": map[string]any{
						"env": "test",
					},
				},
			},
			"status": map[string]any{
				"phase": "Active",
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "True",
					},
				},
			},
		},
	}
}

// --- Subscription && /v1/model/:model-id/subscriptions endpoints tests ---

func createTestSubscriptionWithAnnotations(name string, groups []string, modelNames []string, annotations map[string]string) *unstructured.Unstructured {
	groupsSlice := make([]any, len(groups))
	for i, g := range groups {
		groupsSlice[i] = map[string]any{"name": g}
	}

	modelRefs := make([]any, len(modelNames))
	for i, m := range modelNames {
		modelRefs[i] = map[string]any{
			"name": m,
			"tokenRateLimits": []any{
				map[string]any{"limit": int64(1000), "window": "1m"},
			},
		}
	}

	metadata := map[string]any{
		"name":      name,
		"namespace": "test-ns",
	}
	if len(annotations) > 0 {
		annMap := make(map[string]any, len(annotations))
		for k, v := range annotations {
			annMap[k] = v
		}
		metadata["annotations"] = annMap
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "maas.opendatahub.io/v1alpha1",
			"kind":       "MaaSSubscription",
			"metadata":   metadata,
			"spec": map[string]any{
				"owner": map[string]any{
					"groups": groupsSlice,
				},
				"priority":  int64(10),
				"modelRefs": modelRefs,
			},
			"status": map[string]any{
				"phase": "Active",
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": "True",
					},
				},
			},
		},
	}
}

// runSelectSubscriptionTest executes a subscription selection test case.
func runSelectSubscriptionTest(
	t *testing.T, router *gin.Engine,
	groups []string, username, requestedSubscription, requestedModel string,
	expectedName, expectedError, description string,
) {
	t.Helper()

	reqBody := subscription.SelectRequest{
		Groups:                groups,
		Username:              username,
		RequestedSubscription: requestedSubscription,
		RequestedModel:        requestedModel,
	}
	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatalf("failed to marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("%s: expected status 200, got %d", description, w.Code)
	}

	var response subscription.SelectResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if expectedError != "" {
		// Expecting an error response
		if response.Error != expectedError {
			t.Errorf("%s: expected error code %q, got %q. Message: %s", description, expectedError, response.Error, response.Message)
		}
	} else {
		// Expecting a success response
		if response.Name != expectedName {
			t.Errorf("%s: expected subscription %q, got %q", description, expectedName, response.Name)
		}
	}
}

// TestHandler_SelectSubscription_ModelBasedAutoSelection tests auto-selection based on model availability.
func TestHandler_SelectSubscription_ModelBasedAutoSelection(t *testing.T) {
	// Create subscriptions with different models
	subscriptions := []*unstructured.Unstructured{
		createTestSubscriptionWithModels("gold", []string{"premium-users"}, []struct{ ns, name string }{
			{ns: "models", name: "llm"},
			{ns: "models", name: "embedding"},
		}, 10, "org-gold", "cc-gold"),
		createTestSubscriptionWithModels("silver", []string{"premium-users"}, []struct{ ns, name string }{
			{ns: "models", name: "small-model"},
		}, 10, "org-silver", "cc-silver"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	tests := []struct {
		name           string
		groups         []string
		username       string
		requestedModel string
		expectedName   string
		expectedError  string
		description    string
	}{
		{
			name:           "auto-select when only gold has llm model",
			groups:         []string{"premium-users"},
			username:       "alice",
			requestedModel: "models/llm",
			expectedName:   "gold",
			description:    "User has access to both gold and silver, but only gold has models/llm. Should auto-select gold.",
		},
		{
			name:           "auto-select when only silver has small-model",
			groups:         []string{"premium-users"},
			username:       "alice",
			requestedModel: "models/small-model",
			expectedName:   "silver",
			description:    "User has access to both gold and silver, but only silver has models/small-model. Should auto-select silver.",
		},
		{
			name:           "auto-select when only gold has embedding model",
			groups:         []string{"premium-users"},
			username:       "alice",
			requestedModel: "models/embedding",
			expectedName:   "gold",
			description:    "User has access to both gold and silver, but only gold has models/embedding. Should auto-select gold.",
		},
		{
			name:           "error when no subscription has the requested model",
			groups:         []string{"premium-users"},
			username:       "alice",
			requestedModel: "models/nonexistent",
			expectedError:  "not_found",
			description:    "User has access to gold and silver, but neither has models/nonexistent. Should return not_found error.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := subscription.SelectRequest{
				Groups:         tt.groups,
				Username:       tt.username,
				RequestedModel: tt.requestedModel,
			}
			jsonBody, err := json.Marshal(reqBody)
			if err != nil {
				t.Fatalf("failed to marshal request: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBuffer(jsonBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Errorf("%s: expected status 200, got %d", tt.description, w.Code)
			}

			var response subscription.SelectResponse
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatalf("failed to unmarshal response: %v", err)
			}

			if tt.expectedError != "" {
				// Expecting an error response
				if response.Error != tt.expectedError {
					t.Errorf("%s: expected error code %q, got %q", tt.description, tt.expectedError, response.Error)
				}
			} else {
				// Expecting a success response
				if response.Name != tt.expectedName {
					t.Errorf("%s: expected subscription %q, got %q", tt.description, tt.expectedName, response.Name)
				}
			}
		})
	}
}

// TestHandler_SelectSubscription_ModelValidation tests that explicit subscription selection validates model access.
func TestHandler_SelectSubscription_ModelValidation(t *testing.T) {
	// Create subscriptions with different models
	subscriptions := []*unstructured.Unstructured{
		createTestSubscriptionWithModels("gold", []string{"premium-users"}, []struct{ ns, name string }{
			{ns: "models", name: "llm"},
		}, 10, "org-gold", "cc-gold"),
		createTestSubscriptionWithModels("silver", []string{"premium-users"}, []struct{ ns, name string }{
			{ns: "models", name: "small-model"},
		}, 10, "org-silver", "cc-silver"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	tests := []struct {
		name                  string
		groups                []string
		username              string
		requestedSubscription string
		requestedModel        string
		expectedName          string
		expectedError         string
		description           string
	}{
		{
			name:                  "explicit selection with correct model",
			groups:                []string{"premium-users"},
			username:              "alice",
			requestedSubscription: "gold",
			requestedModel:        "models/llm",
			expectedName:          "gold",
			description:           "User explicitly selects gold subscription which has models/llm. Should succeed.",
		},
		{
			name:                  "explicit selection with wrong model",
			groups:                []string{"premium-users"},
			username:              "alice",
			requestedSubscription: "silver",
			requestedModel:        "models/llm",
			expectedError:         "model_not_in_subscription",
			description:           "User explicitly selects silver subscription but it doesn't have models/llm. Should return model_not_in_subscription error.",
		},
		{
			name:                  "explicit selection gold with small-model",
			groups:                []string{"premium-users"},
			username:              "alice",
			requestedSubscription: "gold",
			requestedModel:        "models/small-model",
			expectedError:         "model_not_in_subscription",
			description:           "User explicitly selects gold subscription but it doesn't have models/small-model. Should return model_not_in_subscription error.",
		},
		{
			name:                  "explicit selection silver with small-model",
			groups:                []string{"premium-users"},
			username:              "alice",
			requestedSubscription: "silver",
			requestedModel:        "models/small-model",
			expectedName:          "silver",
			description:           "User explicitly selects silver subscription which has models/small-model. Should succeed.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runSelectSubscriptionTest(
				t, router,
				tt.groups, tt.username, tt.requestedSubscription, tt.requestedModel,
				tt.expectedName, tt.expectedError, tt.description,
			)
		})
	}
}

// TestHandler_SelectSubscription_MultipleSubscriptionsSameModel tests behavior when multiple subscriptions have the same model.
func TestHandler_SelectSubscription_MultipleSubscriptionsSameModel(t *testing.T) {
	// Create two subscriptions that both have the same model
	subscriptions := []*unstructured.Unstructured{
		createTestSubscriptionWithModels("gold", []string{"premium-users"}, []struct{ ns, name string }{
			{ns: "models", name: "llm"},
		}, 10, "org-gold", "cc-gold"),
		createTestSubscriptionWithModels("platinum", []string{"premium-users"}, []struct{ ns, name string }{
			{ns: "models", name: "llm"},
		}, 20, "org-platinum", "cc-platinum"),
	}

	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouter(lister)

	tests := []struct {
		name                  string
		groups                []string
		username              string
		requestedSubscription string
		requestedModel        string
		expectedName          string
		expectedError         string
		description           string
	}{
		{
			name:           "error when both subscriptions have the model",
			groups:         []string{"premium-users"},
			username:       "alice",
			requestedModel: "models/llm",
			expectedError:  "multiple_subscriptions",
			description:    "User has access to both gold and platinum, and both have models/llm. Should require explicit selection.",
		},
		{
			name:                  "explicit selection works when both have model",
			groups:                []string{"premium-users"},
			username:              "alice",
			requestedSubscription: "gold",
			requestedModel:        "models/llm",
			expectedName:          "gold",
			description:           "User explicitly selects gold when both subscriptions have the model. Should honor explicit selection.",
		},
		{
			name:                  "explicit selection of higher priority subscription",
			groups:                []string{"premium-users"},
			username:              "alice",
			requestedSubscription: "platinum",
			requestedModel:        "models/llm",
			expectedName:          "platinum",
			description:           "User explicitly selects platinum (higher priority) when both subscriptions have the model. Should honor explicit selection.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runSelectSubscriptionTest(
				t, router,
				tt.groups, tt.username, tt.requestedSubscription, tt.requestedModel,
				tt.expectedName, tt.expectedError, tt.description,
			)
		})
	}
}

func setupListTestRouter(lister subscription.Lister, username string, groups []string) *gin.Engine {
	return setupListTestRouterWithModels(lister, nil, username, groups)
}

func setupListTestRouterWithModels(lister subscription.Lister, modelLister models.MaaSModelRefLister, username string, groups []string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()

	log := logger.New(false)
	selector := subscription.NewSelector(log, lister, modelLister, nil)
	handler := subscription.NewHandler(log, selector, nil)

	setUser := func(c *gin.Context) {
		c.Set("user", &token.UserContext{
			Username: username,
			Groups:   groups,
		})
		c.Next()
	}

	router.GET("/v1/subscriptions", setUser, handler.ListSubscriptions)
	router.GET("/v1/model/:model-id/subscriptions", setUser, handler.ListSubscriptionsForModel)
	return router
}

type mockAuthPolicyLister struct {
	policies []*unstructured.Unstructured
}

func (m *mockAuthPolicyLister) List() ([]*unstructured.Unstructured, error) {
	return m.policies, nil
}

func inventoryIdentityFor(t *testing.T, organizationID string, roles []string) *token.VerifiedIdentity {
	t.Helper()
	return flatAdminIdentity(t, organizationID, roles)
}

func createInventorySubscription(
	t *testing.T,
	name string,
	ownerGroups []string,
	associatedOrganizationID string,
	attributionOrganizationID string,
	phase string,
	modelRefs []map[string]any,
) *unstructured.Unstructured {
	t.Helper()
	subscriptionObject := createSubscriptionForAdmin(t, name, "test-ns", associatedOrganizationID, attributionOrganizationID, phase, ownerGroups)
	spec, ok := subscriptionObject.Object["spec"].(map[string]any)
	require.True(t, ok)
	refs := make([]any, 0, len(modelRefs))
	for _, ref := range modelRefs {
		refs = append(refs, ref)
	}
	spec["modelRefs"] = refs
	return subscriptionObject
}

func createInventoryPolicy(name string, users []string, groups []string, modelRefs []map[string]any) *unstructured.Unstructured {
	usersSlice := make([]any, len(users))
	for index, user := range users {
		usersSlice[index] = user
	}
	groupsSlice := make([]any, len(groups))
	for index, group := range groups {
		groupsSlice[index] = map[string]any{"name": group}
	}
	refs := make([]any, len(modelRefs))
	for index, ref := range modelRefs {
		refs[index] = ref
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "maas.opendatahub.io/v1alpha1",
			"kind":       "MaaSAuthPolicy",
			"metadata": map[string]any{
				"name":      name,
				"namespace": "test-ns",
			},
			"spec": map[string]any{
				"subjects": map[string]any{
					"users":  usersSlice,
					"groups": groupsSlice,
				},
				"modelRefs": refs,
			},
		},
	}
}

func setupInventoryTestRouter(
	lister subscription.Lister,
	policies []*unstructured.Unstructured,
	username string,
	groups []string,
	identity *token.VerifiedIdentity,
) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	log := logger.New(false)
	selector := subscription.NewSelector(
		log,
		lister,
		nil,
		authpolicy.NewChecker(log, &mockAuthPolicyLister{policies: policies}),
		subscription.WithSubscriptionNamespace("test-ns"),
	)
	handler := subscription.NewHandler(log, selector, nil)

	setContext := func(c *gin.Context) {
		if identity != nil {
			c.Set("verified_identity", identity)
		}
		if username != "" || groups != nil {
			c.Set("user", &token.UserContext{Username: username, Groups: groups})
		}
		c.Next()
	}

	router.GET("/v1/subscriptions", setContext, handler.ListSubscriptions)
	router.GET("/v1/model/:model-id/subscriptions", setContext, handler.ListSubscriptionsForModel)
	return router
}

func TestListSubscriptions_OwnerOnlyOmitsRolesAndUsesAssociation(t *testing.T) {
	subscriptionObject := createInventorySubscription(t, "owner-sub", []string{"owner-group"}, organizationA, organizationB, "Active", []map[string]any{
		{"name": "model-a", "namespace": "model-ns"},
	})
	policies := []*unstructured.Unstructured{
		createInventoryPolicy("owner-access", nil, []string{"owner-group"}, []map[string]any{
			{"name": "model-a", "namespace": "model-ns"},
		}),
	}
	router := setupInventoryTestRouter(
		&mockLister{subscriptions: []*unstructured.Unstructured{subscriptionObject}},
		policies,
		"alice",
		[]string{"owner-group"},
		nil,
	)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	var result []subscription.SubscriptionInfo
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
	require.Len(t, result, 1)
	assert.Empty(t, result[0].Roles)
	assert.Equal(t, organizationA, result[0].OrganizationID)
	require.Len(t, result[0].ModelRefs, 1)

	var rawResult []map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rawResult))
	require.Len(t, rawResult, 1)
	assert.NotContains(t, rawResult[0], "namespace")
	assert.NotContains(t, rawResult[0], "owner")
	rawModelRefs, ok := rawResult[0]["model_refs"].([]any)
	require.True(t, ok)
	require.Len(t, rawModelRefs, 1)
	rawModelRef, ok := rawModelRefs[0].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, rawModelRef, "subjects")
}

func TestListSubscriptions_AdminUnionRolesAndCompleteModelRefs(t *testing.T) {
	ownerSubscription := createInventorySubscription(t, "owner-admin-sub", []string{"owner-group"}, organizationA, organizationB, "Active", []map[string]any{
		{"name": "model-a", "namespace": "model-ns"},
	})
	adminSubscription := createInventorySubscription(t, "pending-owner-admin-sub", []string{"owner-group"}, organizationA, organizationB, "Pending", []map[string]any{
		{"name": "model-a", "namespace": "model-ns"},
		{"name": "model-b", "namespace": "model-ns"},
	})
	ownerOnlySubscription := createInventorySubscription(t, "owner-only-sub", []string{"owner-group"}, organizationB, organizationA, "Active", []map[string]any{
		{"name": "model-c", "namespace": "model-ns"},
	})
	unmarkedSubscription := createInventorySubscription(t, "unmarked-sub", []string{"owner-group"}, "", organizationB, "Active", []map[string]any{
		{"name": "model-d", "namespace": "model-ns"},
	})
	bAdminOnlySubscription := createInventorySubscription(t, "b-admin-only-sub", nil, organizationB, organizationA, "Active", []map[string]any{
		{"name": "model-e", "namespace": "model-ns"},
	})
	policies := []*unstructured.Unstructured{
		createInventoryPolicy("owner-access", nil, []string{"owner-group"}, []map[string]any{
			{"name": "model-a", "namespace": "model-ns"},
			{"name": "model-b", "namespace": "model-ns"},
			{"name": "model-c", "namespace": "model-ns"},
			{"name": "model-d", "namespace": "model-ns"},
		}),
	}
	identity := inventoryIdentityFor(t, organizationA, []string{"admins"})
	router := setupInventoryTestRouter(
		&mockLister{subscriptions: []*unstructured.Unstructured{
			ownerSubscription,
			ownerSubscription,
			adminSubscription,
			ownerOnlySubscription,
			unmarkedSubscription,
			bAdminOnlySubscription,
		}},
		policies,
		"alice",
		[]string{"owner-group"},
		identity,
	)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	var result []subscription.SubscriptionInfo
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
	require.Len(t, result, 4)

	byName := make(map[string]subscription.SubscriptionInfo, len(result))
	for _, item := range result {
		byName[item.SubscriptionIDHeader] = item
	}
	assert.Equal(t, []string{"owner", "admin"}, byName["owner-admin-sub"].Roles)
	assert.Equal(t, []string{"owner", "admin"}, byName["pending-owner-admin-sub"].Roles)
	assert.Nil(t, byName["owner-admin-sub"].Owner)
	assert.Nil(t, byName["pending-owner-admin-sub"].Owner)
	assert.Empty(t, byName["owner-only-sub"].Roles)
	assert.Empty(t, byName["unmarked-sub"].Roles)
	assert.NotContains(t, byName, "b-admin-only-sub")
	assert.Len(t, byName["pending-owner-admin-sub"].ModelRefs, 2)
	assert.Equal(t, organizationA, byName["owner-admin-sub"].OrganizationID)
	assert.Equal(t, organizationA, byName["pending-owner-admin-sub"].OrganizationID)
	assert.Equal(t, organizationB, byName["owner-only-sub"].OrganizationID)
	assert.Equal(t, organizationB, byName["unmarked-sub"].OrganizationID)
}

func TestListSubscriptions_FlatOrganizationAdminScope(t *testing.T) {
	organizationASubscription := createInventorySubscription(
		t, "organization-a-sub", nil, organizationA, organizationB, "Active", nil,
	)
	organizationBSubscription := createInventorySubscription(
		t, "organization-b-sub", nil, organizationB, organizationA, "Active", nil,
	)
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		organizationASubscription,
		organizationBSubscription,
	}}
	tests := []struct {
		name           string
		organizationID string
		roles          []string
		want           []string
	}{
		{name: "organization A admin", organizationID: organizationA, roles: []string{"admins"}, want: []string{"organization-a-sub"}},
		{name: "organization A user", organizationID: organizationA, roles: []string{"users"}, want: []string{}},
		{name: "organization B admin", organizationID: organizationB, roles: []string{"admins"}, want: []string{"organization-b-sub"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router := setupInventoryTestRouter(
				lister,
				nil,
				"",
				nil,
				inventoryIdentityFor(t, test.organizationID, test.roles),
			)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil))

			require.Equal(t, http.StatusOK, recorder.Code)
			var result []subscription.SubscriptionInfo
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
			got := make([]string, 0, len(result))
			for _, item := range result {
				got = append(got, item.SubscriptionIDHeader)
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestListSubscriptions_AdminSubjectInventoryUsesExactModelRefJoins(t *testing.T) {
	subscriptionObject := createInventorySubscription(t, "admin-sub", []string{
		organizationA + "/model-b-owners",
		organizationA + "/owner-no-access",
		organizationA + "/owner-users",
		organizationB + "/owner",
	}, organizationA, organizationB, "Failed", []map[string]any{
		{"name": "model-a", "namespace": "model-ns"},
		{"name": "model-b", "namespace": "model-ns"},
		{"name": "model-c", "namespace": "model-ns"},
	})
	spec, ok := subscriptionObject.Object["spec"].(map[string]any)
	require.True(t, ok)
	owner, ok := spec["owner"].(map[string]any)
	require.True(t, ok)
	owner["users"] = []any{
		organizationA + "/alice",
		organizationA + "/bob",
		organizationA + "/owner-only-user",
	}
	policies := []*unstructured.Unstructured{
		createInventoryPolicy("model-a-access", []string{
			organizationA + "/alice",
			organizationA + "/bob",
			organizationA + "/policy-only-user",
			"unqualified-alice",
		}, []string{
			organizationA + "/policy-only-group",
			organizationA + "/owner-users",
			organizationA + "/users",
			organizationA + "/admins",
			organizationA + "/users",
		}, []map[string]any{{"name": "model-a", "namespace": "model-ns"}}),
		createInventoryPolicy("wrong-namespace", []string{organizationA + "/wrong-namespace-user"}, []string{
			organizationA + "/users",
		}, []map[string]any{{"name": "model-a", "namespace": "other-ns"}}),
		createInventoryPolicy("user-only", []string{organizationA + "/user-only"}, nil, []map[string]any{
			{"name": "model-a", "namespace": "model-ns"},
		}),
		createInventoryPolicy("mixed-organization", []string{organizationA + "/mixed-user"}, []string{
			organizationA + "/users",
			organizationB + "/users",
		}, []map[string]any{{"name": "model-a", "namespace": "model-ns"}}),
		createInventoryPolicy("model-b-access", nil, []string{
			organizationA + "/model-b-owners",
			organizationA + "/viewers",
		}, []map[string]any{{"name": "model-b", "namespace": "model-ns"}}),
	}
	identity := inventoryIdentityFor(t, organizationA, []string{"admins"})
	router := setupInventoryTestRouter(
		&mockLister{subscriptions: []*unstructured.Unstructured{subscriptionObject}},
		policies,
		"",
		nil,
		identity,
	)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	var result []subscription.SubscriptionInfo
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
	require.Len(t, result, 1)
	assert.Equal(t, []string{"admin"}, result[0].Roles)
	require.Len(t, result[0].ModelRefs, 3)
	require.NotNil(t, result[0].Owner)
	assert.Equal(t, []authpolicy.GroupReference{
		{Name: organizationA + "/model-b-owners"},
		{Name: organizationA + "/owner-users"},
	}, result[0].Owner.Groups)
	assert.Equal(t, []string{
		organizationA + "/alice",
		organizationA + "/bob",
	}, result[0].Owner.Users)

	assert.Equal(t, "model-a", result[0].ModelRefs[0].Name)
	require.NotNil(t, result[0].ModelRefs[0].Subjects)
	assert.Equal(t, []authpolicy.GroupReference{
		{Name: organizationA + "/owner-users"},
	}, result[0].ModelRefs[0].Subjects.Groups)
	assert.Equal(t, []string{
		organizationA + "/alice",
		organizationA + "/bob",
	}, result[0].ModelRefs[0].Subjects.Users)

	assert.Equal(t, "model-b", result[0].ModelRefs[1].Name)
	require.NotNil(t, result[0].ModelRefs[1].Subjects)
	assert.Equal(t, []authpolicy.GroupReference{
		{Name: organizationA + "/model-b-owners"},
	}, result[0].ModelRefs[1].Subjects.Groups)
	assert.Empty(t, result[0].ModelRefs[1].Subjects.Users)

	assert.Equal(t, "model-c", result[0].ModelRefs[2].Name)
	assert.Nil(t, result[0].ModelRefs[2].Subjects)

	var rawResult []map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &rawResult))
	require.Len(t, rawResult, 1)
	assert.NotContains(t, rawResult[0], "namespace")
	rawModelRefs, ok := rawResult[0]["model_refs"].([]any)
	require.True(t, ok)
	require.Len(t, rawModelRefs, 3)
	rawModelRef, ok := rawModelRefs[0].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, rawModelRef, "namespace")
	assert.NotContains(t, rawModelRef, "model_access_subjects")
	rawSubjects, ok := rawModelRef["subjects"].(map[string]any)
	require.True(t, ok)
	rawGroups, ok := rawSubjects["groups"].([]any)
	require.True(t, ok)
	require.Len(t, rawGroups, 1)
	assert.Equal(t, map[string]any{"name": organizationA + "/owner-users"}, rawGroups[0])

	rawOwner, ok := rawResult[0]["owner"].(map[string]any)
	require.True(t, ok)
	rawOwnerGroups, ok := rawOwner["groups"].([]any)
	require.True(t, ok)
	require.Len(t, rawOwnerGroups, 2)
	rawOwnerGroup, ok := rawOwnerGroups[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{"name": organizationA + "/model-b-owners"}, rawOwnerGroup)

	rawModelBRef, ok := rawModelRefs[1].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, rawModelBRef, "model_access_subjects")
	rawModelBSubjects, ok := rawModelBRef["subjects"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, rawModelBSubjects, "users")

	rawModelCRef, ok := rawModelRefs[2].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, rawModelCRef, "model_access_subjects")
	assert.NotContains(t, rawModelCRef, "subjects")
}

func TestListSubscriptions_AdminInventorySkipsIncompleteModelRefs(t *testing.T) {
	subscriptionObject := createInventorySubscription(t, "admin-sub", []string{
		organizationA + "/owners",
	}, organizationA, organizationB, "Pending", []map[string]any{
		{"name": "model-a", "namespace": "model-ns"},
		{"name": "missing-namespace"},
		{"namespace": "model-ns"},
	})
	policies := []*unstructured.Unstructured{
		createInventoryPolicy("model-a-access", nil, []string{
			organizationA + "/owners",
		}, []map[string]any{{"name": "model-a", "namespace": "model-ns"}}),
	}
	identity := inventoryIdentityFor(t, organizationA, []string{"admins"})
	router := setupInventoryTestRouter(
		&mockLister{subscriptions: []*unstructured.Unstructured{subscriptionObject}},
		policies,
		"",
		nil,
		identity,
	)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	var result []subscription.SubscriptionInfo
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
	require.Len(t, result, 1)
	require.Len(t, result[0].ModelRefs, 3)
	require.NotNil(t, result[0].ModelRefs[0].Subjects)
	assert.Nil(t, result[0].ModelRefs[1].Subjects)
	assert.Nil(t, result[0].ModelRefs[2].Subjects)
	require.NotNil(t, result[0].Owner)
}

func TestListSubscriptionsForModel_DoesNotUseAdminInventory(t *testing.T) {
	subscriptionObject := createInventorySubscription(t, "admin-sub", nil, organizationA, organizationB, "Pending", []map[string]any{
		{"name": "model-a", "namespace": "model-ns"},
	})
	identity := inventoryIdentityFor(t, organizationA, []string{"admins"})
	router := setupInventoryTestRouter(
		&mockLister{subscriptions: []*unstructured.Unstructured{subscriptionObject}},
		nil,
		"",
		nil,
		identity,
	)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/model/model-a/subscriptions", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	var result []subscription.SubscriptionInfo
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
	assert.Empty(t, result)
}

func TestListSubscriptions_MultipleAccessible(t *testing.T) {
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createTestSubscriptionWithAnnotations("free-sub", []string{"free-users"}, []string{"model-a"}, map[string]string{
			"openshift.io/display-name": "Free Tier",
		}),
		createTestSubscriptionWithAnnotations("premium-sub", []string{"premium-users"}, []string{"model-a", "model-b"}, map[string]string{
			"openshift.io/display-name": "Premium Plan",
			"openshift.io/description":  "High limits for production",
		}),
		createTestSubscriptionWithAnnotations("other-sub", []string{"other-group"}, []string{"model-a"}, nil),
	}}

	router := setupListTestRouter(lister, "alice", []string{"free-users", "premium-users"})
	req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", w.Code, w.Body.String())
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result) != 2 {
		t.Fatalf("expected 2 subscriptions, got %d", len(result))
	}

	found := map[string]string{}
	for _, s := range result {
		found[s.SubscriptionIDHeader] = s.SubscriptionDescription
	}

	if desc, ok := found["free-sub"]; !ok || desc != "" {
		t.Errorf("expected free-sub with empty description (no fallback), got %q", desc)
	}
	if desc, ok := found["premium-sub"]; !ok || desc != "High limits for production" {
		t.Errorf("expected premium-sub with description 'High limits for production', got %q", desc)
	}
}

func TestListSubscriptions_NoAccess(t *testing.T) {
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createTestSubscriptionWithAnnotations("premium-sub", []string{"premium-users"}, []string{"model-a"}, nil),
	}}

	router := setupListTestRouter(lister, "nobody", []string{"unknown-group"})
	req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result) != 0 {
		t.Errorf("expected empty array, got %d items", len(result))
	}
}

func TestListSubscriptionsForModel_FiltersByModel(t *testing.T) {
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createTestSubscriptionWithAnnotations("free-sub", []string{"free-users"}, []string{"model-a"}, map[string]string{
			"openshift.io/display-name": "Free Tier",
		}),
		createTestSubscriptionWithAnnotations("premium-sub", []string{"premium-users"}, []string{"model-a", "model-b"}, map[string]string{
			"openshift.io/display-name": "Premium Plan",
		}),
	}}

	router := setupListTestRouter(lister, "alice", []string{"free-users", "premium-users"})

	// model-b is only in premium-sub
	req := httptest.NewRequest(http.MethodGet, "/v1/model/model-b/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result) != 1 {
		t.Fatalf("expected 1 subscription for model-b, got %d", len(result))
	}
	if result[0].SubscriptionIDHeader != "premium-sub" {
		t.Errorf("expected premium-sub, got %q", result[0].SubscriptionIDHeader)
	}
}

func TestListSubscriptionsForModel_UnknownModel(t *testing.T) {
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createTestSubscriptionWithAnnotations("free-sub", []string{"free-users"}, []string{"model-a"}, nil),
	}}

	router := setupListTestRouter(lister, "alice", []string{"free-users"})

	req := httptest.NewRequest(http.MethodGet, "/v1/model/nonexistent-model/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result) != 0 {
		t.Errorf("expected empty array for unknown model, got %d items", len(result))
	}
}

func TestListSubscriptions_DescriptionNoFallback(t *testing.T) {
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createTestSubscriptionWithAnnotations("both-annotations", []string{"free-users"}, []string{"m"}, map[string]string{
			"openshift.io/display-name": "My Display Name",
			"openshift.io/description":  "My Description",
		}),
		createTestSubscriptionWithAnnotations("with-description-only", []string{"free-users"}, []string{"m"}, map[string]string{
			"openshift.io/description": "Description Only",
		}),
		createTestSubscriptionWithAnnotations("with-display-name-only", []string{"free-users"}, []string{"m"}, map[string]string{
			"openshift.io/display-name": "Display Name Only",
		}),
		createTestSubscriptionWithAnnotations("no-annotations", []string{"free-users"}, []string{"m"}, nil),
	}}

	router := setupListTestRouter(lister, "alice", []string{"free-users"})
	req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result) != 4 {
		t.Fatalf("expected 4 subscriptions, got %d", len(result))
	}

	byID := map[string]subscription.SubscriptionInfo{}
	for _, s := range result {
		byID[s.SubscriptionIDHeader] = s
	}

	// Description preferred over display-name
	if byID["both-annotations"].SubscriptionDescription != "My Description" {
		t.Errorf("expected description 'My Description', got %q", byID["both-annotations"].SubscriptionDescription)
	}
	if byID["both-annotations"].DisplayName != "My Display Name" {
		t.Errorf("expected display_name 'My Display Name', got %q", byID["both-annotations"].DisplayName)
	}
	// Description only
	if byID["with-description-only"].SubscriptionDescription != "Description Only" {
		t.Errorf("expected description 'Description Only', got %q", byID["with-description-only"].SubscriptionDescription)
	}
	// Display-name only: description should be empty (no fallback)
	if byID["with-display-name-only"].SubscriptionDescription != "" {
		t.Errorf("expected empty description (no fallback), got %q", byID["with-display-name-only"].SubscriptionDescription)
	}
	if byID["with-display-name-only"].DisplayName != "Display Name Only" {
		t.Errorf("expected display_name 'Display Name Only', got %q", byID["with-display-name-only"].DisplayName)
	}
	// No annotations: description should be empty (no fallback)
	if byID["no-annotations"].SubscriptionDescription != "" {
		t.Errorf("expected empty description (no fallback), got %q", byID["no-annotations"].SubscriptionDescription)
	}
}

// fakeModelLister implements models.MaaSModelRefLister for testing model ref enrichment.
type fakeModelLister struct {
	items []*unstructured.Unstructured
}

func (f *fakeModelLister) List() ([]*unstructured.Unstructured, error) {
	return f.items, nil
}

// createTestMaaSModelRef builds a fake MaaSModelRef unstructured object with display name and description annotations.
func createTestMaaSModelRef(name, namespace, displayName, description string) *unstructured.Unstructured {
	annotations := map[string]any{}
	if displayName != "" {
		annotations["openshift.io/display-name"] = displayName
	}
	if description != "" {
		annotations["openshift.io/description"] = description
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "maas.opendatahub.io/v1alpha1",
			"kind":       "MaaSModelRef",
			"metadata": map[string]any{
				"name":        name,
				"namespace":   namespace,
				"annotations": annotations,
			},
		},
	}
}

// TestListSubscriptions_NoAuthContext verifies that /v1/subscriptions returns an
// empty list when no user context is present (ExtractUserInfoOptional did not
// set one). This covers the case where no LLMInferenceService is deployed.
func TestListSubscriptions_NoAuthContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()

	log := logger.New(false)
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createTestSubscription("premium-sub", []string{"premium-users"}, 10, "org-1", "cc-1"),
	}}
	selector := subscription.NewSelector(log, lister, nil, nil)
	handler := subscription.NewHandler(log, selector, nil)

	tokenHandler := token.NewHandler(log, "test-tenant")

	// Use ExtractUserInfoOptional — same as production wiring.
	router.GET("/v1/subscriptions", tokenHandler.ExtractUserInfoOptional(), handler.ListSubscriptions)
	router.GET("/v1/model/:model-id/subscriptions", tokenHandler.ExtractUserInfoOptional(), handler.ListSubscriptionsForModel)

	t.Run("returns empty list when no auth headers at all", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}

		var result []subscription.SubscriptionInfo
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if len(result) != 0 {
			t.Errorf("expected empty array, got %d items", len(result))
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("expected Cache-Control: no-store, got %q", cc)
		}
	})

	t.Run("returns empty list when Authorization present but no identity headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
		req.Header.Set("Authorization", "Bearer some-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}

		var result []subscription.SubscriptionInfo
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if len(result) != 0 {
			t.Errorf("expected empty array, got %d items", len(result))
		}
	})

	t.Run("model subscriptions returns empty list when no auth context", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/model/some-model/subscriptions", nil)
		req.Header.Set("Authorization", "Bearer some-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}

		var result []subscription.SubscriptionInfo
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if len(result) != 0 {
			t.Errorf("expected empty array, got %d items", len(result))
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("expected Cache-Control: no-store, got %q", cc)
		}
	})

	t.Run("returns normal response when all auth headers present", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		authedRouter := gin.New()
		authedRouter.GET("/v1/subscriptions", tokenHandler.ExtractUserInfoOptional(), handler.ListSubscriptions)

		req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set("X-Maas-Username", "test-user")
		req.Header.Set("X-Maas-Group", `["premium-users"]`)
		w := httptest.NewRecorder()
		authedRouter.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}

		var result []subscription.SubscriptionInfo
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("failed to unmarshal: %v", err)
		}
		if len(result) != 1 {
			t.Errorf("expected 1 subscription, got %d", len(result))
		}
	})
}

func TestListSubscriptions_ModelRefEnrichment(t *testing.T) {
	sub := createTestSubscriptionWithModels(
		"free-sub",
		[]string{"free-users"},
		[]struct{ ns, name string }{
			{ns: "llm-ns", name: "model-a"},
			{ns: "llm-ns", name: "model-b"},
		},
		10, "org-1", "cc-1",
	)

	subLister := &mockLister{subscriptions: []*unstructured.Unstructured{sub}}
	modelLister := &fakeModelLister{
		items: []*unstructured.Unstructured{
			createTestMaaSModelRef("model-a", "llm-ns", "Model A Display", "A great model"),
			createTestMaaSModelRef("model-b", "llm-ns", "Model B Display", ""),
		},
	}

	router := setupListTestRouterWithModels(subLister, modelLister, "alice", []string{"free-users"})
	req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 subscription, got %d", len(result))
	}

	refs := result[0].ModelRefs
	byName := make(map[string]subscription.ModelRefInfo, len(refs))
	for _, r := range refs {
		byName[r.Name] = r
	}

	// model-a has both display_name and description
	if byName["model-a"].DisplayName != "Model A Display" {
		t.Errorf("model-a: expected display_name %q, got %q", "Model A Display", byName["model-a"].DisplayName)
	}
	if byName["model-a"].Description != "A great model" {
		t.Errorf("model-a: expected description %q, got %q", "A great model", byName["model-a"].Description)
	}

	// model-b has a display_name but no description annotation
	if byName["model-b"].DisplayName != "Model B Display" {
		t.Errorf("model-b: expected display_name %q, got %q", "Model B Display", byName["model-b"].DisplayName)
	}
	if byName["model-b"].Description != "" {
		t.Errorf("model-b: expected empty description, got %q", byName["model-b"].Description)
	}
}

func TestListSubscriptions_ModelRefEnrichment_NilLister(t *testing.T) {
	sub := createTestSubscriptionWithAnnotations("free-sub", []string{"free-users"}, []string{"model-a"}, nil)
	subLister := &mockLister{subscriptions: []*unstructured.Unstructured{sub}}

	// nil model lister: enrichment is skipped, response must still succeed with empty display_name/description
	router := setupListTestRouterWithModels(subLister, nil, "alice", []string{"free-users"})
	req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 subscription, got %d", len(result))
	}
	for _, ref := range result[0].ModelRefs {
		if ref.DisplayName != "" || ref.Description != "" {
			t.Errorf("expected empty display_name and description with nil lister, got %q / %q", ref.DisplayName, ref.Description)
		}
	}
}

func TestListSubscriptions_ModelRefEnrichment_ModelNotFound(t *testing.T) {
	sub := createTestSubscriptionWithAnnotations("free-sub", []string{"free-users"}, []string{"unknown-model"}, nil)
	subLister := &mockLister{subscriptions: []*unstructured.Unstructured{sub}}
	// model lister does not contain "unknown-model"
	modelLister := &fakeModelLister{
		items: []*unstructured.Unstructured{
			createTestMaaSModelRef("other-model", "llm-ns", "Other Model", "Some description"),
		},
	}

	router := setupListTestRouterWithModels(subLister, modelLister, "alice", []string{"free-users"})
	req := httptest.NewRequest(http.MethodGet, "/v1/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 subscription, got %d", len(result))
	}
	for _, ref := range result[0].ModelRefs {
		if ref.DisplayName != "" || ref.Description != "" {
			t.Errorf("expected empty fields when model not found, got %q / %q", ref.DisplayName, ref.Description)
		}
	}
}

func TestListSubscriptionsForModel_NoAccess(t *testing.T) {
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createTestSubscriptionWithAnnotations("premium-sub", []string{"premium-users"}, []string{"model-a"}, nil),
	}}

	router := setupListTestRouter(lister, "nobody", []string{"unknown-group"})
	req := httptest.NewRequest(http.MethodGet, "/v1/model/model-a/subscriptions", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", w.Code)
	}

	var result []subscription.SubscriptionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if len(result) != 0 {
		t.Errorf("expected empty array when user has no access, got %d items", len(result))
	}
}

func TestHandler_SelectSubscription_RecordsUnauthorizedRejection(t *testing.T) {
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("premium-sub", []string{"premium-users"}, 10, "org-1", "cc-1"),
	}

	metrics := &mockMetricsRecorder{}
	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouterWithMetrics(lister, metrics)

	reqBody := `{
		"username": "alice",
		"groups": ["basic-users"],
		"requestedSubscription": "premium-sub"
	}`

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if len(metrics.rejections) != 1 {
		t.Fatalf("expected 1 rejection recorded, got %d", len(metrics.rejections))
	}
	if metrics.rejections[0] != "unauthorized" {
		t.Errorf("expected rejection reason 'unauthorized', got %s", metrics.rejections[0])
	}
}

func TestHandler_SelectSubscription_RecordsNoCapacityRejection(t *testing.T) {
	// Empty subscription list
	metrics := &mockMetricsRecorder{}
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{}}
	router := setupTestRouterWithMetrics(lister, metrics)

	reqBody := `{
		"username": "alice",
		"groups": ["basic-users"]
	}`

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if len(metrics.rejections) != 1 {
		t.Fatalf("expected 1 rejection recorded, got %d", len(metrics.rejections))
	}
	if metrics.rejections[0] != "no-capacity" {
		t.Errorf("expected rejection reason 'no-capacity', got %s", metrics.rejections[0])
	}
}

func TestHandler_SelectSubscription_RecordsNoCapacityForModelNotInSubscription(t *testing.T) {
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("basic-sub", []string{"basic-users"}, 10, "org-1", "cc-1"),
	}

	metrics := &mockMetricsRecorder{}
	lister := &mockLister{subscriptions: subscriptions}
	router := setupTestRouterWithMetrics(lister, metrics)

	reqBody := `{
		"username": "alice",
		"groups": ["basic-users"],
		"requestedModel": "test-ns/nonexistent-model"
	}`

	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	if len(metrics.rejections) != 1 {
		t.Fatalf("expected 1 rejection recorded, got %d", len(metrics.rejections))
	}
	if metrics.rejections[0] != "no-capacity" {
		t.Errorf("expected rejection reason 'no-capacity', got %s", metrics.rejections[0])
	}
}

func TestHandler_SelectSubscription_RecordsQuotaExceededForFailedPhase(t *testing.T) {
	metrics := &mockMetricsRecorder{}
	lister := &fakeLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionWithHealth("failed-sub", []string{"basic-users"}, nil, 10, defaultTestTokenRateLimit, phaseFailed, false),
	}}
	router := setupTestRouterWithMetrics(lister, metrics)

	reqBody := `{
		"username": "alice",
		"groups": ["basic-users"],
		"requestedModel": "test-model"
	}`
	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if len(metrics.rejections) != 1 {
		t.Fatalf("expected 1 rejection recorded, got %d", len(metrics.rejections))
	}
	if metrics.rejections[0] != "quota-exceeded" {
		t.Errorf("expected rejection reason 'quota-exceeded', got %s", metrics.rejections[0])
	}
}

func TestHandler_SelectSubscription_RecordsRateLimitedForTRLPNotReady(t *testing.T) {
	metrics := &mockMetricsRecorder{}
	lister := &fakeLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionWithTRLPStatus("degraded-sub", []string{"basic-users"}, phaseDegraded, []map[string]any{
			{
				"name":      "model-a",
				"namespace": "ns",
				"ready":     true,
				"reason":    "Valid",
			},
		}, []map[string]any{
			{
				"model":     "model-a",
				"name":      "maas-trlp-model-a",
				"namespace": "ns",
				"ready":     false,
				"reason":    "NotAccepted",
				"message":   "status not available",
			},
		}),
	}}
	router := setupTestRouterWithMetrics(lister, metrics)

	reqBody := `{
		"username": "alice",
		"groups": ["basic-users"],
		"requestedModel": "ns/model-a"
	}`
	req := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if len(metrics.rejections) != 1 {
		t.Fatalf("expected 1 rejection recorded, got %d", len(metrics.rejections))
	}
	if metrics.rejections[0] != "rate-limited" {
		t.Errorf("expected rejection reason 'rate-limited', got %s", metrics.rejections[0])
	}
}

const validCallbackIdentity = `{
  "source": "oidc",
  "claims": {
    "iss": "https://issuer.example.com",
    "sub": "user-1",
    "aud": "maas-api",
    "azp": "maas-client",
    "groups": [],
    "org_id": "42c3e46f-2477-44d7-a85b-d3b43f6b31fa",
    "roles": ["admins"]
  }
}`

const (
	organizationA = "42c3e46f-2477-44d7-a85b-d3b43f6b31fa"
	organizationB = "53d4f57e-3588-55e8-b96c-4ec54a7c42fa"
)

func callbackIdentityFor(t *testing.T, organizationID string, roles, groups []string) string {
	t.Helper()
	claims := map[string]any{
		"iss":    "https://issuer.example.com",
		"sub":    "user-1",
		"aud":    "maas-api",
		"azp":    "maas-client",
		"org_id": organizationID,
	}
	if roles != nil {
		claims["roles"] = roles
	}
	if groups != nil {
		claims["groups"] = groups
	}
	data, err := json.Marshal(map[string]any{"source": "oidc", "claims": claims})
	require.NoError(t, err)
	return string(data)
}

func createSubscriptionForAdmin(t *testing.T, name, namespace, associatedOrganizationID, attributionOrganizationID, phase string, ownerGroups []string) *unstructured.Unstructured {
	t.Helper()
	subscriptionObject := createTestSubscription(name, ownerGroups, 10, attributionOrganizationID, "cost-center")
	metadata, ok := subscriptionObject.Object["metadata"].(map[string]any)
	require.True(t, ok)
	metadata["namespace"] = namespace
	spec, ok := subscriptionObject.Object["spec"].(map[string]any)
	require.True(t, ok)
	if associatedOrganizationID != "" {
		spec["organization"] = map[string]any{"id": associatedOrganizationID}
	}
	status, ok := subscriptionObject.Object["status"].(map[string]any)
	require.True(t, ok)
	status["phase"] = phase
	status["conditions"] = []any{readyCondition(phase)}
	return subscriptionObject
}

func setupAdminTestRouter(lister subscription.Lister, accessChecker subscription.ModelAccessChecker) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	log := logger.New(false)
	selector := subscription.NewSelector(log, lister, nil, accessChecker, subscription.WithTenantName("grid-tenant"))
	handler := subscription.NewHandler(log, selector, nil)
	tokenHandler := token.NewHandler(log, "grid-tenant")
	router.POST("/subscriptions/select", tokenHandler.RejectTrustedIdentityHeaders(), handler.SelectSubscription)
	return router
}

func subscriptionAdminRequest(t *testing.T, requestedSubscription, identity string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"purpose":               subscription.PurposeSubscriptionAdmin,
		"requestedSubscription": requestedSubscription,
		"identity":              json.RawMessage(identity),
	})
	require.NoError(t, err)
	return string(body)
}

func adminDecision(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	admin, ok := response["admin"].(map[string]any)
	require.True(t, ok, "expected admin decision")
	return admin
}

func assertSubscriptionAdminAllowed(t *testing.T, response map[string]any, expectedSubscription string) {
	t.Helper()
	admin := adminDecision(t, response)
	assert.Equal(t, true, admin["allowed"])
	scope, ok := admin["scope"].(map[string]any)
	require.True(t, ok, "expected positive admin scope")
	assert.Equal(t, "grid-tenant", scope["tenant"])
	assert.Equal(t, "test-ns", scope["namespace"])
	assert.Equal(t, expectedSubscription, scope["subscription"])
	assert.Equal(t, organizationA, scope["organizationId"])
	assert.Equal(t, false, response["accessAllowed"])
	assert.NotContains(t, response, "name")
	assert.Empty(t, response["error"])
}

type panickingModelAccessChecker struct{}

func (panickingModelAccessChecker) AuthorizedModels([]string, string) (map[authpolicy.ModelKey]bool, error) {
	panic("inference model-access checker must not be used for subscription administration")
}

func postSelection(t *testing.T, router *gin.Engine, body string) map[string]any {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)

	var response map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	return response
}

func TestHandler_SelectSubscription_ExplicitSelectPurposePreservesLegacyBehavior(t *testing.T) {
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("basic-sub", []string{"basic-users"}, 10, "org-basic", "cc-basic"),
	}
	router := setupTestRouter(&mockLister{subscriptions: subscriptions})

	response := postSelection(t, router, `{
		"purpose": "select",
		"username": "alice",
		"groups": ["basic-users"]
	}`)

	assert.Equal(t, "basic-sub", response["name"])
	assert.Empty(t, response["purpose"])
	assert.Equal(t, true, response["accessAllowed"])
}

func TestHandler_SelectSubscription_RejectsIdentityInSelectMode(t *testing.T) {
	router := setupTestRouter(&mockLister{subscriptions: nil})

	response := postSelection(t, router, `{
		"purpose": "select",
		"username": "alice",
		"groups": ["basic-users"],
		"identity": `+validCallbackIdentity+`
	}`)

	assert.Equal(t, "bad_request", response["error"])
	assert.NotContains(t, response, "name")
}

func TestHandler_SelectSubscription_SubscriptionAdminFailsClosed(t *testing.T) {
	router := setupTestRouter(&mockLister{subscriptions: nil})

	response := postSelection(t, router, `{
		"purpose": "subscription-admin",
		"requestedSubscription": "basic-sub",
		"identity": `+validCallbackIdentity+`
	}`)

	assert.Equal(t, subscription.PurposeSubscriptionAdmin, response["purpose"])
	assert.Equal(t, "not_found", response["error"])
	assert.Equal(t, false, response["accessAllowed"])
	assert.Equal(t, false, adminDecision(t, response)["allowed"])
}

func TestHandler_SelectSubscription_SubscriptionAdminRejectsMalformedIdentity(t *testing.T) {
	router := setupTestRouter(&mockLister{subscriptions: nil})

	response := postSelection(t, router, `{
		"purpose": "subscription-admin",
		"requestedSubscription": "basic-sub",
		"identity": {"source":"authorino","claims":{}}
	}`)

	assert.Equal(t, "invalid_identity", response["error"])
	assert.Equal(t, false, response["accessAllowed"])
	assert.Equal(t, false, adminDecision(t, response)["allowed"])
}

func TestHandler_SelectSubscription_SubscriptionAdminAllowsOrganizationAdmin(t *testing.T) {
	adminIdentity := callbackIdentityFor(t, organizationA, []string{"admins"}, nil)

	tests := []struct {
		name   string
		target string
		phase  string
	}{
		{name: "qualified active subscription", target: "test-ns/grid-sub-a", phase: "Active"},
		{name: "bare subscription alias", target: "grid-sub-a", phase: "Active"},
		{name: "pending subscription", target: "grid-sub-a", phase: "Pending"},
		{name: "failed subscription", target: "grid-sub-a", phase: "Failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lister := &mockLister{subscriptions: []*unstructured.Unstructured{
				createSubscriptionForAdmin(t, "grid-sub-a", "test-ns", organizationA, organizationB, test.phase, nil),
			}}
			router := setupAdminTestRouter(lister, nil)
			response := postSelection(t, router, subscriptionAdminRequest(t, test.target, adminIdentity))
			assertSubscriptionAdminAllowed(t, response, "grid-sub-a")
		})
	}
}

func TestHandler_SelectSubscription_SubscriptionAdminAllowsMultipleSubscriptionsPerOrganization(t *testing.T) {
	adminIdentity := callbackIdentityFor(t, organizationA, []string{"admins"}, nil)
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionForAdmin(t, "grid-sub-a-1", "test-ns", organizationA, organizationB, "Active", nil),
		createSubscriptionForAdmin(t, "grid-sub-a-2", "test-ns", organizationA, organizationB, "Pending", nil),
	}}
	router := setupAdminTestRouter(lister, nil)

	for _, subscriptionName := range []string{"grid-sub-a-1", "grid-sub-a-2"} {
		response := postSelection(t, router, subscriptionAdminRequest(t, subscriptionName, adminIdentity))
		assertSubscriptionAdminAllowed(t, response, subscriptionName)
	}
}

func TestHandler_SelectSubscription_SubscriptionAdminRequiresAdminForRequestedSubscription(t *testing.T) {
	identity := callbackIdentityFor(t, organizationA, []string{"admins"}, nil)
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionForAdmin(t, "grid-sub-a", "test-ns", organizationA, organizationB, "Active", nil),
		createSubscriptionForAdmin(t, "grid-sub-b", "test-ns", organizationB, organizationA, "Active", nil),
	}}
	router := setupAdminTestRouter(lister, nil)

	response := postSelection(t, router, subscriptionAdminRequest(t, "grid-sub-a", identity))
	assertSubscriptionAdminAllowed(t, response, "grid-sub-a")

	response = postSelection(t, router, subscriptionAdminRequest(t, "grid-sub-b", identity))
	admin := adminDecision(t, response)
	assert.Equal(t, false, admin["allowed"])
	assert.Nil(t, admin["scope"])
	assert.Equal(t, "access_denied", admin["reason"])
	assert.Equal(t, "access_denied", response["error"])
}

func TestHandler_SelectSubscription_SubscriptionAdminDeniesCrossOrganizationAndLegacyGrants(t *testing.T) {
	adminGroup := organizationA + "/ai-grid-admins"
	aAdmin := callbackIdentityFor(t, organizationA, []string{"admins"}, []string{adminGroup})
	aUserWithAdminGroup := callbackIdentityFor(t, organizationA, []string{"users"}, []string{adminGroup})
	bAdmin := callbackIdentityFor(t, organizationB, []string{"admins"}, nil)

	tests := []struct {
		name           string
		identity       string
		association    string
		attribution    string
		ownerGroups    []string
		expectedReason string
	}{
		{
			name:           "B admin cannot administer an A subscription",
			identity:       bAdmin,
			association:    organizationA,
			attribution:    organizationA,
			ownerGroups:    []string{adminGroup},
			expectedReason: "access_denied",
		},
		{
			name:           "owner model and attribution groups do not grant admin",
			identity:       aUserWithAdminGroup,
			association:    organizationA,
			attribution:    organizationA,
			ownerGroups:    []string{adminGroup},
			expectedReason: "access_denied",
		},
		{
			name:           "missing organization association",
			identity:       aAdmin,
			association:    "",
			attribution:    organizationA,
			ownerGroups:    []string{adminGroup},
			expectedReason: "unresolved_association",
		},
		{
			name:           "invalid organization association",
			identity:       aAdmin,
			association:    "not-a-uuid",
			attribution:    organizationA,
			ownerGroups:    []string{adminGroup},
			expectedReason: "unresolved_association",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lister := &mockLister{subscriptions: []*unstructured.Unstructured{
				createSubscriptionForAdmin(t, "grid-sub", "test-ns", test.association, test.attribution, "Active", test.ownerGroups),
			}}
			router := setupAdminTestRouter(lister, nil)
			response := postSelection(t, router, subscriptionAdminRequest(t, "grid-sub", test.identity))

			admin, ok := response["admin"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, false, admin["allowed"])
			assert.Nil(t, admin["scope"])
			assert.Equal(t, test.expectedReason, admin["reason"])
			assert.Equal(t, test.expectedReason, response["error"])
			assert.Equal(t, false, response["accessAllowed"])
		})
	}
}

func TestHandler_SelectSubscription_SubscriptionAdminDeniesAmbiguousBareName(t *testing.T) {
	adminIdentity := callbackIdentityFor(t, organizationA, []string{"admins"}, nil)
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionForAdmin(t, "grid-sub", "test-ns", organizationA, organizationB, "Active", nil),
		createSubscriptionForAdmin(t, "grid-sub", "other-ns", organizationA, organizationB, "Active", nil),
	}}
	router := setupAdminTestRouter(lister, nil)

	response := postSelection(t, router, subscriptionAdminRequest(t, "grid-sub", adminIdentity))
	admin := adminDecision(t, response)
	assert.Equal(t, false, admin["allowed"])
	assert.Equal(t, "ambiguous_subscription", response["error"])

	response = postSelection(t, router, subscriptionAdminRequest(t, "test-ns/grid-sub", adminIdentity))
	assertSubscriptionAdminAllowed(t, response, "grid-sub")
}

func TestHandler_SelectSubscription_SubscriptionAdminMissingRolesHasNoAdmin(t *testing.T) {
	identity := `{
		"source": "oidc",
		"claims": {
			"iss": "https://issuer.example.com",
			"sub": "user-1",
			"aud": "maas-api",
			"azp": "maas-client",
			"org_id": "` + organizationA + `"
		}
	}`
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionForAdmin(t, "grid-sub", "test-ns", organizationA, organizationB, "Active", nil),
	}}
	router := setupAdminTestRouter(lister, nil)

	response := postSelection(t, router, subscriptionAdminRequest(t, "grid-sub", identity))
	admin := adminDecision(t, response)
	assert.Equal(t, false, admin["allowed"])
	assert.Nil(t, admin["scope"])
	assert.Equal(t, "access_denied", admin["reason"])
	assert.Equal(t, "access_denied", response["error"])
}

func TestHandler_SelectSubscription_SubscriptionAdminRejectsDuplicateOrganizationIDClaims(t *testing.T) {
	identity := `{
		"source": "oidc",
		"claims": {
			"iss": "https://issuer.example.com",
			"sub": "user-1",
			"aud": "maas-api",
			"azp": "maas-client",
			"org_id": "` + organizationA + `",
			"org_id": "` + organizationA + `",
			"roles": ["admins"]
		}
	}`
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionForAdmin(t, "grid-sub", "test-ns", organizationA, organizationB, "Active", nil),
	}}
	router := setupAdminTestRouter(lister, nil)

	response := postSelection(t, router, subscriptionAdminRequest(t, "grid-sub", identity))
	assert.Equal(t, "invalid_identity", response["error"])
	assert.Equal(t, false, adminDecision(t, response)["allowed"])
}

func TestHandler_SelectSubscription_SubscriptionAdminDoesNotUseInferenceAccessChecker(t *testing.T) {
	adminIdentity := callbackIdentityFor(t, organizationA, []string{"admins"}, nil)
	lister := &mockLister{subscriptions: []*unstructured.Unstructured{
		createSubscriptionForAdmin(t, "grid-sub", "test-ns", organizationA, organizationB, "Active", nil),
	}}
	router := setupAdminTestRouter(lister, panickingModelAccessChecker{})

	response := postSelection(t, router, subscriptionAdminRequest(t, "grid-sub", adminIdentity))
	assertSubscriptionAdminAllowed(t, response, "grid-sub")
}

func TestHandler_SelectSubscription_SubscriptionAdminRejectsOversizedIdentity(t *testing.T) {
	router := setupTestRouter(&mockLister{subscriptions: nil})
	identity := strings.Replace(
		validCallbackIdentity,
		"https://issuer.example.com",
		"https://"+strings.Repeat("a", token.MaxIdentityEnvelopeBytes),
		1,
	)

	response := postSelection(t, router, `{
		"purpose": "subscription-admin",
		"requestedSubscription": "basic-sub",
		"identity": `+identity+`
	}`)

	assert.Equal(t, "invalid_identity", response["error"])
	assert.Equal(t, "trusted identity is too large", response["message"])
	assert.Equal(t, false, response["accessAllowed"])
	assert.Equal(t, false, adminDecision(t, response)["allowed"])
}

func TestHandler_SelectSubscription_RejectsOversizedRequestBody(t *testing.T) {
	router := setupTestRouter(&mockLister{subscriptions: nil})
	body := `{"purpose":"subscription-admin","identity":"` +
		strings.Repeat("a", 1<<20+1) + `"}`

	response := postSelection(t, router, body)

	assert.Equal(t, "bad_request", response["error"])
	assert.Equal(t, "invalid request body", response["message"])
	assert.NotContains(t, response, "admin")
}

func TestHandler_SelectSubscription_PreservesLargeLegacyGroups(t *testing.T) {
	// Legacy selection forwards the complete provider group claim. Unlike the
	// bounded admin identity envelope, that claim has no upstream count limit,
	// so the callback must not impose a tighter limit than the API-wide body
	// guard. This payload is intentionally larger than 64 KiB.
	group := strings.Repeat("grid-users-", 6) + "0"
	groups := make([]string, 2048)
	for index := range groups {
		groups[index] = group
	}
	subscriptions := []*unstructured.Unstructured{
		createTestSubscription("large-groups-sub", []string{group}, 10, "org-large", "cc-large"),
	}
	router := setupTestRouter(&mockLister{subscriptions: subscriptions})

	body, err := json.Marshal(map[string]any{
		"username": "alice",
		"groups":   groups,
	})
	require.NoError(t, err)
	require.Greater(t, len(body), 64*1024)

	response := postSelection(t, router, string(body))

	assert.Equal(t, "large-groups-sub", response["name"])
	assert.Equal(t, true, response["accessAllowed"])
}

func TestHandler_SelectSubscription_RejectsUnknownPurpose(t *testing.T) {
	router := setupTestRouter(&mockLister{subscriptions: nil})

	response := postSelection(t, router, `{
		"purpose": "client-selected-admin",
		"username": "alice"
	}`)

	assert.Equal(t, "bad_purpose", response["error"])
}

func TestHandler_SelectSubscription_RejectsDirectIdentityHeaderInjection(t *testing.T) {
	router := setupTestRouter(&mockLister{subscriptions: nil})

	request := httptest.NewRequest(http.MethodPost, "/subscriptions/select", bytes.NewBufferString(`{
		"username": "alice"
	}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(constant.HeaderIdentity, validCallbackIdentity)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), "basic-sub")
}
