package handlers_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openai/openai-go/v2/packages/pagination"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"knative.dev/pkg/apis"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/handlers"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/models"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
	"github.com/opendatahub-io/models-as-a-service/maas-api/test/fixtures"
)

const (
	maasModelRefGVRGroup    = "maas.opendatahub.io"
	maasModelRefGVRVersion  = "v1alpha1"
	maasModelRefGVRResource = "maasmodelrefs"
)

// maasModelRefUnstructured returns an unstructured MaaSModelRef for testing (name, namespace, endpoint URL, ready, annotations).
func maasModelRefUnstructured(name, namespace, endpoint string, ready bool, annotations map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   maasModelRefGVRGroup,
		Version: maasModelRefGVRVersion,
		Kind:    "MaaSModelRef",
	})
	u.SetName(name)
	u.SetNamespace(namespace)
	u.SetCreationTimestamp(metav1.NewTime(time.Unix(1700000000, 0)))
	_ = unstructured.SetNestedField(u.Object, endpoint, "status", "endpoint")
	if ready {
		_ = unstructured.SetNestedField(u.Object, "Ready", "status", "phase")
		_ = unstructured.SetNestedSlice(u.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")
	}
	_ = unstructured.SetNestedField(u.Object, "llmisvc", "spec", "modelRef", "kind")
	if len(annotations) > 0 {
		u.SetAnnotations(annotations)
	}
	return u
}

// fakeMaaSModelRefLister implements models.MaaSModelRefLister for tests (namespace -> items).
type fakeMaaSModelRefLister map[string][]*unstructured.Unstructured

func (f fakeMaaSModelRefLister) List() ([]*unstructured.Unstructured, error) {
	// Return all items from all namespaces
	var out []*unstructured.Unstructured
	for _, items := range f {
		for _, u := range items {
			out = append(out, u.DeepCopy())
		}
	}
	return out, nil
}

// modelRefsFor returns spec.modelRefs entries granting every MaaSModelRef in the lister.
func modelRefsFor(lister fakeMaaSModelRefLister) []any {
	var refs []any
	for _, items := range lister {
		for _, u := range items {
			refs = append(refs, map[string]any{"name": u.GetName(), "namespace": u.GetNamespace()})
		}
	}
	return refs
}

// fakeSubscriptionLister implements subscription.Lister for tests.
// Returns a single default subscription granting modelRefs so that tests auto-select it.
type fakeSubscriptionLister struct {
	modelRefs []any
	groups    []string
}

func (f *fakeSubscriptionLister) List() ([]*unstructured.Unstructured, error) {
	// Return a single subscription that matches all users
	sub := &unstructured.Unstructured{}
	sub.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "maas.opendatahub.io",
		Version: "v1alpha1",
		Kind:    "MaaSSubscription",
	})
	sub.SetName("test-subscription")
	sub.SetNamespace(fixtures.TestNamespace)

	// Set spec.owner.groups to match test users
	groups := f.groups
	if groups == nil {
		groups = []string{"free-users", "premium-users"}
	}
	groupRefs := make([]any, 0, len(groups))
	for _, group := range groups {
		groupRefs = append(groupRefs, map[string]any{"name": group})
	}
	_ = unstructured.SetNestedSlice(sub.Object, groupRefs, "spec", "owner", "groups")
	if len(f.modelRefs) > 0 {
		_ = unstructured.SetNestedSlice(sub.Object, f.modelRefs, "spec", "modelRefs")
	}

	_ = unstructured.SetNestedField(sub.Object, "Active", "status", "phase")
	_ = unstructured.SetNestedSlice(sub.Object, []any{
		map[string]any{"type": "Ready", "status": "True"},
	}, "status", "conditions")

	return []*unstructured.Unstructured{sub}, nil
}

func TestListModelsUsesVerifiedFlatIdentityGroups(t *testing.T) {
	const orgID = "42c3e46f-2477-44d7-a85b-d3b43f6b31fa"
	testLogger := logger.Development()
	modelServer := createMockModelServer(t, "org-model")
	lister := fakeMaaSModelRefLister{
		fixtures.TestNamespace: []*unstructured.Unstructured{
			maasModelRefUnstructured("org-model", fixtures.TestNamespace, modelServer.URL, true, nil),
		},
	}
	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)
	selector := subscription.NewSelector(testLogger, &fakeSubscriptionLister{
		modelRefs: modelRefsFor(lister),
		groups:    []string{orgID + "/users"},
	}, nil, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, selector, lister, nil)
	router, _ := fixtures.SetupTestServer(t, fixtures.TestServerConfig{Objects: []runtime.Object{}})
	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	router.GET("/v1/models", tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfoOptional(), modelsHandler.ListLLMs)
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.Header.Set("Authorization", "Bearer valid-token")
	//nolint:lll // JSON identity envelope requires full structure on one line
	request.Header.Set(constant.HeaderIdentity, `{"source":"oidc","claims":{"iss":"https://issuer.example.com","sub":"user-1","aud":"maas-api","azp":"maas-client","groups":["users"],"org_id":"`+orgID+`"}}`)
	request.Header.Set(constant.HeaderUsername, "user-1")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response pagination.Page[models.Model]
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Len(t, response.Data, 1)
	assert.Equal(t, "org-model", response.Data[0].ID)
}

// fakeSubDef holds a subscription's owner groups and optional model refs (name/namespace).
type fakeSubDef struct {
	groups    []string
	modelRefs []struct{ name, namespace string }
}

// fakeMultiSubscriptionLister returns multiple subscriptions keyed by subscription name.
type fakeMultiSubscriptionLister map[string]fakeSubDef

func (f fakeMultiSubscriptionLister) List() ([]*unstructured.Unstructured, error) {
	result := make([]*unstructured.Unstructured, 0, len(f))
	for subName, def := range f {
		sub := &unstructured.Unstructured{}
		sub.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "maas.opendatahub.io",
			Version: "v1alpha1",
			Kind:    "MaaSSubscription",
		})
		sub.SetName(subName)
		sub.SetNamespace(fixtures.TestNamespace)

		// Set spec.owner.groups
		groupSlice := make([]any, len(def.groups))
		for i, g := range def.groups {
			groupSlice[i] = map[string]any{"name": g}
		}
		_ = unstructured.SetNestedSlice(sub.Object, groupSlice, "spec", "owner", "groups")

		// Set spec.modelRefs when provided (scopes which models this subscription can see).
		if len(def.modelRefs) > 0 {
			refs := make([]any, len(def.modelRefs))
			for i, r := range def.modelRefs {
				refs[i] = map[string]any{"name": r.name, "namespace": r.namespace}
			}
			_ = unstructured.SetNestedSlice(sub.Object, refs, "spec", "modelRefs")
		}

		_ = unstructured.SetNestedField(sub.Object, "Active", "status", "phase")
		_ = unstructured.SetNestedSlice(sub.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")

		result = append(result, sub)
	}
	return result, nil
}

// makeModelsResponse creates a JSON response for /v1/models endpoint.
func makeModelsResponse(modelIDs ...string) []byte {
	if len(modelIDs) == 0 {
		return []byte(`{"object":"list","data":[]}`)
	}
	if len(modelIDs) == 1 {
		return fmt.Appendf(nil, `{"object":"list","data":[{"id":%q,"object":"model","created":1700000000,"owned_by":"test"}]}`, modelIDs[0])
	}
	// Multiple models
	data := make([]string, 0, len(modelIDs))
	for _, id := range modelIDs {
		data = append(data, fmt.Sprintf(`{"id":%q,"object":"model","created":1700000000,"owned_by":"test"}`, id))
	}
	return fmt.Appendf(nil, `{"object":"list","data":[%s]}`, strings.Join(data, ","))
}

