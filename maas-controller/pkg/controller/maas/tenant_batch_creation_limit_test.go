//nolint:testpackage
package maas

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

const batchTestTenantNamespace = "models-as-a-service"

func batchTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := tenantTestScheme(t)
	utilruntime.Must(gatewayapiv1.Install(s))
	return s
}

func pathMatch(matchType gatewayapiv1.PathMatchType, value string) gatewayapiv1.HTTPRouteMatch {
	return gatewayapiv1.HTTPRouteMatch{Path: &gatewayapiv1.HTTPPathMatch{Type: &matchType, Value: &value}}
}

// batchTestRoute is an HTTPRoute attached to the test tenant Gateway from another namespace.
func batchTestRoute(namespace, name string, matches ...gatewayapiv1.HTTPRouteMatch) *gatewayapiv1.HTTPRoute {
	return &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: gatewayapiv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{ParentRefs: []gatewayapiv1.ParentReference{{
				Name:      gatewayapiv1.ObjectName(testTenantGatewayName),
				Namespace: ptr.To(gatewayapiv1.Namespace(testTenantGatewayNamespace)),
			}}},
			Rules: []gatewayapiv1.HTTPRouteRule{{Matches: matches}},
		},
	}
}

// batchGatewayRoute has the matches of the route llm-d-batch-gateway-operator creates.
func batchGatewayRoute(namespace, name string) *gatewayapiv1.HTTPRoute {
	return batchTestRoute(namespace, name,
		pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches"),
		pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/files"))
}

func TestRouteServesBatchJobs(t *testing.T) {
	get := gatewayapiv1.HTTPMethodGet
	post := gatewayapiv1.HTTPMethodPost
	withMethod := func(match gatewayapiv1.HTTPRouteMatch, method *gatewayapiv1.HTTPMethod) gatewayapiv1.HTTPRouteMatch {
		match.Method = method
		return match
	}
	cases := []struct {
		name    string
		matches []gatewayapiv1.HTTPRouteMatch
		want    bool
	}{
		{"the batch-gateway route", batchGatewayRoute("ns", "r").Spec.Rules[0].Matches, true},
		{"exact /v1/batches", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchExact, "/v1/batches")}, true},
		{"prefix with a trailing slash", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches/")}, true},
		{"a wider prefix", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1")}, true},
		{"the root prefix", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/")}, true},
		{"a match without a path", []gatewayapiv1.HTTPRouteMatch{{}}, true},
		{"a rule without matches", nil, true},
		{"a regular expression that takes the path", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchRegularExpression, "/v1/(batches|files)(/.*)?")}, true},
		{"POST only", []gatewayapiv1.HTTPRouteMatch{withMethod(pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches"), &post)}, true},
		// The prefix match is by path element, so these are other paths.
		{"a path that only shares the prefix", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batch")}, false},
		{"a longer path", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches/batch_abc")}, false},
		{"exact on another path", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchExact, "/v1/batches/")}, false},
		// A route for /v1/files alone may be another Files API, such as the AI gateway's.
		{"files only", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/files")}, false},
		{"a model route", []gatewayapiv1.HTTPRouteMatch{
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a"),
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/chat/completions"),
		}, false},
		{"the maas-api route", []gatewayapiv1.HTTPRouteMatch{
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/models"),
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/maas-api/v1"),
		}, false},
		{"GET only", []gatewayapiv1.HTTPRouteMatch{withMethod(pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches"), &get)}, false},
		{"a regular expression for another path", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchRegularExpression, "/v1/batches/.+")}, false},
		{"an invalid regular expression", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchRegularExpression, "/v1/batches(")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(routeServesBatchJobs(batchTestRoute("ns", "route", tc.matches...))).To(Equal(tc.want))
		})
	}
}

func batchTestTenant(rate *maasv1alpha1.BatchCreationRateLimit) *maasv1alpha1.MaasTenantConfig {
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: batchTestTenantNamespace},
	}
	if rate != nil {
		tenant.Spec.Batch = &maasv1alpha1.TenantBatchConfig{CreationRateLimit: rate}
	}
	return tenant
}

// batchTestPolicy is a batch creation limit policy as an earlier reconcile of the tenant
// in tenantNamespace left it.
func batchTestPolicy(namespace, name, tenantNamespace string) *unstructured.Unstructured {
	policy := tenantTestUnstructured(tenantreconcile.GVKRateLimitPolicy, namespace, name)
	policy.SetLabels(map[string]string{
		labelComponent:                       batchCreationLimitComponent,
		tenantreconcile.LabelTenantNamespace: tenantNamespace,
	})
	return policy
}

func batchLimitPolicies(g Gomega, c client.Client) map[types.NamespacedName]unstructured.Unstructured {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(tenantreconcile.GVKRateLimitPolicy.GroupVersion().WithKind("RateLimitPolicyList"))
	g.Expect(c.List(context.Background(), list)).To(Succeed())
	policies := map[types.NamespacedName]unstructured.Unstructured{}
	for _, policy := range list.Items {
		policies[client.ObjectKeyFromObject(&policy)] = policy
	}
	return policies
}

func TestEnsureBatchCreationLimits(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	gateway := maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: testTenantGatewayName}
	mcfg := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: "config-uid"}}

	otherGateway := batchGatewayRoute("other-batch", "batch-gateway-apiserver")
	otherGateway.Spec.ParentRefs[0].Name = "another-gateway"
	// A parentRef without a namespace names a Gateway in the route's own namespace.
	sameNamespaceGateway := batchGatewayRoute(testTenantGatewayNamespace, "local-batch")
	sameNamespaceGateway.Spec.ParentRefs[0].Namespace = nil

	cl := fake.NewClientBuilder().WithScheme(batchTestScheme(t)).WithObjects(
		batchGatewayRoute("batch-api", "batch-gateway-apiserver"),
		sameNamespaceGateway,
		otherGateway,
		batchTestRoute("llm", "model-a", pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a")),
		batchTestRoute("files", "files-api", pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/files")),
		// The route of this policy is gone, and this tenant created the policy.
		batchTestPolicy("old-batch", batchCreationLimitPolicyPrefix+"removed", batchTestTenantNamespace),
		// Another tenant's policy.
		batchTestPolicy("redteam-batch", batchCreationLimitPolicyPrefix+"batch", "ai-tenant-redteam"),
	).Build()
	r := &TenantReconciler{Client: cl, Scheme: cl.Scheme(), TenantNamespace: batchTestTenantNamespace}

	// when
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), batchTestTenant(nil), gateway, mcfg)).To(Succeed())

	// then: one policy per Batch API route on the tenant Gateway, and the other tenant's.
	policies := batchLimitPolicies(g, cl)
	batchPolicy := types.NamespacedName{Namespace: "batch-api", Name: "maas-batch-limit-batch-gateway-apiserver"}
	g.Expect(policies).To(HaveLen(3))
	g.Expect(policies).To(HaveKey(batchPolicy))
	g.Expect(policies).To(HaveKey(types.NamespacedName{Namespace: testTenantGatewayNamespace, Name: "maas-batch-limit-local-batch"}))
	g.Expect(policies).To(HaveKey(types.NamespacedName{Namespace: "redteam-batch", Name: "maas-batch-limit-batch"}))

	policy := policies[batchPolicy]
	g.Expect(policy.Object["spec"]).To(Equal(map[string]any{
		"targetRef": map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": "batch-gateway-apiserver"},
		"limits": map[string]any{"creation-per-user": map[string]any{
			"when":     []any{map[string]any{"predicate": celBatchCreationRequest}},
			"rates":    []any{map[string]any{"limit": int64(20), "window": "1m"}},
			"counters": []any{map[string]any{"expression": "auth.identity.userid"}},
		}},
	}))
	g.Expect(policy.GetLabels()).To(HaveKeyWithValue(tenantreconcile.LabelTenantNamespace, batchTestTenantNamespace))
	g.Expect(policy.GetOwnerReferences()).To(HaveLen(1))
	g.Expect(policy.GetOwnerReferences()[0].UID).To(Equal(mcfg.UID))

	// when the admin sets a limit
	tenant := batchTestTenant(&maasv1alpha1.BatchCreationRateLimit{Limit: 300, Window: "1h"})
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), tenant, gateway, mcfg)).To(Succeed())

	// then
	policy = batchLimitPolicies(g, cl)[batchPolicy]
	rates, _, err := unstructured.NestedSlice(policy.Object, "spec", "limits", batchCreationLimitName, "rates")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(rates).To(Equal([]any{map[string]any{"limit": int64(300), "window": "1h"}}))

	// when the tenant is deleted
	g.Expect(r.deleteBatchCreationLimits(ctx, logr.Discard(), tenant, nil)).To(Succeed())

	// then only the other tenant's policy is left
	policies = batchLimitPolicies(g, cl)
	g.Expect(policies).To(HaveLen(1))
	g.Expect(policies).To(HaveKey(types.NamespacedName{Namespace: "redteam-batch", Name: "maas-batch-limit-batch"}))
}

