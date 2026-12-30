package maas

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/gomega"
)

const claimTestGatewayNamespace = "openshift-ingress"

func claimTestTenant(name, gateway string) *maasv1alpha1.AITenant {
	return &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			UID:        types.UID(name + "-uid"),
			Generation: 2,
			Finalizers: []string{aitenantFinalizer},
		},
		Spec: maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: gateway}},
	}
}

func claimRecord(owner, gateway string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayClaimName(maasv1alpha1.TenantGatewayRef{Namespace: claimTestGatewayNamespace, Name: gateway}),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels:    map[string]string{"maas.opendatahub.io/gateway-claim": "true"},
			Annotations: map[string]string{
				aitenantNameAnnotation:      owner,
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
		Data: map[string]string{"gatewayNamespace": claimTestGatewayNamespace, "gatewayName": gateway},
	}
}

func claimTestReconciler(t *testing.T, objects ...client.Object) *AITenantReconciler {
	t.Helper()
	s := aitenantTestScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&maasv1alpha1.AITenant{}).WithObjects(objects...).Build()
	return &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: claimTestGatewayNamespace,
	}
}

// TestAITenantReconcile_StaleClaimChanged covers legacy policy cleanup that updates the former
// claim before this tenant releases it.
func TestAITenantReconcile_StaleClaimChanged(t *testing.T) {
	g := NewWithT(t)

	// given
	tenant := claimTestTenant("team-a", "team-gw")
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), claimRecord("team-a", "old-gw"))
	base := r.Client
	changeClaimBeforeDelete(t, r)
	stale := &corev1.ConfigMap{}
	staleKey := client.ObjectKeyFromObject(claimRecord("team-a", "old-gw"))

	// when
	key := client.ObjectKeyFromObject(tenant)
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(time.Second))
	updated := &maasv1alpha1.AITenant{}
	g.Expect(base.Get(t.Context(), key, updated)).To(Succeed())
	g.Expect(updated.Status.Phase).NotTo(Equal("Failed"))
	g.Expect(base.Get(t.Context(), staleKey, stale)).To(Succeed())

	r.Client = base
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(base.Get(t.Context(), staleKey, stale))).To(BeTrue())
}

func TestEnsureGatewayClaim_PreviousGateway(t *testing.T) {
	const previous, next = "old-gw", "team-gw"
	routeOn := func(name string, gateways ...string) *gatewayapiv1.HTTPRoute {
		route := newHTTPRouteWithGateway(name, "opendatahub", gateways[0], claimTestGatewayNamespace)
		for _, gateway := range gateways[1:] {
			route.Spec.ParentRefs = append(route.Spec.ParentRefs, newHTTPRouteWithGateway(name, "opendatahub", gateway, claimTestGatewayNamespace).Spec.ParentRefs...)
		}
		return route
	}
	inOwnNamespace := routeOn("maas-api-route-team-a", previous)
	inOwnNamespace.Spec.ParentRefs[0].Namespace = nil
	incomplete := claimRecord("team-a", previous)
	incomplete.Data = nil

	for _, tt := range []struct {
		name   string
		tenant string
		claim  *corev1.ConfigMap
		route  *gatewayapiv1.HTTPRoute
		kept   bool
	}{
		{name: "route on the previous Gateway", route: routeOn("maas-api-route-team-a", previous), kept: true},
		{name: "route on both Gateways", route: routeOn("maas-api-route-team-a", next, previous), kept: true},
		{name: "route of the default tenant", tenant: tenantreconcile.DefaultAITenantName, route: routeOn("maas-api-route", previous), kept: true},
		{name: "route on the new Gateway", route: routeOn("maas-api-route-team-a", next)},
		{name: "route of another tenant", route: routeOn("maas-api-route-team-b", previous)},
		{name: "route on a Gateway of the same name in another namespace", route: inOwnNamespace},
		{name: "claim that doesn't name its Gateway", claim: incomplete, route: routeOn("maas-api-route-team-a", previous)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			tenant := claimTestTenant(cmp.Or(tt.tenant, "team-a"), next)
			claim := cmp.Or(tt.claim, claimRecord(tenant.Name, previous))
			r := claimTestReconciler(t, tenant, claim, tt.route)

			g.Expect(r.ensureGatewayClaim(t.Context(), tenant, r.gatewayRefFor(tenant))).To(Succeed())

			condition := apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)
			g.Expect(condition).To(And(HaveField("Status", metav1.ConditionTrue), HaveField("Reason", "Claimed")))
			err := r.Get(t.Context(), client.ObjectKeyFromObject(claim), &corev1.ConfigMap{})
			if tt.kept {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(condition.Message).To(HaveSuffix("keeps gateway openshift-ingress/old-gw until HTTPRoute opendatahub/" + tt.route.Name + " has left it"))
			} else {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "got %v", err)
				g.Expect(condition.Message).NotTo(ContainSubstring("keeps gateway"))
			}
		})
	}
}