// createMockModelServer creates a test server that returns a valid /v1/models response.
func createMockModelServer(t *testing.T, modelID string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(authHeader, "Bearer ") && len(authHeader) > 7 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(makeModelsResponse(modelID))
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// createMockModelServerWithSubscriptionCheck creates a test server that checks both Authorization and x-maas-subscription headers.
func createMockModelServerWithSubscriptionCheck(t *testing.T, modelID string, requiredSubscription string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		subscriptionHeader := r.Header.Get("X-Maas-Subscription")
		w.Header().Set("Content-Type", "application/json")

		// Check authorization
		if !strings.HasPrefix(authHeader, "Bearer ") || len(authHeader) <= 7 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		// Check subscription (if required)
		if requiredSubscription != "" && subscriptionHeader != requiredSubscription {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(makeModelsResponse(modelID))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestListingModels(t *testing.T) { //nolint:maintidx // table-driven test with many scenarios
	testLogger := logger.Development()
	strptr := func(s string) *string { return &s }

	const (
		testGatewayName      = "test-gateway"
		testGatewayNamespace = "test-gateway-ns"
	)

	// Create individual mock servers for each model that return valid /v1/models responses
	llamaServer := createMockModelServer(t, "llama-7b")
	gptServer := createMockModelServer(t, "gpt-3-turbo")
	bertServer := createMockModelServer(t, "bert-base")
	llamaPrivateServer := createMockModelServer(t, "llama-7b-private-url")
	fallbackServer := createMockModelServer(t, "fallback-model-name")
	metadataServer := createMockModelServer(t, "model-with-metadata")
	capabilitiesServer := createMockModelServer(t, "model-with-capabilities")
	partialMetadataServer := createMockModelServer(t, "model-with-partial-metadata")
	emptyMetadataServer := createMockModelServer(t, "model-with-empty-metadata")

	llmTestScenarios := []fixtures.LLMTestScenario{
		{
			Name:             "llama-7b",
			Namespace:        "model-serving",
			URL:              fixtures.PublicURL(llamaServer.URL),
			Ready:            true,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
			AssertDetails: func(t *testing.T, model models.Model) {
				t.Helper()
				assert.Nil(t, model.Details, "Expected modelDetails to be nil for model without annotations")
			},
		},
		{
			Name:             "gpt-3-turbo",
			Namespace:        "openai-models",
			URL:              fixtures.PublicURL(gptServer.URL),
			Ready:            true,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
		},
		{
			Name:             "bert-base",
			Namespace:        "nlp-models",
			URL:              fixtures.PublicURL(bertServer.URL),
			Ready:            false,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
		},
		{
			Name:             "llama-7b-private-url",
			Namespace:        "model-serving",
			URL:              fixtures.AddressEntry(llamaPrivateServer.URL),
			Ready:            true,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
		},
		{
			Name:             "model-without-url",
			Namespace:        fixtures.TestNamespace,
			URL:              fixtures.PublicURL(""),
			Ready:            false,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
		},
		{
			Name:             "fallback-model-name",
			Namespace:        fixtures.TestNamespace,
			URL:              fixtures.PublicURL(fallbackServer.URL),
			Ready:            true,
			SpecModelName:    strptr("fallback-model-name"),
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
		},
		{
			Name:             "model-with-metadata",
			Namespace:        "model-serving",
			URL:              fixtures.PublicURL(metadataServer.URL),
			Ready:            true,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
			Annotations: map[string]string{
				constant.AnnotationGenAIUseCase: "General purpose LLM",
				constant.AnnotationDescription:  "A large language model for general AI tasks",
				constant.AnnotationDisplayName:  "Test Model Alpha",
			},
			AssertDetails: func(t *testing.T, model models.Model) {
				t.Helper()
				require.NotNil(t, model.Details, "Expected modelDetails to be populated from annotations")
				assert.Equal(t, "Test Model Alpha", model.Details.DisplayName)
				assert.Equal(t, "A large language model for general AI tasks", model.Details.Description)
				assert.Equal(t, "General purpose LLM", model.Details.GenAIUseCase)
			},
		},
		{
			Name:             "model-with-capabilities",
			Namespace:        "model-serving",
			URL:              fixtures.PublicURL(capabilitiesServer.URL),
			Ready:            true,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
			Annotations: map[string]string{
				constant.AnnotationModelCapabilities: `["audio-speech-recognition","image-text-inferencing"]`,
			},
			AssertDetails: func(t *testing.T, model models.Model) {
				t.Helper()
				require.NotNil(t, model.Details, "Expected modelDetails to be populated from capabilities annotation")
				assert.Equal(t, []string{"audio-speech-recognition", "image-text-inferencing"}, model.Details.ModelCapabilities)
			},
		},
		{
			Name:             "model-with-partial-metadata",
			Namespace:        "model-serving",
			URL:              fixtures.PublicURL(partialMetadataServer.URL),
			Ready:            true,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
			Annotations: map[string]string{
				constant.AnnotationDisplayName: "Test Model Beta",
			},
			AssertDetails: func(t *testing.T, model models.Model) {
				t.Helper()
				require.NotNil(t, model.Details, "Expected modelDetails to be populated from annotations")
				assert.Equal(t, "Test Model Beta", model.Details.DisplayName)
				assert.Empty(t, model.Details.Description)
				assert.Empty(t, model.Details.GenAIUseCase)
			},
		},
		{
			Name:             "model-with-empty-metadata",
			Namespace:        "model-serving",
			URL:              fixtures.PublicURL(emptyMetadataServer.URL),
			Ready:            true,
			GatewayName:      testGatewayName,
			GatewayNamespace: testGatewayNamespace,
			Annotations: map[string]string{
				constant.AnnotationDisplayName: "",
			},
			AssertDetails: func(t *testing.T, model models.Model) {
				t.Helper()
				assert.Nil(t, model.Details, "Expected modelDetails to be nil when annotation values are empty strings")
			},
		},
	}
	// Build MaaSModelRef unstructured list from scenarios (same URLs as mock servers for access validation).
	maasModelRefItems := make([]*unstructured.Unstructured, 0, len(llmTestScenarios))
	for _, s := range llmTestScenarios {
		endpoint := s.URL.String()
		maasModelRefItems = append(maasModelRefItems, maasModelRefUnstructured(s.Name, fixtures.TestNamespace, endpoint, s.Ready, s.Annotations))
	}
	maasModelRefLister := fakeMaaSModelRefLister{fixtures.TestNamespace: maasModelRefItems}

	config := fixtures.TestServerConfig{
		Objects: []runtime.Object{},
	}
	router, _ := fixtures.SetupTestServer(t, config)

	modelMgr, errMgr := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, errMgr)

	// Set up test fixtures
	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	// Create a mock subscription selector that auto-selects for single subscription users
	subscriptionSelector := subscription.NewSelector(testLogger, &fakeSubscriptionLister{modelRefs: modelRefsFor(maasModelRefLister)}, nil, nil)

	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, maasModelRefLister, nil)

	// Create token handler to extract user info middleware
	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)

	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	w := httptest.NewRecorder()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	require.NoError(t, err, "Failed to create request")

	// Set headers required by ExtractUserInfo middleware
	req.Header.Set("Authorization", "Bearer valid-token")
	req.Header.Set(constant.HeaderUsername, "test-user@example.com")
	req.Header.Set(constant.HeaderGroup, `["free-users"]`)
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "Expected status OK")

	// Verify anti-caching and freshness headers (authorization timing race mitigation)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"),
		"Expected Cache-Control: no-store to prevent caching of authorization-checked listings")
	accessCheckedAt := w.Header().Get("X-Access-Checked-At")
	assert.NotEmpty(t, accessCheckedAt, "Expected X-Access-Checked-At header with RFC3339 timestamp")
	if accessCheckedAt != "" {
		_, parseErr := time.Parse(time.RFC3339, accessCheckedAt)
		require.NoError(t, parseErr, "X-Access-Checked-At should be valid RFC3339")
	}

	var response pagination.Page[models.Model]
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err, "Failed to unmarshal response body")

	assert.Equal(t, "list", response.Object, "Expected object type to be 'list'")
	// Count scenarios that are Ready — FilterModelsByAccess includes models based on readiness.
	readyCount := 0
	for _, s := range llmTestScenarios {
		if s.Ready {
			readyCount++
		}
	}
	require.Len(t, response.Data, readyCount, "Mismatched number of models returned")

	modelsByName := make(map[string]models.Model)
	for _, model := range response.Data {
		modelsByName[model.ID] = model
	}

	for _, scenario := range llmTestScenarios {
		// Skip models that are not Ready — they are excluded by FilterModelsByAccess.
		if !scenario.Ready {
			continue
		}

		// expected ID mirrors toModels(): fallback to metadata.name unless spec.model.name is non-empty
		expectedModelID := scenario.Name
		if scenario.SpecModelName != nil && *scenario.SpecModelName != "" {
			expectedModelID = *scenario.SpecModelName
		}

		t.Run(expectedModelID, func(t *testing.T) {
			actualModel, exists := modelsByName[expectedModelID]
			require.True(t, exists, "Model '%s' not found in response", expectedModelID)

			assert.NotZero(t, actualModel.Created, "Expected 'Created' timestamp to be set")

			assert.Equal(t, expectedModelID, actualModel.ID)
			assert.Equal(t, "model", string(actualModel.Object))
			assert.Equal(t, mustParseURL(normalizedCatalogURL(scenario.URL.String())), actualModel.URL)
			assert.Equal(t, scenario.Ready, actualModel.Ready)

			// Run scenario-specific assertions if defined
			if scenario.AssertDetails != nil {
				scenario.AssertDetails(t, actualModel)
			}
		})
	}
}

