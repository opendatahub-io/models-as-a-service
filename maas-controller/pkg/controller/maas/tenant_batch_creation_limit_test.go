//nolint:testpackage
package maas

import (
	"context"
	"errors"
	"strings"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

const batchTestTenantNamespace = "models-as-a-service"

// batchPolicyName is the name of the test tenant's policy for a route.
func batchPolicyName(routeName string) string {
	return batchCreationLimitPolicyName(batchTestTenantNamespace, routeName)
}

func batchTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := tenantTestScheme(t)
	utilruntime.Must(gatewayapiv1.Install(s))
	return s
}

func pathMatch(matchType gatewayapiv1.PathMatchType, value string) gatewayapiv1.HTTPRouteMatch {
	return gatewayapiv1.HTTPRouteMatch{Path: &gatewayapiv1.HTTPPathMatch{Type: &matchType, Value: &value}}
}

// modelHeaderMatch is the match ExternalModel routes have for body-based routing: the
// model header alone, with no path.
func modelHeaderMatch() gatewayapiv1.HTTPRouteMatch {
	return gatewayapiv1.HTTPRouteMatch{Headers: []gatewayapiv1.HTTPHeaderMatch{{Name: "X-Gateway-Model-Name", Value: "llm/model-a"}}}
}

func withModelHeader(match gatewayapiv1.HTTPRouteMatch) gatewayapiv1.HTTPRouteMatch {
	match.Headers = modelHeaderMatch().Headers
	return match
}

func gatewayParentRef(name string) gatewayapiv1.ParentReference {
	return gatewayapiv1.ParentReference{
		Name:      gatewayapiv1.ObjectName(name),
		Namespace: ptr.To(gatewayapiv1.Namespace(testTenantGatewayNamespace)),
	}
}

// batchTestRoute is an HTTPRoute the test tenant Gateway accepted, in another namespace.
func batchTestRoute(namespace, name string, matches ...gatewayapiv1.HTTPRouteMatch) *gatewayapiv1.HTTPRoute {
	route := &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: gatewayapiv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{ParentRefs: []gatewayapiv1.ParentReference{gatewayParentRef(testTenantGatewayName)}},
			Rules:           []gatewayapiv1.HTTPRouteRule{{Matches: matches}},
		},
	}
	setRouteAccepted(route, metav1.ConditionTrue)
	return route
}

// setRouteAccepted reports the Accepted condition for every parent of the route.
func setRouteAccepted(route *gatewayapiv1.HTTPRoute, status metav1.ConditionStatus) {
	route.Status.Parents = nil
	for _, parentRef := range route.Spec.ParentRefs {
		route.Status.Parents = append(route.Status.Parents, gatewayapiv1.RouteParentStatus{
			ParentRef:      parentRef,
			ControllerName: "openshift.io/gateway-controller/v1",
			Conditions: []metav1.Condition{{
				Type: string(gatewayapiv1.RouteConditionAccepted), Status: status, Reason: "Test", LastTransitionTime: metav1.Now(),
			}},
		})
	}
}