func TestEnsureGatewayClaim_SeveralPreviousGateways(t *testing.T) {
	g := NewWithT(t)
	tenant := claimTestTenant("team-a", "team-gw")
	route := newHTTPRouteWithGateway("maas-api-route-team-a", "opendatahub", "gw-b", claimTestGatewayNamespace)
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, newHTTPRouteWithGateway("", "", "gw-a", claimTestGatewayNamespace).Spec.ParentRefs...)
	r := claimTestReconciler(t, tenant, claimRecord("team-a", "gw-a"), claimRecord("team-a", "gw-b"), claimRecord("team-a", "gw-c"), route)

	g.Expect(r.ensureGatewayClaim(t.Context(), tenant, r.gatewayRefFor(tenant))).To(Succeed())

	g.Expect(apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)).To(
		HaveField("Message", ContainSubstring("keeps gateway openshift-ingress/gw-a and openshift-ingress/gw-b until")))
}

func TestEnsureGatewayClaim_PreviousGatewayRouteUnreadable(t *testing.T) {
	g := NewWithT(t)
	tenant, claim := claimTestTenant("team-a", "team-gw"), claimRecord("team-a", "old-gw")
	r := claimTestReconciler(t, tenant, claim)
	stored, ok := r.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	errRead := errors.New("api server unavailable")
	r.APIReader = interceptor.NewClient(stored, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*gatewayapiv1.HTTPRoute); ok {
			return errRead
		}
		return cl.Get(ctx, key, obj, opts...)
	}})

	g.Expect(r.ensureGatewayClaim(t.Context(), tenant, r.gatewayRefFor(tenant))).To(MatchError(errRead))

	g.Expect(stored.Get(t.Context(), client.ObjectKeyFromObject(claim), claim)).To(Succeed())
}

func TestEnsureGatewayClaim_WaitsForHolder(t *testing.T) {
	const gateway = "team-gw"
	const claimed = "gateway openshift-ingress/team-gw is already claimed by AITenant ai-tenants/team-b"
	errRead := errors.New("api server unavailable")
	for _, tt := range []struct {
		name      string
		holder    string
		route     *gatewayapiv1.HTTPRoute
		routeErr  error
		wantRoute bool
	}{
		{name: "holder moves, its route is still here", holder: "other-gw", route: newHTTPRouteWithGateway("maas-api-route-team-b", "opendatahub", gateway, claimTestGatewayNamespace), wantRoute: true},
		{name: "holder moves, its route is on another Gateway", holder: "other-gw", route: newHTTPRouteWithGateway("maas-api-route-team-b", "opendatahub", "other-gw", claimTestGatewayNamespace)},
		{name: "holder moves without a route", holder: "missing-gw"},
		{name: "holder moves, its route can't be read", holder: "other-gw", routeErr: errRead},
		{name: "holder stays", holder: gateway, route: newHTTPRouteWithGateway("maas-api-route-team-b", "opendatahub", gateway, claimTestGatewayNamespace)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			tenant := claimTestTenant("team-a", gateway)
			objects := []client.Object{tenant, claimTestTenant("team-b", tt.holder), claimRecord("team-b", gateway)}
			if tt.route != nil {
				objects = append(objects, tt.route)
			}
			r := claimTestReconciler(t, objects...)
			stored, ok := r.Client.(client.WithWatch)
			g.Expect(ok).To(BeTrue())
			r.APIReader = interceptor.NewClient(stored, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*gatewayapiv1.HTTPRoute); ok && tt.routeErr != nil {
					return tt.routeErr
				}
				return cl.Get(ctx, key, obj, opts...)
			}})

			err := r.ensureGatewayClaim(t.Context(), tenant, r.gatewayRefFor(tenant))

			condition := apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)
			g.Expect(condition).To(And(HaveField("Status", metav1.ConditionFalse), HaveField("Reason", reasonClaimedByAnotherTenant)))
			if tt.wantRoute {
				g.Expect(condition.Message).To(Equal(claimed + " and becomes free once HTTPRoute opendatahub/maas-api-route-team-b has left it"))
				g.Expect(err).To(MatchError(condition.Message))
			} else {
				g.Expect(condition.Message).To(Equal(claimed))
				g.Expect(err).To(MatchError(claimed + "; each AITenant requires a dedicated Gateway for isolation"))
			}
		})
	}
}