func mustParseURL(rawURL string) *apis.URL {
	if rawURL == "" {
		return nil
	}
	u, err := apis.ParseURL(rawURL)
	if err != nil {
		panic("test setup failed: invalid URL: " + err.Error())
	}
	return u
}

func normalizedCatalogURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if strings.EqualFold(parsed.Scheme, "http") {
		parsed.Scheme = "https"
	}
	parsed.Path = ""
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

func TestListingModelsWithSubscriptionHeader(t *testing.T) {
	testLogger := logger.Development()

	// Create mock servers that require specific subscription headers
	// Use bare subscription names to match what Authorino injects from API key validation
	premiumModelServer := createMockModelServerWithSubscriptionCheck(t, "premium-model", "premium")
	freeModelServer := createMockModelServerWithSubscriptionCheck(t, "free-model", "free")

	// Build MaaSModelRef unstructured list
	maasModelRefItems := []*unstructured.Unstructured{
		maasModelRefUnstructured("premium-model", fixtures.TestNamespace, premiumModelServer.URL, true, nil),
		maasModelRefUnstructured("free-model", fixtures.TestNamespace, freeModelServer.URL, true, nil),
	}
	maasModelRefLister := fakeMaaSModelRefLister{fixtures.TestNamespace: maasModelRefItems}

	config := fixtures.TestServerConfig{
		Objects: []runtime.Object{},
	}
	router, _ := fixtures.SetupTestServer(t, config)

	modelMgr, errMgr := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, errMgr)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	// Create subscriptions with modelRefs so each subscription only sees its own model.
	// Since FilterModelsByAccess no longer probes backends, model scoping is done exclusively
	// via subscription ModelRefs (the primary access boundary).
	multiSubLister := fakeMultiSubscriptionLister{
		"premium": {
			groups:    []string{"premium-users"},
			modelRefs: []struct{ name, namespace string }{{"premium-model", fixtures.TestNamespace}},
		},
		"free": {
			groups:    []string{"free-users"},
			modelRefs: []struct{ name, namespace string }{{"free-model", fixtures.TestNamespace}},
		},
	}
	subscriptionSelector := subscription.NewSelector(testLogger, multiSubLister, nil, nil)

	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, maasModelRefLister, nil)
	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)

	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	// Table-driven tests for API key auth (X-MaaS-Subscription header injected by Authorino)
	subscriptionTests := []struct {
		name               string
		subscription       string
		userGroups         string
		expectedModelID    string
		expectedModelCount int
	}{
		{
			name:               "API key - premium subscription",
			subscription:       "premium",
			userGroups:         `["premium-users"]`,
			expectedModelID:    "premium-model",
			expectedModelCount: 1,
		},
		{
			name:               "API key - free subscription",
			subscription:       "free",
			userGroups:         `["free-users"]`,
			expectedModelID:    "free-model",
			expectedModelCount: 1,
		},
	}

	for _, tt := range subscriptionTests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
			require.NoError(t, err, "Failed to create request")

			req.Header.Set("Authorization", "Bearer valid-token")
			// Simulate Authorino injecting X-MaaS-Subscription from API key validation
			req.Header.Set("X-Maas-Subscription", tt.subscription)
			req.Header.Set(constant.HeaderUsername, "test-user@example.com")
			req.Header.Set(constant.HeaderGroup, tt.userGroups)
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code, "Expected status OK")

			var response pagination.Page[models.Model]
			err = json.Unmarshal(w.Body.Bytes(), &response)
			require.NoError(t, err, "Failed to unmarshal response body")

			require.Len(t, response.Data, tt.expectedModelCount, "Expected model count mismatch")
			assert.Equal(t, tt.expectedModelID, response.Data[0].ID)
		})
	}

	t.Run("user token - single subscription returns all models", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err, "Failed to create request")

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["free-users"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "Expected status OK")

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err, "Failed to unmarshal response body")

		// User token (no X-MaaS-Subscription header) returns all accessible models
		// User only has access to "free" subscription, so returns that one model
		require.Len(t, response.Data, 1, "Expected one model from accessible subscription")
		assert.Equal(t, "free-model", response.Data[0].ID)
	})

	t.Run("without subscription header - user token returns all models", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err, "Failed to create request")

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["free-users", "premium-users"]`)
		router.ServeHTTP(w, req)

		// User token (no X-MaaS-Subscription header) returns all accessible models
		require.Equal(t, http.StatusOK, w.Code, "Expected status OK")

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err, "Failed to unmarshal response body")

		// User has access to both subscriptions, should return both models
		require.Len(t, response.Data, 2, "Expected both models from both subscriptions")

		modelIDs := make(map[string]bool)
		for _, model := range response.Data {
			modelIDs[model.ID] = true
		}
		assert.True(t, modelIDs["premium-model"], "Should include premium model")
		assert.True(t, modelIDs["free-model"], "Should include free model")
	})

	// FIND-009: Subscription error responses are unified so callers cannot
	// distinguish "not found" from "access denied" (prevents existence probing).
	subscriptionErrorTests := []struct {
		name         string
		subscription string
		userGroups   string
	}{
		{
			name:         "user token - unknown subscription - returns 403",
			subscription: "nonexistent-subscription",
			userGroups:   `["free-users"]`,
		},
		{
			name:         "user token - no access to subscription - returns 403",
			subscription: "premium",
			userGroups:   `["free-users"]`,
		},
	}

	for _, tt := range subscriptionErrorTests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
			require.NoError(t, err, "Failed to create request")

			req.Header.Set("Authorization", "Bearer valid-token")
			req.Header.Set("X-Maas-Subscription", tt.subscription)
			req.Header.Set(constant.HeaderUsername, "test-user@example.com")
			req.Header.Set(constant.HeaderGroup, tt.userGroups)
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusForbidden, w.Code, "Expected 403 Forbidden")

			var errorResponse map[string]any
			err = json.Unmarshal(w.Body.Bytes(), &errorResponse)
			require.NoError(t, err, "Failed to unmarshal error response")

			errorObj, ok := errorResponse["error"].(map[string]any)
			require.True(t, ok, "Expected error object")
			assert.Equal(t, "permission_error", errorObj["type"])
			// Both cases return the same message to prevent subscription existence probing
			assert.Equal(t, "access denied to requested subscription", errorObj["message"])
		})
	}
}
func TestListModels_ReturnAllModels(t *testing.T) {
	testLogger := logger.Development()

	// Create mock servers for models
	// Use bare subscription names to match what Authorino injects from API key validation
	model1Server := createMockModelServerWithSubscriptionCheck(t, "model-1", "sub-a")
	model2Server := createMockModelServerWithSubscriptionCheck(t, "model-2", "sub-b")
	model3Server := createMockModelServerWithSubscriptionCheck(t, "model-3", "sub-a")

	// Setup MaaSModelRef lister with three models
	lister := fakeMaaSModelRefLister{
		"test-ns": []*unstructured.Unstructured{
			maasModelRefUnstructured("model-1", "test-ns", model1Server.URL, true, nil),
			maasModelRefUnstructured("model-2", "test-ns", model2Server.URL, true, nil),
			maasModelRefUnstructured("model-3", "test-ns", model3Server.URL, true, nil),
		},
	}

	// Setup subscription lister with display metadata
	createSubscriptionWithMeta := func(name string, groups []string, displayName, description string, modelRefs []any) *unstructured.Unstructured {
		sub := &unstructured.Unstructured{}
		sub.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "maas.opendatahub.io",
			Version: "v1alpha1",
			Kind:    "MaaSSubscription",
		})
		sub.SetName(name)
		sub.SetNamespace(fixtures.TestNamespace)

		groupSlice := make([]any, len(groups))
		for i, g := range groups {
			groupSlice[i] = map[string]any{"name": g}
		}

		spec := map[string]any{
			"owner": map[string]any{
				"groups": groupSlice,
			},
			"modelRefs": modelRefs,
		}

		_ = unstructured.SetNestedMap(sub.Object, spec, "spec")

		if displayName != "" || description != "" {
			annotations := map[string]string{}
			if displayName != "" {
				annotations[constant.AnnotationDisplayName] = displayName
			}
			if description != "" {
				annotations[constant.AnnotationDescription] = description
			}
			sub.SetAnnotations(annotations)
		}

		_ = unstructured.SetNestedField(sub.Object, "Active", "status", "phase")
		_ = unstructured.SetNestedSlice(sub.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")

		return sub
	}

	subscriptionLister := &fakeSubscriptionListerWithMeta{
		subscriptions: []*unstructured.Unstructured{
			createSubscriptionWithMeta("sub-a", []string{"group-a"}, "Subscription A", "Description for A", []any{
				map[string]any{"name": "model-1", "namespace": "test-ns"},
				map[string]any{"name": "model-3", "namespace": "test-ns"},
			}),
			createSubscriptionWithMeta("sub-b", []string{"group-b"}, "Subscription B", "Description for B", []any{
				map[string]any{"name": "model-2", "namespace": "test-ns"},
			}),
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, subscriptionLister, nil, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

	config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, config)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	t.Run("user token - returns all models from all subscriptions", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		// No X-MaaS-Subscription header = user token authentication
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["group-a", "group-b"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, "list", response.Object)
		assert.Len(t, response.Data, 3, "Should return all 3 models from both subscriptions")

		// Verify subscription info is attached
		subscriptionNames := make(map[string]bool)
		for _, model := range response.Data {
			require.NotEmpty(t, model.Subscriptions, "Subscriptions array should not be empty")
			for _, sub := range model.Subscriptions {
				subscriptionNames[sub.Name] = true
			}
		}

		assert.True(t, subscriptionNames["sub-a"], "Should have models from sub-a")
		assert.True(t, subscriptionNames["sub-b"], "Should have models from sub-b")
	})

	t.Run("user token - returns empty list when user has no subscriptions", func(t *testing.T) {
		emptySubscriptionLister := &fakeSubscriptionListerWithMeta{
			subscriptions: []*unstructured.Unstructured{
				createSubscriptionWithMeta("sub-a", []string{"other-group"}, "", "", modelRefsFor(lister)),
			},
		}

		subscriptionSelector := subscription.NewSelector(testLogger, emptySubscriptionLister, nil, nil)
		emptyHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

		config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
		router2, _ := fixtures.SetupTestServer(t, config)

		_, cleanup2 := fixtures.StubTokenProviderAPIs(t)
		defer cleanup2()

		tokenHandler2 := token.NewHandler(testLogger, fixtures.TestTenant)
		v1_2 := router2.Group("/v1")
		v1_2.GET("/models", tokenHandler2.ExtractUserInfo(), emptyHandler.ListLLMs)

		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		// No X-MaaS-Subscription header = user token authentication
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["user-group"]`)
		router2.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, "list", response.Object)
		assert.Empty(t, response.Data, "Should return empty list when user has no subscriptions")
	})

	t.Run("user token - attaches subscription metadata to models", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		// No X-MaaS-Subscription header = user token authentication
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["group-a"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		// Find model-1 which should have sub-a metadata
		var model1 *models.Model
		for i := range response.Data {
			if response.Data[i].ID == "model-1" {
				model1 = &response.Data[i]
				break
			}
		}

		require.NotNil(t, model1, "model-1 should be in response")
		require.NotEmpty(t, model1.Subscriptions, "Subscriptions array should not be empty")
		require.Len(t, model1.Subscriptions, 1, "model-1 should have exactly 1 subscription")
		assert.Equal(t, "sub-a", model1.Subscriptions[0].Name)
		assert.Equal(t, "Subscription A", model1.Subscriptions[0].DisplayName)
		assert.Equal(t, "Description for A", model1.Subscriptions[0].Description)
	})
}