// batchGatewayRoute has the matches of the route llm-d-batch-gateway-operator creates.
func batchGatewayRoute(namespace, name string) *gatewayapiv1.HTTPRoute {
	return batchTestRoute(namespace, name,
		pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches"),
		pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/files"))
}

func TestIsBatchRoute(t *testing.T) {
	get := gatewayapiv1.HTTPMethodGet
	post := gatewayapiv1.HTTPMethodPost
	withMethod := func(match gatewayapiv1.HTTPRouteMatch, method *gatewayapiv1.HTTPMethod) gatewayapiv1.HTTPRouteMatch {
		match.Method = method
		return match
	}
	batches := "/v1/batches"
	cases := []struct {
		name    string
		matches []gatewayapiv1.HTTPRouteMatch
		want    bool
	}{
		{"the batch-gateway route", batchGatewayRoute("ns", "r").Spec.Rules[0].Matches, true},
		{"exact /v1/batches", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchExact, "/v1/batches")}, true},
		// Gateway API: a PathPrefix match ignores a trailing slash.
		{"prefix with a trailing slash", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches/")}, true},
		{"a path without a type is a prefix", []gatewayapiv1.HTTPRouteMatch{{Path: &gatewayapiv1.HTTPPathMatch{Value: &batches}}}, true},
		{"POST only", []gatewayapiv1.HTTPRouteMatch{withMethod(pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches"), &post)}, true},
		{"with a header condition", []gatewayapiv1.HTTPRouteMatch{withModelHeader(pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches"))}, true},

		// The model routes of the platform: each has a rule on the model header alone
		// that takes any path, written with PathPrefix "/" or with no path at all.
		{"an LLMInferenceService route", []gatewayapiv1.HTTPRouteMatch{
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a/v1/chat/completions"),
			withModelHeader(pathMatch(gatewayapiv1.PathMatchExact, "/v1/chat/completions")),
			withModelHeader(pathMatch(gatewayapiv1.PathMatchPathPrefix, "/")),
		}, false},
		{"an ExternalModel route", []gatewayapiv1.HTTPRouteMatch{
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a"),
			modelHeaderMatch(),
		}, false},
		{"a match without a path", []gatewayapiv1.HTTPRouteMatch{{}}, false},
		{"a rule without matches", nil, false},
		{"the root prefix", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/")}, false},
		{"a wider prefix", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1")}, false},
		{"a path that only shares the prefix", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batchesx")}, false},
		{"a longer path", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches/batch_abc")}, false},
		// An Exact match keeps the trailing slash.
		{"exact with a trailing slash", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchExact, "/v1/batches/")}, false},
		// A route for /v1/files alone may be another Files API, such as the AI gateway's.
		{"files only", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/files")}, false},
		{"the maas-api route", []gatewayapiv1.HTTPRouteMatch{
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/models"),
			pathMatch(gatewayapiv1.PathMatchPathPrefix, "/maas-api/v1"),
		}, false},
		{"GET only", []gatewayapiv1.HTTPRouteMatch{withMethod(pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/batches"), &get)}, false},
		{"a regular expression", []gatewayapiv1.HTTPRouteMatch{pathMatch(gatewayapiv1.PathMatchRegularExpression, "/v1/batches")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(isBatchRoute(batchTestRoute("ns", "route", tc.matches...))).To(Equal(tc.want))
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

var (
	batchTestGateway = maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: testTenantGatewayName}
	batchTestConfig  = &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: "config-uid"}}
)

func TestEnsureBatchCreationLimits(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	otherGateway := batchGatewayRoute("other-batch", "batch-gateway-apiserver")
	otherGateway.Spec.ParentRefs[0].Name = "another-gateway"
	setRouteAccepted(otherGateway, metav1.ConditionTrue)
	// A parentRef without a namespace names a Gateway in the route's own namespace.
	sameNamespaceGateway := batchGatewayRoute(testTenantGatewayNamespace, "local-batch")
	sameNamespaceGateway.Spec.ParentRefs[0].Namespace = nil
	setRouteAccepted(sameNamespaceGateway, metav1.ConditionTrue)
	// The Gateway's allowedRoutes do not admit this namespace.
	rejected := batchGatewayRoute("uninvited", "batch-gateway-apiserver")
	setRouteAccepted(rejected, metav1.ConditionFalse)
	undecided := batchGatewayRoute("new-batch", "batch-gateway-apiserver")
	undecided.Status.Parents = nil

	cl := fake.NewClientBuilder().WithScheme(batchTestScheme(t)).WithObjects(
		batchGatewayRoute("batch-api", "batch-gateway-apiserver"),
		sameNamespaceGateway,
		otherGateway,
		rejected,
		undecided,
		batchTestRoute("llm", "model-a", pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a"), modelHeaderMatch()),
		batchTestRoute("files", "files-api", pathMatch(gatewayapiv1.PathMatchPathPrefix, "/v1/files")),
		// The route of this policy is gone, and this tenant created the policy.
		batchTestPolicy("old-batch", batchCreationLimitPolicyPrefix+"removed", batchTestTenantNamespace),
		// Another tenant's policy.
		batchTestPolicy("redteam-batch", batchCreationLimitPolicyPrefix+"batch", "ai-tenant-redteam"),
	).Build()
	r := &TenantReconciler{Client: cl, Scheme: cl.Scheme(), TenantNamespace: batchTestTenantNamespace}

	// when
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), batchTestTenant(nil), batchTestGateway, batchTestConfig)).To(BeEmpty())

	// then: one policy per Batch API route the tenant Gateway accepted, and the other tenant's.
	policies := batchLimitPolicies(g, cl)
	batchPolicy := types.NamespacedName{Namespace: "batch-api", Name: batchPolicyName("batch-gateway-apiserver")}
	g.Expect(policies).To(HaveLen(3))
	g.Expect(policies).To(HaveKey(batchPolicy))
	g.Expect(policies).To(HaveKey(types.NamespacedName{Namespace: testTenantGatewayNamespace, Name: batchPolicyName("local-batch")}))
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
	g.Expect(policy.GetOwnerReferences()[0].UID).To(Equal(batchTestConfig.UID))

	// when the admin sets a limit
	tenant := batchTestTenant(&maasv1alpha1.BatchCreationRateLimit{Limit: 300, Window: "1h"})
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), tenant, batchTestGateway, batchTestConfig)).To(BeEmpty())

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

// The routes live in namespaces the tenant does not control. One that cannot take its
// policy, here a namespace that refuses it, costs the other routes nothing and comes back
// as a warning, not as an error that would stop the tenant reconcile.
func TestEnsureBatchCreationLimitsSurvivesAFailingRoute(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	refuseNamespace := interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if u, ok := obj.(interface{ GetNamespace() string }); ok && u.GetNamespace() == "locked" {
				return errors.New("namespace locked refuses the policy")
			}
			return c.Apply(ctx, obj, opts...)
		},
	}
	cl := fake.NewClientBuilder().WithScheme(batchTestScheme(t)).WithInterceptorFuncs(refuseNamespace).WithObjects(
		batchGatewayRoute("batch-api", "batch-gateway-apiserver"),
		batchGatewayRoute("locked", "batch-gateway-apiserver"),
		// An earlier reconcile applied the failing route's policy, and one for a route that is gone.
		batchTestPolicy("locked", batchPolicyName("batch-gateway-apiserver"), batchTestTenantNamespace),
		batchTestPolicy("old-batch", batchCreationLimitPolicyPrefix+"removed", batchTestTenantNamespace),
	).Build()
	r := &TenantReconciler{Client: cl, Scheme: cl.Scheme(), TenantNamespace: batchTestTenantNamespace}

	// when
	warning := r.ensureBatchCreationLimits(ctx, logr.Discard(), batchTestTenant(nil), batchTestGateway, batchTestConfig)

	// then
	g.Expect(warning).To(HavePrefix("batch creation limit not applied: "))
	g.Expect(warning).To(ContainSubstring("namespace locked refuses the policy"))
	policies := batchLimitPolicies(g, cl)
	g.Expect(policies).To(HaveLen(2))
	g.Expect(policies).To(HaveKey(types.NamespacedName{Namespace: "batch-api", Name: batchPolicyName("batch-gateway-apiserver")}))
	// The policy that could not be re-applied is still wanted, so it stays.
	g.Expect(policies).To(HaveKey(types.NamespacedName{Namespace: "locked", Name: batchPolicyName("batch-gateway-apiserver")}))
}

// A route attached to the Gateways of two tenants gets one policy from each. A policy
// both tenants wrote would change hands on every reconcile.
func TestEnsureBatchCreationLimitsOnRouteSharedByTenants(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	redteamGateway := maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: "redteam-gateway"}
	redteamAITenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Name: "redteam", Namespace: tenantreconcile.DefaultAITenantNamespace},
		Status:     maasv1alpha1.AITenantStatus{GatewayRef: redteamGateway},
	}
	defaultTenant := batchTestTenant(nil)
	redteam := batchTestTenant(&maasv1alpha1.BatchCreationRateLimit{Limit: 5, Window: "1m"})
	redteam.Namespace = tenantreconcile.TenantNamespaceForAITenant("redteam", batchTestTenantNamespace)
	redteam.Labels = map[string]string{tenantreconcile.LabelManagedByAITenant: "true", tenantreconcile.LabelTenantName: "redteam"}

	route := batchGatewayRoute("batch-api", "shared")
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, gatewayParentRef(redteamGateway.Name))
	setRouteAccepted(route, metav1.ConditionTrue)
	cl := fake.NewClientBuilder().WithScheme(batchTestScheme(t)).
		WithObjects(route, redteamAITenant, defaultTenant, redteam).WithStatusSubresource(redteamAITenant).Build()
	r := &TenantReconciler{
		Client: cl, Scheme: cl.Scheme(), TenantNamespace: batchTestTenantNamespace,
		GatewayName: testTenantGatewayName, GatewayNamespace: testTenantGatewayNamespace,
	}

	// when the two tenants set different limits
	defaultWarning := r.ensureBatchCreationLimits(ctx, logr.Discard(), defaultTenant, batchTestGateway, batchTestConfig)
	redteamWarning := r.ensureBatchCreationLimits(ctx, logr.Discard(), redteam, redteamGateway, batchTestConfig)

	// then each tenant names the route and the other tenant, and both keep their policy
	g.Expect(defaultWarning).To(HavePrefix("batch creation limit not applied: HTTPRoute batch-api/shared is shared with tenant " + redteam.Namespace))
	g.Expect(redteamWarning).To(HavePrefix("batch creation limit not applied: HTTPRoute batch-api/shared is shared with tenant " + batchTestTenantNamespace))
	policies := batchLimitPolicies(g, cl)
	g.Expect(policies).To(HaveLen(2))
	for _, tenantNamespace := range []string{batchTestTenantNamespace, redteam.Namespace} {
		name := batchCreationLimitPolicyName(tenantNamespace, "shared")
		policy, found := policies[types.NamespacedName{Namespace: "batch-api", Name: name}]
		g.Expect(found).To(BeTrue(), name)
		g.Expect(policy.GetLabels()).To(HaveKeyWithValue(tenantreconcile.LabelTenantNamespace, tenantNamespace))
	}

	// when the tenants set the same limit, written in another unit
	redteam.Spec.Batch.CreationRateLimit = &maasv1alpha1.BatchCreationRateLimit{Limit: defaultBatchCreationLimit, Window: "60s"}
	g.Expect(cl.Update(ctx, redteam)).To(Succeed())

	// then the shared route is no warning
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), defaultTenant, batchTestGateway, batchTestConfig)).To(BeEmpty())
	g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), redteam, redteamGateway, batchTestConfig)).To(BeEmpty())
	g.Expect(batchLimitPolicies(g, cl)).To(HaveLen(2))

	// when one tenant goes, the other keeps its policy
	g.Expect(r.deleteBatchCreationLimits(ctx, logr.Discard(), redteam, nil)).To(Succeed())
	g.Expect(batchLimitPolicies(g, cl)).To(HaveKey(types.NamespacedName{Namespace: "batch-api", Name: batchPolicyName("shared")}))
	g.Expect(batchLimitPolicies(g, cl)).To(HaveLen(1))
}