func TestAITenantForMaaSAPIRoute(t *testing.T) {
	r := claimTestReconciler(t)
	for _, tt := range []struct {
		name, namespace, route string
		labels                 map[string]string
		want                   string
	}{
		{name: "route of a tenant", namespace: "opendatahub", route: "maas-api-route-team-a", want: "team-a"},
		{name: "route of the default tenant", namespace: "opendatahub", route: "maas-api-route", want: tenantreconcile.DefaultAITenantName},
		{name: "wrong label", namespace: "opendatahub", route: "maas-api-route-team-a", labels: map[string]string{tenantreconcile.LabelTenantName: "team-b"}, want: "team-a"},
		{name: "name that no tenant uses", namespace: "opendatahub", route: "maas-api-route-" + tenantreconcile.DefaultAITenantName},
		{name: "same name in another namespace", namespace: "llm", route: "maas-api-route-team-a"},
		{name: "model route of a tenant", namespace: "opendatahub", route: "model", labels: map[string]string{tenantreconcile.LabelTenantName: "team-a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			route := newHTTPRouteWithGateway(tt.route, tt.namespace, "team-gw", claimTestGatewayNamespace)
			route.Labels = tt.labels
			var want []reconcile.Request
			if tt.want != "" {
				want = []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: tt.want}}}
			}
			NewWithT(t).Expect(r.enqueueAITenantForMaaSAPIRoute(t.Context(), route)).To(Equal(want))
		})
	}
}

func TestAITenantsForReleasedClaim(t *testing.T) {
	r := claimTestReconciler(t, claimTestTenant("team-a", "team-gw"), claimTestTenant("team-b", "team-gw"), claimTestTenant("team-c", "other-gw"))
	elsewhere, incomplete, foreign := claimRecord("team-a", "team-gw"), claimRecord("team-a", "team-gw"), claimRecord("team-a", "team-gw")
	elsewhere.Namespace = "opendatahub"
	incomplete.Data = nil
	foreign.Name = "settings"
	request := func(name string) reconcile.Request {
		return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: name}}
	}
	for _, tt := range []struct {
		name  string
		claim *corev1.ConfigMap
		want  []reconcile.Request
	}{
		{name: "claim on a Gateway that two tenants ask for", claim: claimRecord("team-c", "team-gw"), want: []reconcile.Request{request("team-a"), request("team-b")}},
		{name: "claim on a Gateway that nobody asks for", claim: claimRecord("team-a", "free-gw")},
		{name: "claim in another namespace", claim: elsewhere},
		{name: "claim that doesn't name its Gateway", claim: incomplete},
		{name: "ConfigMap that isn't a claim", claim: foreign},
	} {
		t.Run(tt.name, func(t *testing.T) {
			NewWithT(t).Expect(r.enqueueAITenantsForReleasedClaim(t.Context(), tt.claim)).To(ConsistOf(tt.want))
		})
	}
}

func TestDeletedOnly(t *testing.T) {
	g := NewWithT(t)
	claim := claimRecord("team-a", "team-gw")
	g.Expect(deletedOnly().Delete(event.DeleteEvent{Object: claim})).To(BeTrue())
	g.Expect(deletedOnly().Create(event.CreateEvent{Object: claim})).To(BeFalse())
	g.Expect(deletedOnly().Update(event.UpdateEvent{ObjectOld: claim, ObjectNew: claim})).To(BeFalse())
	g.Expect(deletedOnly().Generic(event.GenericEvent{Object: claim})).To(BeFalse())
}

func TestDeleteGatewayClaim_Changed(t *testing.T) {
	g := NewWithT(t)
	tenant, claim := claimTestTenant("team-a", "team-gw"), claimRecord("team-a", "team-gw")
	r := claimTestReconciler(t, tenant, claim)
	base := r.Client
	changeClaimBeforeDelete(t, r)

	g.Expect(apierrors.IsConflict(r.deleteGatewayClaim(t.Context(), tenant))).To(BeTrue())
	g.Expect(base.Get(t.Context(), client.ObjectKeyFromObject(claim), claim)).To(Succeed())
}

// changeClaimBeforeDelete updates a claim after the reconciler has read it, as legacy cleanup does.
func changeClaimBeforeDelete(t *testing.T, r *AITenantReconciler) {
	t.Helper()
	base, ok := r.Client.(client.WithWatch)
	NewWithT(t).Expect(ok).To(BeTrue())
	r.Client = interceptor.NewClient(base, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		current := &corev1.ConfigMap{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
			return err
		}
		if err := c.Update(ctx, current); err != nil {
			return err
		}
		return c.Delete(ctx, obj, opts...)
	}})
}

