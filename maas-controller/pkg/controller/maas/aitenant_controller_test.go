//nolint:testpackage
package maas

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	batcv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/oidcprobe"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/webhook"

	. "github.com/onsi/gomega"
)

func aitenantTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(appsv1.AddToScheme(s))
	utilruntime.Must(batcv1.AddToScheme(s))
	utilruntime.Must(gatewayapiv1.Install(s))
	utilruntime.Must(maasv1alpha1.AddToScheme(s))
	return s
}

func aitenantRevocationOperandObjects(appNS, tenantName string, extra ...client.Object) []client.Object {
	tenantID := tenantName
	if tenantName == tenantreconcile.DefaultAITenantName {
		tenantID = ""
	}
	objects := []client.Object{
		&maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: aitenantAPIKeyCleanupServiceAccountName, Namespace: appNS}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.MaaSAPIServiceName(tenantID), Namespace: appNS}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.MaaSAPIDeploymentName(tenantID), Namespace: appNS},
			Status:     appsv1.DeploymentStatus{AvailableReplicas: 1},
		},
	}
	return append(objects, extra...)
}

// TestApplyAITenantMetadata_DoesNotTouchPayloadProcessingTypeAnnotation asserts that
// maas.opendatahub.io/payload-processing-type is no longer mirrored from AITenant onto
// MaasTenantConfig: it lives only on MaasTenantConfig, set directly by operators, and
// applyAITenantMetadata must leave a pre-existing value on the tenant config alone
// regardless of what (if anything) the owning AITenant carries.
func TestApplyAITenantMetadata_DoesNotTouchPayloadProcessingTypeAnnotation(t *testing.T) {
	g := NewWithT(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "praxis-team",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	config := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "ai-tenant-praxis-team",
			Annotations: map[string]string{
				tenantreconcile.AnnotationPayloadProcessingType: tenantreconcile.PayloadProcessingTypePraxis,
			},
		},
	}

	applyAITenantMetadata(config, aitenant, config.Namespace)

	g.Expect(config.Annotations).To(HaveKeyWithValue(
		tenantreconcile.AnnotationPayloadProcessingType,
		tenantreconcile.PayloadProcessingTypePraxis,
	), "operator-set payload-processing-type on MaasTenantConfig must survive AITenant metadata reconciliation")
}

// TestRemoveAITenantMetadata_DoesNotTouchPayloadProcessingTypeAnnotation asserts that
// releasing AITenant ownership of a namespace/object (e.g. on AITenant deletion) does
// not also clear the operator-set payload-processing-type selection.
func TestRemoveAITenantMetadata_DoesNotTouchPayloadProcessingTypeAnnotation(t *testing.T) {
	g := NewWithT(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "praxis-team",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	config := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "ai-tenant-praxis-team",
			Annotations: map[string]string{
				tenantreconcile.AnnotationPayloadProcessingType: tenantreconcile.PayloadProcessingTypePraxis,
			},
		},
	}
	applyAITenantMetadata(config, aitenant, config.Namespace)

	removeAITenantMetadata(config, aitenant, config.Namespace)

	g.Expect(config.Annotations).To(HaveKeyWithValue(
		tenantreconcile.AnnotationPayloadProcessingType,
		tenantreconcile.PayloadProcessingTypePraxis,
	))
}

// TestEnsureTenantConfig_SeedsIPPMigrationMarkerOnCreate asserts that a
// brand-new MaasTenantConfig is seeded with cleanup-complete at creation
// time, so its first-ever deploy is never blocked by the payload-processing
// backend swap handshake (see tenantreconcile.AnnotationPayloadProcessingStatus).
func TestEnsureTenantConfig_SeedsIPPMigrationMarkerOnCreate(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	gateway := existingAITenantGateway("team-a")
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, gateway).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-a"}, &tenant)).To(Succeed())
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(
		tenantreconcile.AnnotationPayloadProcessingStatus,
		tenantreconcile.PayloadProcessingStatusCleanupComplete,
	))
}

// TestEnsureTenantConfig_DoesNotReSeedIPPMigrationMarkerAfterClaim asserts
// that once a transitioning-in party has claimed the status (legacy deletes
// it to absent; see tenantreconcile.claimLegacySteady), a later, unrelated
// AITenant reconcile must NOT resurrect cleanup-complete: seeding only ever
// happens on the literal Create path.
func TestEnsureTenantConfig_DoesNotReSeedIPPMigrationMarkerAfterClaim(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	gateway := existingAITenantGateway("team-a")
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, gateway).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	tenantKey := client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-a"}
	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), tenantKey, &tenant)).To(Succeed())

	// Simulate a transitioning-in legacy party claiming (deleting to absent).
	delete(tenant.Annotations, tenantreconcile.AnnotationPayloadProcessingStatus)
	g.Expect(cl.Update(context.Background(), &tenant)).To(Succeed())

	// A later, unrelated reconcile (e.g. triggered by a gateway status
	// change) must not resurrect cleanup-complete.
	g.Expect(cl.Get(context.Background(), key, aitenant)).To(Succeed())
	_, _, err := r.ensureTenantConfig(context.Background(), aitenant)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(cl.Get(context.Background(), tenantKey, &tenant)).To(Succeed())
	g.Expect(tenant.Annotations).NotTo(HaveKey(tenantreconcile.AnnotationPayloadProcessingStatus))
}

func existingAITenantGateway(name string) *gatewayapiv1.Gateway {
	return &gatewayapiv1.Gateway{
		TypeMeta: metav1.TypeMeta{
			APIVersion: gatewayapiv1.GroupVersion.String(),
			Kind:       "Gateway",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "openshift-ingress",
			Labels: map[string]string{
				"platform.opendatahub.io/owner": "network-admin",
			},
			Annotations: map[string]string{
				"network.opendatahub.io/ticket": "approved",
			},
		},
		Spec: gatewayapiv1.GatewaySpec{
			GatewayClassName: gatewayapiv1.ObjectName("openshift-default"),
		},
	}
}

type firstNotFoundReader struct {
	client.Reader
	first    bool
	resource schema.GroupResource
}

func (r *firstNotFoundReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if r.first {
		r.first = false
		return apierrors.NewNotFound(r.resource, key.Name)
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func reconcileAITenantTwice(t *testing.T, r *AITenantReconciler, key types.NamespacedName) {
	t.Helper()
	g := NewWithT(t)
	ctx := context.Background()

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	// Finalizer convergence and tenant namespace creation can each requeue for
	// one second before MaasTenantConfig is created.
	converged := false
	for i := 0; i < 3; i++ {
		res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		if res.RequeueAfter != time.Second {
			converged = true
			break
		}
	}
	g.Expect(converged).To(BeTrue(), "AITenant bootstrap did not converge after expected one-second requeues")
}

func reconcileAITenantToActive(t *testing.T, r *AITenantReconciler, key types.NamespacedName) {
	t.Helper()
	g := NewWithT(t)

	res := reconcileAITenantWithReadyTenantConfig(t, r, key)
	// AITenants with OIDC configured requeue every oidcRequeueInterval to
	// re-probe the issuer; tenants without OIDC return no requeue.
	g.Expect(res.RequeueAfter).To(SatisfyAny(BeZero(), Equal(oidcRequeueInterval)))
}

// reconcileAITenantWithReadyTenantConfig bootstraps the AITenant, marks its
// MaasTenantConfig Ready and returns the result of the reconcile after that.
func reconcileAITenantWithReadyTenantConfig(t *testing.T, r *AITenantReconciler, key types.NamespacedName) ctrl.Result {
	t.Helper()
	g := NewWithT(t)
	ctx := context.Background()

	reconcileAITenantTwice(t, r, key)

	var aitenant maasv1alpha1.AITenant
	g.Expect(r.Get(ctx, key, &aitenant)).To(Succeed())
	var tenantConfig maasv1alpha1.MaasTenantConfig
	tenantConfigKey := client.ObjectKey{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: aitenant.Status.TenantNamespace,
	}
	g.Expect(r.Get(ctx, tenantConfigKey, &tenantConfig)).To(Succeed())
	tenantConfig.Status.Phase = "Active"
	apimeta.SetStatusCondition(&tenantConfig.Status.Conditions, metav1.Condition{
		Type:               tenantreconcile.ReadyConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "Reconciled",
		ObservedGeneration: tenantConfig.Generation,
		LastTransitionTime: metav1.Now(),
	})
	g.Expect(r.Update(ctx, &tenantConfig)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	return res
}

func TestAITenantReconcile_ValidatesExistingGatewayAndCreatesBootstrapResources(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{}
	g.Expect(json.Unmarshal([]byte(`{
		"metadata": {
			"name": "team-a",
			"namespace": "ai-tenants"
		},
		"spec": {
			"oidc": {
				"issuerUrl": "https://issuer.example.com/realms/team-a",
				"clientId": "team-a-client"
			},
			"rbac": {
				"admins": [
					{"kind": "User", "name": "alice@example.com"}
				]
			}
		}
	}`), aitenant)).To(Succeed())
	gateway := existingAITenantGateway("team-a")
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, gateway).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
		OIDCProbe: func(_ context.Context, _ string, _ *x509.CertPool) oidcprobe.Result {
			return oidcprobe.Result{OK: true, Reason: oidcprobe.ReasonAvailable, Message: "fake probe OK"}
		},
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "ai-tenant-team-a"}, &ns)).To(Succeed())
	g.Expect(ns.Annotations).To(HaveKeyWithValue(aitenantCreatedAnnotation, "true"))
	g.Expect(ns.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, "team-a"))
	g.Expect(ns.Labels).To(HaveKeyWithValue("opendatahub.io/generated-namespace", "true"))
	g.Expect(ns.Labels).To(HaveKeyWithValue(aiGatewayTenantLabel, "team-a"))
	g.Expect(ns.Labels).To(HaveKeyWithValue(aitenantManagedLabel, "true"))
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas.opendatahub.io/tenant-name", "team-a"))
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas.opendatahub.io/tenant-namespace", "ai-tenant-team-a"))
	g.Expect(ns.Labels).To(HaveKeyWithValue(tenantreconcile.LabelGatewayAccess, "true"))

	var updatedGateway gatewayapiv1.Gateway
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "team-a", Namespace: "openshift-ingress"}, &updatedGateway)).To(Succeed())
	g.Expect(updatedGateway.Labels).To(HaveKeyWithValue("platform.opendatahub.io/owner", "network-admin"))
	g.Expect(updatedGateway.Labels).NotTo(HaveKey(aiGatewayTenantLabel))
	g.Expect(updatedGateway.Labels).NotTo(HaveKey(aitenantManagedLabel))
	g.Expect(updatedGateway.Annotations).To(HaveKeyWithValue("network.opendatahub.io/ticket", "approved"))
	g.Expect(updatedGateway.Annotations).NotTo(HaveKey(aitenantNameAnnotation))
	g.Expect(updatedGateway.Annotations).NotTo(HaveKey(aitenantNamespaceAnnotation))
	g.Expect(updatedGateway.Spec).To(Equal(gateway.Spec))

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-a"}, &tenant)).To(Succeed())
	g.Expect(tenant.Labels).To(HaveKeyWithValue(aiGatewayTenantLabel, "team-a"))
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, "team-a"))
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(aitenantNamespaceAnnotation, tenantreconcile.DefaultAITenantNamespace))

	var tenantRole rbacv1.Role
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: tenantAdminRoleName(aitenant), Namespace: "ai-tenant-team-a"}, &tenantRole)).To(Succeed())
	g.Expect(tenantRole.Rules).NotTo(BeEmpty())
	for _, rule := range tenantRole.Rules {
		g.Expect(rule.Verbs).NotTo(ContainElement("*"))
		g.Expect(rule.Resources).NotTo(ContainElement("*"))
		g.Expect(rule.Verbs).NotTo(ContainElement("escalate"))
		g.Expect(rule.Verbs).NotTo(ContainElement("bind"))
		g.Expect(rule.Verbs).NotTo(ContainElement("impersonate"))
	}

	var tenantBinding rbacv1.RoleBinding
	err := cl.Get(context.Background(), client.ObjectKey{Name: tenantAdminRoleName(aitenant), Namespace: "ai-tenant-team-a"}, &tenantBinding)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	var aitenantRole rbacv1.Role
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: aitenantAccessRoleName(aitenant), Namespace: tenantreconcile.DefaultAITenantNamespace}, &aitenantRole)).To(Succeed())
	g.Expect(aitenantRole.Rules).NotTo(BeEmpty())

	var aitenantBinding rbacv1.RoleBinding
	err = cl.Get(context.Background(), client.ObjectKey{Name: aitenantAccessRoleName(aitenant), Namespace: tenantreconcile.DefaultAITenantNamespace}, &aitenantBinding)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	g.Expect(updated.Status.GatewayRef).To(Equal(maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "team-a",
	}))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(ready.Reason).To(Equal("Reconciled"))

	oidcReady := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionOIDCReady)
	g.Expect(oidcReady).NotTo(BeNil())
	g.Expect(oidcReady.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(oidcReady.Reason).To(Equal(oidcprobe.ReasonAvailable))
}

func TestAITenantReconcile_PersistsGatewayStatusBeforeTenantCreate(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	gateway := existingAITenantGateway("team-a")

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, gateway).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*maasv1alpha1.MaasTenantConfig); ok {
					var current maasv1alpha1.AITenant
					g.Expect(c.Get(ctx, key, &current)).To(Succeed())
					g.Expect(current.Status.GatewayRef).To(Equal(maasv1alpha1.TenantGatewayRef{
						Name:      "team-a",
						Namespace: "openshift-ingress",
					}))
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	reconcileAITenantToActive(t, r, key)
}

// TestAITenantReconcile_StatusUpdateRetriesOnConflict reproduces a concurrent
// writer bumping the AITenant resourceVersion between the reconciler's read and
// its status write. The status update must re-read the live object and retry
// instead of failing the reconcile into backoff: a dropped phase/Ready stamp
// here leaves the ai-gateway-controller reporting "AITenant is not DeployReady
// yet" and re-applying per-tenant payloads in a loop.
func TestAITenantReconcile_StatusUpdateRetriesOnConflict(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	gateway := existingAITenantGateway("team-a")

	const concurrentCondition = "ConsumerPortalProxyReady"
	raced := false
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, gateway).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName != "status" {
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				}
				if at, ok := obj.(*maasv1alpha1.AITenant); ok && at.Name == key.Name && !raced {
					raced = true
					// Simulate a concurrent writer on the AITenant (e.g. the
					// ai-gateway-controller) winning the race with a condition
					// of its own, which the reconciler's stale copy lacks.
					live := &maasv1alpha1.AITenant{}
					if err := c.Get(ctx, key, live); err != nil {
						return err
					}
					apimeta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
						Type: concurrentCondition, Status: metav1.ConditionTrue, Reason: "Available",
					})
					if err := c.Status().Update(ctx, live); err != nil {
						return err
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	reconcileAITenantToActive(t, r, key)
	g.Expect(raced).To(BeTrue(), "interceptor never simulated a concurrent AITenant write; test did not exercise the retry path")

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(ready.Reason).To(Equal("Reconciled"))
	// The retry re-reads the live object, so the concurrent writer's change
	// must survive the status update.
	g.Expect(apimeta.IsStatusConditionTrue(updated.Status.Conditions, concurrentCondition)).To(BeTrue())
}
func TestAITenantReconcile_DefaultTenantCreatesConfigBeforeGatewayReady(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantreconcile.DefaultAITenantName,
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	g.Expect(updated.Status.GatewayRef).To(Equal(maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      tenantreconcile.DefaultAITenantName,
	}))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("GatewayCheckFailed"))
	g.Expect(ready.Message).To(ContainSubstring("must be created by a network or cluster administrator"))

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: "models-as-a-service",
	}, &tenant)).To(Succeed())
	g.Expect(tenant.Labels).To(HaveKeyWithValue(aitenantManagedLabel, "true"))
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, tenantreconcile.DefaultAITenantName))

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "models-as-a-service"}, &ns)).To(Succeed())
}

func TestAITenantReconcile_CustomTenantWaitsForGatewayBeforeCreatingResources(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-missing-gw",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}
	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	err = cl.Get(context.Background(), client.ObjectKey{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: "ai-tenant-team-missing-gw",
	}, &maasv1alpha1.MaasTenantConfig{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	err = cl.Get(context.Background(), client.ObjectKey{Name: "ai-tenant-team-missing-gw"}, &corev1.Namespace{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestAITenantReconcile_RetriesTenantConfigAfterNamespaceNotFound(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-retry",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
		},
	}
	tenantNamespace := "ai-tenant-team-retry"
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNamespace}}
	gateway := existingAITenantGateway(aitenant.Name)

	namespaceNotFound := true
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, namespace, gateway).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*maasv1alpha1.MaasTenantConfig); ok && namespaceNotFound {
					namespaceNotFound = false
					return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, obj.GetNamespace())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}
	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))
	err = cl.Get(context.Background(), client.ObjectKey{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: tenantNamespace,
	}, &maasv1alpha1.MaasTenantConfig{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	var pending maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &pending)).To(Succeed())
	ready := apimeta.FindStatusCondition(pending.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("TenantNamespacePending"))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))
	g.Expect(cl.Get(context.Background(), client.ObjectKey{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: tenantNamespace,
	}, &maasv1alpha1.MaasTenantConfig{})).To(Succeed())
}

func TestAITenantReconcile_ExplicitGatewayNameResolvesExistingGateway(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-explicit",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "network-approved-gw"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("network-approved-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.GatewayRef).To(Equal(maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "network-approved-gw",
	}))

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-explicit"}, &tenant)).To(Succeed())
}