// A tenant whose Gateway did not accept the shared route, or that has no MaasTenantConfig,
// attaches no policy to it, so its limit is no conflict.
func TestEnsureBatchCreationLimitsIgnoresTenantsWithoutAPolicyOnTheRoute(t *testing.T) {
	ctx := context.Background()
	redteamGateway := maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: "redteam-gateway"}
	redteamAITenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Name: "redteam", Namespace: tenantreconcile.DefaultAITenantNamespace},
		Status:     maasv1alpha1.AITenantStatus{GatewayRef: redteamGateway},
	}
	redteam := batchTestTenant(&maasv1alpha1.BatchCreationRateLimit{Limit: 5, Window: "1m"})
	redteam.Namespace = tenantreconcile.TenantNamespaceForAITenant("redteam", batchTestTenantNamespace)
	sharedRoute := func() *gatewayapiv1.HTTPRoute {
		route := batchGatewayRoute("batch-api", "shared")
		route.Spec.ParentRefs = append(route.Spec.ParentRefs, gatewayParentRef(redteamGateway.Name))
		setRouteAccepted(route, metav1.ConditionTrue)
		return route
	}
	notAccepted := sharedRoute()
	notAccepted.Status.Parents[1].Conditions[0].Status = metav1.ConditionFalse

	for name, objects := range map[string][]client.Object{
		"the other Gateway did not accept the route": {notAccepted, redteamAITenant, redteam},
		"the other tenant has no MaasTenantConfig":   {sharedRoute(), redteamAITenant},
	} {
		g := NewWithT(t)
		cl := fake.NewClientBuilder().WithScheme(batchTestScheme(t)).
			WithObjects(objects...).WithStatusSubresource(redteamAITenant).Build()
		r := &TenantReconciler{
			Client: cl, Scheme: cl.Scheme(), TenantNamespace: batchTestTenantNamespace,
			GatewayName: testTenantGatewayName, GatewayNamespace: testTenantGatewayNamespace,
		}

		g.Expect(r.ensureBatchCreationLimits(ctx, logr.Discard(), batchTestTenant(nil), batchTestGateway, batchTestConfig)).To(BeEmpty(), name)
		g.Expect(batchLimitPolicies(g, cl)).To(HaveLen(1), name)
	}
}