func TestAITenantReconcile_GatewayClaimed(t *testing.T) {
	const gateway = "team-gw"
	errAPI := errors.New("api server unavailable")

	claimed := func(gateway string, generation int64) *maasv1alpha1.AITenantStatus {
		return &maasv1alpha1.AITenantStatus{
			GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: claimTestGatewayNamespace, Name: gateway},
			Conditions: []metav1.Condition{{
				Type: maasv1alpha1.AITenantConditionGatewayClaimed, Status: metav1.ConditionTrue, Reason: "Claimed", ObservedGeneration: generation,
			}},
		}
	}
	ownerless := claimRecord("team-a", gateway)
	ownerless.Annotations = nil
	otherUID := claimRecord("team-a", gateway)
	otherUID.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: maasv1alpha1.GroupVersion.String(), Kind: maasv1alpha1.AITenantKind, Name: "team-a", UID: "other-uid", Controller: ptr.To(true),
	}}
	fail := func(funcs interceptor.Funcs) func(*AITenantReconciler) {
		return func(r *AITenantReconciler) {
			base, ok := r.Client.(client.WithWatch)
			if !ok {
				t.Fatalf("unexpected client %T", r.Client)
			}
			cl := interceptor.NewClient(base, funcs)
			r.Client, r.APIReader = cl, cl
		}
	}

	tests := []struct {
		name      string
		tenant    string
		reported  *maasv1alpha1.AITenantStatus
		objects   []client.Object
		configure func(*AITenantReconciler)
		status    metav1.ConditionStatus
		reason    string
		phase     string
		ready     string
	}{
		{
			name:    "free Gateway",
			objects: []client.Object{existingAITenantGateway(gateway)},
			status:  metav1.ConditionTrue, reason: "Claimed",
			phase: "Pending", ready: "TenantNamespacePending",
		},
		{
			name:     "claim held since an older generation",
			reported: claimed(gateway, 1),
			objects:  []client.Object{existingAITenantGateway(gateway), claimRecord("team-a", gateway)},
			status:   metav1.ConditionTrue, reason: "Claimed",
			phase: "Pending", ready: "TenantNamespacePending",
		},
		{
			name:     "claim of another tenant",
			reported: claimed("old-gw", 2),
			objects:  []client.Object{existingAITenantGateway(gateway), claimRecord("team-a", "old-gw"), claimRecord("team-b", gateway)},
			status:   metav1.ConditionFalse, reason: "ClaimedByAnotherTenant",
			phase: "Failed", ready: "GatewayClaimFailed",
		},
		{
			name:    "claim without an owner",
			objects: []client.Object{existingAITenantGateway(gateway), ownerless},
			status:  metav1.ConditionUnknown, reason: "GetFailed",
			phase: "Failed", ready: "GatewayClaimFailed",
		},
		{
			name:    "claim of this tenant under another UID",
			objects: []client.Object{existingAITenantGateway(gateway), otherUID},
			status:  metav1.ConditionUnknown, reason: "GetFailed",
			phase: "Failed", ready: "GatewayClaimFailed",
		},
		{
			name:    "claim cannot be written",
			objects: []client.Object{existingAITenantGateway(gateway)},
			configure: fail(interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok {
					return errAPI
				}
				return cl.Create(ctx, obj, opts...)
			}}),
			status: metav1.ConditionUnknown, reason: "GetFailed",
			phase: "Failed", ready: "GatewayClaimFailed",
		},
		{
			name:    "claim cannot be read",
			objects: []client.Object{existingAITenantGateway(gateway), claimRecord("team-b", gateway)},
			configure: fail(interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok {
					return errAPI
				}
				return cl.Get(ctx, key, obj, opts...)
			}}),
			status: metav1.ConditionUnknown, reason: "GetFailed",
			phase: "Failed", ready: "GatewayClaimFailed",
		},
		{
			name:     "claim on the former Gateway cannot be released",
			reported: claimed("old-gw", 1),
			objects:  []client.Object{existingAITenantGateway(gateway), claimRecord("team-a", "old-gw")},
			configure: fail(interceptor.Funcs{Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errAPI
			}}),
			status: metav1.ConditionTrue, reason: "Claimed",
			phase: "Failed", ready: "GatewayClaimFailed",
		},
		{
			name:     "flag moves the Gateway at the same generation",
			reported: claimed(gateway, 2),
			objects: []client.Object{claimRecord("team-a", gateway), &gatewayapiv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: gateway, Namespace: "other-ingress"},
			}},
			configure: func(r *AITenantReconciler) { r.GatewayNamespace = "other-ingress" },
			status:    metav1.ConditionTrue, reason: "Claimed",
			phase: "Pending", ready: "TenantNamespacePending",
		},
		{
			name:     "new Gateway does not exist",
			reported: claimed("old-gw", 1),
			objects:  []client.Object{claimRecord("team-a", "old-gw")},
			status:   metav1.ConditionUnknown, reason: "ClaimPending",
			phase: "Failed", ready: "GatewayCheckFailed",
		},
		{
			name:     "claimed Gateway is gone",
			reported: claimed(gateway, 2),
			objects:  []client.Object{claimRecord("team-a", gateway)},
			status:   metav1.ConditionUnknown, reason: "Unknown",
			phase: "Failed", ready: "GatewayCheckFailed",
		},
		{
			name:    "default tenant before its first claim",
			tenant:  tenantreconcile.DefaultAITenantName,
			objects: []client.Object{existingAITenantGateway(gateway)},
			status:  metav1.ConditionUnknown, reason: "ClaimPending",
			phase: "Pending", ready: "TenantNamespacePending",
		},
		{
			name:     "default tenant lost its namespace",
			tenant:   tenantreconcile.DefaultAITenantName,
			reported: claimed(gateway, 2),
			objects:  []client.Object{existingAITenantGateway(gateway), claimRecord(tenantreconcile.DefaultAITenantName, gateway)},
			status:   metav1.ConditionUnknown, reason: "Unknown",
			phase: "Pending", ready: "TenantNamespacePending",
		},
		{
			name:     "default tenant in a terminating namespace",
			tenant:   tenantreconcile.DefaultAITenantName,
			reported: claimed(gateway, 2),
			objects: []client.Object{
				existingAITenantGateway(gateway), claimRecord(tenantreconcile.DefaultAITenantName, gateway),
				&corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "models-as-a-service"},
					Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
				},
			},
			status: metav1.ConditionUnknown, reason: "Unknown",
			phase: "Failed", ready: "TenantNamespaceFailed",
		},
		{
			name:     "default tenant cannot write its config",
			tenant:   tenantreconcile.DefaultAITenantName,
			reported: claimed(gateway, 2),
			objects: []client.Object{
				existingAITenantGateway(gateway), claimRecord(tenantreconcile.DefaultAITenantName, gateway),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "models-as-a-service"}},
			},
			configure: fail(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return errAPI
			}}),
			status: metav1.ConditionUnknown, reason: "Unknown",
			phase: "Failed", ready: "TenantConfigReconcileFailed",
		},
		{
			name:     "default tenant loses its namespace before it writes its config",
			tenant:   tenantreconcile.DefaultAITenantName,
			reported: claimed(gateway, 2),
			objects: []client.Object{
				existingAITenantGateway(gateway), claimRecord(tenantreconcile.DefaultAITenantName, gateway),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "models-as-a-service"}},
			},
			configure: fail(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return apierrors.NewNotFound(corev1.Resource("namespaces"), "models-as-a-service")
			}}),
			status: metav1.ConditionUnknown, reason: "Unknown",
			phase: "Pending", ready: "TenantNamespacePending",
		},
		{
			name:     "legacy Tenant cannot be migrated",
			reported: claimed(gateway, 2),
			objects: []client.Object{claimRecord("team-a", gateway), &maasv1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.TenantInstanceName, Namespace: "ai-tenant-team-a"},
				Spec:       maasv1alpha1.TenantSpec{GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: "other-ingress"}},
			}},
			status: metav1.ConditionUnknown, reason: "Unknown",
			phase: "Failed", ready: "LegacyTenantMigrationFailed",
		},
		{
			name:      "invalid placement",
			reported:  claimed(gateway, 1),
			objects:   []client.Object{claimRecord("team-a", gateway)},
			configure: func(r *AITenantReconciler) { r.AppNamespace = tenantreconcile.DefaultAITenantNamespace },
			status:    metav1.ConditionUnknown, reason: "Unknown",
			phase: "Failed", ready: "InvalidPlacement",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given
			name := tt.tenant
			if name == "" {
				name = "team-a"
			}
			tenant := claimTestTenant(name, gateway)
			if tt.reported != nil {
				tenant.Status = *tt.reported
			}
			r := claimTestReconciler(t, append(tt.objects, tenant)...)
			if tt.configure != nil {
				tt.configure(r)
			}

			// and a check that no status write says True for a Gateway the tenant does not hold
			stored, ok := r.Client.(client.WithWatch)
			g.Expect(ok).To(BeTrue())
			r.Client = interceptor.NewClient(stored, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					written, ok := obj.(*maasv1alpha1.AITenant)
					g.Expect(ok).To(BeTrue())
					if apimeta.IsStatusConditionTrue(written.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed) {
						var claim corev1.ConfigMap
						g.Expect(stored.Get(ctx, client.ObjectKey{Namespace: written.Namespace, Name: gatewayClaimName(written.Status.GatewayRef)}, &claim)).To(Succeed())
						g.Expect(isClaimOwnedByAITenant(&claim, written)).To(BeTrue())
					}
					return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
				},
			})

			// when
			key := client.ObjectKeyFromObject(tenant)
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			g.Expect(err).NotTo(HaveOccurred())
			if tt.ready == "LegacyTenantMigrationFailed" {
				// The legacy namespace conflicts with static controller configuration.
				g.Expect(result.RequeueAfter).To(BeZero())
			}

			// then
			var updated maasv1alpha1.AITenant
			g.Expect(r.Get(ctx, key, &updated)).To(Succeed())
			condition := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(tt.status))
			g.Expect(condition.Reason).To(Equal(tt.reason))
			g.Expect(condition.ObservedGeneration).To(Equal(updated.Generation))

			g.Expect(updated.Status.Phase).To(Equal(tt.phase))
			ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Reason).To(Equal(tt.ready))
		})
	}
}