func TestAITenantReconcile_MigratesAndDeletesPreExistingTenant(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	const tenantPrefix = "team-adoptcfg"
	tenantID := tenantPrefix + strings.Repeat("a", 35-len(tenantPrefix))
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(tenantID, "models-as-a-service")

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantID,
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			OIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "https://issuer.example.com/realms/adoptcfg",
				ClientID:  "adoptcfg-client",
			},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNamespace}}
	maxExpirationDays := int32(45)
	preExistingTenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: tenantNamespace,
		},
		Spec: maasv1alpha1.TenantSpec{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Namespace: "openshift-ingress",
				Name:      "old-gateway",
			},
			APIKeys: &maasv1alpha1.TenantAPIKeysConfig{
				MaxExpirationDays: &maxExpirationDays,
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, preExistingTenant, existingAITenantGateway("old-gateway")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
		OIDCProbe: func(_ context.Context, _ string, _ *x509.CertPool) oidcprobe.Result {
			return oidcprobe.Result{OK: true, Reason: oidcprobe.ReasonAvailable, Message: "fake probe OK"}
		},
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	var readyConfig maasv1alpha1.MaasTenantConfig
	readyConfigKey := client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNamespace}
	g.Expect(cl.Get(context.Background(), readyConfigKey, &readyConfig)).To(Succeed())
	apimeta.SetStatusCondition(&readyConfig.Status.Conditions, metav1.Condition{
		Type:               tenantreconcile.ReadyConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "Reconciled",
		ObservedGeneration: readyConfig.Generation,
		LastTransitionTime: metav1.Now(),
	})
	g.Expect(cl.Update(context.Background(), &readyConfig)).To(Succeed())

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	// OIDC is configured and healthy, so the happy path does not requeue:
	// only an unhealthy issuer is re-probed on a timer.
	g.Expect(res).To(Equal(ctrl.Result{}))

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Spec.Gateway).NotTo(BeNil())
	g.Expect(updated.Spec.Gateway.Name).To(Equal("old-gateway"))

	var config maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNamespace}, &config)).To(Succeed())
	g.Expect(config.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, tenantID))
	g.Expect(config.Labels).To(HaveKeyWithValue(tenantreconcile.LabelManagedByAITenant, "true"))
	g.Expect(config.Labels).To(HaveKeyWithValue(tenantreconcile.LabelTenantName, tenantID))
	g.Expect(config.Labels).To(HaveKeyWithValue(tenantreconcile.LabelTenantNamespace, tenantNamespace))
	g.Expect(config.Spec.APIKeys).NotTo(BeNil())
	g.Expect(config.Spec.APIKeys.MaxExpirationDays).NotTo(BeNil())
	g.Expect(*config.Spec.APIKeys.MaxExpirationDays).To(Equal(maxExpirationDays))

	var tenant maasv1alpha1.Tenant
	err = cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.TenantInstanceName, Namespace: tenantNamespace}, &tenant)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestAITenantReconcile_AdoptsDefaultTenant(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	const tenantNamespace = "models-as-a-service"
	maxExpirationDays := int32(45)
	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
		Name:      tenantreconcile.DefaultAITenantName,
		Namespace: tenantreconcile.DefaultAITenantNamespace,
	}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNamespace}}
	legacyTenant := &maasv1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{
		Name:      maasv1alpha1.TenantInstanceName,
		Namespace: tenantNamespace,
	}, Spec: maasv1alpha1.TenantSpec{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "old-gateway",
	}, APIKeys: &maasv1alpha1.TenantAPIKeysConfig{
		MaxExpirationDays: &maxExpirationDays,
	}}}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, legacyTenant, existingAITenantGateway("old-gateway")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  tenantNamespace,
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	for range 3 {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
	}

	var config maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNamespace}, &config)).To(Succeed())
	g.Expect(config.Labels).To(HaveKeyWithValue(tenantreconcile.LabelManagedByAITenant, "true"))
	g.Expect(config.Labels).To(HaveKeyWithValue(tenantreconcile.LabelTenantName, tenantreconcile.DefaultAITenantName))
	g.Expect(config.Labels).To(HaveKeyWithValue(tenantreconcile.LabelTenantNamespace, tenantNamespace))
	g.Expect(config.Spec.APIKeys).NotTo(BeNil())
	g.Expect(config.Spec.APIKeys.MaxExpirationDays).NotTo(BeNil())
	g.Expect(*config.Spec.APIKeys.MaxExpirationDays).To(Equal(maxExpirationDays))
}

func TestAITenantReconcile_RemovesLegacyTenantWithStaleFinalizerAfterMigration(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-stalefinalizer",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-tenant-team-stalefinalizer"}}
	// Simulates an install upgraded from a pre-MaasTenantConfig version, where a
	// reconciler used to add tenantFinalizer directly to Tenant objects. No reconciler
	// for the Tenant kind exists anymore, so nothing else would ever remove this.
	preExistingTenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       maasv1alpha1.TenantInstanceName,
			Namespace:  "ai-tenant-team-stalefinalizer",
			Finalizers: []string{tenantFinalizer},
		},
		Spec: maasv1alpha1.TenantSpec{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Namespace: "openshift-ingress",
				Name:      "old-gateway",
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, preExistingTenant, existingAITenantGateway("old-gateway")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	for i := 0; i < 3; i++ {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
	}

	var tenant maasv1alpha1.Tenant
	err := cl.Get(context.Background(), client.ObjectKey{
		Name:      maasv1alpha1.TenantInstanceName,
		Namespace: "ai-tenant-team-stalefinalizer",
	}, &tenant)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestCleanupMigratedLegacyTenant(t *testing.T) {
	tenantNamespace := "ai-tenant-team-cleanup"
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-cleanup",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	maxExpirationDays := int32(30)
	telemetryEnabled := true

	newConfig := func() *maasv1alpha1.MaasTenantConfig {
		config := &maasv1alpha1.MaasTenantConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      maasv1alpha1.MaasTenantConfigInstanceName,
				Namespace: tenantNamespace,
			},
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				APIKeys:   &maasv1alpha1.TenantAPIKeysConfig{MaxExpirationDays: &maxExpirationDays},
				Telemetry: &maasv1alpha1.TenantTelemetryConfig{Enabled: &telemetryEnabled},
			},
		}
		applyAITenantMetadata(config, aitenant, tenantNamespace)
		return config
	}
	newLegacy := func() *maasv1alpha1.Tenant {
		return &maasv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{
				Name:      maasv1alpha1.TenantInstanceName,
				Namespace: tenantNamespace,
				Annotations: map[string]string{
					legacyDeprecatedByAnnotation: maasv1alpha1.MaasTenantConfigKind,
					legacyMigratedToAnnotation:   maasv1alpha1.MaasTenantConfigInstanceName,
				},
			},
			Spec: maasv1alpha1.TenantSpec{
				APIKeys:   &maasv1alpha1.TenantAPIKeysConfig{MaxExpirationDays: &maxExpirationDays},
				Telemetry: &maasv1alpha1.TenantTelemetryConfig{Enabled: &telemetryEnabled},
			},
		}
	}

	tests := []struct {
		name          string
		includeConfig bool
		mutateConfig  func(*maasv1alpha1.MaasTenantConfig)
		mutateLegacy  func(*maasv1alpha1.Tenant)
		wantDeleted   bool
	}{
		{
			name:          "deletes marked legacy Tenant after verified migration",
			includeConfig: true,
			wantDeleted:   true,
		},
		{
			name:          "keeps legacy Tenant when MaasTenantConfig is absent",
			includeConfig: false,
		},
		{
			name:          "keeps legacy Tenant without controller migration marker",
			includeConfig: true,
			mutateLegacy: func(legacy *maasv1alpha1.Tenant) {
				delete(legacy.Annotations, legacyMigratedToAnnotation)
			},
		},
		{
			name:          "keeps legacy Tenant with unexpected migration target",
			includeConfig: true,
			mutateLegacy: func(legacy *maasv1alpha1.Tenant) {
				legacy.Annotations[legacyMigratedToAnnotation] = "other-config"
			},
		},
		{
			name:          "keeps legacy Tenant when config belongs to another AITenant",
			includeConfig: true,
			mutateConfig: func(config *maasv1alpha1.MaasTenantConfig) {
				config.Annotations[aitenantNameAnnotation] = "another-tenant"
			},
		},
		{
			name:          "keeps legacy Tenant when config tenant namespace marker does not match",
			includeConfig: true,
			mutateConfig: func(config *maasv1alpha1.MaasTenantConfig) {
				config.Labels[tenantreconcile.LabelTenantNamespace] = "ai-tenant-other"
			},
		},
		{
			name:          "keeps legacy Tenant while config is terminating",
			includeConfig: true,
			mutateConfig: func(config *maasv1alpha1.MaasTenantConfig) {
				now := metav1.Now()
				config.DeletionTimestamp = &now
				config.Finalizers = []string{"test.example.com/hold"}
			},
		},
		{
			name:          "keeps legacy Tenant claimed by another AITenant",
			includeConfig: true,
			mutateLegacy: func(legacy *maasv1alpha1.Tenant) {
				legacy.Annotations[aitenantNameAnnotation] = "another-tenant"
				legacy.Annotations[aitenantNamespaceAnnotation] = tenantreconcile.DefaultAITenantNamespace
			},
		},
		{
			name:          "keeps legacy Tenant when API key config was not copied",
			includeConfig: true,
			mutateConfig: func(config *maasv1alpha1.MaasTenantConfig) {
				config.Spec.APIKeys = nil
			},
		},
		{
			name:          "keeps legacy Tenant when telemetry config was not copied",
			includeConfig: true,
			mutateConfig: func(config *maasv1alpha1.MaasTenantConfig) {
				config.Spec.Telemetry = nil
			},
		},
		{
			name:          "keeps legacy Tenant when config has different API key settings",
			includeConfig: true,
			mutateConfig: func(config *maasv1alpha1.MaasTenantConfig) {
				differentDays := int32(90)
				config.Spec.APIKeys = &maasv1alpha1.TenantAPIKeysConfig{MaxExpirationDays: &differentDays}
			},
		},
		{
			name:          "keeps legacy Tenant when config has different telemetry settings",
			includeConfig: true,
			mutateConfig: func(config *maasv1alpha1.MaasTenantConfig) {
				differentEnabled := false
				config.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{Enabled: &differentEnabled}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			s := aitenantTestScheme(t)
			legacy := newLegacy()
			if tt.mutateLegacy != nil {
				tt.mutateLegacy(legacy)
			}
			objects := []client.Object{legacy}
			if tt.includeConfig {
				config := newConfig()
				if tt.mutateConfig != nil {
					tt.mutateConfig(config)
				}
				objects = append(objects, config)
			}
			unexpected := &maasv1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: "unexpected-tenant", Namespace: tenantNamespace},
			}
			objects = append(objects, unexpected)

			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
			r := &AITenantReconciler{Client: cl, APIReader: cl}
			g.Expect(r.cleanupMigratedLegacyTenant(context.Background(), aitenant, tenantNamespace)).To(Succeed())

			err := cl.Get(context.Background(), client.ObjectKeyFromObject(legacy), &maasv1alpha1.Tenant{})
			if tt.wantDeleted {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				g.Expect(r.cleanupMigratedLegacyTenant(context.Background(), aitenant, tenantNamespace)).To(Succeed())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(cl.Get(context.Background(), client.ObjectKeyFromObject(unexpected), &maasv1alpha1.Tenant{})).To(Succeed())
		})
	}
}

func TestAITenantReconcile_IgnoresLegacyDefaultGatewayForNonDefaultTenant(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-migrateme",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-tenant-team-migrateme"}}
	legacyTenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "ai-tenant-team-migrateme",
		},
		Spec: maasv1alpha1.TenantSpec{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Namespace: "openshift-ingress",
				Name:      "maas-default-gateway",
			},
		},
	}
	defaultGatewayClaim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayClaimName(maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "maas-default-gateway"}),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels: map[string]string{
				"maas.opendatahub.io/gateway-claim": "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      tenantreconcile.DefaultAITenantName,
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
		Data: map[string]string{
			"gatewayNamespace": "openshift-ingress",
			"gatewayName":      "maas-default-gateway",
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(
			aitenant,
			ns,
			legacyTenant,
			defaultGatewayClaim,
			existingAITenantGateway("maas-default-gateway"),
			existingAITenantGateway("team-migrateme"),
		).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayName:      "maas-default-gateway",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	g.Expect(updated.Spec.Gateway).To(BeNil())
	g.Expect(updated.Status.GatewayRef).To(Equal(maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "team-migrateme",
	}))

	var config maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-migrateme"}, &config)).To(Succeed())
	g.Expect(config.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, "team-migrateme"))
}

func TestAITenantReconcile_RetriesLegacyMigration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failRead bool
		message  string
	}{
		{name: "legacy Gateway still claimed", message: "already claimed by AITenant"},
		{name: "temporary legacy Tenant read failure", failRead: true, message: "legacy Tenant unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			ns := tenantreconcile.DefaultAITenantNamespace
			tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
				Name: "migrating", Namespace: ns, UID: "migrating-uid", Finalizers: []string{aitenantFinalizer},
			}}
			r := &AITenantReconciler{Scheme: aitenantTestScheme(t), GatewayNamespace: "openshift-ingress"}
			ref := maasv1alpha1.TenantGatewayRef{Namespace: r.GatewayNamespace, Name: "previous"}
			legacy := &maasv1alpha1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.TenantInstanceName, Namespace: r.tenantNamespaceName(tenant)},
				Spec:       maasv1alpha1.TenantSpec{GatewayRef: ref},
			}
			cl := fake.NewClientBuilder().WithScheme(r.Scheme).WithStatusSubresource(tenant).
				WithObjects(tenant, legacy, existingAITenantGateway(ref.Name)).Build()
			r.APIReader = cl
			r.Client = cl

			// The new tenant's implicit Gateway is free. Only the migration patch requests the held Gateway.
			holder := &maasv1alpha1.AITenant{
				ObjectMeta: metav1.ObjectMeta{Name: "holder", Namespace: ns, UID: "holder-uid"},
				Spec:       maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "missing"}},
			}
			if tc.failRead {
				r.APIReader = interceptor.NewClient(cl, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*maasv1alpha1.Tenant); ok {
							return errors.New("legacy Tenant unavailable")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			} else {
				g.Expect(cl.Create(ctx, holder)).To(Succeed())
				g.Expect(r.ensureGatewayClaim(ctx, holder, ref)).To(Succeed())
				validator := &webhook.AITenantValidator{Client: cl, AITenantNamespace: ns, GatewayNamespace: r.GatewayNamespace}
				r.Client = interceptor.NewClient(cl, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if updated, ok := obj.(*maasv1alpha1.AITenant); ok {
							if _, err := validator.ValidateUpdate(ctx, tenant, updated); err != nil {
								return err
							}
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			}

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)}
			result, err := r.Reconcile(ctx, req)
			g.Expect(err).NotTo(HaveOccurred())
			var current maasv1alpha1.AITenant
			g.Expect(cl.Get(ctx, req.NamespacedName, &current)).To(Succeed())
			g.Expect(current.Spec.Gateway).To(BeNil())
			ready := apimeta.FindStatusCondition(current.Status.Conditions, maasv1alpha1.AITenantConditionReady)
			g.Expect(ready).To(HaveField("Reason", "LegacyTenantMigrationFailed"))
			g.Expect(ready.Message).To(ContainSubstring(tc.message))
			g.Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			// An unchanged failure status must keep the retry scheduled.
			result, err = r.Reconcile(ctx, req)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			// Neither recovery generates a watched event. Run the scheduled retry.
			if tc.failRead {
				r.APIReader = cl
			} else {
				g.Expect(r.deleteGatewayClaim(ctx, holder)).To(Succeed())
			}
			result, err = r.Reconcile(ctx, req)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(time.Second))
			g.Expect(cl.Get(ctx, req.NamespacedName, &current)).To(Succeed())
			g.Expect(current.Spec.Gateway).To(HaveField("Name", ref.Name))
		})
	}
}

func TestAITenantReconcile_LegacyGatewayNamespaceMismatchFailsMigration(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-mismatch",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-tenant-team-mismatch"}}
	legacyTenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "ai-tenant-team-mismatch",
		},
		Spec: maasv1alpha1.TenantSpec{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Namespace: "custom-gateway-ns",
				Name:      "team-mismatch-gateway",
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, legacyTenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("LegacyTenantMigrationFailed"))
	g.Expect(ready.Message).To(ContainSubstring("spec.gatewayRef.namespace"))
	g.Expect(ready.Message).To(ContainSubstring("custom-gateway-ns"))

	var config maasv1alpha1.MaasTenantConfig
	err = cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-mismatch"}, &config)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	var preserved maasv1alpha1.Tenant
	g.Expect(cl.Get(context.Background(), client.ObjectKeyFromObject(legacyTenant), &preserved)).To(Succeed())
	g.Expect(preserved.Annotations).NotTo(HaveKey(legacyMigratedToAnnotation))
}

func TestAITenantReconcile_LabelsPreExistingDerivedNamespace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-b",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-tenant-team-b"}}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, existingAITenantGateway("team-b")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var updatedNS corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "ai-tenant-team-b"}, &updatedNS)).To(Succeed())
	g.Expect(updatedNS.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, "team-b"))
	g.Expect(updatedNS.Annotations).NotTo(HaveKey(aitenantCreatedAnnotation))
}

func TestAITenantReconcile_RejectsWrongInfraNamespace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-wrong-infra",
			Namespace: "other-infra",
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantTwice(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("InvalidPlacement"))
	g.Expect(ready.Message).To(ContainSubstring(`configured AITenant infrastructure namespace "` + tenantreconcile.DefaultAITenantNamespace + `"`))
	g.Expect(apierrors.IsNotFound(cl.Get(context.Background(), client.ObjectKey{Name: "ai-tenant-team-wrong-infra"}, &corev1.Namespace{}))).To(BeTrue())
}

func TestAITenantReconcile_RejectsProtectedNamespace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-d",
			Namespace: "opendatahub",
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantTwice(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("InvalidPlacement"))
}

func TestAITenantReconcile_RejectsDerivedNamespaceOverDNSLabelLimit(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenantName := strings.Repeat("a", 54)
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      aitenantName,
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantTwice(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("InvalidPlacement"))
	g.Expect(ready.Message).To(ContainSubstring("derived tenant namespace"))
	g.Expect(ready.Message).To(ContainSubstring("must be no more than 63 characters"))
	g.Expect(apierrors.IsNotFound(cl.Get(context.Background(), client.ObjectKey{Name: tenantreconcile.TenantNamespaceForAITenant(aitenantName, "models-as-a-service")}, &corev1.Namespace{}))).To(BeTrue())
}

func TestAITenantReconcile_AllowsDefaultTenantNamespaceFromInfraNamespace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "models-as-a-service",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "maas-default-gateway"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("maas-default-gateway")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	g.Expect(updated.Status.TenantNamespace).To(Equal("models-as-a-service"))
	g.Expect(updated.Status.GatewayRef).To(Equal(maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "maas-default-gateway",
	}))

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "models-as-a-service"}, &tenant)).To(Succeed())
	g.Expect(tenant.Labels).To(HaveKeyWithValue(aiGatewayTenantLabel, "models-as-a-service"))
}

func TestAITenantReconcile_DefaultAITenantUsesConfiguredTenantNamespace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "models-as-a-service",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "maas-default-gateway"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("maas-default-gateway")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "custom-maas",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	g.Expect(updated.Status.TenantNamespace).To(Equal("custom-maas"))

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "custom-maas"}, &tenant)).To(Succeed())
	g.Expect(tenant.Labels).To(HaveKeyWithValue(aiGatewayTenantLabel, "models-as-a-service"))
	g.Expect(apierrors.IsNotFound(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "models-as-a-service"}, &maasv1alpha1.MaasTenantConfig{}))).To(BeTrue())
}

func TestAITenantReconcile_IdempotentWhenActive(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-idem",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("team-idem")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var afterActive maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &afterActive)).To(Succeed())
	g.Expect(afterActive.Status.Phase).To(Equal("Active"))

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var afterRepeat maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &afterRepeat)).To(Succeed())
	g.Expect(afterRepeat.Status.Phase).To(Equal("Active"))
	g.Expect(afterRepeat.Status).To(Equal(afterActive.Status))
}