// fakeSubscriptionListerWithMeta implements subscription.Lister with custom subscriptions.
type fakeSubscriptionListerWithMeta struct {
	subscriptions []*unstructured.Unstructured
}

func (f *fakeSubscriptionListerWithMeta) List() ([]*unstructured.Unstructured, error) {
	return f.subscriptions, nil
}

func TestListModelsUsesLastReportedReady(t *testing.T) {
	log := logger.New(false)
	manager, err := models.NewManager(log, 15, "", false, 0, nil)
	require.NoError(t, err)
	ref := maasModelRefUnstructured("model-a", "ns", "https://gateway.example.com/ns/backend", true, nil)
	refs := fakeMaaSModelRefLister{"ns": {ref}}
	subs, err := (&fakeSubscriptionLister{modelRefs: modelRefsFor(refs)}).List()
	require.NoError(t, err)
	for _, obj := range []*unstructured.Unstructured{ref, subs[0]} {
		unstructured.RemoveNestedField(obj.Object, "status", "phase")
		require.NoError(t, unstructured.SetNestedSlice(obj.Object, []any{
			map[string]any{"type": "Ready", "status": "True", "reason": "Reconciled", "observedGeneration": int64(1)},
		}, "status", "conditions"))
	}
	selector := subscription.NewSelector(log, &fakeSubscriptionListerWithMeta{subscriptions: subs}, refs, nil)
	handler := handlers.NewModelsHandler(log, manager, selector, refs, nil)
	list := func(generation int64) string {
		t.Helper()
		ref.SetGeneration(generation)
		subs[0].SetGeneration(generation)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("user", &token.UserContext{Username: "alice", Groups: []string{"free-users"}, Tenant: fixtures.TestTenant})
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		c.Request.Header.Set("Authorization", "Bearer valid-token")
		handler.ListLLMs(c)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}

	current := list(1)
	require.JSONEq(t, `{"object":"list","data":[{
		"id":"model-a","created":1700000000,"object":"model","owned_by":"ns/model-a",
		"kind":"llmisvc","url":"https://gateway.example.com","ready":true,
		"subscriptions":[{"name":"test-subscription"}]
	}]}`, current)
	assert.JSONEq(t, current, list(2))
}