func TestAITenantReconcile_GatewayClaimEvidence(t *testing.T) {
	const gateway = "team-gw"
	for _, tc := range []struct {
		name   string
		change func(*corev1.ConfigMap)
		proven bool
	}{
		{"different Gateway name", func(c *corev1.ConfigMap) { c.Data["gatewayName"] = "different" }, false},
		{"different Gateway namespace", func(c *corev1.ConfigMap) { c.Data["gatewayNamespace"] = "different" }, false},
		{"missing Gateway", func(c *corev1.ConfigMap) { c.Data = nil }, false},
		{"foreign group", func(c *corev1.ConfigMap) { c.OwnerReferences[0].APIVersion = "other.example.com/v1" }, false},
		{"invalid version", func(c *corev1.ConfigMap) { c.OwnerReferences[0].APIVersion = "maas.opendatahub.io/v1.bad" }, false},
		{"future version", func(c *corev1.ConfigMap) { c.OwnerReferences[0].APIVersion = "maas.opendatahub.io/v2beta1" }, true},
		{"foreign kind", func(c *corev1.ConfigMap) { c.OwnerReferences[0].Kind = "Deployment" }, false},
		{"missing UID", func(c *corev1.ConfigMap) { c.OwnerReferences[0].UID = "" }, false},
		{"different name with this tenant UID", func(c *corev1.ConfigMap) { c.OwnerReferences[0].UID = "team-a-uid" }, false},
		{"contradictory annotation", func(c *corev1.ConfigMap) { c.Annotations[aitenantNameAnnotation] = "team-c" }, false},
		{"not a controller", func(c *corev1.ConfigMap) { c.OwnerReferences[0].Controller = ptr.To(false) }, false},
		{"wrong legacy namespace", func(c *corev1.ConfigMap) {
			c.OwnerReferences = nil
			c.Annotations[aitenantNamespaceAnnotation] = "different"
		}, false},
		{"invalid legacy name", func(c *corev1.ConfigMap) {
			c.OwnerReferences = nil
			c.Annotations[aitenantNameAnnotation] = "team.b"
		}, false},
		{"legacy", func(c *corev1.ConfigMap) { c.OwnerReferences = nil }, true},
		{"controller without annotations", func(c *corev1.ConfigMap) { c.Annotations = nil }, true},
		{"controller with annotations", func(*corev1.ConfigMap) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			tenant := claimTestTenant("team-a", gateway)
			holder := claimTestTenant("team-b", gateway)
			claim := claimRecord(holder.Name, gateway)
			claim.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(holder, maasv1alpha1.GroupVersion.WithKind(maasv1alpha1.AITenantKind))}
			tc.change(claim)
			r := claimTestReconciler(t, tenant, existingAITenantGateway(gateway), claim)
			key := client.ObjectKeyFromObject(tenant)
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			g.Expect(r.Get(ctx, key, tenant)).To(Succeed())
			g.Expect(tenant.Status.Phase).To(Equal("Failed"))
			ready := apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionReady)
			g.Expect(ready).To(HaveField("Reason", "GatewayClaimFailed"))
			// Preserve the original Ready text, even for an incomplete record.
			readyName := claim.Annotations[aitenantNameAnnotation]
			if owner := metav1.GetControllerOf(claim); owner != nil && owner.Kind == maasv1alpha1.AITenantKind {
				readyName = owner.Name
			}
			g.Expect(ready.Message).To(Equal("gateway openshift-ingress/team-gw is already claimed by AITenant " +
				claim.Annotations[aitenantNamespaceAnnotation] + "/" + readyName + "; each AITenant requires a dedicated Gateway for isolation"))
			condition := apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)
			g.Expect(condition).To(HaveField("ObservedGeneration", tenant.Generation))
			if tc.proven {
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal("ClaimedByAnotherTenant"))
				g.Expect(condition.Message).To(ContainSubstring(claim.Namespace + "/" + holder.Name))
			} else {
				g.Expect(condition.Status).To(Equal(metav1.ConditionUnknown))
				g.Expect(condition.Reason).To(Equal("GetFailed"))
				g.Expect(condition.Message).NotTo(ContainSubstring("already claimed by"))
			}
		})
	}
}