func TestAITenantReconcile_DeletingTenantConfigBlocksActive(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-ghost",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	// Simulate a ghost MaasTenantConfig that is mid-deletion (has DeletionTimestamp
	// and a cleanup finalizer). This happens during reinstall when the old tenant
	// config is still cleaning up while a new AITenant is created.
	now := metav1.Now()
	ghostTenantConfig := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace:         "ai-tenant-team-ghost",
			DeletionTimestamp: &now,
			Finalizers:        []string{tenantFinalizer},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-ghost",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-tenant-team-ghost"}}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ghostTenantConfig, ns, existingAITenantGateway("team-ghost")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}

	// First reconcile adds the finalizer.
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	// Second reconcile should detect the deleting MaasTenantConfig and NOT go Active.
	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("TenantConfigReconcileFailed"))
	g.Expect(ready.Message).To(ContainSubstring("being deleted"))

	// Simulate the ghost finalizer completing: remove finalizer so the object can be deleted.
	var ghost maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-ghost"}, &ghost)).To(Succeed())
	controllerutil.RemoveFinalizer(&ghost, tenantFinalizer)
	g.Expect(cl.Update(ctx, &ghost)).To(Succeed())

	// After the ghost is gone, reconciliation should create a new MaasTenantConfig
	// but remain Pending until the tenant controller reports the runtime Ready.
	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Pending"))
	readyAfter := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(readyAfter).NotTo(BeNil())
	g.Expect(readyAfter.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(readyAfter.Reason).To(Equal("TenantConfigNotReady"))

	var replacement maasv1alpha1.MaasTenantConfig
	replacementKey := client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-ghost"}
	g.Expect(cl.Get(ctx, replacementKey, &replacement)).To(Succeed())
	apimeta.SetStatusCondition(&replacement.Status.Conditions, metav1.Condition{
		Type:               tenantreconcile.ReadyConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "Reconciled",
		ObservedGeneration: replacement.Generation,
		LastTransitionTime: metav1.Now(),
	})
	g.Expect(cl.Update(ctx, &replacement)).To(Succeed())

	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	readyAfter = apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(readyAfter).NotTo(BeNil())
	g.Expect(readyAfter.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(readyAfter.Reason).To(Equal("Reconciled"))
}

func TestAITenantReconcile_RejectsNamespaceOwnedByAnotherAITenant(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-conflict",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ai-tenant-team-conflict",
			Annotations: map[string]string{
				aitenantNameAnnotation:      "other-aitenant",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, existingAITenantGateway("team-conflict")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Failed"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("TenantNamespaceFailed"))
	g.Expect(ready.Message).To(ContainSubstring("another AITenant"))
}

func TestAITenantReconcile_DeletionCleansOwnedResourcesButPreservesNamespaceAndUserObjects(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-del",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
			Annotations: map[string]string{
				aitenantAPIKeysRevokedAnnotation: "true",
			},
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ai-tenant-team-del",
			Annotations: map[string]string{
				aitenantNameAnnotation:       "team-del",
				aitenantNamespaceAnnotation:  tenantreconcile.DefaultAITenantNamespace,
				aitenantCreatedAnnotation:    "true",
				"customer.example.com/owner": "alice",
			},
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":         "maas-controller",
				"app.kubernetes.io/part-of":            tenantreconcile.ComponentName,
				aitenantManagedLabel:                   "true",
				aiGatewayTenantLabel:                   "team-del",
				"opendatahub.io/generated-namespace":   "true",
				"maas.opendatahub.io/tenant-name":      "team-del",
				"maas.opendatahub.io/tenant-namespace": "ai-tenant-team-del",
				"customer.example.com/purpose":         "other-work",
			},
		},
	}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantAdminRoleName(aitenant),
			Namespace: "ai-tenant-team-del",
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-del",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantAdminRoleName(aitenant),
			Namespace: "ai-tenant-team-del",
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-del",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: tenantAdminRoleName(aitenant)},
	}
	userBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-del-manual-admin",
			Namespace: "ai-tenant-team-del",
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: tenantAdminRoleName(aitenant)},
		Subjects: []rbacv1.Subject{
			{Kind: "User", APIGroup: rbacv1.GroupName, Name: "alice@example.com"},
		},
	}
	userSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-extra-secret",
			Namespace: "ai-tenant-team-del",
		},
		Type: corev1.SecretTypeOpaque,
	}
	objRole := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      aitenantAccessRoleName(aitenant),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-del",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	objBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      aitenantAccessRoleName(aitenant),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-del",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: aitenantAccessRoleName(aitenant)},
	}
	gateway := existingAITenantGateway("team-del")
	gateway.Labels[aiGatewayTenantLabel] = "preexisting-value"
	gateway.Annotations[aitenantNameAnnotation] = "team-del"
	gatewayAuthPolicy := tenantGatewayPolicy(t, gateway.Name, "team-del-maas-auth")

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, gateway, gatewayAuthPolicy, role, binding, userBinding, userSecret, objRole, objBinding).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureGatewayClaim(ctx, aitenant, r.gatewayRefFor(aitenant))).To(Succeed())
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Duration(0)))

	var survivingGateway gatewayapiv1.Gateway
	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: "openshift-ingress", Name: "team-del"}, &survivingGateway)).To(Succeed())
	g.Expect(survivingGateway.Labels).To(HaveKeyWithValue(aiGatewayTenantLabel, "preexisting-value"))
	g.Expect(survivingGateway.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, "team-del"))

	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Namespace: "ai-tenant-team-del", Name: maasv1alpha1.MaasTenantConfigInstanceName}, &maasv1alpha1.MaasTenantConfig{}))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Namespace: "ai-tenant-team-del", Name: maasv1alpha1.TenantInstanceName}, &maasv1alpha1.Tenant{}))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Namespace: "ai-tenant-team-del", Name: tenantAdminRoleName(aitenant)}, &rbacv1.Role{}))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: aitenantAccessRoleName(aitenant)}, &rbacv1.Role{}))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Namespace: "ai-tenant-team-del", Name: tenantAdminRoleName(aitenant)}, &rbacv1.RoleBinding{}))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: aitenantAccessRoleName(aitenant)}, &rbacv1.RoleBinding{}))).To(BeTrue())
	err = cl.Get(ctx, client.ObjectKeyFromObject(gatewayAuthPolicy), gatewayAuthPolicy)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	var survivingNS corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "ai-tenant-team-del"}, &survivingNS)).To(Succeed())
	g.Expect(survivingNS.DeletionTimestamp.IsZero()).To(BeTrue())
	g.Expect(survivingNS.Annotations).NotTo(HaveKey(aitenantNameAnnotation))
	g.Expect(survivingNS.Annotations).NotTo(HaveKey(aitenantNamespaceAnnotation))
	g.Expect(survivingNS.Annotations).NotTo(HaveKey(aitenantCreatedAnnotation))
	g.Expect(survivingNS.Labels).NotTo(HaveKey("app.kubernetes.io/managed-by"))
	g.Expect(survivingNS.Labels).NotTo(HaveKey("app.kubernetes.io/part-of"))
	g.Expect(survivingNS.Labels).NotTo(HaveKey(aitenantManagedLabel))
	g.Expect(survivingNS.Labels).NotTo(HaveKey(aiGatewayTenantLabel))
	g.Expect(survivingNS.Labels).NotTo(HaveKey(tenantreconcile.LabelTenantName))
	g.Expect(survivingNS.Labels).NotTo(HaveKey(tenantreconcile.LabelTenantNamespace))
	g.Expect(survivingNS.Labels).NotTo(HaveKey("opendatahub.io/generated-namespace"))
	g.Expect(survivingNS.Labels).To(HaveKeyWithValue("customer.example.com/purpose", "other-work"))
	g.Expect(survivingNS.Annotations).To(HaveKeyWithValue("customer.example.com/owner", "alice"))

	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: "ai-tenant-team-del", Name: "team-del-manual-admin"}, &rbacv1.RoleBinding{})).To(Succeed())
	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: "ai-tenant-team-del", Name: "user-extra-secret"}, &corev1.Secret{})).To(Succeed())

	var remaining maasv1alpha1.AITenant
	err = cl.Get(ctx, key, &remaining)
	if !apierrors.IsNotFound(err) {
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(remaining.Finalizers).NotTo(ContainElement(aitenantFinalizer))
	}
}

func TestAITenantUpsert_PatchesAfterCreateAlreadyExistsRace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-race",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "race-child",
			Namespace: "ai-tenant-team-race",
			Labels: map[string]string{
				"stale": "true",
			},
		},
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(existing).
		Build()
	reader := &firstNotFoundReader{
		Reader:   baseClient,
		first:    true,
		resource: schema.GroupResource{Resource: "configmaps"},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(existing).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, obj.GetName())
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:    cl,
		Scheme:    s,
		APIReader: reader,
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "race-child",
			Namespace: "ai-tenant-team-race",
		},
	}
	err := r.upsert(context.Background(), configMap, aitenant, func(obj client.Object) error {
		applyAITenantMetadata(obj, aitenant, tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, ""))
		cm, ok := obj.(*corev1.ConfigMap)
		g.Expect(ok).To(BeTrue())
		cm.Data = map[string]string{"fresh": "true"}
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())

	var updated corev1.ConfigMap
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Namespace: "ai-tenant-team-race", Name: "race-child"}, &updated)).To(Succeed())
	g.Expect(updated.Labels).To(HaveKeyWithValue(aiGatewayTenantLabel, "team-race"))
	g.Expect(updated.Data).To(HaveKeyWithValue("fresh", "true"))
}

func TestAITenantReconcile_OIDCStaysInAITenantSpec(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-oidc",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			OIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "https://issuer.example.com/realms/team-oidc",
				ClientID:  "team-oidc-client",
				TTL:       600,
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("team-oidc")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-oidc"}, &tenant)).To(Succeed())
	g.Expect(tenant.Spec.APIKeys).To(BeNil())
}

func TestAITenantReconcile_NoOIDCSetsTenantOIDCNil(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-nooidc",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("team-nooidc")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var tenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-nooidc"}, &tenant)).To(Succeed())
	g.Expect(tenant.Spec.APIKeys).To(BeNil())
}

func TestAITenantChildName_Truncation(t *testing.T) {
	g := NewWithT(t)
	name := "tenant-abcdefghijklmnopqrstuvwxyz-abcdefghijklmnopqrstuvwxyz-abcdefghijklmnopqrstuvwxyz"

	got := aitenantChildName(name, aitenantTenantAdminRoleSuffix)
	g.Expect(len(got)).To(BeNumerically("<=", 63))
	g.Expect(got).To(HavePrefix("aitenant-tenant-"))
	g.Expect(got).To(ContainSubstring("-tenant-admin-"))
}

func TestAITenantAPIKeyRevocationJobName_Truncation(t *testing.T) {
	g := NewWithT(t)

	g.Expect(aitenantAPIKeyRevocationJobName("team-revoke")).To(Equal("maas-api-revoke-keys-team-revoke"))

	name := strings.Repeat("a", 41)
	got := aitenantAPIKeyRevocationJobName(name)
	g.Expect(len(got)).To(BeNumerically("<=", validation.DNS1123LabelMaxLength-6))
	g.Expect(len(got + "-abcde")).To(BeNumerically("<=", validation.DNS1123LabelMaxLength))
	g.Expect(got).To(HavePrefix("maas-api-revoke-keys-"))
	g.Expect(got).NotTo(Equal("maas-api-revoke-keys-" + name))
}

func TestGatewayClaimName_Deterministic(t *testing.T) {
	g := NewWithT(t)

	ref := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "team-a"}
	name1 := gatewayClaimName(ref)
	name2 := gatewayClaimName(ref)
	g.Expect(name1).To(Equal(name2))
	g.Expect(name1).To(HavePrefix("gateway-claim-"))
	g.Expect(len(name1)).To(BeNumerically("<=", 63))
}

func TestGatewayClaimName_UniquenessAcrossRefs(t *testing.T) {
	g := NewWithT(t)

	refA := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "gw-a"}
	refB := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "gw-b"}
	g.Expect(gatewayClaimName(refA)).NotTo(Equal(gatewayClaimName(refB)))
}

func TestAITenantReconcile_GatewayClaimCreated(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-claim",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "team-claim-gw"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("team-claim-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))

	// Verify the gateway claim ConfigMap was created.
	gatewayRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "team-claim-gw"}
	claimName := gatewayClaimName(gatewayRef)
	var claim corev1.ConfigMap
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: claimName}, &claim)).To(Succeed())
	g.Expect(claim.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, "team-claim"))
	g.Expect(claim.Data).To(HaveKeyWithValue("gatewayNamespace", "openshift-ingress"))
	g.Expect(claim.Data).To(HaveKeyWithValue("gatewayName", "team-claim-gw"))
}

func TestAITenantReconcile_GatewayClaimBlocksDuplicateGateway(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	// Create the first AITenant and reconcile it to establish its claim.
	aitenant1 := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-first",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "shared-gw"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant1, existingAITenantGateway("shared-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key1 := types.NamespacedName{Name: aitenant1.Name, Namespace: aitenant1.Namespace}
	reconcileAITenantToActive(t, r, key1)

	var updated1 maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key1, &updated1)).To(Succeed())
	g.Expect(updated1.Status.Phase).To(Equal("Active"))

	// Now create a second AITenant referencing the same gateway.
	aitenant2 := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-second",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "shared-gw"},
		},
	}
	g.Expect(cl.Create(context.Background(), aitenant2)).To(Succeed())

	key2 := types.NamespacedName{Name: aitenant2.Name, Namespace: aitenant2.Namespace}

	// First reconcile adds the finalizer.
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key2})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Second))

	// Second reconcile should fail due to gateway claim conflict.
	res, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key2})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	var updated2 maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key2, &updated2)).To(Succeed())
	g.Expect(updated2.Status.Phase).To(Equal("Failed"))
	ready := apimeta.FindStatusCondition(updated2.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("GatewayClaimFailed"))
	g.Expect(ready.Message).To(ContainSubstring("already claimed"))
	g.Expect(ready.Message).To(ContainSubstring("team-first"))
}

func tenantGatewayPolicy(t *testing.T, gateway, name string) *unstructured.Unstructured {
	t.Helper()
	policy := newReadyGatewayAuthPolicy("openshift-ingress", name)
	policy.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "maas-controller"})
	NewWithT(t).Expect(unstructured.SetNestedMap(policy.Object, map[string]any{
		"group": gatewayapiv1.GroupVersion.Group, "kind": "Gateway", "name": gateway,
	}, "spec", "targetRef")).To(Succeed())
	return policy
}

func TestAITenantReconcile_RefusedTenantDeletionPreservesGateway(t *testing.T) {
	for _, tt := range []struct {
		name    string
		timeout time.Duration
	}{
		{"normal", 0},
		{"forced", time.Nanosecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			s := aitenantTestScheme(t)
			gw := gatewayWithMatchLabels("gw-a", map[string]string{"example.com/route": "true"})
			infra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub"}}
			owner := &maasv1alpha1.AITenant{
				ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace, UID: "a"},
				Spec:       maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: gw.Name}},
			}
			cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(owner).WithObjects(owner, gw, infra).Build()
			recorder := events.NewFakeRecorder(10)
			r := &AITenantReconciler{
				Client: cl, Scheme: s, APIReader: cl, AppNamespace: infra.Name,
				TenantNamespace: "models-as-a-service", GatewayNamespace: gw.Namespace,
				DeletionTimeout: tt.timeout, Recorder: recorder,
			}
			ownerKey := client.ObjectKeyFromObject(owner)
			reconcileAITenantToActive(t, r, ownerKey)
			policy := tenantGatewayPolicy(t, gw.Name, "gw-a-maas-auth")
			g.Expect(cl.Create(ctx, policy)).To(Succeed())
			claimKey := client.ObjectKey{Namespace: owner.Namespace, Name: gatewayClaimName(r.gatewayRefFor(owner))}

			// The new Gateway is missing, so team-a still holds the old claim.
			g.Expect(cl.Get(ctx, ownerKey, owner)).To(Succeed())
			owner.Spec.Gateway.Name = "gw-b"
			g.Expect(cl.Update(ctx, owner)).To(Succeed())
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: ownerKey})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cl.Get(ctx, ownerKey, owner)).To(Succeed())
			g.Expect(apimeta.FindStatusCondition(owner.Status.Conditions, maasv1alpha1.AITenantConditionReady)).To(HaveField("Reason", "GatewayCheckFailed"))

			refused := &maasv1alpha1.AITenant{
				ObjectMeta: metav1.ObjectMeta{Name: "team-b", Namespace: owner.Namespace, UID: "b"},
				Spec:       maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: gw.Name}},
			}
			g.Expect(cl.Create(ctx, refused)).To(Succeed())
			key := client.ObjectKeyFromObject(refused)
			reconcileAITenantTwice(t, r, key)
			g.Expect(cl.Get(ctx, key, refused)).To(Succeed())
			g.Expect(apimeta.FindStatusCondition(refused.Status.Conditions, maasv1alpha1.AITenantConditionReady)).To(HaveField("Reason", "GatewayClaimFailed"))
			setMapValue(&refused.Annotations, aitenantAPIKeysRevokedAnnotation, "true")
			g.Expect(cl.Update(ctx, refused)).To(Succeed())
			g.Expect(cl.Delete(ctx, refused)).To(Succeed())
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(apierrors.IsNotFound(cl.Get(ctx, key, refused))).To(BeTrue())
			if tt.timeout > 0 {
				g.Expect(recorder.Events).To(Receive(ContainSubstring("AITenantCleanupForced")))
			}

			var claim corev1.ConfigMap
			g.Expect(cl.Get(ctx, claimKey, &claim)).To(Succeed())
			g.Expect(metav1.IsControlledBy(&claim, owner)).To(BeTrue())
			g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
			g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(infra), infra)).To(Succeed())
			g.Expect(infra.Labels).To(HaveKeyWithValue("example.com/route", "true"))
			g.Expect(infra.Annotations).To(HaveKeyWithValue(gatewayLabelsAnnotation, `{"example.com/route":["gw-a"]}`))
		})
	}
}