// A route attached to the Gateways of two tenants gets one policy from each. A policy
// both tenants wrote would change hands on every reconcile.
func TestEnsureBatchCreationLimitsOnRouteSharedByTenants(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	mcfg := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: "config-uid"}}
	redteamGateway := maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: "redteam-gateway"}
	redteam := batchTestTenant(&maasv1alpha1.BatchCreationRateLimit{Limit: 5, Window: "1m"})
	redteam.Namespace = "ai-tenant-redteam"
	redteam.Labels = map[string]string{tenantreconcile.LabelManagedByAITenant: "true", tenantreconcile.LabelTenantName: "redteam"}

	route := batchGatewayRoute("batch-api", "shared")
	secondParent := route.Spec.ParentRefs[0]
	secondParent.Name = gatewayapiv1.ObjectName(redteamGateway.Name)
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, secondParent)
	cl := fake.NewClientBuilder().WithScheme(batchTestScheme(t)).WithObjects(route).Build()
	r := &TenantReconciler{Client: cl, Scheme: cl.Scheme(), TenantNamespace: batchTestTenantNamespace}

	// when
	defaultGateway := maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: testTenantGatewayName}
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), batchTestTenant(nil), defaultGateway, mcfg)).To(Succeed())
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), redteam, redteamGateway, mcfg)).To(Succeed())

	// then
	policies := batchLimitPolicies(g, cl)
	g.Expect(policies).To(HaveLen(2))
	for name, tenantNamespace := range map[string]string{
		"maas-batch-limit-shared":         batchTestTenantNamespace,
		"maas-batch-limit-shared-redteam": "ai-tenant-redteam",
	} {
		policy, found := policies[types.NamespacedName{Namespace: "batch-api", Name: name}]
		g.Expect(found).To(BeTrue(), name)
		g.Expect(policy.GetLabels()).To(HaveKeyWithValue(tenantreconcile.LabelTenantNamespace, tenantNamespace))
	}

	// when one tenant goes, the other keeps its policy
	g.Expect(r.deleteBatchCreationLimits(ctx, logr.Discard(), redteam, nil)).To(Succeed())
	g.Expect(batchLimitPolicies(g, cl)).To(HaveKey(types.NamespacedName{Namespace: "batch-api", Name: "maas-batch-limit-shared"}))
	g.Expect(batchLimitPolicies(g, cl)).To(HaveLen(1))
}