func TestAITenantReconcile_GatewayClaimedAfterOwnerRepair(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	tenant := claimTestTenant("team-a", "team-gw")
	key := client.ObjectKeyFromObject(tenant)
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"))
	reconcileAITenantToActive(t, r, key)
	g.Expect(r.Get(ctx, key, tenant)).To(Succeed())

	// The annotations still identify the tenant, but its owner reference
	// no longer marks it as the controller of the claim.
	claimKey := client.ObjectKey{Namespace: tenant.Namespace, Name: gatewayClaimName(tenant.Status.GatewayRef)}
	var claim corev1.ConfigMap
	g.Expect(r.Get(ctx, claimKey, &claim)).To(Succeed())
	claim.OwnerReferences[0].Controller = ptr.To(false)
	claim.OwnerReferences[0].BlockOwnerDeletion = ptr.To(false)
	g.Expect(r.Update(ctx, &claim)).To(Succeed())

	// An active tenant has no timed retry to correct a stale observation.
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
	g.Expect(r.Get(ctx, claimKey, &claim)).To(Succeed())
	g.Expect(metav1.IsControlledBy(&claim, tenant)).To(BeTrue())
	g.Expect(r.Get(ctx, key, tenant)).To(Succeed())
	condition := apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)
	g.Expect(condition).To(HaveField("Status", metav1.ConditionTrue))
	g.Expect(condition.Reason).To(Equal("Claimed"))
	g.Expect(condition.ObservedGeneration).To(Equal(tenant.Generation))
}