func TestAITenantReconcile_GatewayChangeDuringDeletionReleasesOriginalLabels(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	s := aitenantTestScheme(t)
	tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
		Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace, UID: "a",
		Finalizers: []string{aitenantFinalizer}, Annotations: map[string]string{aitenantAPIKeysRevokedAnnotation: "true"},
	}}
	peer := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-b", Namespace: tenant.Namespace, UID: "b"}}
	infra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "opendatahub", Labels: map[string]string{"a": "true", "shared": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"a":["team-a"],"shared":["team-a","team-b"]}`},
	}}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(tenant).WithObjects(infra, peer).Build()
	r := &AITenantReconciler{Client: cl, Scheme: s, APIReader: cl, AppNamespace: infra.Name, GatewayNamespace: "openshift-ingress"}
	original, occupied := r.gatewayRefFor(tenant), r.gatewayRefFor(peer)
	tenant.Status.GatewayRef = original
	g.Expect(cl.Create(ctx, tenant)).To(Succeed())
	g.Expect(r.ensureGatewayClaim(ctx, tenant, original)).To(Succeed())
	g.Expect(r.ensureGatewayClaim(ctx, peer, occupied)).To(Succeed())

	key := client.ObjectKeyFromObject(tenant)
	g.Expect(cl.Delete(ctx, tenant)).To(Succeed())
	g.Expect(cl.Get(ctx, key, tenant)).To(Succeed())
	tenant.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: occupied.Name}
	g.Expect(cl.Update(ctx, tenant)).To(Succeed())

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, key, tenant))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Namespace: tenant.Namespace, Name: gatewayClaimName(original)}, &corev1.ConfigMap{}))).To(BeTrue())
	g.Expect(r.canCleanUpGateway(ctx, peer, occupied, "")).To(BeTrue())
	var got corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(infra), &got)).To(Succeed())
	g.Expect(got.Labels).NotTo(HaveKey("a"))
	g.Expect(got.Labels).To(HaveKeyWithValue("shared", "true"))
	g.Expect(got.Annotations).To(HaveKeyWithValue(gatewayLabelsAnnotation, `{"shared":["team-b"]}`))
}

func otherTenant(name, gateway string) *maasv1alpha1.AITenant {
	tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: tenantreconcile.DefaultAITenantNamespace, UID: "other",
	}}
	if gateway != "" {
		tenant.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: gateway}
	}
	return tenant
}

func inNamespace(tenant *maasv1alpha1.AITenant, namespace string) *maasv1alpha1.AITenant {
	tenant.Namespace = namespace
	return tenant
}

func withStatusGateway(tenant *maasv1alpha1.AITenant, gateway string) *maasv1alpha1.AITenant {
	tenant.Status.GatewayRef = maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: gateway}
	return tenant
}

func terminating(tenant *maasv1alpha1.AITenant, finalizer string) *maasv1alpha1.AITenant {
	now := metav1.Now()
	tenant.DeletionTimestamp = &now
	tenant.Finalizers = []string{finalizer}
	return tenant
}

func TestAITenantGatewayCleanupRequiresMatchingClaim(t *testing.T) {
	for _, tt := range []struct {
		name, status, spec, claimed, target string
		deletePolicy, removeLabel           bool
		unmanaged                           bool
		claimData                           map[string]string
		other                               *maasv1alpha1.AITenant
	}{
		{name: "missing claim", spec: "gw-a", target: "gw-a", deletePolicy: true, removeLabel: true},
		{name: "missing claim, gateway in another spec", spec: "gw-a", target: "gw-a", other: otherTenant("team-b", "gw-a")},
		{name: "missing claim, gateway is the default of another tenant", spec: "gw-a", target: "gw-a", other: otherTenant("gw-a", "")},
		{name: "missing claim, gateway in another status", spec: "gw-a", target: "gw-a", other: withStatusGateway(otherTenant("team-b", "gw-b"), "gw-a")},
		{name: "missing claim, tenant recreated", spec: "gw-a", target: "gw-a", other: otherTenant(tenantreconcile.DefaultAITenantName, "gw-a")},
		{name: "missing claim, another tenant still cleans up", spec: "gw-a", target: "gw-a", other: terminating(otherTenant("team-b", "gw-a"), aitenantFinalizer)},
		{name: "missing claim, another tenant has cleaned up", spec: "gw-a", target: "gw-a", other: terminating(otherTenant("team-b", "gw-a"), metav1.FinalizerDeleteDependents), deletePolicy: true, removeLabel: true},
		{name: "missing claim, tenant outside the AITenant namespace", spec: "gw-a", target: "gw-a", other: inNamespace(otherTenant("team-b", "gw-a"), "elsewhere"), deletePolicy: true, removeLabel: true},
		{name: "missing claim, another tenant on another gateway", spec: "gw-a", target: "gw-a", other: otherTenant("team-b", "gw-b"), deletePolicy: true, removeLabel: true},
		{name: "empty claim data", spec: "gw-a", claimed: "gw-a", target: "gw-a", claimData: map[string]string{}},
		{name: "mismatched claim data", spec: "gw-a", claimed: "gw-a", target: "gw-a", claimData: map[string]string{"gatewayNamespace": "openshift-ingress", "gatewayName": "gw-b"}},
		{name: "unmanaged policy", spec: "gw-a", claimed: "gw-a", target: "gw-a", unmanaged: true, removeLabel: true},
		{name: "owned status only", status: "gw-a", spec: "gw-b", claimed: "gw-a", target: "gw-a", deletePolicy: true, removeLabel: true},
		{name: "owned status only, spec gateway used by another tenant", status: "gw-a", spec: "gw-b", claimed: "gw-a", target: "gw-a", other: otherTenant("team-b", "gw-b"), deletePolicy: true},
		{name: "owned spec only", status: "gw-b", spec: "gw-a", claimed: "gw-a", target: "gw-b", deletePolicy: true, removeLabel: true},
		{name: "owned spec only, status gateway used by another tenant", status: "gw-b", spec: "gw-a", claimed: "gw-a", target: "gw-b", other: otherTenant("team-b", "gw-b"), removeLabel: true},
		{name: "different policy target", spec: "gw-a", claimed: "gw-a", target: "gw-b", removeLabel: true},
		{name: "retargeted default", spec: "gw-a", claimed: "gw-a", target: "gw-a", deletePolicy: true, removeLabel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			s := aitenantTestScheme(t)
			tenant := &maasv1alpha1.AITenant{
				ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.DefaultAITenantName, Namespace: tenantreconcile.DefaultAITenantNamespace},
				Spec:       maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: tt.spec}},
			}
			infra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub",
				Labels:      map[string]string{"route": "true"},
				Annotations: map[string]string{gatewayLabelsAnnotation: `{"route":["` + tt.spec + `"]}`},
			}}
			name := tt.spec
			if tt.status != "" {
				tenant.Status.GatewayRef = maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: tt.status}
				name = tt.status
			}
			policy := tenantGatewayPolicy(t, tt.target, name+"-maas-auth")
			if tt.unmanaged {
				policy.SetAnnotations(map[string]string{ManagedByODHOperator: "false"})
			}
			singleton := tenantGatewayPolicy(t, legacyDefaultGatewayName, maasGatewayAuthPolicyName)
			objects := []client.Object{infra, policy, singleton}
			if tt.other != nil {
				objects = append(objects, tt.other)
			}
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
			// The cache can miss a tenant that has just been created or moved.
			cached := interceptor.NewClient(cl, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*maasv1alpha1.AITenantList); ok {
						return errors.New("AITenants must be listed live")
					}
					return c.List(ctx, list, opts...)
				},
			})
			r := &AITenantReconciler{Client: cached, Scheme: s, APIReader: cl, AppNamespace: infra.Name, GatewayNamespace: policy.GetNamespace(), GatewayName: legacyDefaultGatewayName}
			if tt.claimed != "" {
				ref := maasv1alpha1.TenantGatewayRef{Namespace: r.GatewayNamespace, Name: tt.claimed}
				g.Expect(r.ensureGatewayClaim(ctx, tenant, ref)).To(Succeed())
				if tt.claimData != nil {
					var claim corev1.ConfigMap
					g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: tenant.Namespace, Name: gatewayClaimName(ref)}, &claim)).To(Succeed())
					claim.Data = tt.claimData
					g.Expect(cl.Update(ctx, &claim)).To(Succeed())
				}
			}
			g.Expect(r.deleteTenantGatewayAuthPolicy(ctx, tenant)).To(Succeed())
			g.Expect(r.cleanupGatewayLabelsOnDelete(ctx, tenant)).To(Succeed())
			g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(singleton), singleton)).To(Succeed())
			err := cl.Get(ctx, client.ObjectKeyFromObject(policy), policy)
			if tt.deletePolicy {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			var got corev1.Namespace
			g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(infra), &got)).To(Succeed())
			if tt.removeLabel {
				g.Expect(got.Labels).NotTo(HaveKey("route"))
			} else {
				g.Expect(got.Labels).To(HaveKeyWithValue("route", "true"))
			}
		})
	}
}

// deletedTenantsWithoutClaim returns a reconciler for tenants that are being
// deleted after the garbage collector has removed the claim on "gw-a".
func deletedTenantsWithoutClaim(t *testing.T, funcs interceptor.Funcs, tenants ...*maasv1alpha1.AITenant) (*AITenantReconciler, *unstructured.Unstructured) {
	t.Helper()
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	policy := tenantGatewayPolicy(t, "gw-a", "gw-a-maas-auth")
	objects := []client.Object{policy, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "opendatahub", Labels: map[string]string{"route": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"route":["gw-a"]}`},
	}}}
	for _, tenant := range tenants {
		tenant.Annotations = map[string]string{aitenantAPIKeysRevokedAnnotation: "true"}
		objects = append(objects, tenant)
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&maasv1alpha1.AITenant{}).WithObjects(objects...).WithInterceptorFuncs(funcs).Build()
	r := &AITenantReconciler{Client: cl, Scheme: s, APIReader: cl, AppNamespace: "opendatahub", TenantNamespace: "models-as-a-service", GatewayNamespace: policy.GetNamespace()}
	ref := r.gatewayRefFor(tenants[0])
	g.Expect(r.ensureGatewayClaim(t.Context(), tenants[0], ref)).To(Succeed())
	g.Expect(cl.Delete(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: tenants[0].Namespace, Name: gatewayClaimName(ref)}})).To(Succeed())
	return r, policy
}

func expectGatewayResources(t *testing.T, r *AITenantReconciler, policy *unstructured.Unstructured, present bool) {
	t.Helper()
	g := NewWithT(t)
	err := r.Get(t.Context(), client.ObjectKeyFromObject(policy), policy.DeepCopy())
	var infra corev1.Namespace
	g.Expect(r.Get(t.Context(), client.ObjectKey{Name: r.AppNamespace}, &infra)).To(Succeed())
	if present {
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(infra.Labels).To(HaveKeyWithValue("route", "true"))
		g.Expect(infra.Annotations).To(HaveKey(gatewayLabelsAnnotation))
		return
	}
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the AuthPolicy should be deleted")
	g.Expect(infra.Labels).NotTo(HaveKey("route"))
	g.Expect(infra.Annotations).NotTo(HaveKey(gatewayLabelsAnnotation))
}

// Foreground deletion and the deletion of the AITenant namespace remove the
// claim while the AITenant finalizer still waits.
func TestAITenantReconcile_DeletionAfterClaimIsGarbageCollected(t *testing.T) {
	for _, tt := range []struct {
		name    string
		timeout time.Duration
	}{
		{"normal", 0},
		{"forced", time.Nanosecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// given
			g := NewWithT(t)
			tenant := terminating(otherTenant("team-a", "gw-a"), aitenantFinalizer)
			r, policy := deletedTenantsWithoutClaim(t, interceptor.Funcs{}, tenant)
			r.DeletionTimeout = tt.timeout

			// when
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})

			// then
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(apierrors.IsNotFound(r.Get(t.Context(), client.ObjectKeyFromObject(tenant), tenant))).To(BeTrue())
			expectGatewayResources(t, r, policy, false)
		})
	}
}

func TestAITenantReconcile_LastDeletedTenantCleansUpGateway(t *testing.T) {
	for _, tt := range []struct {
		name         string
		order        []string
		spec, status string
	}{
		{"holder first", []string{"team-a", "team-b"}, "gw-a", "gw-a"},
		{"refused tenant first", []string{"team-b", "team-a"}, "gw-a", "gw-a"},
		{"refused tenant edited towards the gateway", []string{"team-a", "team-b"}, "gw-a", "gw-b"},
		{"refused tenant edited away from the gateway", []string{"team-a", "team-b"}, "gw-b", "gw-a"},
	} {
		order := tt.order
		t.Run(tt.name, func(t *testing.T) {
			// given
			g := NewWithT(t)
			holder := terminating(otherTenant("team-a", "gw-a"), aitenantFinalizer)
			refused := withStatusGateway(terminating(otherTenant("team-b", tt.spec), aitenantFinalizer), tt.status)
			holder.UID, refused.UID = "a", "b"
			// The garbage collector removes this finalizer after ours is gone.
			holder.Finalizers = append(holder.Finalizers, metav1.FinalizerDeleteDependents)
			r, policy := deletedTenantsWithoutClaim(t, interceptor.Funcs{}, holder, refused)
			var logs []string
			ctx := ctrl.LoggerInto(t.Context(), funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{}))
			reconcile := func(name string) {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: holder.Namespace, Name: name}})
				g.Expect(err).NotTo(HaveOccurred())
			}

			// when
			reconcile(order[0])

			// then
			expectGatewayResources(t, r, policy, true)
			for _, kept := range []string{"AuthPolicy gw-a-maas-auth", "labels of namespace opendatahub"} {
				g.Expect(logs).To(ContainElement(And(ContainSubstring(kept), ContainSubstring(order[1]))))
			}

			// when
			reconcile(order[1])

			// then
			expectGatewayResources(t, r, policy, false)
			g.Expect(logs).To(ContainElement(And(ContainSubstring("deleted"), ContainSubstring("gw-a-maas-auth"))))
		})
	}
}

// The default tenant uses maas-gateway-auth even while another tenant holds the
// claim on the default Gateway.
func TestAITenantReconcile_DefaultGatewayAuthPolicy(t *testing.T) {
	const defaultTenant, second = tenantreconcile.DefaultAITenantName, "team-b"
	for _, tt := range []struct {
		name, claimedBy, movedTo string
		deleted                  []string
		kept                     bool
	}{
		{name: "no claim, default tenant deleted first", deleted: []string{defaultTenant, second}},
		{name: "no claim, second tenant deleted first", deleted: []string{second, defaultTenant}},
		{name: "claimed by the default tenant, second tenant deleted last", claimedBy: defaultTenant, deleted: []string{defaultTenant, second}},
		{name: "claimed by the second tenant, default tenant deleted first", claimedBy: second, deleted: []string{defaultTenant, second}},
		{name: "claimed by the second tenant, second tenant deleted first", claimedBy: second, deleted: []string{second, defaultTenant}},
		{name: "no claim, default tenant lives", deleted: []string{second}, kept: true},
		{name: "claimed by the default tenant, default tenant lives", claimedBy: defaultTenant, deleted: []string{second}, kept: true},
		{name: "claimed by the second tenant, default tenant lives", claimedBy: second, deleted: []string{second}, kept: true},
		{name: "default tenant is moving away", claimedBy: defaultTenant, movedTo: "gw-missing", deleted: []string{second}, kept: true},
		{name: "default tenant has moved away", movedTo: "gw-b", deleted: []string{second}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// given
			g := NewWithT(t)
			ctx := t.Context()
			s := aitenantTestScheme(t)
			tenants := map[string]*maasv1alpha1.AITenant{}
			policy := tenantGatewayPolicy(t, legacyDefaultGatewayName, maasGatewayAuthPolicyName)
			objects := []client.Object{policy}
			for _, name := range []string{defaultTenant, second} {
				tenant := withStatusGateway(otherTenant(name, legacyDefaultGatewayName), legacyDefaultGatewayName)
				tenant.UID = types.UID(name)
				tenant.Finalizers = []string{aitenantFinalizer}
				tenant.Annotations = map[string]string{aitenantAPIKeysRevokedAnnotation: "true"}
				tenants[name] = tenant
				objects = append(objects, tenant)
			}
			cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(&maasv1alpha1.AITenant{}).WithObjects(objects...).Build()
			r := &AITenantReconciler{
				Client: cl, Scheme: s, APIReader: cl, AppNamespace: "opendatahub", TenantNamespace: "models-as-a-service",
				GatewayNamespace: policy.GetNamespace(), GatewayName: legacyDefaultGatewayName,
			}
			if tt.claimedBy != "" {
				g.Expect(r.ensureGatewayClaim(ctx, tenants[tt.claimedBy], r.gatewayRefFor(tenants[tt.claimedBy]))).To(Succeed())
			}
			if tt.movedTo != "" {
				moved := tenants[defaultTenant]
				g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(moved), moved)).To(Succeed())
				moved.Spec.Gateway.Name = tt.movedTo
				g.Expect(cl.Update(ctx, moved)).To(Succeed())
				g.Expect(cl.Status().Update(ctx, withStatusGateway(moved, tt.movedTo))).To(Succeed())
			}

			// when
			for _, name := range tt.deleted {
				g.Expect(cl.Delete(ctx, tenants[name])).To(Succeed())
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenants[name])})
				g.Expect(err).NotTo(HaveOccurred())
			}

			// then
			err := cl.Get(ctx, client.ObjectKeyFromObject(policy), policy)
			if tt.kept {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the AuthPolicy should be deleted")
			}
		})
	}
}

func TestAITenantReconcile_RetriesWhenTenantsCannotBeListed(t *testing.T) {
	// given
	g := NewWithT(t)
	failure := errors.New("temporary list error")
	fail := true
	tenant := terminating(otherTenant("team-a", "gw-a"), aitenantFinalizer)
	r, policy := deletedTenantsWithoutClaim(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*maasv1alpha1.AITenantList); ok && fail {
				fail = false
				return failure
			}
			return c.List(ctx, list, opts...)
		},
	}, tenant)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)}

	// when
	_, err := r.Reconcile(t.Context(), req)

	// then
	g.Expect(err).To(MatchError(failure))
	expectGatewayResources(t, r, policy, true)
	g.Expect(r.Get(t.Context(), req.NamespacedName, tenant)).To(Succeed())

	// when
	_, err = r.Reconcile(t.Context(), req)

	// then
	g.Expect(err).NotTo(HaveOccurred())
	expectGatewayResources(t, r, policy, false)
}

// Forced deletion has a single pass, so nothing comes back for what a
// concurrent write kept it from cleaning up.
func TestAITenantReconcile_ForcedDeletionRetriesConflicts(t *testing.T) {
	// given
	g := NewWithT(t)
	ctx := t.Context()
	s := aitenantTestScheme(t)
	tenant := otherTenant("team-a", "gw-a")
	infra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "opendatahub", Labels: map[string]string{"route": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"route":["gw-a"]}`},
	}}
	tenantNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-tenant-team-a"}}
	applyAITenantMetadata(tenantNamespace, tenant, tenantNamespace.Name)
	policy := tenantGatewayPolicy(t, "gw-a", "gw-a-maas-auth")
	written := map[string]bool{}
	writeConcurrently := func(ctx context.Context, c client.WithWatch, obj client.Object) error {
		if written[obj.GetName()] {
			return nil
		}
		written[obj.GetName()] = true
		live, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			return errors.New("not a client.Object")
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			return err
		}
		annotations := live.GetAnnotations()
		setMapValue(&annotations, "concurrent", "true")
		live.SetAnnotations(annotations)
		return c.Update(ctx, live)
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(tenant).WithObjects(infra, tenantNamespace, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				_, isPolicy := obj.(*unstructured.Unstructured)
				_, isClaim := obj.(*corev1.ConfigMap)
				if isPolicy || isClaim {
					if err := writeConcurrently(ctx, c, obj); err != nil {
						return err
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					if err := writeConcurrently(ctx, c, obj); err != nil {
						return err
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &AITenantReconciler{
		Client: cl, Scheme: s, APIReader: cl, AppNamespace: infra.Name, TenantNamespace: "models-as-a-service",
		GatewayNamespace: policy.GetNamespace(), DeletionTimeout: time.Nanosecond,
	}
	tenant.Finalizers = []string{aitenantFinalizer}
	tenant.Annotations = map[string]string{aitenantAPIKeysRevokedAnnotation: "true"}
	g.Expect(cl.Create(ctx, tenant)).To(Succeed())
	ref := r.gatewayRefFor(tenant)
	g.Expect(r.ensureGatewayClaim(ctx, tenant, ref)).To(Succeed())
	g.Expect(cl.Delete(ctx, tenant)).To(Succeed())

	// when
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(written).To(HaveLen(4))
	expectGatewayResources(t, r, policy, false)
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenantNamespace), tenantNamespace)).To(Succeed())
	g.Expect(tenantNamespace.Annotations).NotTo(HaveKey(aitenantNameAnnotation))
	g.Expect(tenantNamespace.Labels).NotTo(HaveKey(aiGatewayTenantLabel))
	claim := client.ObjectKey{Namespace: tenant.Namespace, Name: gatewayClaimName(ref)}
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, claim, &corev1.ConfigMap{}))).To(BeTrue())
}

func TestAITenantGatewayCleanupUsesLiveClaim(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	s := aitenantTestScheme(t)
	tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
		Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace, UID: "old",
	}}
	policy := tenantGatewayPolicy(t, tenant.Name, "team-a-maas-auth")
	infra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "opendatahub", Labels: map[string]string{"route": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"route":["team-a"]}`},
	}}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(policy, infra).Build()
	r := &AITenantReconciler{Client: cl, Scheme: s, AppNamespace: infra.Name, GatewayNamespace: policy.GetNamespace()}
	ref := r.gatewayRefFor(tenant)
	g.Expect(r.ensureGatewayClaim(ctx, tenant, ref)).To(Succeed())

	// Simulate a claim handoff while each target is fetched. Only the live
	// reader sees the new tenant UID. A cached or premature read sees the old one.
	targetRead := false
	r.APIReader = interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if claim, ok := obj.(*corev1.ConfigMap); ok {
				if targetRead {
					claim.OwnerReferences[0].UID = "new"
				}
			} else {
				targetRead = true
			}
			return nil
		},
	})
	g.Expect(r.deleteTenantGatewayAuthPolicy(ctx, tenant)).To(Succeed())
	targetRead = false
	g.Expect(r.cleanupGatewayLabelsOnDelete(ctx, tenant)).To(Succeed())
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
	var got corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(infra), &got)).To(Succeed())
	g.Expect(got.Labels).To(HaveKeyWithValue("route", "true"))
}