func TestListModels_DeduplicationBySubscription(t *testing.T) {
	testLogger := logger.Development()

	// Create a mock server that responds to both subscriptions
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(makeModelsResponse("shared-model"))
	}))
	t.Cleanup(modelServer.Close)

	// Setup MaaSModelRef lister with one model
	lister := fakeMaaSModelRefLister{
		"test-ns": []*unstructured.Unstructured{
			maasModelRefUnstructured("shared-model", "test-ns", modelServer.URL, true, nil),
		},
	}

	// Setup two subscriptions that both have access to the same model
	createSubscription := func(name string, groups []string) *unstructured.Unstructured {
		sub := &unstructured.Unstructured{}
		sub.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "maas.opendatahub.io",
			Version: "v1alpha1",
			Kind:    "MaaSSubscription",
		})
		sub.SetName(name)
		sub.SetNamespace(fixtures.TestNamespace)

		groupSlice := make([]any, len(groups))
		for i, g := range groups {
			groupSlice[i] = map[string]any{"name": g}
		}

		_ = unstructured.SetNestedMap(sub.Object, map[string]any{
			"owner": map[string]any{
				"groups": groupSlice,
			},
			"modelRefs": modelRefsFor(lister),
		}, "spec")

		_ = unstructured.SetNestedField(sub.Object, "Active", "status", "phase")
		_ = unstructured.SetNestedSlice(sub.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")

		return sub
	}

	subscriptionLister := &fakeSubscriptionListerWithMeta{
		subscriptions: []*unstructured.Unstructured{
			createSubscription("sub-a", []string{"user-group"}),
			createSubscription("sub-b", []string{"user-group"}),
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, subscriptionLister, nil, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

	config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, config)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	t.Run("same model in different subscriptions aggregates into subscriptions array", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set("X-Maas-Return-All-Models", "true")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["user-group"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		// Should have 1 entry with 2 subscriptions aggregated
		assert.Len(t, response.Data, 1, "Same model instance should aggregate subscriptions into one entry")

		model := response.Data[0]
		assert.Equal(t, "shared-model", model.ID)

		// Should have 2 subscriptions in the array
		require.Len(t, model.Subscriptions, 2, "Model should have 2 subscriptions")

		subscriptionNames := []string{
			model.Subscriptions[0].Name,
			model.Subscriptions[1].Name,
		}

		assert.Contains(t, subscriptionNames, "sub-a")
		assert.Contains(t, subscriptionNames, "sub-b")
	})
}

func TestListModels_DifferentModelRefsWithSameModelID(t *testing.T) {
	testLogger := logger.Development()

	// Create two mock servers that both return the same model ID "gpt-4"
	// but represent different MaaSModelRef instances
	modelServerA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(makeModelsResponse("gpt-4"))
	}))
	t.Cleanup(modelServerA.Close)

	modelServerB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(makeModelsResponse("gpt-4"))
	}))
	t.Cleanup(modelServerB.Close)

	// Setup MaaSModelRef lister with two different MaaSModelRefs that return same model ID
	lister := fakeMaaSModelRefLister{
		"namespace-a": []*unstructured.Unstructured{
			maasModelRefUnstructured("gpt-4-ref", "namespace-a", modelServerA.URL, true, nil),
		},
		"namespace-b": []*unstructured.Unstructured{
			maasModelRefUnstructured("gpt-4-ref", "namespace-b", modelServerB.URL, true, nil),
		},
	}

	// Setup single subscription
	createSubscription := func(name string, groups []string) *unstructured.Unstructured {
		sub := &unstructured.Unstructured{}
		sub.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "maas.opendatahub.io",
			Version: "v1alpha1",
			Kind:    "MaaSSubscription",
		})
		sub.SetName(name)
		sub.SetNamespace(fixtures.TestNamespace)

		groupSlice := make([]any, len(groups))
		for i, g := range groups {
			groupSlice[i] = map[string]any{"name": g}
		}

		_ = unstructured.SetNestedMap(sub.Object, map[string]any{
			"owner": map[string]any{
				"groups": groupSlice,
			},
			"modelRefs": modelRefsFor(lister),
		}, "spec")

		_ = unstructured.SetNestedField(sub.Object, "Active", "status", "phase")
		_ = unstructured.SetNestedSlice(sub.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")

		return sub
	}

	subscriptionLister := &fakeSubscriptionListerWithMeta{
		subscriptions: []*unstructured.Unstructured{
			createSubscription("sub-a", []string{"user-group"}),
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, subscriptionLister, nil, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

	config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, config)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	t.Run("different MaaSModelRefs with same model ID but different URLs return separate entries", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set("X-Maas-Return-All-Models", "true")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["user-group"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		// Should have 2 entries because URLs are different (deduplication by model ID + URL)
		assert.Len(t, response.Data, 2, "Different URLs should create separate entries even with same model ID")

		// Both should have model ID "gpt-4-ref" (MaaSModelRef metadata.name) and subscription "sub-a".
		// The backend probe is no longer used; the model ID comes from the MaaSModelRef name.
		for _, model := range response.Data {
			assert.Equal(t, "gpt-4-ref", model.ID)
			require.Len(t, model.Subscriptions, 1, "Each model should have 1 subscription")
			assert.Equal(t, "sub-a", model.Subscriptions[0].Name)
		}

		// Verify we have 2 different URLs
		urls := []string{response.Data[0].URL.String(), response.Data[1].URL.String()}
		assert.NotEqual(t, urls[0], urls[1], "Should have different URLs")
	})
}