func TestSameBatchCreationRate(t *testing.T) {
	g := NewWithT(t)
	rate := func(limit int32, window string) maasv1alpha1.BatchCreationRateLimit {
		return maasv1alpha1.BatchCreationRateLimit{Limit: limit, Window: window}
	}
	g.Expect(sameBatchCreationRate(rate(20, "1m"), rate(20, "1m"))).To(BeTrue())
	g.Expect(sameBatchCreationRate(rate(20, "1m"), rate(20, "60s"))).To(BeTrue())
	g.Expect(sameBatchCreationRate(rate(20, "24h"), rate(20, "1440m"))).To(BeTrue())
	g.Expect(sameBatchCreationRate(rate(20, "1m"), rate(5, "1m"))).To(BeFalse())
	g.Expect(sameBatchCreationRate(rate(20, "1m"), rate(20, "1h"))).To(BeFalse())
}

func TestBatchCreationLimitPolicyName(t *testing.T) {
	g := NewWithT(t)
	name := batchCreationLimitPolicyName

	// A name that changed between two builds would leave the old policy behind until the
	// next reconcile, so the name is fixed here.
	g.Expect(name("models-as-a-service", "batch-gateway-apiserver")).To(Equal("maas-batch-limit-batch-gateway-apiserver-983eb0b5"))

	// One route on the Gateways of two tenants: a policy each.
	g.Expect(name("models-as-a-service", "batch")).NotTo(Equal(name("ai-tenant-redteam", "batch")))
	// Two routes in one namespace whose names differ by a tenant's name. With the tenant
	// name as the suffix both policies would be "maas-batch-limit-batch-redteam".
	g.Expect(name("models-as-a-service", "batch-redteam")).NotTo(Equal(name("ai-tenant-redteam", "batch")))

	// The longest route name still gives a valid object name, one per tenant.
	long := strings.Repeat("a", 253)
	g.Expect(len(name("models-as-a-service", long))).To(BeNumerically("<=", 253))
	g.Expect(name("models-as-a-service", long)).NotTo(Equal(name("ai-tenant-redteam", long)))
	g.Expect(name("models-as-a-service", long)).NotTo(Equal(name("models-as-a-service", long[:252]+"b")))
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
	tenantGateway := gatewayParentRef("redteam-gateway")
	service := gatewayapiv1.ParentReference{Kind: ptr.To(gatewayapiv1.Kind("Service")), Name: "mesh"}
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, tenantGateway, tenantGateway, service)

	g.Expect(r.mapHTTPRouteToMaasTenantConfigs(context.Background(), route)).To(ConsistOf(
		tenantRequest(batchTestTenantNamespace),
		tenantRequest(tenantreconcile.TenantNamespaceForAITenant("redteam", batchTestTenantNamespace)),
	))

	// A route moved from the default Gateway to the tenant Gateway. Its status names the
	// default Gateway until that Gateway's controller removes the entry; the default
	// tenant deletes its policy on that update, so it has to receive it.
	moved := batchGatewayRoute("batch-api", "batch-gateway-apiserver")
	moved.Spec.ParentRefs = []gatewayapiv1.ParentReference{tenantGateway}
	g.Expect(r.mapHTTPRouteToMaasTenantConfigs(context.Background(), moved)).To(ConsistOf(
		tenantRequest(batchTestTenantNamespace),
		tenantRequest(tenantreconcile.TenantNamespaceForAITenant("redteam", batchTestTenantNamespace)),
	))

	// A route on no Gateway at all maps to no tenant.
	detached := batchGatewayRoute("batch-api", "batch-gateway-apiserver")
	detached.Spec.ParentRefs, detached.Status.Parents = nil, nil
	g.Expect(r.mapHTTPRouteToMaasTenantConfigs(context.Background(), detached)).To(BeEmpty())
}