func TestAITenantReconcile_RetriesGatewayCleanupBeforeReleasingClaim(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	s := aitenantTestScheme(t)
	tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
		Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace, UID: "owner",
		Finalizers: []string{aitenantFinalizer}, Annotations: map[string]string{aitenantAPIKeysRevokedAnnotation: "true"},
	}}
	infra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "opendatahub", Labels: map[string]string{"route": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"route":["team-a"]}`},
	}}
	policy := tenantGatewayPolicy(t, tenant.Name, "team-a-maas-auth")
	failure := errors.New("temporary read error")
	failRead, failPatch := true, true
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(tenant).WithObjects(tenant, infra, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && failRead {
					failRead = false
					return failure
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.Namespace); ok && failPatch {
					failPatch = false
					return apierrors.NewConflict(schema.GroupResource{Resource: "namespaces"}, obj.GetName(), errors.New("concurrent patch"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &AITenantReconciler{Client: cl, Scheme: s, APIReader: cl, AppNamespace: infra.Name, GatewayNamespace: policy.GetNamespace()}
	ref := r.gatewayRefFor(tenant)
	g.Expect(r.ensureGatewayClaim(ctx, tenant, ref)).To(Succeed())
	claimKey := client.ObjectKey{Namespace: tenant.Namespace, Name: gatewayClaimName(ref)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)}
	g.Expect(cl.Delete(ctx, tenant)).To(Succeed())

	_, err := r.Reconcile(ctx, req)
	g.Expect(err).To(MatchError(failure))
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
	_, err = r.Reconcile(ctx, req)
	g.Expect(apierrors.IsConflict(err)).To(BeTrue())
	g.Expect(cl.Get(ctx, claimKey, &corev1.ConfigMap{})).To(Succeed())
	g.Expect(cl.Get(ctx, req.NamespacedName, tenant)).To(Succeed())
	g.Expect(tenant.Finalizers).To(ContainElement(aitenantFinalizer))

	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, claimKey, &corev1.ConfigMap{}))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, req.NamespacedName, tenant))).To(BeTrue())
	var got corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(infra), &got)).To(Succeed())
	g.Expect(got.Labels).NotTo(HaveKey("route"))
}

func TestAITenantReconcile_GatewayClaimCleanedOnDeletion(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-cleanup",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "cleanup-gw"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("cleanup-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	// Verify claim exists.
	gatewayRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "cleanup-gw"}
	claimName := gatewayClaimName(gatewayRef)
	var claim corev1.ConfigMap
	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: claimName}, &claim)).To(Succeed())

	// Delete the AITenant and reconcile.
	var toDelete maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &toDelete)).To(Succeed())
	setMapValue(&toDelete.Annotations, aitenantAPIKeysRevokedAnnotation, "true")
	g.Expect(cl.Update(ctx, &toDelete)).To(Succeed())
	g.Expect(cl.Delete(ctx, &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-cleanup"}})).To(Succeed())
	g.Expect(cl.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ai-tenant-team-cleanup"}})).To(Succeed())
	g.Expect(cl.Get(ctx, key, &toDelete)).To(Succeed())
	g.Expect(cl.Delete(ctx, &toDelete)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	// Verify claim is deleted.
	err = cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: claimName}, &corev1.ConfigMap{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestAITenantReconcile_GatewayClaimIdempotent(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-idem-claim",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "idem-gw"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("idem-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var afterFirst maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &afterFirst)).To(Succeed())
	g.Expect(afterFirst.Status.Phase).To(Equal("Active"))

	// Third reconcile should be idempotent -- claim already exists and owned by this AITenant.
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var afterRepeat maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &afterRepeat)).To(Succeed())
	g.Expect(afterRepeat.Status.Phase).To(Equal("Active"))
}

func TestAITenantReconcile_GatewayClaimHasOwnerReference(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-ownerref",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "ownerref-gw"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("ownerref-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(context.Background(), key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))

	// Verify the gateway claim ConfigMap has an OwnerReference pointing to the AITenant.
	gatewayRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "ownerref-gw"}
	claimName := gatewayClaimName(gatewayRef)
	var claim corev1.ConfigMap
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: claimName}, &claim)).To(Succeed())
	g.Expect(claim.OwnerReferences).To(HaveLen(1))
	g.Expect(claim.OwnerReferences[0].Name).To(Equal("team-ownerref"))
	g.Expect(claim.OwnerReferences[0].Kind).To(Equal("AITenant"))
	isController := true
	g.Expect(claim.OwnerReferences[0].Controller).To(Equal(&isController))
}

func TestAITenantReconcile_GatewayClaimRetroactiveOwnerReference(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-retroactive",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			UID:       "retro-uid-1234",
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "retro-gw"},
		},
	}
	gatewayRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "retro-gw"}
	claimName := gatewayClaimName(gatewayRef)

	// Pre-create a claim ConfigMap WITHOUT an OwnerReference, simulating a
	// claim created before the OwnerReference feature was deployed.
	preExistingClaim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":      "maas-controller",
				"maas.opendatahub.io/gateway-claim": "true",
				aitenantManagedLabel:                "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-retroactive",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
			// No OwnerReferences set.
		},
		Data: map[string]string{
			"gatewayNamespace": "openshift-ingress",
			"gatewayName":      "retro-gw",
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("retro-gw"), preExistingClaim).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}

	// Verify the pre-existing claim has no OwnerReferences.
	var before corev1.ConfigMap
	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: claimName}, &before)).To(Succeed())
	g.Expect(before.OwnerReferences).To(BeEmpty())

	// Reconcile the AITenant -- the controller should retroactively add the
	// OwnerReference to the existing claim.
	reconcileAITenantToActive(t, r, key)

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))

	// Verify the OwnerReference was retroactively added.
	var after corev1.ConfigMap
	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: claimName}, &after)).To(Succeed())
	g.Expect(after.OwnerReferences).To(HaveLen(1))
	g.Expect(after.OwnerReferences[0].Name).To(Equal("team-retroactive"))
	g.Expect(after.OwnerReferences[0].Kind).To(Equal("AITenant"))
	isController := true
	g.Expect(after.OwnerReferences[0].Controller).To(Equal(&isController))
}

func TestAITenantReconcile_StaleClaimCleanedOnGatewayRetarget(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	// Create an AITenant pointing to gateway-old and reconcile it.
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-retarget",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "gateway-old"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, existingAITenantGateway("gateway-old"), existingAITenantGateway("gateway-new")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	// Verify old claim exists.
	oldRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "gateway-old"}
	oldClaimName := gatewayClaimName(oldRef)
	var oldClaim corev1.ConfigMap
	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: oldClaimName}, &oldClaim)).To(Succeed())

	// Retarget the AITenant to gateway-new.
	var current maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &current)).To(Succeed())
	base := current.DeepCopy()
	current.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: "gateway-new"}
	g.Expect(cl.Patch(ctx, &current, client.MergeFrom(base))).To(Succeed())

	// Reconcile again -- this should create the new claim and clean up the old one.
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	// Verify new claim exists.
	newRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "gateway-new"}
	newClaimName := gatewayClaimName(newRef)
	var newClaim corev1.ConfigMap
	g.Expect(cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: newClaimName}, &newClaim)).To(Succeed())
	g.Expect(newClaim.Annotations).To(HaveKeyWithValue(aitenantNameAnnotation, "team-retarget"))

	// Verify old claim was deleted.
	err = cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: oldClaimName}, &corev1.ConfigMap{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestAITenantReconcile_DeletionCleansAllClaimsIncludingStale(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	// Simulate a stale claim left from a prior gateway reference plus the current claim.
	staleRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "stale-gw"}
	staleClaim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayClaimName(staleRef),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels: map[string]string{
				"maas.opendatahub.io/gateway-claim": "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-delall",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	currentRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "current-gw"}
	currentClaim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayClaimName(currentRef),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels: map[string]string{
				"maas.opendatahub.io/gateway-claim": "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-delall",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-delall",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
			Annotations: map[string]string{
				aitenantAPIKeysRevokedAnnotation: "true",
			},
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "current-gw"},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, staleClaim, currentClaim, existingAITenantGateway("current-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	// Both claims should be deleted.
	err = cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: gatewayClaimName(staleRef)}, &corev1.ConfigMap{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	err = cl.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: gatewayClaimName(currentRef)}, &corev1.ConfigMap{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestAPIKeyRevocationJobSecurityContext(t *testing.T) {
	const appNS = "maas-system"
	scheme := aitenantTestScheme(t)
	for _, tc := range []struct {
		name string
		xks  bool
	}{
		{name: "xKS", xks: true},
		{name: "OpenShift"},
	} {
		checkJob := func(t *testing.T, c client.Client) {
			t.Helper()
			g := NewWithT(t)
			var jobs batcv1.JobList
			g.Expect(c.List(t.Context(), &jobs, client.InNamespace(appNS))).To(Succeed())
			g.Expect(jobs.Items).To(HaveLen(1))
			pod := jobs.Items[0].Spec.Template.Spec
			g.Expect(pod.SecurityContext).NotTo(BeNil())
			g.Expect(pod.SecurityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
			g.Expect(pod.Containers).To(HaveLen(1))
			g.Expect(pod.Containers[0].SecurityContext).NotTo(BeNil())
			g.Expect(pod.Containers[0].SecurityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
			g.Expect(pod.Containers[0].SecurityContext.RunAsUser).To(BeNil())
			if tc.xks {
				g.Expect(pod.SecurityContext.RunAsUser).To(HaveValue(Equal(int64(1001))))
			} else {
				g.Expect(pod.SecurityContext.RunAsUser).To(BeNil())
			}
		}

		t.Run(tc.name+"/AITenant", func(t *testing.T) {
			tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(aitenantRevocationOperandObjects(appNS, tenant.Name)...).Build()
			r := &AITenantReconciler{Client: c, AppNamespace: appNS, IsXKS: tc.xks}
			_, err := r.ensureTenantAPIKeysRevoked(t.Context(), tenant)
			NewWithT(t).Expect(err).NotTo(HaveOccurred())
			checkJob(t, c)
		})

		t.Run(tc.name+"/MaaSSubscription", func(t *testing.T) {
			sub := newMaaSSubscription("sub-delete", "models-as-a-service", "team-a", "llm", 100)
			config := &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
				Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: sub.Namespace,
			}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).Build()
			r := &MaaSSubscriptionReconciler{Client: c, AppNamespace: appNS, IsXKS: tc.xks}
			_, err := r.ensureSubscriptionAPIKeysRevoked(t.Context(), ctrl.Log, sub)
			NewWithT(t).Expect(err).NotTo(HaveOccurred())
			checkJob(t, c)
		})
	}
}

func TestAITenantReconcile_DeletionCreatesAPIKeyRevocationJob(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-revoke",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
		},
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, "models-as-a-service")
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNamespace,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        aitenant.Name,
				tenantreconcile.LabelTenantNamespace:   tenantNamespace,
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}, &appsv1.Deployment{}).
		WithObjects(aitenantRevocationOperandObjects("odh-ai-gateway-infra", aitenant.Name, aitenant, tenant)...).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "odh-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var job batcv1.Job
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "maas-api-revoke-keys-team-revoke", Namespace: "odh-ai-gateway-infra"}, &job)).To(Succeed())
	g.Expect(job.Spec.Template.Labels).To(HaveKeyWithValue("app", "maas-api-cleanup"))
	g.Expect(job.Spec.Template.Spec.ServiceAccountName).To(Equal("maas-api-cleanup"))
	g.Expect(job.Spec.TTLSecondsAfterFinished).NotTo(BeNil())
	g.Expect(*job.Spec.TTLSecondsAfterFinished).To(Equal(aitenantAPIKeyCleanupTTLSeconds))
	g.Expect(job.Spec.Template.Spec.AutomountServiceAccountToken).NotTo(BeNil())
	g.Expect(*job.Spec.Template.Spec.AutomountServiceAccountToken).To(BeTrue())
	g.Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
	container := job.Spec.Template.Spec.Containers[0]
	g.Expect(container.Command).To(Equal([]string{"/bin/sh", "-c"}))
	g.Expect(container.Args).To(HaveLen(1))
	g.Expect(container.Args[0]).To(ContainSubstring("/var/run/secrets/kubernetes.io/serviceaccount/token"))
	g.Expect(container.Args[0]).To(ContainSubstring("Authorization: Bearer ${TOKEN}"))
	g.Expect(container.Args[0]).To(ContainSubstring("https://maas-api-team-revoke.odh-ai-gateway-infra.svc:8443/internal/v1/tenants/team-revoke/api-keys"))
	g.Expect(container.Args[0]).To(ContainSubstring(aitenantAPIKeyCleanupOpenShiftCAPath))
	g.Expect(container.Args[0]).To(ContainSubstring(aitenantAPIKeyCleanupXKSCAPath))
	g.Expect(container.Args[0]).To(ContainSubstring(`--cacert "${CA_BUNDLE}"`))
	g.Expect(strings.Join(container.Args, " ")).NotTo(ContainSubstring(" -k "))
	g.Expect(jobHasOptionalConfigMapVolume(&job, "maas-api-openshift-ca", aitenantAPIKeyCleanupOpenShiftCABundleName)).To(BeTrue())
	g.Expect(jobHasOptionalSecretVolume(&job, "maas-api-xks-ca", aitenantAPIKeyCleanupXKSCABundleName, "tls.crt")).To(BeTrue())
	g.Expect(containerHasVolumeMount(&job.Spec.Template.Spec.Containers[0], "maas-api-openshift-ca", "/etc/pki/maas-api/openshift")).To(BeTrue())
	g.Expect(containerHasVolumeMount(&job.Spec.Template.Spec.Containers[0], "maas-api-xks-ca", "/etc/pki/maas-api/xks")).To(BeTrue())
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenant), &maasv1alpha1.MaasTenantConfig{})).To(Succeed())
	var maasAPIDeployment appsv1.Deployment
	g.Expect(cl.Get(ctx, client.ObjectKey{
		Namespace: "odh-ai-gateway-infra",
		Name:      tenantreconcile.MaaSAPIDeploymentName(aitenant.Name),
	}, &maasAPIDeployment)).To(Succeed(),
		"maas-api must remain available until API-key revocation completes")

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Terminating"))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("DeletionInProgress"))
}

func jobHasOptionalConfigMapVolume(job *batcv1.Job, name, configMapName string) bool {
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name == name && volume.ConfigMap != nil && volume.ConfigMap.Name == configMapName &&
			volume.ConfigMap.Optional != nil && *volume.ConfigMap.Optional {
			return true
		}
	}
	return false
}

func jobHasOptionalSecretVolume(job *batcv1.Job, name, secretName, key string) bool {
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name != name || volume.Secret == nil || volume.Secret.SecretName != secretName ||
			volume.Secret.Optional == nil || !*volume.Secret.Optional {
			continue
		}
		for _, item := range volume.Secret.Items {
			if item.Key == key && item.Path == "service-ca.crt" {
				return true
			}
		}
	}
	return false
}

func containerHasVolumeMount(container *corev1.Container, name, mountPath string) bool {
	for _, mount := range container.VolumeMounts {
		if mount.Name == name && mount.MountPath == mountPath && mount.ReadOnly {
			return true
		}
	}
	return false
}

func TestEnsureTenantAPIKeysRevoked_CompletedJobMarksRevokedAndKeepsJob(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-revoke-done",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	job := tenantAPIKeyRevocationJob(aitenant, "odh-ai-gateway-infra")
	job.Status.Conditions = []batcv1.JobCondition{
		{
			Type:               batcv1.JobComplete,
			Status:             corev1.ConditionTrue,
			LastProbeTime:      metav1.Now(),
			LastTransitionTime: metav1.Now(),
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, job).
		Build()
	r := &AITenantReconciler{
		Client:       cl,
		Scheme:       s,
		APIReader:    cl,
		AppNamespace: "odh-ai-gateway-infra",
	}

	revoked, err := r.ensureTenantAPIKeysRevoked(ctx, aitenant)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(revoked).To(BeTrue())

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(aitenant), &updated)).To(Succeed())
	revokedCondition := apimeta.FindStatusCondition(updated.Status.Conditions, aitenantAPIKeysRevokedCondition)
	g.Expect(revokedCondition).NotTo(BeNil())
	g.Expect(revokedCondition.Status).To(Equal(metav1.ConditionTrue))

	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(job), &batcv1.Job{})).To(Succeed(),
		"completed Job must remain as durable proof until AITenant cleanup finishes")
}

func TestEnsureTenantAPIKeysRevoked_UsesAPIReaderForJobLookup(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-revoke-uncached",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	job := tenantAPIKeyRevocationJob(aitenant, "odh-ai-gateway-infra")
	job.Status.Conditions = []batcv1.JobCondition{
		{
			Type:               batcv1.JobComplete,
			Status:             corev1.ConditionTrue,
			LastProbeTime:      metav1.Now(),
			LastTransitionTime: metav1.Now(),
		},
	}
	apiReader := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(aitenant.DeepCopy(), job).
		Build()
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*batcv1.Job); ok {
					return apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "jobs"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:       cl,
		Scheme:       s,
		APIReader:    apiReader,
		AppNamespace: "odh-ai-gateway-infra",
	}

	revoked, err := r.ensureTenantAPIKeysRevoked(ctx, aitenant)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(revoked).To(BeTrue())

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(aitenant), &updated)).To(Succeed())
	revokedCondition := apimeta.FindStatusCondition(updated.Status.Conditions, aitenantAPIKeysRevokedCondition)
	g.Expect(revokedCondition).NotTo(BeNil())
	g.Expect(revokedCondition.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(apiReader.Get(ctx, client.ObjectKeyFromObject(job), &batcv1.Job{})).To(Succeed(),
		"completed Job must remain as durable proof until AITenant cleanup finishes")
}

func TestEnsureTenantAPIKeysRevoked_SkipsWhenConfigIsGone(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-revoke-skip",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}
	recorder := events.NewFakeRecorder(1)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:       cl,
		Scheme:       s,
		APIReader:    cl,
		AppNamespace: "odh-ai-gateway-infra",
		Recorder:     recorder,
	}

	revoked, err := r.ensureTenantAPIKeysRevoked(ctx, aitenant)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(revoked).To(BeTrue())

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(aitenant), &updated)).To(Succeed())
	revokedCondition := apimeta.FindStatusCondition(updated.Status.Conditions, aitenantAPIKeysRevokedCondition)
	g.Expect(revokedCondition).NotTo(BeNil())
	g.Expect(revokedCondition.Reason).To(Equal(aitenantAPIKeysRevokedReasonOperandsUnavailable))

	select {
	case event := <-recorder.Events:
		g.Expect(event).To(ContainSubstring("APIKeyCleanupSkipped"))
	default:
		t.Fatal("expected APIKeyCleanupSkipped warning event")
	}
}

func TestEnsureTenantAPIKeysRevoked_RejectsCompletedJobFromPreviousAITenantUID(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-recreated",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			UID:       types.UID("new-uid"),
		},
	}
	previousAITenant := aitenant.DeepCopy()
	previousAITenant.UID = types.UID("old-uid")
	job := tenantAPIKeyRevocationJob(previousAITenant, "odh-ai-gateway-infra")
	job.Status.Conditions = []batcv1.JobCondition{{
		Type:   batcv1.JobComplete,
		Status: corev1.ConditionTrue,
	}}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, job).
		Build()
	r := &AITenantReconciler{
		Client:       cl,
		Scheme:       s,
		APIReader:    cl,
		AppNamespace: "odh-ai-gateway-infra",
	}

	revoked, err := r.ensureTenantAPIKeysRevoked(ctx, aitenant)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(revoked).To(BeFalse())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(job), &batcv1.Job{}))).To(BeTrue())

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(aitenant), &updated)).To(Succeed())
	g.Expect(apimeta.FindStatusCondition(updated.Status.Conditions, aitenantAPIKeysRevokedCondition)).To(BeNil())
}

func TestAITenantReconcile_CompletedRevocationJobSurvivesPendingTenantCleanup(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-revoke-pending",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
		},
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, "models-as-a-service")
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNamespace,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        aitenant.Name,
				tenantreconcile.LabelTenantNamespace:   tenantNamespace,
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      aitenant.Name,
				aitenantNamespaceAnnotation: aitenant.Namespace,
			},
		},
	}
	job := tenantAPIKeyRevocationJob(aitenant, "odh-ai-gateway-infra")
	job.Status.Conditions = []batcv1.JobCondition{{
		Type:   batcv1.JobComplete,
		Status: corev1.ConditionTrue,
	}}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, tenant, job).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "odh-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}
	key := client.ObjectKeyFromObject(aitenant)
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(5 * time.Second))
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(job), &batcv1.Job{})).To(Succeed())

	// Even if persisted status is absent on the next pass, the completed Job
	// must still prevent a second revocation while tenant cleanup is pending.
	var current maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &current)).To(Succeed())
	apimeta.RemoveStatusCondition(&current.Status.Conditions, aitenantAPIKeysRevokedCondition)
	g.Expect(cl.Status().Update(ctx, &current)).To(Succeed())

	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(5 * time.Second))
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(job), &batcv1.Job{})).To(Succeed())

	// Simulate MaasTenantConfig finalizer completion, then verify that the
	// AITenant and the durable revocation marker are both removed.
	var deletingTenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenant), &deletingTenant)).To(Succeed())
	controllerutil.RemoveFinalizer(&deletingTenant, tenantFinalizer)
	g.Expect(cl.Update(ctx, &deletingTenant)).To(Succeed())

	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, key, &maasv1alpha1.AITenant{}))).To(BeTrue())
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(job), &batcv1.Job{}))).To(BeTrue())
}

func TestAITenantReconcile_FailedAPIKeyRevocationJobSetsDeletionBlockedAndRequeues(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-revoke-fail",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
		},
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, "models-as-a-service")
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNamespace,
			Annotations: map[string]string{
				aitenantNameAnnotation:      aitenant.Name,
				aitenantNamespaceAnnotation: aitenant.Namespace,
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: tenantNamespace,
			Annotations: map[string]string{
				aitenantNameAnnotation:      aitenant.Name,
				aitenantNamespaceAnnotation: aitenant.Namespace,
			},
		},
	}
	job := tenantAPIKeyRevocationJob(aitenant, "odh-ai-gateway-infra")
	job.Status.Conditions = []batcv1.JobCondition{
		{
			Type:               batcv1.JobFailed,
			Status:             corev1.ConditionTrue,
			Reason:             "BackoffLimitExceeded",
			Message:            "pod failed",
			LastProbeTime:      metav1.Now(),
			LastTransitionTime: metav1.Now(),
		},
	}
	var failedJobDeletePropagation *metav1.DeletionPropagation
	recorder := events.NewFakeRecorder(10)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, tenant, ns, job).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*batcv1.Job); ok {
					deleteOptions := (&client.DeleteOptions{}).ApplyOptions(opts)
					failedJobDeletePropagation = deleteOptions.PropagationPolicy
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "odh-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
		Recorder:         recorder,
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Terminating"))
	g.Expect(updated.Finalizers).To(ContainElement(aitenantFinalizer))
	ready := apimeta.FindStatusCondition(updated.Status.Conditions, maasv1alpha1.AITenantConditionReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Reason).To(Equal("DeletionBlocked"))
	g.Expect(ready.Message).To(ContainSubstring("API key revocation Job"))

	err = cl.Get(ctx, client.ObjectKeyFromObject(job), &batcv1.Job{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	g.Expect(failedJobDeletePropagation).NotTo(BeNil())
	g.Expect(*failedJobDeletePropagation).To(Equal(metav1.DeletePropagationBackground))
	select {
	case event := <-recorder.Events:
		g.Expect(event).To(ContainSubstring("APIKeyCleanupFailed"))
	default:
		t.Fatal("expected APIKeyCleanupFailed warning event")
	}

	var remainingTenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(tenant), &remainingTenant)).To(Succeed())
	g.Expect(remainingTenant.Finalizers).NotTo(ContainElement(tenantFinalizer))
	g.Expect(remainingTenant.DeletionTimestamp.IsZero()).To(BeTrue())

	var remainingNS corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: tenantNamespace}, &remainingNS)).To(Succeed())
	g.Expect(remainingNS.DeletionTimestamp.IsZero()).To(BeTrue())
}

func TestAITenantReconcile_DeletionAddsTenantFinalizerBeforeDelete(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantreconcile.DefaultAITenantName,
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Annotations: map[string]string{
				aitenantAPIKeysRevokedAnnotation: "true",
			},
			Finalizers: []string{aitenantFinalizer},
		},
	}
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "models-as-a-service",
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace:   "models-as-a-service",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      tenantreconcile.DefaultAITenantName,
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "models-as-a-service",
			Annotations: map[string]string{
				aitenantNameAnnotation:      tenantreconcile.DefaultAITenantName,
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, tenant, ns).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "odh-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(5 * time.Second))

	var updatedTenant maasv1alpha1.MaasTenantConfig
	g.Expect(cl.Get(ctx, client.ObjectKey{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: "models-as-a-service",
	}, &updatedTenant)).To(Succeed())
	g.Expect(updatedTenant.Finalizers).To(ContainElement(tenantFinalizer))
	g.Expect(updatedTenant.DeletionTimestamp.IsZero()).To(BeTrue())
}

func TestAITenantReconcile_TerminatingNamespaceDoesNotBlockDeletion(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	now := metav1.Now()
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-ns-blocked",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
			Annotations: map[string]string{
				aitenantAPIKeysRevokedAnnotation: "true",
			},
		},
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, "models-as-a-service")
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:              tenantNamespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{"example.com/stuck"},
			Annotations: map[string]string{
				aitenantNameAnnotation:      aitenant.Name,
				aitenantNamespaceAnnotation: aitenant.Namespace,
			},
		},
		Status: corev1.NamespaceStatus{
			Conditions: []corev1.NamespaceCondition{
				{
					Type:               corev1.NamespaceFinalizersRemaining,
					Status:             corev1.ConditionTrue,
					Message:            "some resources have finalizers",
					LastTransitionTime: metav1.Now(),
				},
			},
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "odh-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var remaining maasv1alpha1.AITenant
	err = cl.Get(ctx, key, &remaining)
	if !apierrors.IsNotFound(err) {
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(remaining.Finalizers).NotTo(ContainElement(aitenantFinalizer))
	}

	var remainingNS corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: tenantNamespace}, &remainingNS)).To(Succeed())
	g.Expect(remainingNS.Finalizers).To(ContainElement("example.com/stuck"))
}

func TestAITenantReconcile_DefaultTenantDeletionCompletesInZeroTenantState(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	gatewayRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "maas-default-gateway"}
	claim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayClaimName(gatewayRef),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels: map[string]string{
				"maas.opendatahub.io/gateway-claim": "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      tenantreconcile.DefaultAITenantName,
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       tenantreconcile.DefaultAITenantName,
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
			Annotations: map[string]string{
				aitenantAPIKeysRevokedAnnotation: "true",
			},
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: gatewayRef.Name},
		},
	}
	tenantNamespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "models-as-a-service",
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":       "maas-controller",
				"app.kubernetes.io/part-of":          tenantreconcile.ComponentName,
				aitenantManagedLabel:                 "true",
				aiGatewayTenantLabel:                 tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantName:      tenantreconcile.DefaultAITenantName,
				tenantreconcile.LabelTenantNamespace: "models-as-a-service",
				"opendatahub.io/generated-namespace": "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      tenantreconcile.DefaultAITenantName,
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
				aitenantCreatedAnnotation:   "true",
			},
		},
	}
	userSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "user-preserved", Namespace: tenantNamespace.Name},
	}
	gatewayAuthPolicy := tenantGatewayPolicy(t, gatewayRef.Name, maasGatewayAuthPolicyName)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, claim, tenantNamespace, userSecret, gatewayAuthPolicy).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "odh-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: gatewayRef.Namespace,
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var survivingNamespace corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: tenantNamespace.Name}, &survivingNamespace)).To(Succeed())
	g.Expect(survivingNamespace.Labels).NotTo(HaveKey(aitenantManagedLabel))
	g.Expect(survivingNamespace.Labels).NotTo(HaveKey(aiGatewayTenantLabel))
	g.Expect(survivingNamespace.Labels).NotTo(HaveKey(tenantreconcile.LabelTenantName))
	g.Expect(survivingNamespace.Labels).NotTo(HaveKey(tenantreconcile.LabelTenantNamespace))
	g.Expect(survivingNamespace.Annotations).NotTo(HaveKey(aitenantNameAnnotation))
	g.Expect(survivingNamespace.Annotations).NotTo(HaveKey(aitenantNamespaceAnnotation))
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(userSecret), &corev1.Secret{})).To(Succeed())
	err = cl.Get(ctx, client.ObjectKey{Namespace: "models-as-a-service", Name: maasv1alpha1.MaasTenantConfigInstanceName}, &maasv1alpha1.MaasTenantConfig{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	err = cl.Get(ctx, client.ObjectKeyFromObject(claim), &corev1.ConfigMap{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	err = cl.Get(ctx, client.ObjectKeyFromObject(gatewayAuthPolicy), gatewayAuthPolicy)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

	var remaining maasv1alpha1.AITenant
	err = cl.Get(ctx, key, &remaining)
	if !apierrors.IsNotFound(err) {
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(remaining.Finalizers).NotTo(ContainElement(aitenantFinalizer))
	}
}

func TestIsClaimOwnedByAITenant_OwnerRefTakesPrecedenceOverAnnotations(t *testing.T) {
	g := NewWithT(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-legit",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			UID:       "uid-legit",
		},
	}
	isController := true

	// Case 1: Matching OwnerReference and annotations → owned.
	claimOwned := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-legit",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "AITenant",
				Name:       "team-legit",
				UID:        "uid-legit",
				Controller: &isController,
			}},
		},
	}
	g.Expect(isClaimOwnedByAITenant(claimOwned, aitenant)).To(BeTrue())

	// Case 2: Annotations match but OwnerReference points to a different AITenant
	// (e.g. spoofed annotations or TOCTOU swap) → rejected.
	claimSpoofed := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-legit",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "AITenant",
				Name:       "team-other",
				UID:        "uid-other",
				Controller: &isController,
			}},
		},
	}
	g.Expect(isClaimOwnedByAITenant(claimSpoofed, aitenant)).To(BeFalse())

	// Case 3: No OwnerReference (legacy claim) with matching annotations → owned.
	claimLegacy := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-legit",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	g.Expect(isClaimOwnedByAITenant(claimLegacy, aitenant)).To(BeTrue())

	// Case 4: OwnerReference with matching name but mismatched UID → rejected.
	claimWrongUID := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-legit",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "AITenant",
				Name:       "team-legit",
				UID:        "uid-different",
				Controller: &isController,
			}},
		},
	}
	g.Expect(isClaimOwnedByAITenant(claimWrongUID, aitenant)).To(BeFalse())
}

func TestAITenantReconcile_DeleteGatewayClaimSkipsSpoofedOwnerRef(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-delete-spoof",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			UID:        "uid-delete-spoof",
			Finalizers: []string{aitenantFinalizer},
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "del-gw"},
		},
	}

	isController := true
	gwRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "del-gw"}

	// Create a claim with matching annotations but OwnerReference pointing to
	// a different AITenant (spoofed annotations). deleteGatewayClaim must skip it.
	spoofedClaim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayClaimName(gwRef),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels: map[string]string{
				"maas.opendatahub.io/gateway-claim": "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-delete-spoof",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "AITenant",
				Name:       "team-real-owner",
				UID:        "uid-real-owner",
				Controller: &isController,
			}},
		},
	}

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ai-tenant-team-delete-spoof",
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-delete-spoof",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns, spoofedClaim, existingAITenantGateway("del-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	// Delete the AITenant and reconcile.
	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())

	// The spoofed claim must NOT have been deleted because its OwnerReference
	// points to a different AITenant.
	var remaining corev1.ConfigMap
	err = cl.Get(ctx, client.ObjectKey{
		Namespace: tenantreconcile.DefaultAITenantNamespace,
		Name:      gatewayClaimName(gwRef),
	}, &remaining)
	g.Expect(err).NotTo(HaveOccurred(), "spoofed claim should survive deleteGatewayClaim")
}

func TestEnsureGatewayClaim_RejectsEmptyNamespace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-empty-ns",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			UID:       "uid-empty-ns",
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		GatewayNamespace: "openshift-ingress",
	}

	err := r.ensureGatewayClaim(context.Background(), aitenant, maasv1alpha1.TenantGatewayRef{
		Namespace: "",
		Name:      "some-gateway",
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("gateway reference must have both namespace and name set"))
	g.Expect(err.Error()).To(ContainSubstring(`namespace=""`))
}

func TestEnsureGatewayClaim_RejectsEmptyName(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-empty-name",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			UID:       "uid-empty-name",
		},
	}
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(aitenant).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		GatewayNamespace: "openshift-ingress",
	}

	err := r.ensureGatewayClaim(context.Background(), aitenant, maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "",
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("gateway reference must have both namespace and name set"))
	g.Expect(err.Error()).To(ContainSubstring(`name=""`))
}

func TestGatewayClaimName_DistinguishesNamespaceFromName(t *testing.T) {
	g := NewWithT(t)

	// Verify that "ns-a/gw" and "ns/a-gw" produce different claim names.
	// This ensures the "/" separator prevents cross-field collisions.
	refA := maasv1alpha1.TenantGatewayRef{Namespace: "ns-a", Name: "gw"}
	refB := maasv1alpha1.TenantGatewayRef{Namespace: "ns", Name: "a-gw"}
	g.Expect(gatewayClaimName(refA)).NotTo(Equal(gatewayClaimName(refB)))

	// Also verify that empty namespace would collide without the guard:
	// "/gw-a" and "/gw-a" are trivially equal, but "x/gw-a" and "/xgw-a"
	// would differ because the separator is part of the hash input.
	refC := maasv1alpha1.TenantGatewayRef{Namespace: "x", Name: "gw-a"}
	refD := maasv1alpha1.TenantGatewayRef{Namespace: "", Name: "xgw-a"}
	g.Expect(gatewayClaimName(refC)).NotTo(Equal(gatewayClaimName(refD)),
		"hash includes separator so different field splits produce different names")
}

func TestAITenantReconcile_CleanupStaleClaimsSkipsSpoofedOwnerRef(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-cleanup-spoof",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			UID:       "uid-cleanup-spoof",
		},
		Spec: maasv1alpha1.AITenantSpec{
			Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "new-gw"},
		},
	}

	isController := true
	staleRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "old-gw"}

	// Create a stale claim with matching annotations but OwnerReference pointing
	// to a different AITenant. cleanupStaleClaims must skip it.
	spoofedStaleClaim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayClaimName(staleRef),
			Namespace: tenantreconcile.DefaultAITenantNamespace,
			Labels: map[string]string{
				"maas.opendatahub.io/gateway-claim": "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-cleanup-spoof",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "AITenant",
				Name:       "team-real-owner",
				UID:        "uid-real-owner",
				Controller: &isController,
			}},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, spoofedStaleClaim, existingAITenantGateway("new-gw")).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	currentRef := maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "new-gw"}
	err := r.cleanupStaleClaims(ctx, aitenant, currentRef)
	g.Expect(err).NotTo(HaveOccurred())

	// The spoofed stale claim must NOT have been deleted because its
	// OwnerReference points to a different AITenant.
	var remaining corev1.ConfigMap
	err = cl.Get(ctx, client.ObjectKey{
		Namespace: tenantreconcile.DefaultAITenantNamespace,
		Name:      gatewayClaimName(staleRef),
	}, &remaining)
	g.Expect(err).NotTo(HaveOccurred(), "spoofed stale claim should survive cleanupStaleClaims")
}

func TestAITenantReconcile_DeletionTimeoutDoesNotBypassAPIKeyCleanup(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	deletionTime := metav1.NewTime(time.Now().Add(-15 * time.Minute))
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "team-timeout",
			Namespace:         tenantreconcile.DefaultAITenantNamespace,
			Finalizers:        []string{aitenantFinalizer},
			DeletionTimestamp: &deletionTime,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant("team-timeout", "models-as-a-service")
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: tenantNamespace,
			Labels: map[string]string{
				aitenantManagedLabel: "true",
				aiGatewayTenantLabel: "team-timeout",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-timeout",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNamespace,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        "team-timeout",
				tenantreconcile.LabelTenantNamespace:   tenantNamespace,
			},
		},
	}

	recorder := events.NewFakeRecorder(10)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}, &appsv1.Deployment{}).
		WithObjects(aitenantRevocationOperandObjects("opendatahub", "team-timeout", aitenant, ns, tenant)...).
		Build()
	r := &AITenantReconciler{
		Client:          cl,
		Scheme:          s,
		APIReader:       cl,
		AppNamespace:    "opendatahub",
		TenantNamespace: "models-as-a-service",
		DeletionTimeout: 10 * time.Minute,
		Recorder:        recorder,
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(10 * time.Second))

	var remaining maasv1alpha1.AITenant
	err = cl.Get(ctx, key, &remaining)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(remaining.Finalizers).To(ContainElement(aitenantFinalizer),
		"security cleanup must keep the finalizer until API keys are invalidated")
	g.Expect(recorder.Events).To(BeEmpty())
}

func TestAITenantReconcile_DeletionRemovesRouteBeforeClaim(t *testing.T) {
	errDelete := errors.New("api server unavailable")
	for _, tt := range []struct {
		name string
		// timeout forces the deletion, which started 15 minutes ago.
		timeout time.Duration
		// configStuck keeps MaasTenantConfig in its own cleanup. Otherwise it is gone without one.
		configStuck     bool
		routeFinalizers []string
		deleteErr       error
		wantRoute       bool
		wantErr         error
	}{
		{name: "normal, config is gone"},
		{name: "forced, config is stuck", timeout: 10 * time.Minute, configStuck: true},
		{name: "normal, route has a finalizer", routeFinalizers: []string{"example.com/keep"}, wantRoute: true},
		{name: "forced, route has a finalizer", timeout: 10 * time.Minute, configStuck: true, routeFinalizers: []string{"example.com/keep"}, wantRoute: true},
		{name: "normal, route can't be deleted", deleteErr: errDelete, wantRoute: true, wantErr: errDelete},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			tenant := deletedTestTenant("team-a", tenantreconcile.DefaultAITenantNamespace)
			route := newHTTPRouteWithGateway("maas-api-route-team-a", "opendatahub", "team-a", claimTestGatewayNamespace)
			route.Finalizers = tt.routeFinalizers
			otherRoute := newHTTPRouteWithGateway("maas-api-route-team-b", "opendatahub", "team-b", claimTestGatewayNamespace)
			claim := claimRecord("team-a", "team-a")
			objects := []client.Object{tenant, route, otherRoute, claim}
			if tt.configStuck {
				config := &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
					Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "ai-tenant-team-a", Finalizers: []string{tenantFinalizer},
				}}
				applyAITenantMetadata(config, tenant, config.Namespace)
				objects = append(objects, config)
			}
			r := claimTestReconciler(t, objects...)
			r.DeletionTimeout = tt.timeout
			stored, ok := r.Client.(client.WithWatch)
			g.Expect(ok).To(BeTrue())
			r.Client = interceptor.NewClient(stored, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == route.Name && tt.deleteErr != nil {
					return tt.deleteErr
				}
				if obj.GetName() == claim.Name {
					current := &gatewayapiv1.HTTPRoute{}
					err := c.Get(ctx, client.ObjectKeyFromObject(route), current)
					g.Expect(apierrors.IsNotFound(err) || !current.DeletionTimestamp.IsZero()).To(BeTrue(), "the claim is released before the route is deleted")
				}
				return c.Delete(ctx, obj, opts...)
			}})
			gone := func(obj client.Object) bool {
				return apierrors.IsNotFound(stored.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
			}

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})

			if tt.wantErr != nil {
				g.Expect(err).To(MatchError(tt.wantErr))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(gone(route)).To(Equal(!tt.wantRoute), "route is gone")
			g.Expect(gone(claim)).To(Equal(tt.wantErr == nil), "claim is released")
			g.Expect(gone(tenant)).To(Equal(tt.wantErr == nil), "AITenant is gone")
			g.Expect(gone(otherRoute)).To(BeFalse(), "route of another tenant")
		})
	}
}

// An AITenant outside the AITenant namespace is never provisioned, but it gets the finalizer.
func TestAITenantReconcile_DeletionOfMisplacedTenantKeepsRoute(t *testing.T) {
	g := NewWithT(t)
	misplaced := deletedTestTenant("team-a", "elsewhere")
	route := newHTTPRouteWithGateway("maas-api-route-team-a", "opendatahub", "team-a", claimTestGatewayNamespace)
	r := claimTestReconciler(t, misplaced, claimTestTenant("team-a", "team-a"), route)

	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(misplaced)})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(r.Get(t.Context(), client.ObjectKeyFromObject(misplaced), misplaced))).To(BeTrue())
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(route), route)).To(Succeed())
}

func deletedTestTenant(name, namespace string) *maasv1alpha1.AITenant {
	tenant := claimTestTenant(name, name)
	tenant.Namespace = namespace
	tenant.DeletionTimestamp = new(metav1.NewTime(time.Now().Add(-15 * time.Minute)))
	tenant.Annotations = map[string]string{aitenantAPIKeysRevokedAnnotation: "true"}
	return tenant
}

func TestAITenantReconcile_DeletionProceedsNormallyBeforeTimeout(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "team-notimeout",
			Namespace:  tenantreconcile.DefaultAITenantNamespace,
			Finalizers: []string{aitenantFinalizer},
			Annotations: map[string]string{
				aitenantAPIKeysRevokedAnnotation: "true",
			},
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ai-tenant-team-notimeout",
			Labels: map[string]string{
				aitenantManagedLabel: "true",
				aiGatewayTenantLabel: "team-notimeout",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-notimeout",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}

	recorder := events.NewFakeRecorder(10)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, ns).
		Build()
	r := &AITenantReconciler{
		Client:          cl,
		Scheme:          s,
		APIReader:       cl,
		AppNamespace:    "opendatahub",
		TenantNamespace: "models-as-a-service",
		DeletionTimeout: 10 * time.Minute,
		Recorder:        recorder,
	}

	g.Expect(cl.Delete(ctx, aitenant)).To(Succeed())

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(time.Duration(0)))

	var remaining maasv1alpha1.AITenant
	err = cl.Get(ctx, key, &remaining)
	if !apierrors.IsNotFound(err) {
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(remaining.Finalizers).NotTo(ContainElement(aitenantFinalizer),
			"finalizer must be removed via normal cleanup path")
	}

	select {
	case event := <-recorder.Events:
		t.Fatalf("expected no AITenantCleanupForced event but got: %s", event)
	default:
	}
}

func TestAITenantReconcile_DeletionTimeoutDisabledWhenZero(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	deletionTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "team-noforce",
			Namespace:         tenantreconcile.DefaultAITenantNamespace,
			Finalizers:        []string{aitenantFinalizer},
			DeletionTimestamp: &deletionTime,
		},
		Spec: maasv1alpha1.AITenantSpec{},
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant("team-noforce", "models-as-a-service")
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: tenantNamespace,
			Labels: map[string]string{
				aitenantManagedLabel: "true",
				aiGatewayTenantLabel: "team-noforce",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      "team-noforce",
				aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNamespace,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        "team-noforce",
				tenantreconcile.LabelTenantNamespace:   tenantNamespace,
			},
		},
	}

	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}, &appsv1.Deployment{}).
		WithObjects(aitenantRevocationOperandObjects("opendatahub", "team-noforce", aitenant, ns, tenant)...).
		Build()
	r := &AITenantReconciler{
		Client:          cl,
		Scheme:          s,
		APIReader:       cl,
		AppNamespace:    "opendatahub",
		TenantNamespace: "models-as-a-service",
		DeletionTimeout: 0,
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(BeNumerically(">", 0),
		"should requeue for normal cleanup when timeout is disabled, not force-remove")
}

func gatewayWithMatchLabels(name string, matchLabels map[string]string) *gatewayapiv1.Gateway {
	from := gatewayapiv1.NamespacesFromSelector
	gw := existingAITenantGateway(name)
	gw.Spec.Listeners = []gatewayapiv1.Listener{
		{
			Name: "https", Port: 443, Protocol: gatewayapiv1.HTTPSProtocolType,
			AllowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{
					From: &from,
					Selector: &metav1.LabelSelector{
						MatchLabels: matchLabels,
					},
				},
			},
		},
	}
	return gw
}

func TestEnsureInfraNamespaceGatewayLabelsAppliesMatchLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "redhat-ai-gateway-infra"}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"maas-gateway-access": "true"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas-gateway-access", "true"))

	// Verify ownership annotation was set.
	var ownership map[string][]string
	g.Expect(json.Unmarshal([]byte(ns.Annotations[gatewayLabelsAnnotation]), &ownership)).To(Succeed())
	g.Expect(ownership).To(HaveKeyWithValue("maas-gateway-access", []string{"team-a"}))
}

func TestEnsureInfraNamespaceGatewayLabelsSkipsWhenNoSelector(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "redhat-ai-gateway-infra"}}
	gw := existingAITenantGateway("team-a")

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(BeEmpty())
}

func TestEnsureInfraNamespaceGatewayLabelsPreservesExistingLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "redhat-ai-gateway-infra",
		Labels: map[string]string{"app.kubernetes.io/managed-by": "maas-controller"},
	}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"maas-gateway-access": "true"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas-gateway-access", "true"))
	g.Expect(ns.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "maas-controller"))
}

func TestEnsureInfraNamespaceGatewayLabelsSkipsPatchWhenAlreadyLabeled(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "redhat-ai-gateway-infra",
		Labels:      map[string]string{"maas-gateway-access": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"maas-gateway-access":["team-a"]}`},
	}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"maas-gateway-access": "true"})

	patchCalled := false
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if obj.GetName() == "redhat-ai-gateway-infra" {
					patchCalled = true
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)).To(Succeed())
	g.Expect(patchCalled).To(BeFalse(), "should not patch when labels and ownership annotation are already correct")
}

