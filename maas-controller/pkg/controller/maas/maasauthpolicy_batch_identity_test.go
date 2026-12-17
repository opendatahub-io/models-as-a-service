/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package maas

import (
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// The batch creation limit (ensureBatchCreationLimits) counts batch job and file creation
// per user on auth.identity.userid. These tests run batch requests through
// newAuthorinoGateway and assert the identity the gateway AuthPolicy publishes for it.

// batchIdentity is auth.identity as the batch-identity filter publishes it.
func batchIdentity(userid, groups string) map[string]any {
	return map[string]any{
		"userid":                userid,
		"groups_str":            groups,
		"selected_subscription": "",
		"subscription_info":     map[string]any{},
	}
}

func TestBatchCreationRequestPublishesRateLimitIdentity(t *testing.T) {
	everyVariant := func(celPolicyVariant) bool { return true }
	validKey := maasAPIReplies{validateEndpoint: celTestAPIKeyValidation("system:authenticated", "dev")}

	cases := []struct {
		name string
		// variants selects the policy shapes that accept the request's credential.
		variants     func(celPolicyVariant) bool
		request      gatewayRequest
		maasAPI      maasAPIReplies
		wantIdentity map[string]any
	}{
		{
			name:         "API key creates a batch job",
			variants:     everyVariant,
			request:      apiKeyRequest("/v1/batches"),
			maasAPI:      validKey,
			wantIdentity: batchIdentity("alice", "system:authenticated,dev"),
		},
		{
			// request.path carries the query string.
			name:         "x-api-key uploads a file with a query string",
			variants:     func(v celPolicyVariant) bool { return v.xAPIKeyEnabled },
			request:      xAPIKeyRequest("/v1/files?purpose=batch"),
			maasAPI:      validKey,
			wantIdentity: batchIdentity("alice", "system:authenticated,dev"),
		},
		{
			name:         "TokenReview identity uploads a file",
			variants:     everyVariant,
			request:      tokenReviewRequest("/v1/files", []string{"dev", "ops"}),
			wantIdentity: batchIdentity("system:serviceaccount:ns:sa", "dev,ops"),
		},
		{
			name:         "TokenReview identity without groups creates a batch job",
			variants:     everyVariant,
			request:      tokenReviewRequest("/v1/batches", nil),
			wantIdentity: batchIdentity("system:serviceaccount:ns:sa", ""),
		},
		{
			name:         "OIDC identity creates a batch job",
			variants:     func(v celPolicyVariant) bool { return v.oidc != nil },
			request:      oidcRequest("/v1/batches", celTestOIDCClaims()),
			wantIdentity: batchIdentity("alice", celTestOrganizationID+"/users"),
		},
	}

	for _, tc := range cases {
		for variantName, variant := range celPolicyVariants() {
			if !tc.variants(variant) {
				continue
			}
			t.Run(tc.name+"/"+variantName, func(t *testing.T) {
				// given
				gateway := newAuthorinoGateway(t, variant.spec(t), tc.maasAPI)

				// when
				outcome := gateway.evaluate(t, tc.request)

				// then
				if !outcome.allowed {
					t.Fatalf("allowed = false (status %v, body %q), want the request allowed", outcome.status, outcome.body)
				}
				if got := outcome.metadata["identity"]; !reflect.DeepEqual(got, tc.wantIdentity) {
					t.Errorf("auth.identity = %#v, want %#v", got, tc.wantIdentity)
				}
				// No subscription is selected for a request that names no model.
				if slices.Contains(outcome.calledEndpoints(), selectEndpoint) {
					t.Errorf("maas-api calls = %v, want no subscription selection", outcome.calledEndpoints())
				}
				// batch-gateway reads the user from this header; the new filter must not
				// cost the request its other response items.
				if got, want := outcome.headers["x-maas-username"], tc.wantIdentity["userid"]; got != want {
					t.Errorf("upstream header x-maas-username = %q, want %q", got, want)
				}
			})
		}
	}
}

// Only creation is limited, so only creation gets an identity.
func TestBatchRequestsOtherThanCreationPublishNoIdentity(t *testing.T) {
	requests := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/batches"},
		{http.MethodGet, "/v1/batches?limit=20&after=batch_abc"},
		{http.MethodGet, "/v1/batches/batch_abc"},
		{http.MethodPost, "/v1/batches/batch_abc/cancel"},
		{http.MethodGet, "/v1/files"},
		{http.MethodGet, "/v1/files/file-abc/content"},
		{http.MethodDelete, "/v1/files/file-abc"},
		// Other paths that only share the prefix. batch-gateway serves none of them.
		{http.MethodPost, "/v1/batches/"},
		{http.MethodPost, "/v1/batchesx"},
		{http.MethodPost, "/v1/filesystem"},
	}

	spec := celPolicyVariants()["default"].spec(t)
	for _, tc := range requests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			// given
			gateway := newAuthorinoGateway(t, spec, nil)
			request := tokenReviewRequest(tc.path, []string{"dev"})
			request.method = tc.method

			// when
			outcome := gateway.evaluate(t, request)

			// then
			if !outcome.allowed {
				t.Fatalf("allowed = false (status %v, body %q), want the request allowed", outcome.status, outcome.body)
			}
			if identity, published := outcome.metadata["identity"]; published {
				t.Errorf("auth.identity = %#v, want none", identity)
			}
		})
	}
}