func TestListModels_DifferentModelRefsWithSameURLAndModelID(t *testing.T) {
	testLogger := logger.Development()

	// Create ONE mock server that both MaaSModelRefs will point to
	sharedModelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(makeModelsResponse("gpt-4"))
	}))
	t.Cleanup(sharedModelServer.Close)

	// Setup MaaSModelRef lister with two different MaaSModelRefs pointing to the SAME URL
	lister := fakeMaaSModelRefLister{
		"namespace-a": []*unstructured.Unstructured{
			maasModelRefUnstructured("gpt-4-ref", "namespace-a", sharedModelServer.URL, true, nil),
		},
		"namespace-b": []*unstructured.Unstructured{
			maasModelRefUnstructured("gpt-4-another-ref", "namespace-b", sharedModelServer.URL, true, nil),
		},
	}

	// Setup single subscription
	createSubscription := func(name string, groups []string) *unstructured.Unstructured {
		sub := &unstructured.Unstructured{}
		sub.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "maas.opendatahub.io",
			Version: "v1alpha1",
			Kind:    "MaaSSubscription",
		})
		sub.SetName(name)
		sub.SetNamespace(fixtures.TestNamespace)

		groupSlice := make([]any, len(groups))
		for i, g := range groups {
			groupSlice[i] = map[string]any{"name": g}
		}

		_ = unstructured.SetNestedMap(sub.Object, map[string]any{
			"owner": map[string]any{
				"groups": groupSlice,
			},
			"modelRefs": modelRefsFor(lister),
		}, "spec")

		_ = unstructured.SetNestedField(sub.Object, "Active", "status", "phase")
		_ = unstructured.SetNestedSlice(sub.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")

		return sub
	}

	subscriptionLister := &fakeSubscriptionListerWithMeta{
		subscriptions: []*unstructured.Unstructured{
			createSubscription("sub-a", []string{"user-group"}),
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, subscriptionLister, nil, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

	config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, config)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	t.Run("different MaaSModelRefs with same URL and model ID remain separate entries", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set("X-Maas-Return-All-Models", "true")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["user-group"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		// Should have 2 entries because different MaaSModelRef resources (different ownedBy)
		// even though they have the same URL and model ID
		assert.Len(t, response.Data, 2, "Different MaaSModelRef resources should remain separate entries")

		// Model IDs come from MaaSModelRef metadata.name (no backend probe).
		// The two refs have different names, so they produce different IDs.
		for _, model := range response.Data {
			assert.Contains(t, []string{"gpt-4-ref", "gpt-4-another-ref"}, model.ID)
			assert.Equal(t, normalizedCatalogURL(sharedModelServer.URL), model.URL.String())
			require.Len(t, model.Subscriptions, 1, "Each model should have 1 subscription")
			assert.Equal(t, "sub-a", model.Subscriptions[0].Name)
			// OwnedBy should be either namespace-a/gpt-4-ref or namespace-b/gpt-4-another-ref
			assert.Contains(t, []string{"namespace-a/gpt-4-ref", "namespace-b/gpt-4-another-ref"}, model.OwnedBy)
		}
	})
}

func TestListModels_DifferentModelRefsWithSameModelIDAndDifferentSubscriptions(t *testing.T) {
	testLogger := logger.Development()

	// Create two mock servers that both return the same model ID "gpt-4"
	// One accessible via sub-a, one via sub-b
	// Use bare subscription names to match what Authorino injects from API key validation
	modelServerA := createMockModelServerWithSubscriptionCheck(t, "gpt-4", "sub-a")
	modelServerB := createMockModelServerWithSubscriptionCheck(t, "gpt-4", "sub-b")

	// Setup MaaSModelRef lister with two different MaaSModelRefs in different namespaces
	lister := fakeMaaSModelRefLister{
		"namespace-a": []*unstructured.Unstructured{
			maasModelRefUnstructured("gpt-4-ref", "namespace-a", modelServerA.URL, true, nil),
		},
		"namespace-b": []*unstructured.Unstructured{
			maasModelRefUnstructured("gpt-4-ref", "namespace-b", modelServerB.URL, true, nil),
		},
	}

	// Setup two subscriptions. Each subscription has a ModelRef scoping it to a single
	// namespace so FilterModelsByAccess (readiness-based) returns only the expected model.
	createSubscription := func(name, modelNamespace string, groups []string) *unstructured.Unstructured {
		sub := &unstructured.Unstructured{}
		sub.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "maas.opendatahub.io",
			Version: "v1alpha1",
			Kind:    "MaaSSubscription",
		})
		sub.SetName(name)
		sub.SetNamespace(fixtures.TestNamespace)

		groupSlice := make([]any, len(groups))
		for i, g := range groups {
			groupSlice[i] = map[string]any{"name": g}
		}

		_ = unstructured.SetNestedSlice(sub.Object, groupSlice, "spec", "owner", "groups")
		_ = unstructured.SetNestedSlice(sub.Object, []any{
			map[string]any{"name": "gpt-4-ref", "namespace": modelNamespace},
		}, "spec", "modelRefs")

		_ = unstructured.SetNestedField(sub.Object, "Active", "status", "phase")
		_ = unstructured.SetNestedSlice(sub.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")

		return sub
	}

	subscriptionLister := &fakeSubscriptionListerWithMeta{
		subscriptions: []*unstructured.Unstructured{
			createSubscription("sub-a", "namespace-a", []string{"user-group"}),
			createSubscription("sub-b", "namespace-b", []string{"user-group"}),
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, subscriptionLister, nil, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

	config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, config)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	t.Run("different MaaSModelRefs with same model ID but different URLs return separate entries", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set("X-Maas-Return-All-Models", "true")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["user-group"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		// Should have 2 entries because URLs are different (even though model ID is same)
		assert.Len(t, response.Data, 2, "Different URLs should create separate entries even with same model ID")

		// Model ID comes from MaaSModelRef metadata.name ("gpt-4-ref").
		// Each model is scoped to a single subscription via ModelRefs.
		modelsByURL := make(map[string]models.Model)
		for _, model := range response.Data {
			assert.Equal(t, "gpt-4-ref", model.ID, "Both entries should have model ID gpt-4-ref")
			require.Len(t, model.Subscriptions, 1, "Each model should have exactly 1 subscription")
			modelsByURL[model.URL.String()] = model
		}

		// Verify we have 2 different URLs
		assert.Len(t, modelsByURL, 2, "Should have 2 different URLs")

		// Verify each has the correct subscription
		subscriptionNames := make(map[string]bool)
		for _, model := range response.Data {
			subscriptionNames[model.Subscriptions[0].Name] = true
		}
		assert.True(t, subscriptionNames["sub-a"], "Should have model with sub-a")
		assert.True(t, subscriptionNames["sub-b"], "Should have model with sub-b")
	})
}