func TestMapHTTPRouteToMaasTenantConfigs(t *testing.T) {
	g := NewWithT(t)
	redteam := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Name: "redteam", Namespace: tenantreconcile.DefaultAITenantNamespace},
		Status: maasv1alpha1.AITenantStatus{
			GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: "redteam-gateway"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(batchTestScheme(t)).WithObjects(redteam).WithStatusSubresource(redteam).Build()
	r := &TenantReconciler{
		Client: cl, TenantNamespace: batchTestTenantNamespace,
		GatewayName: testTenantGatewayName, GatewayNamespace: testTenantGatewayNamespace,
	}
	tenantRequest := func(namespace string) reconcile.Request {
		return reconcile.Request{NamespacedName: types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: namespace}}
	}

	// A route on the default Gateway and on a tenant Gateway, the second one twice.
	route := batchGatewayRoute("batch-api", "batch-gateway-apiserver")
	tenantGateway := route.Spec.ParentRefs[0]
	tenantGateway.Name = "redteam-gateway"
	service := gatewayapiv1.ParentReference{Kind: ptr.To(gatewayapiv1.Kind("Service")), Name: "mesh"}
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, tenantGateway, tenantGateway, service)

	g.Expect(r.mapHTTPRouteToMaasTenantConfigs(context.Background(), route)).To(ConsistOf(
		tenantRequest(batchTestTenantNamespace),
		tenantRequest(tenantreconcile.TenantNamespaceForAITenant("redteam", batchTestTenantNamespace)),
	))
}

func TestBatchRouteChanged(t *testing.T) {
	g := NewWithT(t)
	changed := batchRouteChanged()
	batch := batchGatewayRoute("batch-api", "batch-gateway-apiserver")
	model := batchTestRoute("llm", "model-a", pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a"))
	edited := func(route *gatewayapiv1.HTTPRoute) *gatewayapiv1.HTTPRoute {
		route = route.DeepCopy()
		route.Generation++
		return route
	}

	g.Expect(changed.Create(event.CreateEvent{Object: batch})).To(BeTrue())
	g.Expect(changed.Create(event.CreateEvent{Object: model})).To(BeFalse())
	g.Expect(changed.Delete(event.DeleteEvent{Object: batch})).To(BeTrue())
	g.Expect(changed.Delete(event.DeleteEvent{Object: model})).To(BeFalse())
	// A status update keeps the generation.
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: batch, ObjectNew: batch.DeepCopy()})).To(BeFalse())
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: batch, ObjectNew: edited(batch)})).To(BeTrue())
	// A route that stops or starts serving the Batch API.
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: batch, ObjectNew: edited(model)})).To(BeTrue())
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: model, ObjectNew: edited(batch)})).To(BeTrue())
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: model, ObjectNew: edited(model)})).To(BeFalse())
}