// Where no ext-proc replaces x-gateway-model-name, as on the batch route, a client can
// send it. The request is then a model request: the identity filter publishes
// auth.identity and batch-identity, which shares its key, must stay out.
func TestBatchCreationRequestWithModelHeaderKeepsModelIdentity(t *testing.T) {
	// given
	request := apiKeyRequest("/v1/batches")
	request.headers["x-gateway-model-name"] = "llm/model-a"
	gateway := newAuthorinoGateway(t, celPolicyVariants()["default"].spec(t), maasAPIReplies{
		validateEndpoint: celTestAPIKeyValidation("system:authenticated"),
		selectEndpoint:   celTestSubscriptionInfo(),
	})

	// when
	outcome := gateway.evaluate(t, request)

	// then
	if !outcome.allowed {
		t.Fatalf("allowed = false (status %v, body %q), want the request allowed", outcome.status, outcome.body)
	}
	identity, _ := outcome.metadata["identity"].(map[string]any)
	for field, want := range map[string]any{"userid": "alice", "selected_subscription": "gold", "keyId": celTestKeyID} {
		if got := identity[field]; !reflect.DeepEqual(got, want) {
			t.Errorf("auth.identity %s = %#v, want %#v from the identity filter", field, got, want)
		}
	}
}

// A request the limit counts must find everything its rate-limit request reads, or the
// gateway lets it through uncounted: Kuadrant's rate-limit service fails open by default.
// That is the counter and, because Kuadrant adds them to every rate-limit request, the
// bounded labels of the tenant TelemetryPolicy. The gateway's CEL fails on a missing
// map key, in has() too unless it is the last key, as cel-go does here.
func TestBatchCreationLimitResolvesOnBatchIdentity(t *testing.T) {
	// given
	expressions := map[string]string{"counter": celBatchCreationCounter}
	for label, expression := range allTelemetryLabels(t) {
		// Labels on the response body are not part of the rate-limit request.
		if strings.Contains(expression, "auth.") {
			expressions["telemetry label "+label] = expression
		}
	}
	if len(expressions) < 2 {
		t.Fatalf("expressions = %v, want the counter and telemetry labels", expressions)
	}

	gateway := newAuthorinoGateway(t, celPolicyVariants()["default"].spec(t), nil)

	// when
	outcome := gateway.evaluate(t, tokenReviewRequest("/v1/batches", []string{"dev"}))

	// then
	env, err := cel.NewEnv(cel.Variable("auth", cel.DynType))
	if err != nil {
		t.Fatalf("CEL environment: %v", err)
	}
	evaluate := func(expression string, auth map[string]any) error {
		ast, issues := env.Compile(expression)
		if issues.Err() != nil {
			return issues.Err()
		}
		program, err := env.Program(ast)
		if err != nil {
			return err
		}
		_, _, err = program.Eval(map[string]any{"auth": auth})
		return err
	}
	for name, expression := range expressions {
		if err := evaluate(expression, outcome.metadata); err != nil {
			t.Errorf("%s %q does not resolve on a batch creation request: %v", name, expression, err)
		}
	}
	// The user alone is not enough, which is why batch-identity publishes more.
	userOnly := map[string]any{"identity": map[string]any{"userid": "alice"}}
	if !slices.ContainsFunc(slices.Collect(maps.Values(expressions)), func(expression string) bool {
		return evaluate(expression, userOnly) != nil
	}) {
		t.Error("every expression resolves with userid alone; batch-identity can publish less")
	}
}

// allTelemetryLabels returns the bounded labels of the TelemetryPolicy the tenant
// reconcile renders when legacy metric compatibility toggles are enabled.
func allTelemetryLabels(t *testing.T) map[string]string {
	t.Helper()
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "models-as-a-service"},
		Spec: maasv1alpha1.MaasTenantConfigSpec{Telemetry: &maasv1alpha1.TenantTelemetryConfig{
			Metrics: &maasv1alpha1.TenantMetricsConfig{
				CaptureOrganization: ptr.To(true),
				CaptureUser:         ptr.To(true),
				CaptureGroup:        ptr.To(true),
				CaptureModelUsage:   ptr.To(true),
			},
		}},
	}
	resources, err := tenantreconcile.PostRender(t.Context(), logr.Discard(), tenant, nil, tenantreconcile.PlatformParams{
		GatewayNamespace: "openshift-ingress",
		GatewayName:      "maas-default-gateway",
	})
	if err != nil {
		t.Fatalf("PostRender: %v", err)
	}
	for i := range resources {
		if resources[i].GroupVersionKind() != tenantreconcile.GVKTelemetryPolicy {
			continue
		}
		labels, found, err := unstructured.NestedStringMap(resources[i].Object, "spec", "metrics", "default", "labels")
		if err != nil || !found {
			t.Fatalf("TelemetryPolicy labels: found = %v, err = %v", found, err)
		}
		return labels
	}
	t.Fatal("tenant reconcile rendered no TelemetryPolicy")
	return nil
}