func TestEnsureInfraNamespaceGatewayLabelsRejectsConflictingValues(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "redhat-ai-gateway-infra"}}

	from := gatewayapiv1.NamespacesFromSelector
	gw := existingAITenantGateway("team-a")
	gw.Spec.Listeners = []gatewayapiv1.Listener{
		{
			Name: "https", Port: 443, Protocol: gatewayapiv1.HTTPSProtocolType,
			AllowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{
					From:     &from,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
				},
			},
		},
		{
			Name: "https-alt", Port: 8443, Protocol: gatewayapiv1.HTTPSProtocolType,
			AllowedRoutes: &gatewayapiv1.AllowedRoutes{
				Namespaces: &gatewayapiv1.RouteNamespaces{
					From:     &from,
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "staging"}},
				},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	err := r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("conflicting namespace selector values"))
}

func TestEnsureInfraNamespaceGatewayLabelsRemovesStaleLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	// The infra namespace has an old label "old-label=true" owned by gateway "team-a".
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "redhat-ai-gateway-infra",
		Labels:      map[string]string{"old-label": "true", "unrelated": "keep"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"old-label":["team-a"]}`},
	}}
	// Gateway "team-a" now wants "new-label=true" only, not "old-label".
	gw := gatewayWithMatchLabels("team-a", map[string]string{"new-label": "true"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("new-label", "true"))
	g.Expect(ns.Labels).NotTo(HaveKey("old-label"), "stale label must be removed")
	g.Expect(ns.Labels).To(HaveKeyWithValue("unrelated", "keep"), "unrelated labels must be preserved")

	var ownership map[string][]string
	g.Expect(json.Unmarshal([]byte(ns.Annotations[gatewayLabelsAnnotation]), &ownership)).To(Succeed())
	g.Expect(ownership).To(HaveKeyWithValue("new-label", []string{"team-a"}))
	g.Expect(ownership).NotTo(HaveKey("old-label"))
}

func TestEnsureInfraNamespaceGatewayLabelsRejectsCrossGatewayConflict(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	// The infra namespace has label "env=prod" owned by gateway "gateway-a".
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "redhat-ai-gateway-infra",
		Labels:      map[string]string{"env": "prod"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"env":["gateway-a"]}`},
	}}
	// Gateway "gateway-b" wants "env=staging" — conflicts with gateway-a's value.
	gw := gatewayWithMatchLabels("gateway-b", map[string]string{"env": "staging"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	err := r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("conflicting"))
	g.Expect(err.Error()).To(ContainSubstring("gateway-a"))
	g.Expect(err.Error()).To(ContainSubstring("gateway-b"))
}