// Both tenants may already exist after concurrent admission or an upgrade.
// The AITenant controller retries the losing claim even without a watch event.
func TestAITenantReconcile_GatewayClaimedAfterRelease(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	// given a tenant on a Gateway that another tenant holds
	const gateway = "shared-gw"
	holder := claimTestTenant("team-first", gateway)
	holder.Annotations = map[string]string{aitenantAPIKeysRevokedAnnotation: "true"}
	waiting := claimTestTenant("team-second", gateway)
	r := claimTestReconciler(t, holder, waiting, existingAITenantGateway(gateway), claimRecord(holder.Name, gateway))

	reconcileTenant := func(tenant *maasv1alpha1.AITenant) ctrl.Result {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})
		g.Expect(err).NotTo(HaveOccurred())
		return res
	}
	gatewayClaimed := func() *metav1.Condition {
		g.Expect(r.Get(ctx, client.ObjectKeyFromObject(waiting), waiting)).To(Succeed())
		return apimeta.FindStatusCondition(waiting.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)
	}

	// when it reconciles while the claim is taken
	g.Expect(reconcileTenant(waiting).RequeueAfter).To(Equal(30 * time.Second))

	// then it is refused, names the holder and stays still on the next pass
	refused := gatewayClaimed()
	g.Expect(refused).To(HaveField("Status", metav1.ConditionFalse))
	g.Expect(refused.Reason).To(Equal("ClaimedByAnotherTenant"))
	g.Expect(refused.ObservedGeneration).To(Equal(waiting.Generation))
	g.Expect(refused.Message).To(ContainSubstring(holder.Name))
	written := waiting.ResourceVersion
	g.Expect(reconcileTenant(waiting).RequeueAfter).To(Equal(30 * time.Second))
	gatewayClaimed()
	g.Expect(waiting.ResourceVersion).To(Equal(written))

	// when the holder is deleted and the requeue fires
	g.Expect(r.Delete(ctx, holder)).To(Succeed())
	reconcileTenant(holder)
	g.Expect(apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(holder), holder))).To(BeTrue())
	reconcileTenant(waiting)

	// then the claim is its own
	g.Expect(gatewayClaimed()).To(And(HaveField("Status", metav1.ConditionTrue), HaveField("Reason", "Claimed")))
}