func TestBatchRouteChanged(t *testing.T) {
	g := NewWithT(t)
	changed := batchRouteChanged()
	batch := batchGatewayRoute("batch-api", "batch-gateway-apiserver")
	model := batchTestRoute("llm", "model-a", pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a"), modelHeaderMatch())
	edited := func(route *gatewayapiv1.HTTPRoute) *gatewayapiv1.HTTPRoute {
		route = route.DeepCopy()
		route.Generation++
		return route
	}

	g.Expect(changed.Create(event.CreateEvent{Object: batch})).To(BeTrue())
	g.Expect(changed.Create(event.CreateEvent{Object: model})).To(BeFalse())
	g.Expect(changed.Delete(event.DeleteEvent{Object: batch})).To(BeTrue())
	g.Expect(changed.Delete(event.DeleteEvent{Object: model})).To(BeFalse())
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: batch, ObjectNew: edited(batch)})).To(BeTrue())
	// A route that stops or starts being a Batch API route.
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: batch, ObjectNew: edited(model)})).To(BeTrue())
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: model, ObjectNew: edited(batch)})).To(BeTrue())
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: model, ObjectNew: edited(model)})).To(BeFalse())

	// The Gateway accepting the route is a status update that matters.
	pending := batch.DeepCopy()
	pending.Status.Parents = nil
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: pending, ObjectNew: batch})).To(BeTrue())
	// Other status updates are not, such as the condition Kuadrant adds for a policy.
	affected := batch.DeepCopy()
	affected.Status.Parents = append(affected.Status.Parents, gatewayapiv1.RouteParentStatus{
		ParentRef:      affected.Spec.ParentRefs[0],
		ControllerName: "kuadrant.io/policy-controller",
		Conditions:     []metav1.Condition{{Type: "kuadrant.io/RateLimitPolicyAffected", Status: metav1.ConditionTrue, Reason: "Accepted"}},
	})
	g.Expect(changed.Update(event.UpdateEvent{ObjectOld: batch, ObjectNew: affected})).To(BeFalse())
}

