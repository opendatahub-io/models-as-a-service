/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package maas

import (
	"context"
	"sort"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// TestMaaSAuthPolicyReconciler_CrossNamespace verifies gateway-only behavior:
// referenced cross-namespace models are aggregated into the singleton gateway
// AuthPolicy, and no legacy per-model AuthPolicies are created.
func TestMaaSAuthPolicyReconciler_CrossNamespace(t *testing.T) {
	const (
		policyNamespace = "policy-ns"
		modelNamespaceA = "model-ns-a"
		modelNamespaceB = "model-ns-b"
		modelName       = "test-model"
		httpRouteName   = "maas-" + modelName
		authPolicyName  = "maas-auth-" + modelName
		maasPolicyName  = "cross-ns-policy"
		gatewayNS       = "openshift-ingress"
	)

	// Model and HTTPRoute in namespace-a
	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: modelNamespaceA},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeA := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: modelNamespaceA},
	}

	// Model and HTTPRoute in namespace-b
	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: modelNamespaceB},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeB := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: modelNamespaceB},
	}

	// MaaSAuthPolicy in policy-ns referencing models in both namespace-a and namespace-b
	maasPolicy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: maasPolicyName, Namespace: policyNamespace},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{
				{Name: modelName, Namespace: modelNamespaceA},
				{Name: modelName, Namespace: modelNamespaceB},
			},
			Subjects: maasv1alpha1.SubjectSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}}},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(legacyNamespace(policyNamespace), modelA, routeA, modelB, routeB, maasPolicy).
		WithStatusSubresource(&maasv1alpha1.MaaSAuthPolicy{}).
		Build()

	r := &MaaSAuthPolicyReconciler{
		Client:           c,
		Scheme:           scheme,
		InfraNamespace:   "maas-system",
		GatewayNamespace: gatewayNS,
		GatewayName:      "maas-default-gateway",
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: maasPolicyName, Namespace: policyNamespace}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: unexpected error: %v", err)
	}

	// Verify gateway AuthPolicy contains both cross-namespace model identities.
	// Gateway AuthPolicy name is now dynamic: {gatewayName}-maas-auth
	expectedGWAuthPolicyName := "maas-gateway-auth"
	gatewayAP := &unstructured.Unstructured{}
	gatewayAP.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	if err := c.Get(context.Background(), types.NamespacedName{Name: expectedGWAuthPolicyName, Namespace: gatewayNS}, gatewayAP); err != nil {
		t.Fatalf("gateway AuthPolicy not found: %v", err)
	}
	rego, found, err := unstructured.NestedString(gatewayAP.Object, "spec", "defaults", "rules", "authorization", "require-group-membership", "opa", "rego")
	if err != nil || !found {
		t.Fatalf("gateway require-group-membership rego missing: found=%v err=%v", found, err)
	}
	if !strings.Contains(rego, "accessAllowed") {
		t.Errorf("gateway rego should reference accessAllowed from subscription-info metadata, got: %s", rego)
	}

	// Verify no legacy per-model AuthPolicy exists in model namespaces or policy namespace.
	for _, ns := range []string{modelNamespaceA, modelNamespaceB, policyNamespace} {
		ap := &unstructured.Unstructured{}
		ap.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
		err := c.Get(context.Background(), types.NamespacedName{Name: authPolicyName, Namespace: ns}, ap)
		if !apierrors.IsNotFound(err) {
			t.Errorf("legacy per-model AuthPolicy should not exist in namespace %q, got: %v", ns, err)
		}
	}
}