func TestCleanupGatewayLabelsOnDelete(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	// The infra namespace has labels from two gateways.
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "redhat-ai-gateway-infra",
		Labels: map[string]string{"team-a-label": "true", "team-b-label": "true", "unmanaged": "keep"},
		Annotations: map[string]string{
			gatewayLabelsAnnotation: `{"team-a-label":["team-a"],"team-b-label":["team-b"]}`,
		},
	}}

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureGatewayClaim(ctx, aitenant, r.gatewayRefFor(aitenant))).To(Succeed())
	g.Expect(r.cleanupGatewayLabelsOnDelete(ctx, aitenant)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).NotTo(HaveKey("team-a-label"), "labels owned by team-a must be removed")
	g.Expect(ns.Labels).To(HaveKeyWithValue("team-b-label", "true"), "labels owned by team-b must be preserved")
	g.Expect(ns.Labels).To(HaveKeyWithValue("unmanaged", "keep"), "unmanaged labels must be preserved")

	var ownership map[string][]string
	g.Expect(json.Unmarshal([]byte(ns.Annotations[gatewayLabelsAnnotation]), &ownership)).To(Succeed())
	g.Expect(ownership).NotTo(HaveKey("team-a-label"))
	g.Expect(ownership).To(HaveKeyWithValue("team-b-label", []string{"team-b"}))
}

func TestCleanupGatewayLabelsOnDeletePreservesSharedLabel(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	// Both gateways share the same label key with the same value.
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "redhat-ai-gateway-infra",
		Labels: map[string]string{"maas-gateway-access": "true"},
		Annotations: map[string]string{
			gatewayLabelsAnnotation: `{"maas-gateway-access":["team-a","team-b"]}`,
		},
	}}

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureGatewayClaim(ctx, aitenant, r.gatewayRefFor(aitenant))).To(Succeed())
	g.Expect(r.cleanupGatewayLabelsOnDelete(ctx, aitenant)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas-gateway-access", "true"),
		"shared label must be preserved when another gateway still owns it")

	var ownership map[string][]string
	g.Expect(json.Unmarshal([]byte(ns.Annotations[gatewayLabelsAnnotation]), &ownership)).To(Succeed())
	g.Expect(ownership).To(HaveKeyWithValue("maas-gateway-access", []string{"team-b"}))
}

func TestEnsureInfraNamespaceGatewayLabelsRejectsCoOwnerValueChange(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	// Both gateways co-own "key" with value "true".
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "redhat-ai-gateway-infra",
		Labels:      map[string]string{"key": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"key":["gateway-a","gateway-b"]}`},
	}}
	// Gateway "gateway-b" now wants "key=false" — conflicts with co-owner gateway-a.
	gw := gatewayWithMatchLabels("gateway-b", map[string]string{"key": "false"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	err := r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("conflicting"))
	g.Expect(err.Error()).To(ContainSubstring("gateway-a"))
	g.Expect(err.Error()).To(ContainSubstring("gateway-b"))
}

func TestEnsureInfraNamespaceGatewayLabelsAllowsSharedOwnership(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	// Gateway "gateway-a" already owns "maas-gateway-access=true".
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "redhat-ai-gateway-infra",
		Labels:      map[string]string{"maas-gateway-access": "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"maas-gateway-access":["gateway-a"]}`},
	}}
	// Gateway "gateway-b" also wants "maas-gateway-access=true" — same value, should succeed.
	gw := gatewayWithMatchLabels("gateway-b", map[string]string{"maas-gateway-access": "true"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas-gateway-access", "true"))

	var ownership map[string][]string
	g.Expect(json.Unmarshal([]byte(ns.Annotations[gatewayLabelsAnnotation]), &ownership)).To(Succeed())
	g.Expect(ownership["maas-gateway-access"]).To(ConsistOf("gateway-a", "gateway-b"))
}

func TestEnsureInfraNamespaceGatewayLabelsRejectsUnownedConflict(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)

	// The infra namespace has a label set manually (no ownership entry).
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "redhat-ai-gateway-infra",
		Labels: map[string]string{"env": "prod"},
	}}
	// Gateway wants "env=staging" — conflicts with the unowned value.
	gw := gatewayWithMatchLabels("gateway-a", map[string]string{"env": "staging"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		GatewayNamespace: "openshift-ingress",
	}

	err := r.ensureInfraNamespaceGatewayLabels(context.Background(), gw)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("outside the controller"))
	g.Expect(err.Error()).To(ContainSubstring("gateway-a"))

	// Verify the label was not overwritten.
	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "redhat-ai-gateway-infra"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("env", "prod"))
}

func TestEnsureTenantNamespaceGatewayLabelsAppliesMatchLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	tenantNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "ai-tenant-team-a",
		Labels: map[string]string{tenantreconcile.LabelGatewayAccess: "true"},
	}}
	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{
		"maas.opendatahub.io/gateway-access-team-a": "true",
		tenantreconcile.LabelGatewayAccess:          "true",
	})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenantNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureTenantNamespaceGatewayLabels(context.Background(), aitenant, gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "ai-tenant-team-a"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas.opendatahub.io/gateway-access-team-a", "true"))
	g.Expect(ns.Labels).To(HaveKeyWithValue(tenantreconcile.LabelGatewayAccess, "true"))

	// The label applyAITenantMetadata sets is not owned by the gateway, so a
	// later selector change cannot remove it.
	var ownership map[string][]string
	g.Expect(json.Unmarshal([]byte(ns.Annotations[gatewayLabelsAnnotation]), &ownership)).To(Succeed())
	g.Expect(ownership).To(Equal(map[string][]string{"maas.opendatahub.io/gateway-access-team-a": {"team-a"}}))
}

func TestEnsureTenantNamespaceGatewayLabelsRemovesStaleLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	tenantNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "ai-tenant-team-a",
		Labels: map[string]string{
			"old-label":                        "true",
			tenantreconcile.LabelGatewayAccess: "true",
			"unrelated":                        "keep",
		},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"old-label":["team-a"]}`},
	}}
	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"new-label": "true"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenantNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureTenantNamespaceGatewayLabels(context.Background(), aitenant, gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "ai-tenant-team-a"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("new-label", "true"))
	g.Expect(ns.Labels).NotTo(HaveKey("old-label"), "stale label must be removed")
	g.Expect(ns.Labels).To(HaveKeyWithValue(tenantreconcile.LabelGatewayAccess, "true"), "AITenant metadata label must be preserved")
	g.Expect(ns.Labels).To(HaveKeyWithValue("unrelated", "keep"), "unrelated labels must be preserved")

	var ownership map[string][]string
	g.Expect(json.Unmarshal([]byte(ns.Annotations[gatewayLabelsAnnotation]), &ownership)).To(Succeed())
	g.Expect(ownership).To(Equal(map[string][]string{"new-label": {"team-a"}}))
}

// After a retarget the labels of the previous Gateway are released, including
// one whose value conflicts with the new Gateway's selector.
func TestEnsureTenantNamespaceGatewayLabelsReleasesPreviousGateway(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	tenantNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "ai-tenant-team-a",
		Labels: map[string]string{
			"gateway-old-label": "true",
			"route-access":      "old",
			"unrelated":         "keep",
		},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"gateway-old-label":["gateway-old"],"route-access":["gateway-old"]}`},
	}}
	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"route-access": "new"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenantNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "redhat-ai-gateway-infra",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureTenantNamespaceGatewayLabels(context.Background(), aitenant, gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "ai-tenant-team-a"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).NotTo(HaveKey("gateway-old-label"), "the previous Gateway's label must be released")
	g.Expect(ns.Labels).To(HaveKeyWithValue("route-access", "new"))
	g.Expect(ns.Labels).To(HaveKeyWithValue("unrelated", "keep"), "unrelated labels must be preserved")
	g.Expect(ns.Annotations).To(HaveKeyWithValue(gatewayLabelsAnnotation, `{"route-access":["team-a"]}`))
}

// A tenant namespace that is also the infra namespace keeps every label the
// infra namespace pass applies, including the one tenant namespaces leave out.
func TestEnsureTenantNamespaceGatewayLabelsSkipsInfraNamespace(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "models-as-a-service",
		Labels:      map[string]string{tenantreconcile.LabelGatewayAccess: "true"},
		Annotations: map[string]string{gatewayLabelsAnnotation: `{"` + tenantreconcile.LabelGatewayAccess + `":["maas-default-gateway"]}`},
	}}
	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.DefaultAITenantName, Namespace: tenantreconcile.DefaultAITenantNamespace}}
	gw := gatewayWithMatchLabels("maas-default-gateway", map[string]string{tenantreconcile.LabelGatewayAccess: "true"})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(infraNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "models-as-a-service",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.ensureTenantNamespaceGatewayLabels(context.Background(), aitenant, gw)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: "models-as-a-service"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue(tenantreconcile.LabelGatewayAccess, "true"))
	g.Expect(ns.Annotations).To(HaveKeyWithValue(gatewayLabelsAnnotation, `{"`+tenantreconcile.LabelGatewayAccess+`":["maas-default-gateway"]}`))
}