// A move changes status.gatewayRef before the controller releases the old claim.
// Check the stored claims independently of admission policy.
func TestAITenantReconcile_GatewayClaimedAfterMoveEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run through make test")
	}
	t.Setenv("USE_EXISTING_CLUSTER", "false")
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := t.Context()

	// given an API server with the first tenant on gw-a
	s := aitenantTestScheme(t)
	env := &envtest.Environment{
		Scheme:                s,
		ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths: []string{
			filepath.Join(pkgtest.ProjectRoot(), "deployment", "base", "maas-controller", "crd", "bases"),
			filepath.Join(pkgtest.ModuleDir(ctx, "sigs.k8s.io/gateway-api"), "config", "crd", "standard", "gateway.networking.k8s.io_gateways.yaml"),
			filepath.Join(pkgtest.ModuleDir(ctx, "sigs.k8s.io/gateway-api"), "config", "crd", "standard", "gateway.networking.k8s.io_httproutes.yaml"),
		},
	}
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed()) })
	cfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	cl, err := client.New(cfg, client.Options{Scheme: s})
	g.Expect(err).NotTo(HaveOccurred())
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: claimTestGatewayNamespace,
	}

	gateway := func(name string) *gatewayapiv1.Gateway {
		gw := existingAITenantGateway(name)
		gw.Spec.Listeners = []gatewayapiv1.Listener{{Name: "http", Port: 80, Protocol: gatewayapiv1.HTTPProtocolType}}
		return gw
	}
	reconcileTenant := func(tenant *maasv1alpha1.AITenant) ctrl.Result {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
		return res
	}
	haveGatewayClaimed := func(status metav1.ConditionStatus, reason string) OmegaMatcher {
		return WithTransform(func(tenant *maasv1alpha1.AITenant) metav1.Condition {
			condition := apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)
			if condition == nil || condition.ObservedGeneration != tenant.Generation {
				return metav1.Condition{}
			}
			return *condition
		}, And(HaveField("Status", status), HaveField("Reason", reason)))
	}

	first, second := claimTestTenant("team-first", "gw-a"), claimTestTenant("team-second", "gw-a")
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.DefaultAITenantNamespace}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: claimTestGatewayNamespace}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: r.AppNamespace}},
		gateway("gw-a"), first,
	} {
		g.Expect(cl.Create(ctx, obj)).To(Succeed())
	}
	reconcileTenant(first)
	g.Expect(first).To(haveGatewayClaimed(metav1.ConditionTrue, "Claimed"))

	// when it moves to a Gateway that does not exist
	first.Spec.Gateway.Name = "gw-b"
	g.Expect(cl.Update(ctx, first)).To(Succeed())
	reconcileTenant(first)

	// then the observation is for gw-b, but the first tenant still holds gw-a
	g.Expect(first.Status.GatewayRef.Name).To(Equal("gw-b"))
	g.Expect(first).To(haveGatewayClaimed(metav1.ConditionUnknown, "ClaimPending"))
	previous := client.ObjectKey{Namespace: first.Namespace, Name: gatewayClaimName(maasv1alpha1.TenantGatewayRef{Namespace: claimTestGatewayNamespace, Name: "gw-a"})}
	var retained corev1.ConfigMap
	g.Expect(cl.Get(ctx, previous, &retained)).To(Succeed())
	g.Expect(metav1.IsControlledBy(&retained, first)).To(BeTrue())

	// when gw-b appears, the event reaches only the first tenant, which releases gw-a
	moved := gateway("gw-b")
	g.Expect(cl.Create(ctx, moved)).To(Succeed())
	g.Expect(r.enqueueAITenantForGateway(ctx, moved)).To(ConsistOf(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(first)}))
	reconcileTenant(first)
	g.Expect(first).To(haveGatewayClaimed(metav1.ConditionTrue, "Claimed"))

	g.Expect(apierrors.IsNotFound(cl.Get(ctx, previous, &retained))).To(BeTrue())

	// a new tenant can now claim gw-a
	g.Expect(cl.Create(ctx, second)).To(Succeed())
	reconcileTenant(second)
	g.Expect(second).To(haveGatewayClaimed(metav1.ConditionTrue, "Claimed"))
	g.Expect(cl.Get(ctx, previous, &retained)).To(Succeed())
	g.Expect(metav1.IsControlledBy(&retained, second)).To(BeTrue())
}