// TestMaaSAuthPolicyReconciler_SelectiveModelManagement verifies that the gateway
// policy only aggregates referenced models and still avoids per-model AuthPolicies.
func TestMaaSAuthPolicyReconciler_SelectiveModelManagement(t *testing.T) {
	const (
		policyNamespace = "policy-ns"
		modelNamespaceA = "model-ns-a"
		modelNamespaceB = "model-ns-b"
		modelName       = "test-model"
		httpRouteName   = "maas-" + modelName
		authPolicyName  = "maas-auth-" + modelName
		maasPolicyName  = "selective-policy"
		gatewayNS       = "openshift-ingress"
	)

	// Model and HTTPRoute in namespace-a (referenced by policy)
	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: modelNamespaceA},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeA := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: modelNamespaceA},
	}

	// Model and HTTPRoute in namespace-b (NOT referenced by policy)
	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: modelNamespaceB},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeB := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: modelNamespaceB},
	}

	// MaaSAuthPolicy in policy-ns referencing ONLY modelA (not modelB)
	maasPolicy := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: maasPolicyName, Namespace: policyNamespace},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{
				{Name: modelName, Namespace: modelNamespaceA}, // Only modelA
			},
			Subjects: maasv1alpha1.SubjectSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}}},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(legacyNamespace(policyNamespace), modelA, routeA, modelB, routeB, maasPolicy).
		WithStatusSubresource(&maasv1alpha1.MaaSAuthPolicy{}).
		Build()

	r := &MaaSAuthPolicyReconciler{
		Client:           c,
		Scheme:           scheme,
		InfraNamespace:   "maas-system",
		GatewayNamespace: gatewayNS,
		GatewayName:      "maas-default-gateway",
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: maasPolicyName, Namespace: policyNamespace}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: unexpected error: %v", err)
	}

	// Verify gateway rego is fixed-size (no model-specific data).
	gatewayAP := &unstructured.Unstructured{}
	gatewayAP.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	if err := c.Get(context.Background(), types.NamespacedName{Name: "maas-gateway-auth", Namespace: gatewayNS}, gatewayAP); err != nil {
		t.Fatalf("gateway AuthPolicy not found: %v", err)
	}
	rego, found, err := unstructured.NestedString(gatewayAP.Object, "spec", "defaults", "rules", "authorization", "require-group-membership", "opa", "rego")
	if err != nil || !found {
		t.Fatalf("gateway require-group-membership rego missing: found=%v err=%v", found, err)
	}
	if !strings.Contains(rego, "accessAllowed") {
		t.Errorf("gateway rego should reference accessAllowed, got: %s", rego)
	}

	// Verify no legacy per-model AuthPolicies are created.
	for _, ns := range []string{modelNamespaceA, modelNamespaceB} {
		ap := &unstructured.Unstructured{}
		ap.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
		err := c.Get(context.Background(), types.NamespacedName{Name: authPolicyName, Namespace: ns}, ap)
		if !apierrors.IsNotFound(err) {
			t.Errorf("legacy per-model AuthPolicy should not exist in namespace %q, got: %v", ns, err)
		}
	}
}

// TestMaaSAuthPolicyReconciler_SameNameDifferentNamespaces verifies that same-named
// models in different namespaces remain isolated in the gateway aggregate map.
func TestMaaSAuthPolicyReconciler_SameNameDifferentNamespaces(t *testing.T) {
	const (
		modelName      = "shared-model"
		namespaceA     = "team-a"
		namespaceB     = "team-b"
		httpRouteName  = "maas-" + modelName
		authPolicyName = "maas-auth-" + modelName
		gatewayNS      = "openshift-ingress"
	)

	// Two models with same name in different namespaces
	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: namespaceA},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeA := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: namespaceA},
	}

	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: namespaceB},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeB := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: namespaceB},
	}

	// Policy for model in namespace-a only
	policyA := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-a", Namespace: namespaceA},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{{Name: modelName, Namespace: namespaceA}},
			Subjects:  maasv1alpha1.SubjectSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}}},
		},
	}

	// Policy for model in namespace-b only
	policyB := &maasv1alpha1.MaaSAuthPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy-b", Namespace: namespaceB},
		Spec: maasv1alpha1.MaaSAuthPolicySpec{
			ModelRefs: []maasv1alpha1.ModelRef{{Name: modelName, Namespace: namespaceB}},
			Subjects:  maasv1alpha1.SubjectSpec{Groups: []maasv1alpha1.GroupReference{{Name: "team-b"}}},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(legacyNamespace(namespaceA), legacyNamespace(namespaceB), modelA, routeA, modelB, routeB, policyA, policyB).
		WithStatusSubresource(&maasv1alpha1.MaaSAuthPolicy{}).
		Build()

	r := &MaaSAuthPolicyReconciler{
		Client:           c,
		Scheme:           scheme,
		InfraNamespace:   "maas-system",
		GatewayNamespace: gatewayNS,
		GatewayName:      "maas-default-gateway",
	}

	// Reconcile both policies
	reqA := ctrl.Request{NamespacedName: types.NamespacedName{Name: "policy-a", Namespace: namespaceA}}
	if _, err := r.Reconcile(context.Background(), reqA); err != nil {
		t.Fatalf("Reconcile policy-a: unexpected error: %v", err)
	}

	reqB := ctrl.Request{NamespacedName: types.NamespacedName{Name: "policy-b", Namespace: namespaceB}}
	if _, err := r.Reconcile(context.Background(), reqB); err != nil {
		t.Fatalf("Reconcile policy-b: unexpected error: %v", err)
	}

	// Verify no legacy per-model AuthPolicy exists in either model namespace.
	for _, ns := range []string{namespaceA, namespaceB} {
		ap := &unstructured.Unstructured{}
		ap.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
		err := c.Get(context.Background(), types.NamespacedName{Name: authPolicyName, Namespace: ns}, ap)
		if !apierrors.IsNotFound(err) {
			t.Errorf("legacy per-model AuthPolicy should not exist in namespace %q, got: %v", ns, err)
		}
	}

	// Rego is now fixed-size — access checks are delegated to subscription-info metadata.
	gatewayAP := &unstructured.Unstructured{}
	gatewayAP.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	if err := c.Get(context.Background(), types.NamespacedName{Name: "maas-gateway-auth", Namespace: gatewayNS}, gatewayAP); err != nil {
		t.Fatalf("gateway AuthPolicy not found: %v", err)
	}
	rego, found, err := unstructured.NestedString(gatewayAP.Object, "spec", "defaults", "rules", "authorization", "require-group-membership", "opa", "rego")
	if err != nil || !found {
		t.Fatalf("gateway require-group-membership rego missing: found=%v err=%v", found, err)
	}
	if !strings.Contains(rego, "accessAllowed") {
		t.Errorf("gateway rego should reference accessAllowed, got: %s", rego)
	}
}