// maasModelRefExternalModelUnstructured creates a MaaSModelRef unstructured with kind=ExternalModel.
func maasModelRefExternalModelUnstructured(name, namespace, modelRefName string, ready bool, annotations map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   maasModelRefGVRGroup,
		Version: maasModelRefGVRVersion,
		Kind:    "MaaSModelRef",
	})
	u.SetName(name)
	u.SetNamespace(namespace)
	u.SetCreationTimestamp(metav1.NewTime(time.Unix(1700000000, 0)))
	if ready {
		_ = unstructured.SetNestedField(u.Object, "Ready", "status", "phase")
		_ = unstructured.SetNestedSlice(u.Object, []any{
			map[string]any{"type": "Ready", "status": "True"},
		}, "status", "conditions")
	}
	_ = unstructured.SetNestedField(u.Object, "ExternalModel", "spec", "modelRef", "kind")
	_ = unstructured.SetNestedField(u.Object, modelRefName, "spec", "modelRef", "name")
	if len(annotations) > 0 {
		u.SetAnnotations(annotations)
	}
	return u
}

func TestListModels_ExternalModelUsesModelRefName(t *testing.T) {
	testLogger := logger.Development()

	const (
		maasModelRefName  = "friendly-alias"
		externalModelName = "gpt-4o-external"
	)

	lister := fakeMaaSModelRefLister{
		fixtures.TestNamespace: []*unstructured.Unstructured{
			maasModelRefExternalModelUnstructured(maasModelRefName, fixtures.TestNamespace, externalModelName, true, nil),
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, &fakeSubscriptionLister{modelRefs: modelRefsFor(lister)}, lister, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

	config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, config)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	w := httptest.NewRecorder()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	require.NoError(t, err)

	req.Header.Set("Authorization", "Bearer valid-token")
	req.Header.Set(constant.HeaderUsername, "test-user@example.com")
	req.Header.Set(constant.HeaderGroup, `["free-users"]`)
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var response pagination.Page[models.Model]
	err = json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err)

	require.Len(t, response.Data, 1, "Should return the ExternalModel")
	assert.Equal(t, externalModelName, response.Data[0].ID,
		"Model ID should be the ExternalModel name, not the MaaSModelRef name")
	assert.Equal(t, "ExternalModel", response.Data[0].Kind)
	assert.Equal(t, fixtures.TestNamespace+"/"+maasModelRefName, response.Data[0].OwnedBy,
		"OwnedBy should still reference the MaaSModelRef for dashboard display")
}

// TestListModels_SubscriptionWithoutModelRefs covers a subscription with empty modelRefs,
// which the selector can return once it drops refs no MaaSAuthPolicy authorizes.
// FilterModelsByAccess only checks readiness, so such a subscription must list no models
// rather than every Ready model in the catalogue.
func TestListModels_SubscriptionWithoutModelRefs(t *testing.T) {
	testLogger := logger.Development()

	lister := fakeMaaSModelRefLister{
		fixtures.TestNamespace: []*unstructured.Unstructured{
			maasModelRefUnstructured("free-model", fixtures.TestNamespace, "https://gateway.example.com/llm/free-model", true, nil),
			maasModelRefUnstructured("premium-model", fixtures.TestNamespace, "https://gateway.example.com/llm/premium-model", true, nil),
		},
	}

	multiSubLister := fakeMultiSubscriptionLister{
		"no-models": {groups: []string{"free-users"}},
		"free": {
			groups:    []string{"free-users"},
			modelRefs: []struct{ name, namespace string }{{"free-model", fixtures.TestNamespace}},
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, multiSubLister, nil, nil)
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, nil)

	config := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, config)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfo(), modelsHandler.ListLLMs)

	t.Run("API key bound to subscription without modelRefs lists no models", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set("X-Maas-Subscription", "no-models")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["free-users"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "[]", string(body["data"]), "Expected an empty list, not null")
	})

	t.Run("user token - subscription without modelRefs contributes no models", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)

		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["free-users"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)

		var response pagination.Page[models.Model]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))

		require.Len(t, response.Data, 1, "Only the model referenced by the free subscription should be listed")
		assert.Equal(t, "free-model", response.Data[0].ID)
		require.Len(t, response.Data[0].Subscriptions, 1)
		assert.Equal(t, "free", response.Data[0].Subscriptions[0].Name)
	})
}

// TestListModels_NoAuthContext verifies that /v1/models returns an empty list
// when no auth context is present (no Authorization header and no identity
// headers). This reproduces the scenario where no LLMInferenceService is
// deployed and Authorino has no auth policy.
func TestListModels_NoAuthContext(t *testing.T) {
	testLogger := logger.Development()

	// Setup with models that would normally be returned
	modelServer := createMockModelServer(t, "some-model")

	lister := fakeMaaSModelRefLister{
		fixtures.TestNamespace: []*unstructured.Unstructured{
			maasModelRefUnstructured("some-model", fixtures.TestNamespace, modelServer.URL, true, nil),
		},
	}

	modelMgr, err := models.NewManager(testLogger, 15, "", false, 0, nil)
	require.NoError(t, err)

	subscriptionSelector := subscription.NewSelector(testLogger, &fakeSubscriptionLister{modelRefs: modelRefsFor(lister)}, nil, nil)
	spy := &spyModelsMetrics{}
	modelsHandler := handlers.NewModelsHandler(testLogger, modelMgr, subscriptionSelector, lister, spy)

	cfg := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, cfg)

	_, cleanup := fixtures.StubTokenProviderAPIs(t)
	defer cleanup()

	// Use ExtractUserInfoOptional (the production middleware for /v1/models)
	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)
	v1 := router.Group("/v1")
	v1.GET("/models", tokenHandler.ExtractUserInfoOptional(), modelsHandler.ListLLMs)

	t.Run("returns empty list when no auth headers at all", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)
		// No Authorization, no username, no group headers
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "Should return 200 OK with empty list")

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, "list", response.Object)
		assert.Empty(t, response.Data, "Should return empty model list when no auth context")
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.NotEmpty(t, w.Header().Get("X-Access-Checked-At"))
	})

	t.Run("returns empty list when Authorization header present but no identity headers", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)
		// User sends a Bearer token, but Authorino doesn't inject identity
		// headers because no LLMInferenceService/auth policy is active.
		req.Header.Set("Authorization", "Bearer some-token")
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "Should return 200 OK with empty list when identity headers absent")

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, "list", response.Object)
		assert.Empty(t, response.Data, "Should return empty model list when no identity context")
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.NotEmpty(t, w.Header().Get("X-Access-Checked-At"))
	})

	t.Run("returns 401 when Authorization header missing but identity headers present", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)
		// Identity headers present but no Authorization
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["free-users"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusUnauthorized, w.Code, "Should return 401 when Authorization missing but identity present")
		require.Equal(t, []string{constant.RejectionUnauthorized}, spy.rejections)
	})

	t.Run("returns normal response when all auth headers present", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer valid-token")
		req.Header.Set(constant.HeaderUsername, "test-user@example.com")
		req.Header.Set(constant.HeaderGroup, `["free-users"]`)
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "Should return 200 OK with models")

		var response pagination.Page[models.Model]
		err = json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, "list", response.Object)
		// With valid auth, models should be returned (filtered by access)
	})
}