func TestBatchCreationRateChanged(t *testing.T) {
	g := NewWithT(t)
	p := batchCreationRateChanged()
	unset := batchTestTenant(nil)
	explicitDefault := batchTestTenant(&maasv1alpha1.BatchCreationRateLimit{Limit: defaultBatchCreationLimit, Window: "60s"})
	raised := batchTestTenant(&maasv1alpha1.BatchCreationRateLimit{Limit: 100, Window: "1h"})

	g.Expect(p.Create(event.CreateEvent{Object: unset})).To(BeTrue())
	g.Expect(p.Delete(event.DeleteEvent{Object: unset})).To(BeTrue())
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: unset, ObjectNew: raised})).To(BeTrue())
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: raised, ObjectNew: unset})).To(BeTrue())
	// The same rate, spelled out, and an update that leaves the limit alone change nothing.
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: unset, ObjectNew: explicitDefault})).To(BeFalse())
	g.Expect(p.Update(event.UpdateEvent{ObjectOld: raised, ObjectNew: raised.DeepCopy()})).To(BeFalse())
}

// A tenant event reaches the other tenants on a shared Batch API route, and no tenant when
// no route is shared.
func TestMapMaasTenantConfigToRouteSharers(t *testing.T) {
	ctx := context.Background()
	aiTenant := func(name string) *maasv1alpha1.AITenant {
		return &maasv1alpha1.AITenant{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: tenantreconcile.DefaultAITenantNamespace},
			Status: maasv1alpha1.AITenantStatus{
				GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: testTenantGatewayNamespace, Name: name + "-gateway"},
			},
		}
	}
	tenant := func(name string) *maasv1alpha1.MaasTenantConfig {
		config := batchTestTenant(nil)
		config.Namespace = tenantreconcile.TenantNamespaceForAITenant(name, batchTestTenantNamespace)
		return config
	}
	request := func(config *maasv1alpha1.MaasTenantConfig) reconcile.Request {
		return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(config)}
	}
	// routeOn is a route the named Gateways accepted.
	routeOn := func(route *gatewayapiv1.HTTPRoute, gateways ...string) *gatewayapiv1.HTTPRoute {
		route.Spec.ParentRefs = nil
		for _, gateway := range gateways {
			route.Spec.ParentRefs = append(route.Spec.ParentRefs, gatewayParentRef(gateway))
		}
		setRouteAccepted(route, metav1.ConditionTrue)
		return route
	}
	defaultTenant, redteam := batchTestTenant(nil), tenant("redteam")
	const redteamGateway, blueteamGateway = "redteam-gateway", "blueteam-gateway"
	shared := func() *gatewayapiv1.HTTPRoute {
		return routeOn(batchGatewayRoute("batch-api", "shared"), testTenantGatewayName, redteamGateway)
	}
	notAccepted := shared()
	notAccepted.Status.Parents[1].Conditions[0].Status = metav1.ConditionFalse

	for _, tc := range []struct {
		name      string
		aiTenants []string
		routes    []*gatewayapiv1.HTTPRoute
		changed   *maasv1alpha1.MaasTenantConfig
		want      []reconcile.Request
	}{
		{
			name:      "a batch route for each tenant",
			aiTenants: []string{"redteam", "blueteam"},
			routes: []*gatewayapiv1.HTTPRoute{
				batchGatewayRoute("batch-api", "batch-gateway-apiserver"),
				routeOn(batchGatewayRoute("redteam-batch", "batch-gateway-apiserver"), redteamGateway),
				routeOn(batchGatewayRoute("blueteam-batch", "batch-gateway-apiserver"), blueteamGateway),
			},
			changed: redteam,
		},
		{
			name:      "the shared route's other tenant, not the tenant with a route of its own",
			aiTenants: []string{"redteam", "blueteam"},
			routes: []*gatewayapiv1.HTTPRoute{
				shared(),
				routeOn(batchGatewayRoute("blueteam-batch", "batch-gateway-apiserver"), blueteamGateway),
			},
			changed: redteam,
			want:    []reconcile.Request{request(defaultTenant)},
		},
		{
			name:      "the changed tenant is not mapped to itself",
			aiTenants: []string{"redteam"},
			routes:    []*gatewayapiv1.HTTPRoute{shared()},
			changed:   defaultTenant,
			want:      []reconcile.Request{request(redteam)},
		},
		{
			name:      "a deleted tenant that no longer resolves to its Gateway",
			aiTenants: nil,
			routes:    []*gatewayapiv1.HTTPRoute{shared()},
			changed:   redteam,
			want:      []reconcile.Request{request(defaultTenant)},
		},
		{
			name:      "the other Gateway did not accept the route",
			aiTenants: []string{"redteam"},
			routes:    []*gatewayapiv1.HTTPRoute{notAccepted},
			changed:   redteam,
		},
		{
			name:      "a model route on two Gateways",
			aiTenants: []string{"redteam"},
			routes: []*gatewayapiv1.HTTPRoute{routeOn(
				batchTestRoute("llm", "model-a", pathMatch(gatewayapiv1.PathMatchPathPrefix, "/llm/model-a"), modelHeaderMatch()),
				testTenantGatewayName, redteamGateway)},
			changed: redteam,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			builder := fake.NewClientBuilder().WithScheme(batchTestScheme(t))
			for _, name := range tc.aiTenants {
				builder = builder.WithObjects(aiTenant(name)).WithStatusSubresource(aiTenant(name))
			}
			for _, route := range tc.routes {
				builder = builder.WithObjects(route)
			}
			r := &TenantReconciler{
				Client: builder.Build(), TenantNamespace: batchTestTenantNamespace,
				GatewayName: testTenantGatewayName, GatewayNamespace: testTenantGatewayNamespace,
			}

			g.Expect(r.mapMaasTenantConfigToRouteSharers(ctx, tc.changed)).To(ConsistOf(tc.want))
		})
	}
}