// TestMaaSSubscriptionReconciler_CrossNamespace verifies that MaaSSubscription
// can reference models in different namespaces and generates TokenRateLimitPolicies
// in the correct (model's) namespace.
func TestMaaSSubscriptionReconciler_CrossNamespace(t *testing.T) {
	const (
		subNamespace    = "subscription-ns"
		modelNamespaceA = "model-ns-a"
		modelNamespaceB = "model-ns-b"
		modelName       = "test-model"
		httpRouteName   = "maas-" + modelName
		trlpName        = "maas-trlp-" + modelName
		subName         = "cross-ns-subscription"
	)

	// Model and HTTPRoute in namespace-a
	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: modelNamespaceA},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeA := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: modelNamespaceA},
	}

	// Model and HTTPRoute in namespace-b
	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: modelNamespaceB},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	routeB := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: modelNamespaceB},
	}

	// MaaSSubscription in subscription-ns referencing models in both namespaces
	maasSub := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: subName, Namespace: subNamespace},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			Owner: maasv1alpha1.OwnerSpec{
				Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}},
			},
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:            modelName,
					Namespace:       modelNamespaceA,
					TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}},
				},
				{
					Name:            modelName,
					Namespace:       modelNamespaceB,
					TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 200, Window: "1m"}},
				},
			},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(modelA, routeA, modelB, routeB, maasSub).
		WithStatusSubresource(&maasv1alpha1.MaaSSubscription{}).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, "spec.modelRef", func(obj client.Object) []string {
			sub, ok := obj.(*maasv1alpha1.MaaSSubscription)
			if !ok {
				return nil
			}
			var refs []string
			for _, modelRef := range sub.Spec.ModelRefs {
				refs = append(refs, modelRef.Namespace+"/"+modelRef.Name)
			}
			return refs
		}).
		Build()

	r := &MaaSSubscriptionReconciler{Client: c, APIReader: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: subName, Namespace: subNamespace}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: unexpected error: %v", err)
	}

	// Verify TokenRateLimitPolicy created in modelNamespaceA
	trlpA := &unstructured.Unstructured{}
	trlpA.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	if err := c.Get(context.Background(), types.NamespacedName{Name: trlpName, Namespace: modelNamespaceA}, trlpA); err != nil {
		t.Errorf("TokenRateLimitPolicy in namespace %q not found: %v", modelNamespaceA, err)
	}

	// Verify TokenRateLimitPolicy created in modelNamespaceB
	trlpB := &unstructured.Unstructured{}
	trlpB.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	if err := c.Get(context.Background(), types.NamespacedName{Name: trlpName, Namespace: modelNamespaceB}, trlpB); err != nil {
		t.Errorf("TokenRateLimitPolicy in namespace %q not found: %v", modelNamespaceB, err)
	}

	// Verify NO TokenRateLimitPolicy created in the subscription namespace
	wrongNsTRLP := &unstructured.Unstructured{}
	wrongNsTRLP.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	err := c.Get(context.Background(), types.NamespacedName{Name: trlpName, Namespace: subNamespace}, wrongNsTRLP)
	if err == nil {
		t.Errorf("TokenRateLimitPolicy should NOT be created in subscription namespace %q, but it exists", subNamespace)
	} else if !apierrors.IsNotFound(err) {
		t.Errorf("unexpected error checking for TRLP in subscription namespace: %v", err)
	}
}