// TestListModels_StrictAuthOnOtherEndpoints verifies that the strict
// ExtractUserInfo middleware still aborts for endpoints other than /v1/models.
// This is a regression test to ensure the optional auth change doesn't weaken
// authentication on subscription or API key endpoints.
func TestListModels_StrictAuthOnOtherEndpoints(t *testing.T) {
	testLogger := logger.Development()

	tokenHandler := token.NewHandler(testLogger, fixtures.TestTenant)

	cfg := fixtures.TestServerConfig{Objects: []runtime.Object{}}
	router, _ := fixtures.SetupTestServer(t, cfg)

	// Use the strict ExtractUserInfo for a non-models endpoint
	v1 := router.Group("/v1")
	v1.GET("/strict-endpoint", tokenHandler.ExtractUserInfo(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	t.Run("strict middleware aborts when no auth headers", func(t *testing.T) {
		w := httptest.NewRecorder()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/strict-endpoint", nil)
		require.NoError(t, err)
		// No headers at all
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusInternalServerError, w.Code,
			"Strict middleware should abort with 500 when auth headers are missing")

		var body map[string]any
		err = json.Unmarshal(w.Body.Bytes(), &body)
		require.NoError(t, err)
		assert.Equal(t, "AUTH_FAILURE", body["exceptionCode"],
			"Should return AUTH_FAILURE for missing headers on strict endpoints")
	})
}

type spyModelsMetrics struct {
	rejections []string
}

func (s *spyModelsMetrics) RecordRejection(reason string) {
	s.rejections = append(s.rejections, reason)
}

// subscriptionInState returns a subscription owned by the "owners" group, with phase and the matching Ready condition.
// An empty phase leaves the status out, as before the first reconciliation. The CRD allows Pending, but the
// controller doesn't set it.
func subscriptionInState(t *testing.T, name, phase string, modelRefs []any) *unstructured.Unstructured {
	t.Helper()
	readyByPhase := map[string]map[string]any{
		"Active":   {"type": "Ready", "status": "True", "reason": "Reconciled"},
		"Degraded": {"type": "Ready", "status": "False", "reason": "PartialFailure"},
		"Failed":   {"type": "Ready", "status": "False", "reason": "ReconcileFailed"},
		"Pending":  {"type": "Ready", "status": "Unknown", "reason": "Unknown"},
	}

	sub := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"owner":     map[string]any{"groups": []any{map[string]any{"name": "owners"}}},
			"modelRefs": modelRefs,
		},
	}}
	sub.SetName(name)
	sub.SetNamespace(fixtures.TestNamespace)
	if phase != "" {
		ready, ok := readyByPhase[phase]
		require.True(t, ok, "unknown phase %q", phase)
		sub.Object["status"] = map[string]any{"phase": phase, "conditions": []any{ready}}
	}
	return sub
}

type failingSubscriptionLister struct{}

func (failingSubscriptionLister) List() ([]*unstructured.Unstructured, error) {
	return nil, errors.New("informer cache unavailable")
}

// denyAllModels is an access checker for a user whose access policies allow no model.
type denyAllModels struct{}

func (denyAllModels) AuthorizedModels([]string, string) (map[authpolicy.ModelKey]bool, error) {
	return map[authpolicy.ModelKey]bool{}, nil
}

func TestListModels_SubscriptionReadiness(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		notReadyBody     = `{"error":{"message":"subscription is not ready","type":"permission_error"}}`
		accessDeniedBody = `{"error":{"message":"access denied to requested subscription","type":"permission_error"}}`
	)

	log := logger.New(false)
	manager, err := models.NewManager(log, 15, "", false, 0, nil)
	require.NoError(t, err)

	refs := fakeMaaSModelRefLister{"ns": {
		maasModelRefUnstructured("model-active", "ns", "https://gateway.example.com/ns/active", true, nil),
		maasModelRefUnstructured("model-degraded", "ns", "https://gateway.example.com/ns/degraded", true, nil),
		maasModelRefUnstructured("model-pending", "ns", "https://gateway.example.com/ns/pending", true, nil),
		maasModelRefUnstructured("model-failed", "ns", "https://gateway.example.com/ns/failed", true, nil),
		maasModelRefUnstructured("model-unreconciled", "ns", "https://gateway.example.com/ns/unreconciled", true, nil),
	}}
	modelRef := func(name string) []any {
		return []any{map[string]any{"name": name, "namespace": "ns"}}
	}
	subs := &fakeSubscriptionListerWithMeta{subscriptions: []*unstructured.Unstructured{
		subscriptionInState(t, "active", "Active", modelRef("model-active")),
		subscriptionInState(t, "degraded", "Degraded", modelRef("model-degraded")),
		subscriptionInState(t, "pending", "Pending", modelRef("model-pending")),
		subscriptionInState(t, "failed", "Failed", modelRef("model-failed")),
		subscriptionInState(t, "unreconciled", "", modelRef("model-unreconciled")),
	}}

	list := func(t *testing.T, selector *subscription.Selector, authorization, group, subscriptionName string) *httptest.ResponseRecorder {
		t.Helper()
		handler := handlers.NewModelsHandler(log, manager, selector, refs, nil)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("user", &token.UserContext{Username: "alice", Groups: []string{group}, Tenant: fixtures.TestTenant})
		c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		c.Request.Header.Set("Authorization", authorization)
		if subscriptionName != "" {
			c.Request.Header.Set("X-Maas-Subscription", subscriptionName)
		}
		handler.ListLLMs(c)
		return w
	}
	requireModels := func(t *testing.T, w *httptest.ResponseRecorder, want ...string) {
		t.Helper()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var page pagination.Page[models.Model]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		got := make([]string, 0, len(page.Data))
		for _, model := range page.Data {
			got = append(got, model.ID)
		}
		assert.ElementsMatch(t, want, got)
	}

	selector := subscription.NewSelector(log, subs, refs, nil)

	for _, name := range []string{"failed", "unreconciled"} {
		for _, authorization := range []string{"Bearer user-token", "Bearer sk-oai-key"} {
			t.Run(name+" is not ready for its owner/"+authorization, func(t *testing.T) {
				w := list(t, selector, authorization, "owners", name)
				assert.Equal(t, http.StatusForbidden, w.Code)
				assert.JSONEq(t, notReadyBody, w.Body.String())
			})
		}

		t.Run(name+" looks unknown to anyone else", func(t *testing.T) {
			w := list(t, selector, "Bearer user-token", "strangers", name)
			unknown := list(t, selector, "Bearer user-token", "strangers", "no-such-subscription")
			assert.Equal(t, http.StatusForbidden, w.Code)
			assert.JSONEq(t, accessDeniedBody, w.Body.String())
			assert.Equal(t, unknown.Code, w.Code)
			assert.Equal(t, unknown.Body.String(), w.Body.String())
		})
	}

	for _, name := range []string{"active", "degraded", "pending"} {
		t.Run(name+" lists its models", func(t *testing.T) {
			requireModels(t, list(t, selector, "Bearer user-token", "owners", name), "model-"+name)
		})
	}

	t.Run("lookup failure stays a server error", func(t *testing.T) {
		broken := subscription.NewSelector(log, failingSubscriptionLister{}, refs, nil)
		w := list(t, broken, "Bearer user-token", "owners", "failed")
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.JSONEq(t, `{"error":{"message":"Failed to select subscription","type":"server_error"}}`, w.Body.String())
	})

	t.Run("default listing uses Active and Degraded only", func(t *testing.T) {
		requireModels(t, list(t, selector, "Bearer user-token", "owners", ""), "model-active", "model-degraded")
	})

	t.Run("owner without access to any model", func(t *testing.T) {
		restricted := subscription.NewSelector(log, subs, refs, denyAllModels{})
		requireModels(t, list(t, restricted, "Bearer user-token", "owners", "active"))

		w := list(t, restricted, "Bearer user-token", "owners", "failed")
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.JSONEq(t, notReadyBody, w.Body.String())
	})
}