func TestAITenantReconcile_LabelsTenantAndInfraNamespacesWithGatewayMatchLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub"}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"maas.opendatahub.io/gateway-access-team-a": "true"})
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, infraNs, gw).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	reconcileAITenantToActive(t, r, key)

	for _, name := range []string{"opendatahub", "ai-tenant-team-a"} {
		var ns corev1.Namespace
		g.Expect(cl.Get(ctx, client.ObjectKey{Name: name}, &ns)).To(Succeed())
		g.Expect(ns.Labels).To(HaveKeyWithValue("maas.opendatahub.io/gateway-access-team-a", "true"), "namespace %s", name)
		g.Expect(ns.Annotations).To(HaveKeyWithValue(gatewayLabelsAnnotation, `{"maas.opendatahub.io/gateway-access-team-a":["team-a"]}`), "namespace %s", name)
	}

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	g.Expect(apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionTypeDegraded)).To(BeNil())
}

func TestAITenantReconcile_TenantNamespaceLabelConflictSetsDegraded(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
	tenantNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "ai-tenant-team-a",
		Labels: map[string]string{"maas.opendatahub.io/gateway-access-team-a": "false"},
	}}
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub"}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"maas.opendatahub.io/gateway-access-team-a": "true"})
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, tenantNs, infraNs, gw).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res := reconcileAITenantWithReadyTenantConfig(t, r, key)
	g.Expect(res.RequeueAfter).To(Equal(30*time.Second), "a label failure must be retried")

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"), "a label conflict must not block provisioning")
	degraded := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionTypeDegraded)
	g.Expect(degraded).NotTo(BeNil())
	g.Expect(degraded.Reason).To(Equal("TenantNamespaceLabelFailed"))
	g.Expect(degraded.Message).To(ContainSubstring("outside the controller"))

	var ns corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "ai-tenant-team-a"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas.opendatahub.io/gateway-access-team-a", "false"))

	// A retry that fails again keeps Degraded's transition time. Backdate it so
	// a reset to now would show.
	since := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	degraded.LastTransitionTime = since
	g.Expect(cl.Status().Update(ctx, &updated)).To(Succeed())
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(30 * time.Second))
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	degraded = apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionTypeDegraded)
	g.Expect(degraded).NotTo(BeNil())
	g.Expect(degraded.LastTransitionTime.Equal(&since)).To(BeTrue(), "LastTransitionTime %v was reset", degraded.LastTransitionTime)
}

// Retargeting from gateway-a to gateway-b releases gateway-a's labels from the
// tenant namespace, and deleting the AITenant then releases gateway-b's.
func TestAITenantReconcile_RetargetAndDeleteReleaseTenantNamespaceGatewayLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace},
		Spec:       maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "gateway-a"}},
	}
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub"}}
	gwA := gatewayWithMatchLabels("gateway-a", map[string]string{"example.com/gateway-a": "true", "example.com/shared": "true"})
	gwB := gatewayWithMatchLabels("gateway-b", map[string]string{"example.com/gateway-b": "true", "example.com/shared": "true"})
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, infraNs, gwA, gwB).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	tenantNsKey := client.ObjectKey{Name: "ai-tenant-team-a"}
	reconcileAITenantToActive(t, r, key)

	var ns corev1.Namespace
	g.Expect(cl.Get(ctx, tenantNsKey, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("example.com/gateway-a", "true"))
	nsBase := ns.DeepCopy()
	ns.Labels["customer.example.com/purpose"] = "other-work"
	g.Expect(cl.Patch(ctx, &ns, client.MergeFrom(nsBase))).To(Succeed())

	var current maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &current)).To(Succeed())
	base := current.DeepCopy()
	current.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: "gateway-b"}
	g.Expect(cl.Patch(ctx, &current, client.MergeFrom(base))).To(Succeed())
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	g.Expect(cl.Get(ctx, tenantNsKey, &ns)).To(Succeed())
	g.Expect(ns.Labels).NotTo(HaveKey("example.com/gateway-a"), "the previous Gateway's label must be released")
	g.Expect(ns.Labels).To(HaveKeyWithValue("example.com/gateway-b", "true"))
	g.Expect(ns.Labels).To(HaveKeyWithValue("example.com/shared", "true"))
	g.Expect(ns.Annotations).To(HaveKeyWithValue(gatewayLabelsAnnotation, `{"example.com/gateway-b":["gateway-b"],"example.com/shared":["gateway-b"]}`))

	g.Expect(cl.Get(ctx, key, &current)).To(Succeed())
	base = current.DeepCopy()
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations[aitenantAPIKeysRevokedAnnotation] = "true"
	g.Expect(cl.Patch(ctx, &current, client.MergeFrom(base))).To(Succeed())
	g.Expect(cl.Delete(ctx, &current)).To(Succeed())
	tenantConfigKey := client.ObjectKey{Namespace: "ai-tenant-team-a", Name: maasv1alpha1.MaasTenantConfigInstanceName}
	for i := 0; i < 5 && !apierrors.IsNotFound(cl.Get(ctx, key, &current)); i++ {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		// Stand in for the tenant controller, which removes the MaasTenantConfig
		// finalizer once its cleanup is done.
		var tenantConfig maasv1alpha1.MaasTenantConfig
		if cl.Get(ctx, tenantConfigKey, &tenantConfig) == nil && !tenantConfig.DeletionTimestamp.IsZero() {
			controllerutil.RemoveFinalizer(&tenantConfig, tenantFinalizer)
			g.Expect(cl.Update(ctx, &tenantConfig)).To(Succeed())
		}
	}
	g.Expect(apierrors.IsNotFound(cl.Get(ctx, key, &current))).To(BeTrue(), "AITenant deletion did not complete")

	g.Expect(cl.Get(ctx, tenantNsKey, &ns)).To(Succeed())
	g.Expect(ns.Labels).NotTo(HaveKey("example.com/gateway-b"))
	g.Expect(ns.Labels).NotTo(HaveKey("example.com/shared"))
	g.Expect(ns.Labels).To(HaveKeyWithValue("customer.example.com/purpose", "other-work"), "unrelated labels must be preserved")
	g.Expect(ns.Annotations).NotTo(HaveKey(gatewayLabelsAnnotation))
}

func TestAITenantReconcile_RetriesFailedTenantNamespaceLabelPatch(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
	infraNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub"}}
	gw := gatewayWithMatchLabels("team-a", map[string]string{"maas.opendatahub.io/gateway-access-team-a": "true"})
	failLabelPatch := true
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(aitenant, infraNs, gw).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				// Fail the gateway label patch on the tenant namespace like a
				// 409 from a concurrent writer.
				if _, labeling := obj.GetAnnotations()[gatewayLabelsAnnotation]; failLabelPatch && labeling && obj.GetName() == "ai-tenant-team-a" {
					return apierrors.NewConflict(schema.GroupResource{Resource: "namespaces"}, obj.GetName(), errors.New("the object has been modified"))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	key := types.NamespacedName{Name: aitenant.Name, Namespace: aitenant.Namespace}
	res := reconcileAITenantWithReadyTenantConfig(t, r, key)
	g.Expect(res.RequeueAfter).To(Equal(30*time.Second), "no watch fires for the namespace, so the reconcile must requeue")

	var updated maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(updated.Status.Phase).To(Equal("Active"))
	degraded := apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionTypeDegraded)
	g.Expect(degraded).NotTo(BeNil())
	g.Expect(degraded.Reason).To(Equal("TenantNamespaceLabelFailed"))

	failLabelPatch = false
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}))

	var ns corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "ai-tenant-team-a"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("maas.opendatahub.io/gateway-access-team-a", "true"))
	g.Expect(cl.Get(ctx, key, &updated)).To(Succeed())
	g.Expect(apimeta.FindStatusCondition(updated.Status.Conditions, tenantreconcile.ConditionTypeDegraded)).To(BeNil())
}

func TestReleaseTenantNamespacePreservesSharedGatewayLabels(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	s := aitenantTestScheme(t)
	tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
		Name: tenantreconcile.DefaultAITenantName, Namespace: tenantreconcile.DefaultAITenantNamespace,
	}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "opendatahub"}}
	applyAITenantMetadata(ns, tenant, ns.Name)
	ns.Annotations[gatewayLabelsAnnotation] = `{"` + tenantreconcile.LabelGatewayAccess + `":["other"]}`
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(ns).Build()
	r := &AITenantReconciler{Client: cl, Scheme: s, AppNamespace: ns.Name, TenantNamespace: ns.Name}
	g.Expect(r.releaseTenantNamespace(ctx, tenant)).To(Succeed())
	var got corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(ns), &got)).To(Succeed())
	g.Expect(got.Annotations).NotTo(HaveKey(aitenantNameAnnotation))
	g.Expect(got.Labels).To(Equal(map[string]string{tenantreconcile.LabelGatewayAccess: "true"}))
	g.Expect(got.Annotations).To(HaveKeyWithValue(gatewayLabelsAnnotation, ns.Annotations[gatewayLabelsAnnotation]))
}

func TestReleaseTenantNamespaceRemovesGatewayLabels(t *testing.T) {
	g := NewWithT(t)
	s := aitenantTestScheme(t)
	ctx := context.Background()

	aitenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
	tenantNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "ai-tenant-team-a",
		Labels: map[string]string{
			"maas.opendatahub.io/gateway-access-team-a": "true",
			"example.com/gateway-old":                   "true",
			tenantreconcile.LabelGatewayAccess:          "true",
			"customer.example.com/purpose":              "other-work",
		},
		Annotations: map[string]string{
			aitenantNameAnnotation:      "team-a",
			aitenantNamespaceAnnotation: tenantreconcile.DefaultAITenantNamespace,
			// gateway-old is a Gateway the AITenant was retargeted from.
			gatewayLabelsAnnotation: `{"maas.opendatahub.io/gateway-access-team-a":["team-a"],"example.com/gateway-old":["gateway-old"]}`,
		},
	}}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tenantNs).Build()
	r := &AITenantReconciler{
		Client:           cl,
		Scheme:           s,
		APIReader:        cl,
		AppNamespace:     "opendatahub",
		TenantNamespace:  "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
	}

	g.Expect(r.releaseTenantNamespace(ctx, aitenant)).To(Succeed())

	var ns corev1.Namespace
	g.Expect(cl.Get(ctx, client.ObjectKey{Name: "ai-tenant-team-a"}, &ns)).To(Succeed())
	g.Expect(ns.Labels).NotTo(HaveKey("maas.opendatahub.io/gateway-access-team-a"))
	g.Expect(ns.Labels).NotTo(HaveKey("example.com/gateway-old"))
	g.Expect(ns.Labels).NotTo(HaveKey(tenantreconcile.LabelGatewayAccess))
	g.Expect(ns.Labels).To(HaveKeyWithValue("customer.example.com/purpose", "other-work"))
	g.Expect(ns.Annotations).NotTo(HaveKey(gatewayLabelsAnnotation))
	g.Expect(ns.Annotations).NotTo(HaveKey(aitenantNameAnnotation))
}

// status.consumerPortal is written by ai-gateway-controller. maas-controller's
// status update must keep the live value, not write back the copy read
// at the start of its reconcile (absent, older than the latest write, or still
// holding a portal that has since been torn down).
func TestUpdateAITenantStatus_PreservesConsumerPortal(t *testing.T) {
	portal := &maasv1alpha1.AITenantConsumerPortalStatus{
		URL:      "https://maas.apps.example.com/maas-portal/",
		AuthMode: "OpenShift",
	}
	older := &maasv1alpha1.AITenantConsumerPortalStatus{
		URL:      "https://old.apps.example.com/maas-portal/",
		AuthMode: "OIDC",
	}
	cases := map[string]struct {
		livePortal, staleCopy *maasv1alpha1.AITenantConsumerPortalStatus
	}{
		"snapshot predates the first write": {livePortal: portal, staleCopy: nil},
		"snapshot holds an older value":     {livePortal: portal, staleCopy: older},
		// Teardown: ai-gateway-controller cleared the field after this
		// reconcile read it; the stale copy must not resurrect the portal.
		"portal removed since the snapshot": {livePortal: nil, staleCopy: portal},
	}
	for name, tc := range cases {
		livePortal, staleCopy := tc.livePortal, tc.staleCopy
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			s := aitenantTestScheme(t)
			live := &maasv1alpha1.AITenant{
				ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace},
				Status: maasv1alpha1.AITenantStatus{
					Phase:          "Pending",
					ConsumerPortal: livePortal.DeepCopy(),
				},
			}
			cl := fake.NewClientBuilder().
				WithScheme(s).
				WithStatusSubresource(&maasv1alpha1.AITenant{}).
				WithObjects(live).
				Build()
			r := &AITenantReconciler{Client: cl, Scheme: s, APIReader: cl}

			var inReconcile maasv1alpha1.AITenant
			g.Expect(cl.Get(context.Background(), client.ObjectKeyFromObject(live), &inReconcile)).To(Succeed())
			inReconcile.Status.ConsumerPortal = staleCopy.DeepCopy()
			snapshot := inReconcile.Status.DeepCopy()
			inReconcile.Status.Phase = "Active"

			g.Expect(r.updateAITenantStatus(context.Background(), &inReconcile, snapshot)).To(Succeed())

			var got maasv1alpha1.AITenant
			g.Expect(cl.Get(context.Background(), client.ObjectKeyFromObject(live), &got)).To(Succeed())
			g.Expect(got.Status.Phase).To(Equal("Active"))
			if livePortal == nil {
				g.Expect(got.Status.ConsumerPortal).To(BeNil())
			} else {
				g.Expect(got.Status.ConsumerPortal).To(Equal(livePortal))
			}
		})
	}
}

// The OIDC identity mode is recorded once. A status computed from an older read, or a write
// that arrives in between, must neither drop nor change it.
func TestUpdateAITenantStatus_KeepsOIDCIdentityMode(t *testing.T) {
	recorded := identityModeRecorded("NewTenant")
	record := func(ctx context.Context, c client.Client, key client.ObjectKey) error {
		tenant := &maasv1alpha1.AITenant{}
		if err := c.Get(ctx, key, tenant); err != nil {
			return err
		}
		apimeta.SetStatusCondition(&tenant.Status.Conditions, recorded)
		return c.Status().Update(ctx, tenant)
	}
	for name, tc := range map[string]struct {
		recordedBeforeWrite bool // rather than between its read and its patch
		desired             []metav1.Condition
	}{
		"recorded since the pass started":              {recordedBeforeWrite: true},
		"recorded while the pass writes":               {},
		"recorded with another reason since the start": {recordedBeforeWrite: true, desired: []metav1.Condition{identityModeRecorded("PreExistingTenant")}},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()

			// given a pass that has read the tenant without the condition
			tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace}}
			key := client.ObjectKeyFromObject(tenant)
			recordNow := !tc.recordedBeforeWrite
			cl := fake.NewClientBuilder().
				WithScheme(aitenantTestScheme(t)).
				WithStatusSubresource(&maasv1alpha1.AITenant{}).
				WithObjects(tenant).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if recordNow {
							recordNow = false
							if err := record(ctx, c, key); err != nil {
								return err
							}
						}
						return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			r := &AITenantReconciler{Client: cl, APIReader: cl}
			inReconcile := &maasv1alpha1.AITenant{}
			g.Expect(cl.Get(ctx, key, inReconcile)).To(Succeed())
			snapshot := inReconcile.Status.DeepCopy()
			inReconcile.Status.Conditions = tc.desired
			setAITenantPhase(inReconcile, "Active", "Reconciled", "done")
			if tc.recordedBeforeWrite {
				g.Expect(record(ctx, cl, key)).To(Succeed())
			}

			// when
			g.Expect(r.updateAITenantStatus(ctx, inReconcile, snapshot)).To(Succeed())

			// then
			got := &maasv1alpha1.AITenant{}
			g.Expect(cl.Get(ctx, key, got)).To(Succeed())
			g.Expect(got.Status.Phase).To(Equal("Active"))
			g.Expect(identityModeCondition(got)).To(And(Not(BeNil()), HaveField("Reason", recorded.Reason)))
			g.Expect(got.Status.Conditions).To(HaveLen(2))
		})
	}
}

// status.dataPlane and status.consumerPortal belong to ai-gateway-controller.
// The write must not carry them at all: a value this reconcile read earlier can
// be older than the live one.
func TestUpdateAITenantStatus_WritesOnlyOwnedFields(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()

	// given a tenant with both foreign fields set
	s := aitenantTestScheme(t)
	live := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace, Generation: 2},
		Status: maasv1alpha1.AITenantStatus{
			Phase:          "Pending",
			ConsumerPortal: &maasv1alpha1.AITenantConsumerPortalStatus{URL: "https://maas.apps.example.com/maas-portal/", AuthMode: "OpenShift"},
			DataPlane: &maasv1alpha1.AITenantDataPlaneStatus{
				Mode:               maasv1alpha1.AITenantDataPlaneModePraxis,
				ObservedGeneration: 2,
				ObservedGateway:    maasv1alpha1.AITenantObservedGateway{Namespace: "openshift-ingress", Name: "team-a", UID: "gw-uid"},
			},
		},
	}
	var patches []string
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&maasv1alpha1.AITenant{}).
		WithObjects(live).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				patches = append(patches, string(data))
				return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &AITenantReconciler{Client: cl, Scheme: s, APIReader: cl}

	// and a reconcile that read the tenant before either field was written
	var inReconcile maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(live), &inReconcile)).To(Succeed())
	inReconcile.Status.ConsumerPortal = nil
	inReconcile.Status.DataPlane = nil
	snapshot := inReconcile.Status.DeepCopy()

	// when it writes every field maas-controller owns
	inReconcile.Status.TenantNamespace = "ai-tenant-team-a"
	inReconcile.Status.GatewayRef = maasv1alpha1.TenantGatewayRef{Namespace: "openshift-ingress", Name: "team-a"}
	setAITenantPhase(&inReconcile, "Active", "Reconciled", "done")
	g.Expect(r.updateAITenantStatus(ctx, &inReconcile, snapshot)).To(Succeed())

	// then its own fields are stored and the foreign ones are untouched
	var got maasv1alpha1.AITenant
	g.Expect(cl.Get(ctx, client.ObjectKeyFromObject(live), &got)).To(Succeed())
	g.Expect(got.Status.Phase).To(Equal("Active"))
	g.Expect(got.Status.TenantNamespace).To(Equal("ai-tenant-team-a"))
	g.Expect(got.Status.GatewayRef).To(Equal(inReconcile.Status.GatewayRef))
	g.Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, maasv1alpha1.AITenantConditionReady)).To(BeTrue())
	g.Expect(got.Status.ConsumerPortal).To(Equal(live.Status.ConsumerPortal))
	g.Expect(got.Status.DataPlane).To(Equal(live.Status.DataPlane))

	// and the request did not mention them, and holds the lock the replaced
	// conditions list needs
	g.Expect(patches).To(HaveLen(1))
	g.Expect(patches[0]).NotTo(Or(ContainSubstring("consumerPortal"), ContainSubstring("dataPlane")))
	g.Expect(patches[0]).To(ContainSubstring(`"resourceVersion":"`))
}