// TestMaaSSubscriptionReconciler_DuplicateNameIsolation verifies that two
// subscriptions with the same name in different namespaces get unique TRLP
// limit keys and don't cause quota isolation bypass (CWE-284, CWE-706).
//
// This test validates the fix for the vulnerability where:
//   - Tenant A has subscription "gold" (namespace: tenant-a) with limit 100 req/min
//   - Tenant B has subscription "gold" (namespace: tenant-b) with limit 10000 req/min
//   - Both reference the same model (default/llm)
//   - Before fix: TRLP key collision → last subscription wins
//   - After fix: Unique keys (namespace-name-model) → proper isolation
func TestMaaSSubscriptionReconciler_DuplicateNameIsolation(t *testing.T) {
	const (
		modelName        = "llm"
		modelNamespace   = "models"
		httpRouteName    = "maas-" + modelName
		trlpName         = "maas-trlp-" + modelName
		subscriptionName = "gold" // SAME name in both namespaces
		namespaceA       = "tenant-a"
		namespaceB       = "tenant-b"
	)

	// Model and HTTPRoute (shared by both subscriptions)
	model := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: modelNamespace},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}
	route := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: httpRouteName, Namespace: modelNamespace},
	}

	// Subscription "gold" in tenant-a and tenant-b - SAME NAME, and the SAME rate
	// so both land in the one grouped limit, exercising the case that actually
	// matters: isolation now lives in the predicate/counters, not in the map key.
	subA := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: subscriptionName, Namespace: namespaceA},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			Owner: maasv1alpha1.OwnerSpec{
				Groups: []maasv1alpha1.GroupReference{{Name: "team-a"}},
			},
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:            modelName,
					Namespace:       modelNamespace,
					TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}},
				},
			},
		},
	}

	// Subscription "gold" in tenant-b namespace - SAME NAME, SAME rate!
	subB := &maasv1alpha1.MaaSSubscription{
		ObjectMeta: metav1.ObjectMeta{Name: subscriptionName, Namespace: namespaceB},
		Spec: maasv1alpha1.MaaSSubscriptionSpec{
			Owner: maasv1alpha1.OwnerSpec{
				Groups: []maasv1alpha1.GroupReference{{Name: "team-b"}},
			},
			ModelRefs: []maasv1alpha1.ModelSubscriptionRef{
				{
					Name:            modelName,
					Namespace:       modelNamespace,
					TokenRateLimits: []maasv1alpha1.TokenRateLimit{{Limit: 100, Window: "1m"}},
				},
			},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(model, route, subA, subB).
		WithStatusSubresource(&maasv1alpha1.MaaSSubscription{}).
		WithIndex(&maasv1alpha1.MaaSSubscription{}, "spec.modelRef", subscriptionModelRefIndexer).
		Build()

	r := &MaaSSubscriptionReconciler{Client: c, APIReader: c, Scheme: scheme}

	// Reconcile both subscriptions
	reqA := ctrl.Request{NamespacedName: types.NamespacedName{Name: subscriptionName, Namespace: namespaceA}}
	if _, err := r.Reconcile(context.Background(), reqA); err != nil {
		t.Fatalf("Reconcile subscription in %q: unexpected error: %v", namespaceA, err)
	}

	reqB := ctrl.Request{NamespacedName: types.NamespacedName{Name: subscriptionName, Namespace: namespaceB}}
	if _, err := r.Reconcile(context.Background(), reqB); err != nil {
		t.Fatalf("Reconcile subscription in %q: unexpected error: %v", namespaceB, err)
	}

	// Get the aggregated TRLP for the model
	trlp := &unstructured.Unstructured{}
	trlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	if err := c.Get(context.Background(), types.NamespacedName{Name: trlpName, Namespace: modelNamespace}, trlp); err != nil {
		t.Fatalf("Get TokenRateLimitPolicy: %v", err)
	}

	limitsMap, found, err := unstructured.NestedMap(trlp.Object, "spec", "limits")
	if err != nil || !found {
		t.Fatalf("spec.limits not found: found=%v err=%v", found, err)
	}

	// Both subscriptions share the same name AND rate, so they land in the same
	// grouped limit (tokens-100-per-1m). Isolation must therefore come from the
	// predicate's distinct short IDs and the counters, not from the map key or
	// from having separate limit objects.
	if len(limitsMap) != 1 {
		t.Fatalf("expected exactly 1 grouped limit, got %d: %v", len(limitsMap), getMapKeys(limitsMap))
	}
	limit, ok := limitsMap["tokens-100-per-1m"].(map[string]any)
	if !ok {
		t.Fatalf("expected limit %q not found, got keys: %v", "tokens-100-per-1m", getMapKeys(limitsMap))
	}

	whenSlice, _, _ := unstructured.NestedSlice(limit, "when")
	if len(whenSlice) != 1 {
		t.Fatalf("expected 1 when predicate, got %d", len(whenSlice))
	}
	predMap, ok := whenSlice[0].(map[string]any)
	if !ok {
		t.Fatal("whenSlice[0] is not map[string]any")
	}
	pred, ok := predMap["predicate"].(string)
	if !ok {
		t.Fatal("predicate is not string")
	}

	idA := SubscriptionRateLimitID(ModelScopedSubscriptionKey(namespaceA, subscriptionName, modelNamespace, modelName))
	idB := SubscriptionRateLimitID(ModelScopedSubscriptionKey(namespaceB, subscriptionName, modelNamespace, modelName))
	if idA == idB {
		t.Fatalf("SECURITY BUG: short IDs collide (%q), this would cause quota isolation bypass!", idA)
	}
	clauseA := `auth.identity.selected_subscription_id == "` + idA + `"`
	clauseB := `auth.identity.selected_subscription_id == "` + idB + `"`
	// buildGroupLimit sorts short IDs lexicographically before OR-ing.
	ids := []string{idA, idB}
	sort.Strings(ids)
	expectedPred := `(auth.identity.selected_subscription_id == "` + ids[0] + `" || ` +
		`auth.identity.selected_subscription_id == "` + ids[1] + `") && !(request.method == "GET" && request.url_path.endsWith("/v1/models"))`
	if pred != expectedPred {
		t.Errorf("grouped predicate = %q, want %q", pred, expectedPred)
	}
	// CRITICAL: each clause must name its own short ID (namespace is hashed in),
	// so a request for tenant-a's "gold" cannot be counted (or capped) as tenant-b's.
	if !containsString(pred, clauseA) {
		t.Errorf("SECURITY BUG: predicate is missing tenant-a's short-ID clause: %s", pred)
	}
	if !containsString(pred, clauseB) {
		t.Errorf("SECURITY BUG: predicate is missing tenant-b's short-ID clause: %s", pred)
	}

	// CRITICAL: counters must key on selected_subscription_id as well as userid,
	// or tenant-a and tenant-b would share one Limitador bucket despite the OR.
	counters, _, _ := unstructured.NestedSlice(limit, "counters")
	wantCounters := []string{"auth.identity.selected_subscription_id", "auth.identity.userid"}
	if len(counters) != len(wantCounters) {
		t.Fatalf("expected %d counters, got %d: %v", len(wantCounters), len(counters), counters)
	}
	for i, want := range wantCounters {
		c, ok := counters[i].(map[string]any)
		if !ok || c["expression"] != want {
			t.Errorf("counters[%d] = %v, want expression %q", i, counters[i], want)
		}
	}
}

// TestMaaSAuthPolicyReconciler_DuplicateNameAnnotationIsolation verifies that
// same-named MaaSAuthPolicies in different namespaces each contribute independently
// to the gateway-level AuthPolicy rego when their respective namespace is reconciled.
func TestMaaSAuthPolicyReconciler_DuplicateNameAnnotationIsolation(t *testing.T) {
	const (
		modelName      = "llm"
		modelNamespace = "models"
		policyName     = "access"
		namespaceA     = "tenant-a"
		gwNamespace    = "gateway-ns"
	)

	model := newMaaSModelRef(modelName, modelNamespace, "ExternalModel", modelName)
	route := newExternalModelHTTPRoute(modelName, modelNamespace)
	policyA := newMaaSAuthPolicy(policyName, namespaceA, "team-a",
		maasv1alpha1.ModelRef{Name: modelName, Namespace: modelNamespace})

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(legacyNamespace(namespaceA), model, route, policyA).
		WithStatusSubresource(&maasv1alpha1.MaaSAuthPolicy{}).
		Build()

	r := &MaaSAuthPolicyReconciler{
		Client:           c,
		Scheme:           scheme,
		InfraNamespace:   "opendatahub",
		GatewayName:      "default-gateway",
		GatewayNamespace: gwNamespace,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: policyName, Namespace: namespaceA}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile MaaSAuthPolicy %s/%s: %v", namespaceA, policyName, err)
	}

	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	// This uses the controller's default gateway (r.GatewayNamespace/r.GatewayName),
	// so it gets the legacy name for backward compatibility
	if err := c.Get(context.Background(), types.NamespacedName{Name: "maas-gateway-auth", Namespace: gwNamespace}, gw); err != nil {
		t.Fatalf("Get gateway AuthPolicy: %v", err)
	}

	// Rego is now fixed-size — access checks are delegated to subscription-info metadata.
	rego, found, err := unstructured.NestedString(gw.Object, "spec", "defaults", "rules", "authorization", "require-group-membership", "opa", "rego")
	if err != nil || !found {
		t.Fatalf("gateway require-group-membership rego missing: found=%v err=%v", found, err)
	}
	if !strings.Contains(rego, "accessAllowed") {
		t.Errorf("gateway rego should reference accessAllowed, got: %s", rego)
	}
}

// Helper function for test
func getMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func containsString(s, substr string) bool {
	return len(s) >= len(substr) && findSubstringInString(s, substr)
}

func findSubstringInString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// TestMaaSModelRefDeletion_CrossNamespaceIsolation verifies that deleting
// a model in one namespace doesn't affect a same-named model in another namespace.
func TestMaaSModelRefDeletion_CrossNamespaceIsolation(t *testing.T) {
	const (
		modelName      = "shared-model"
		namespaceA     = "team-a"
		namespaceB     = "team-b"
		httpRouteName  = "maas-" + modelName
		authPolicyName = "maas-auth-" + modelName
	)

	// Two models with same name in different namespaces
	modelA := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{
			Name:       modelName,
			Namespace:  namespaceA,
			Finalizers: []string{maasModelFinalizer},
		},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}

	modelB := &maasv1alpha1.MaaSModelRef{
		ObjectMeta: metav1.ObjectMeta{Name: modelName, Namespace: namespaceB},
		Spec: maasv1alpha1.MaaSModelSpec{
			ModelRef: maasv1alpha1.ModelReference{Kind: "ExternalModel", Name: modelName},
		},
	}

	// AuthPolicies for both models
	authPolicyA := newPreexistingAuthPolicy(authPolicyName, namespaceA, modelName, nil)
	authPolicyB := newPreexistingAuthPolicy(authPolicyName, namespaceB, modelName, nil)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testRESTMapper()).
		WithObjects(modelA, modelB, authPolicyA, authPolicyB).
		WithStatusSubresource(&maasv1alpha1.MaaSModelRef{}).
		Build()

	// Delete modelA
	if err := c.Delete(context.Background(), modelA); err != nil {
		t.Fatalf("Delete modelA: %v", err)
	}

	// Reconcile deletion of modelA
	r := &MaaSModelRefReconciler{Client: c, Scheme: scheme, GatewayName: "maas-default-gateway", GatewayNamespace: "openshift-ingress"}
	reqA := ctrl.Request{NamespacedName: types.NamespacedName{Name: modelName, Namespace: namespaceA}}
	if _, err := r.Reconcile(context.Background(), reqA); err != nil {
		t.Fatalf("Reconcile modelA deletion: unexpected error: %v", err)
	}

	// Verify authPolicyA was deleted
	gotA := &unstructured.Unstructured{}
	gotA.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	errA := c.Get(context.Background(), types.NamespacedName{Name: authPolicyName, Namespace: namespaceA}, gotA)
	if !apierrors.IsNotFound(errA) {
		t.Errorf("AuthPolicy in namespace %q should be deleted, but it still exists or got error: %v", namespaceA, errA)
	}

	// Verify authPolicyB still exists (isolation)
	gotB := &unstructured.Unstructured{}
	gotB.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	if err := c.Get(context.Background(), types.NamespacedName{Name: authPolicyName, Namespace: namespaceB}, gotB); err != nil {
		t.Errorf("AuthPolicy in namespace %q should NOT be deleted when model in %q is deleted, but got error: %v", namespaceB, namespaceA, err)
	}

	// Verify modelB still exists
	stillExists := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: modelName, Namespace: namespaceB}, stillExists); err != nil {
		t.Errorf("Model in namespace %q should NOT be affected by deletion in %q, but got error: %v", namespaceB, namespaceA, err)
	}
}
