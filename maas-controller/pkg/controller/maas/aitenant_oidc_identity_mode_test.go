package maas

import (
	"context"
	"crypto/x509"
	"errors"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/oidcprobe"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const identityModeTenantNamespace = "ai-tenant-team-a"

// identityModeTenantConfig is the MaasTenantConfig of team-a as an earlier release left it.
func identityModeTenantConfig() *maasv1alpha1.MaasTenantConfig {
	return &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: identityModeTenantNamespace},
	}
}

func identityModeRecorded(reason string) metav1.Condition {
	return metav1.Condition{
		Type: tenantreconcile.ConditionOIDCIdentityModeDefaulted, Status: metav1.ConditionTrue, Reason: reason, Message: "recorded before",
	}
}

func identityModeCondition(tenant *maasv1alpha1.AITenant) *metav1.Condition {
	return apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionOIDCIdentityModeDefaulted)
}

// tenantUsesSubject reports the mode every consumer of the platform context sees.
func tenantUsesSubject(ctx context.Context, g Gomega, c client.Client) bool {
	config := &maasv1alpha1.MaasTenantConfig{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(identityModeTenantConfig()), config)).To(Succeed())
	platformContext, err := tenantreconcile.ResolvePlatformContext(ctx, c, config, maasv1alpha1.TenantGatewayRef{})
	g.Expect(err).NotTo(HaveOccurred())
	return platformContext.UseOIDCSub
}

func TestAITenantReconcile_OIDCIdentityMode(t *testing.T) {
	legacyTenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.TenantInstanceName, Namespace: identityModeTenantNamespace},
	}
	for name, tc := range map[string]struct {
		annotation string
		status     maasv1alpha1.AITenantStatus
		existing   client.Object

		wantAnnotation string
		wantReason     string
		wantSubject    bool
	}{
		"new tenant": {wantReason: "NewTenant", wantSubject: true},
		"new tenant that opts out": {
			annotation: "false", wantAnnotation: "false", wantReason: "NewTenant",
		},
		"existing tenant": {
			existing: identityModeTenantConfig(), wantAnnotation: "false", wantReason: "PreExistingTenant",
		},
		"existing tenant with a legacy Tenant only": {
			existing: legacyTenant, wantAnnotation: "false", wantReason: "PreExistingTenant",
		},
		"existing tenant that has already switched": {
			annotation: "true", existing: identityModeTenantConfig(), wantAnnotation: "true", wantReason: "PreExistingTenant", wantSubject: true,
		},
		"3.5.7 tenant that uses the subject": {
			status:   maasv1alpha1.AITenantStatus{Conditions: []metav1.Condition{identityModeRecorded("NewTenant")}},
			existing: identityModeTenantConfig(), wantReason: "NewTenant", wantSubject: true,
		},
		"3.5.7 tenant that keeps the login name": {
			annotation: "false", status: maasv1alpha1.AITenantStatus{Conditions: []metav1.Condition{identityModeRecorded("PreExistingTenant")}},
			existing: identityModeTenantConfig(), wantAnnotation: "false", wantReason: "PreExistingTenant",
		},
		"existing tenant whose MaasTenantConfig is missing": {
			status: maasv1alpha1.AITenantStatus{TenantNamespace: identityModeTenantNamespace}, wantAnnotation: "false", wantReason: "PreExistingTenant",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			// given
			tenant := claimTestTenant("team-a", "team-gw")
			tenant.Status = tc.status
			if tc.annotation != "" {
				tenant.Annotations = map[string]string{tenantreconcile.AnnotationUseOIDCSub: tc.annotation}
			}
			objects := []client.Object{tenant, existingAITenantGateway("team-gw")}
			if tc.existing != nil {
				objects = append(objects, tc.existing.DeepCopyObject().(client.Object)) //nolint:forcetypeassert,errcheck // A copy of a client.Object.
			}
			r := claimTestReconciler(t, objects...)
			key := client.ObjectKeyFromObject(tenant)

			// when the tenant is set up and reconciled again after that
			reconcileAITenantToActive(t, r, key)
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			g.Expect(err).NotTo(HaveOccurred())

			// then
			got := &maasv1alpha1.AITenant{}
			g.Expect(r.Get(t.Context(), key, got)).To(Succeed())
			g.Expect(got.Annotations[tenantreconcile.AnnotationUseOIDCSub]).To(Equal(tc.wantAnnotation))
			g.Expect(identityModeCondition(got)).To(And(HaveField("Status", metav1.ConditionTrue), HaveField("Reason", tc.wantReason)))
			g.Expect(tenantUsesSubject(t.Context(), g, r.Client)).To(Equal(tc.wantSubject))
		})
	}
}

func TestAITenantReconcile_OIDCIdentityModeSwitchIsFinal(t *testing.T) {
	g := NewWithT(t)

	// given an existing tenant that keeps the login name
	tenant := claimTestTenant("team-a", "team-gw")
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), identityModeTenantConfig())
	key := client.ObjectKeyFromObject(tenant)
	reconcileAITenantToActive(t, r, key)
	g.Expect(tenantUsesSubject(t.Context(), g, r.Client)).To(BeFalse())

	// when an administrator removes the annotation
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	base := tenant.DeepCopy()
	delete(tenant.Annotations, tenantreconcile.AnnotationUseOIDCSub)
	g.Expect(r.Patch(t.Context(), tenant, client.MergeFrom(base))).To(Succeed())

	// then it stays away
	for range 2 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
	}
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(tenant.Annotations).NotTo(HaveKey(tenantreconcile.AnnotationUseOIDCSub))
	g.Expect(tenantUsesSubject(t.Context(), g, r.Client)).To(BeTrue())
}

// The status write of a new tenant can start a pass whose cached AITenant does not have the
// condition yet.
func TestAITenantReconcile_OIDCIdentityModeStaleCache(t *testing.T) {
	g := NewWithT(t)

	// given
	tenant := claimTestTenant("team-a", "team-gw")
	tenant.Status.Conditions = []metav1.Condition{identityModeRecorded("NewTenant")}
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), identityModeTenantConfig())
	live, ok := r.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	r.Client = interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if cached, ok := obj.(*maasv1alpha1.AITenant); ok {
				apimeta.RemoveStatusCondition(&cached.Status.Conditions, tenantreconcile.ConditionOIDCIdentityModeDefaulted)
			}
			return nil
		},
	})

	// when
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(live.Get(t.Context(), client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
	g.Expect(tenant.Annotations).NotTo(HaveKey(tenantreconcile.AnnotationUseOIDCSub))
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "NewTenant"))
}

// With a status but no record, the next pass would take a new tenant for an existing one.
func TestAITenantReconcile_OIDCIdentityModeFirstStatusWrite(t *testing.T) {
	g := NewWithT(t)

	// given a new tenant whose mode cannot be recorded, while other status writes work
	tenant := claimTestTenant("team-a", "team-gw")
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: identityModeTenantNamespace}})
	key := client.ObjectKeyFromObject(tenant)
	base, ok := r.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	errWrite := errors.New("status write failed")
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if tenant, ok := obj.(*maasv1alpha1.AITenant); ok && identityModeCondition(tenant) != nil {
				return errWrite
			}
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
	})

	// when
	for range 2 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		g.Expect(err).To(MatchError(errWrite))
	}

	// then the tenant is untouched, and is still new once the write works
	g.Expect(base.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(tenant.Status).To(Equal(maasv1alpha1.AITenantStatus{}))
	g.Expect(apierrors.IsNotFound(base.Get(t.Context(), client.ObjectKeyFromObject(identityModeTenantConfig()), &maasv1alpha1.MaasTenantConfig{}))).To(BeTrue())
	r.Client = base
	for range 2 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
	}
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "NewTenant"))
	g.Expect(tenant.Annotations).NotTo(HaveKey(tenantreconcile.AnnotationUseOIDCSub))
}

// A tenant must not be decided on while it is unknown whether it existed before.
func TestAITenantReconcile_OIDCIdentityModeReadError(t *testing.T) {
	for name, unreadable := range map[string]client.Object{
		"MaasTenantConfig": identityModeTenantConfig(),
		"legacy Tenant": &maasv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.TenantInstanceName, Namespace: identityModeTenantNamespace},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)

			// given an existing tenant that was restored without its status
			tenant := claimTestTenant("team-a", "team-gw")
			r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), unreadable)
			base, ok := r.Client.(client.WithWatch)
			g.Expect(ok).To(BeTrue())
			errRead := errors.New("read failed")
			r.APIReader = interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if reflect.TypeOf(obj) == reflect.TypeOf(unreadable) {
						return errRead
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			// when
			key := client.ObjectKeyFromObject(tenant)
			g.Expect(r.recordNewTenantIdentityMode(t.Context(), key)).To(MatchError(errRead))
			_, _ = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}) // Reports a failed migration in the status only.

			// then nothing is decided, and the status does not decide it for the next pass
			g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
			g.Expect(identityModeCondition(tenant)).To(BeNil())
			g.Expect(tenant.Status.TenantNamespace).To(BeEmpty())
			g.Expect(tenant.Annotations).NotTo(HaveKey(tenantreconcile.AnnotationUseOIDCSub))
		})
	}
}

// The namespace of the default tenant is configured and has no prefix.
func TestRecordNewTenantIdentityMode_DefaultTenant(t *testing.T) {
	g := NewWithT(t)

	// given one that was restored without its status
	tenant := claimTestTenant(tenantreconcile.DefaultAITenantName, "maas-default-gateway")
	config := identityModeTenantConfig()
	config.Namespace = "maas-tenant"
	r := claimTestReconciler(t, tenant, config)
	r.TenantNamespace = config.Namespace

	// when
	err := r.recordNewTenantIdentityMode(t.Context(), client.ObjectKeyFromObject(tenant))

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
	g.Expect(identityModeCondition(tenant)).To(BeNil(), "not a new tenant")
}

func TestRecordExistingTenantIdentityMode_KeepsConcurrentWrites(t *testing.T) {
	g := NewWithT(t)

	// given an administrator who switches an existing tenant, and a status write, at the worst moment
	tenant := claimTestTenant("team-a", "team-gw")
	tenant.Status.TenantNamespace = identityModeTenantNamespace
	key := client.ObjectKeyFromObject(tenant)
	r := claimTestReconciler(t, tenant)
	base, ok := r.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	switched, written := false, false
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if !switched {
				switched = true
				other := &maasv1alpha1.AITenant{}
				g.Expect(base.Get(ctx, key, other)).To(Succeed())
				setMapValue(&other.Annotations, tenantreconcile.AnnotationUseOIDCSub, "true")
				g.Expect(base.Update(ctx, other)).To(Succeed())
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if !written {
				written = true
				other := &maasv1alpha1.AITenant{}
				g.Expect(base.Get(ctx, key, other)).To(Succeed())
				setAITenantPhase(other, "Active", "Testing", "written by another pass")
				g.Expect(base.Status().Update(ctx, other)).To(Succeed())
			}
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
	})

	// when
	err := r.recordExistingTenantIdentityMode(t.Context(), key)

	// then
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(base.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(tenantreconcile.AnnotationUseOIDCSub, "true"))
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "PreExistingTenant"))
	g.Expect(apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionReady)).To(HaveField("Reason", "Testing"))
}

// The legacy Tenant can be gone when the migration that it had blocked is tried again.
func TestAITenantReconcile_OIDCIdentityModeRefusedLegacyMigration(t *testing.T) {
	g := NewWithT(t)

	// given
	tenant := claimTestTenant("team-a", "team-gw")
	legacy := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.TenantInstanceName, Namespace: identityModeTenantNamespace},
		Spec:       maasv1alpha1.TenantSpec{GatewayRef: maasv1alpha1.TenantGatewayRef{Name: "team-gw", Namespace: "another-namespace"}},
	}
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), legacy)
	key := client.ObjectKeyFromObject(tenant)

	// when the migration is refused, and the legacy Tenant is deleted because of that
	for range 2 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
	}
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionReady)).To(HaveField("Reason", "LegacyTenantMigrationFailed"))
	g.Expect(r.Delete(t.Context(), legacy)).To(Succeed())
	reconcileAITenantToActive(t, r, key)

	// then
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "PreExistingTenant"))
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(tenantreconcile.AnnotationUseOIDCSub, "false"))
}

// The legacy Tenant can also be gone right after its settings were copied to the AITenant.
func TestAITenantReconcile_OIDCIdentityModeLegacyTenantGoneAfterMigration(t *testing.T) {
	g := NewWithT(t)

	// given a legacy Tenant with settings that the AITenant does not have
	tenant := claimTestTenant("team-a", "team-gw")
	legacy := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.TenantInstanceName, Namespace: identityModeTenantNamespace},
		Spec: maasv1alpha1.TenantSpec{ExternalOIDC: &maasv1alpha1.TenantExternalOIDCConfig{
			IssuerURL: "https://issuer.example.com/realms/test", ClientID: "maas-client",
		}},
	}
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), legacy)
	r.OIDCProbe = func(context.Context, string, *x509.CertPool) oidcprobe.Result {
		return oidcprobe.Result{Reason: oidcprobe.ReasonIssuerUnreachable, Message: "connection refused"}
	}
	key := client.ObjectKeyFromObject(tenant)

	// when the pass that copies them is the last one to see the legacy Tenant
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(tenant.Spec.OIDC).To(HaveField("IssuerURL", legacy.Spec.ExternalOIDC.IssuerURL))
	g.Expect(r.Delete(t.Context(), legacy)).To(Succeed())
	reconcileAITenantToActive(t, r, key)

	// then
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "PreExistingTenant"))
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(tenantreconcile.AnnotationUseOIDCSub, "false"))
	g.Expect(tenantUsesSubject(t.Context(), g, r.Client)).To(BeFalse())
}

// A legacy Tenant without settings to copy counts too, also while it is being deleted.
func TestAITenantReconcile_OIDCIdentityModeLegacyTenantBeingDeleted(t *testing.T) {
	g := NewWithT(t)

	// given
	tenant := claimTestTenant("team-a", "team-gw")
	legacy := &maasv1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{
		Name: maasv1alpha1.TenantInstanceName, Namespace: identityModeTenantNamespace, Finalizers: []string{"example.com/cleanup"},
	}}
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), legacy)
	key := client.ObjectKeyFromObject(tenant)
	g.Expect(r.Delete(t.Context(), legacy)).To(Succeed())

	// when
	reconcileAITenantToActive(t, r, key)

	// then
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "PreExistingTenant"))
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(tenantreconcile.AnnotationUseOIDCSub, "false"))
}

// An AITenant that is created again can find the MaasTenantConfig of its predecessor.
func TestAITenantReconcile_OIDCIdentityModeConfigBeingDeleted(t *testing.T) {
	g := NewWithT(t)

	// given
	tenant := claimTestTenant("team-a", "team-gw")
	leftover := identityModeTenantConfig()
	leftover.Finalizers = []string{"example.com/cleanup"}
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), leftover)
	key := client.ObjectKeyFromObject(tenant)
	g.Expect(r.Delete(t.Context(), leftover)).To(Succeed())

	// when
	for range 2 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
	}

	// then
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "NewTenant"))
	g.Expect(tenant.Annotations).NotTo(HaveKey(tenantreconcile.AnnotationUseOIDCSub))
}

// Admission can reject every update of an existing AITenant, for example by a rule that is
// newer than the object. The tenant keeps the login name and the rest goes on.
func TestAITenantReconcile_OIDCIdentityModeAnnotationRejected(t *testing.T) {
	g := NewWithT(t)

	// given
	tenant := claimTestTenant("team-a", "team-gw")
	r := claimTestReconciler(t, tenant, existingAITenantGateway("team-gw"), identityModeTenantConfig(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: identityModeTenantNamespace}})
	key := client.ObjectKeyFromObject(tenant)
	base, ok := r.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*maasv1alpha1.AITenant); ok {
				return apierrors.NewForbidden(schema.GroupResource{Group: maasv1alpha1.GroupVersion.Group, Resource: "aitenants"}, obj.GetName(), errors.New("rejected"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	recorder := events.NewFakeRecorder(1)
	r.Recorder = recorder

	// when
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})

	// then the error brings a retry, an event shows it, and the pass got to its end
	g.Expect(apierrors.IsForbidden(err)).To(BeTrue())
	g.Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning OIDCIdentityModeNotRecorded"), ContainSubstring("rejected"))))
	g.Expect(base.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionReady)).To(HaveField("Reason", "TenantConfigNotReady"))
	g.Expect(apimeta.IsStatusConditionTrue(tenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed)).To(BeTrue())
	g.Expect(identityModeCondition(tenant)).To(BeNil())
	g.Expect(tenantUsesSubject(t.Context(), g, base)).To(BeFalse())

	// and the tenant still counts as existing when the write is accepted, even if its
	// MaasTenantConfig was deleted meanwhile
	g.Expect(base.Delete(t.Context(), identityModeTenantConfig())).To(Succeed())
	r.Client = base
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(t.Context(), key, tenant)).To(Succeed())
	g.Expect(tenant.Annotations).To(HaveKeyWithValue(tenantreconcile.AnnotationUseOIDCSub, "false"))
	g.Expect(identityModeCondition(tenant)).To(HaveField("Reason", "PreExistingTenant"))
}

// Without the condition, the next pass would put a tenant that uses the subject back on the
// login name.
var _ = Describe("AITenant OIDC identity mode", func() {
	It("survives concurrent status writes", func(ctx SpecContext) {
		// given a tenant that uses the subject
		ns := pkgtest.NewTestNamespace(ctx, envTest).Name
		tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: ns}}
		Expect(envTest.Create(ctx, tenant)).To(Succeed())
		r := &AITenantReconciler{Client: envTest.Client, APIReader: envTest.Client, Scheme: envTest.Client.Scheme(), AITenantNamespace: ns}
		stale := tenant.DeepCopy()

		// when passes that have read the tenant before write their status around the record
		const writers = 4
		written := make(chan error, writers)
		for i := range writers {
			go func() {
				pass := stale.DeepCopy()
				for generation := range int64(5) {
					snapshot := pass.Status.DeepCopy()
					pass.Generation = int64(i)*10 + generation
					setAITenantPhase(pass, "Pending", "Testing", "write of a pass that knows no identity mode")
					if err := r.updateAITenantStatus(ctx, pass, snapshot); err != nil && !apierrors.IsConflict(err) {
						written <- err
						return
					}
				}
				written <- nil
			}()
		}
		Eventually(func() error {
			return r.recordNewTenantIdentityMode(ctx, client.ObjectKeyFromObject(tenant))
		}).Should(Succeed())
		for range writers {
			Expect(<-written).To(Succeed())
		}

		// then
		got := &maasv1alpha1.AITenant{}
		Expect(envTest.Get(ctx, client.ObjectKeyFromObject(tenant), got)).To(Succeed())
		Expect(identityModeCondition(got)).To(HaveField("Reason", "NewTenant"))
		Expect(apimeta.FindStatusCondition(got.Status.Conditions, maasv1alpha1.AITenantConditionReady)).To(HaveField("Reason", "Testing"))
	})

	It("reaches the policies of the tenant without a change of its spec", func(ctx SpecContext) {
		// given a running MaasTenantConfig controller, which writes the gateway policy
		gatewayAPI := pkgtest.ModuleDir(ctx, "sigs.k8s.io/gateway-api")
		_, err := envtest.InstallCRDs(envTest.Config, envtest.CRDInstallOptions{
			Paths: []string{filepath.Join(gatewayAPI, "config", "crd", "standard")},
		})
		Expect(err).NotTo(HaveOccurred())
		s := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(s)).To(Succeed())
		Expect(extv1.AddToScheme(s)).To(Succeed())
		Expect(maasv1alpha1.AddToScheme(s)).To(Succeed())
		Expect(gatewayapiv1.Install(s)).To(Succeed())

		infra := pkgtest.NewTestNamespace(ctx, envTest).Name
		tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-watch", Namespace: infra}}
		Expect(envTest.Create(ctx, tenant)).To(Succeed())
		tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(tenant.Name, "")
		mgr, err := ctrl.NewManager(envTest.Config, ctrl.Options{
			Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
			Cache: cache.Options{DefaultNamespaces: map[string]cache.Config{infra: {}, tenantNamespace: {}}},
		})
		Expect(err).NotTo(HaveOccurred())
		// Without a MaasTenantConfig, a pass ends after it has looked for one.
		passes := &tenantConfigReads{Client: mgr.GetClient()}
		r := &TenantReconciler{Client: passes, Scheme: s, AITenantNamespace: infra, AppNamespace: infra}
		Expect(r.SetupWithManager(mgr)).To(Succeed())
		runCtx, cancel := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(runCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(stopped, 10*time.Second).Should(Receive(BeNil()))
		})
		Eventually(passes.count.Load, 15*time.Second).Should(BeNumerically(">", 0))
		quiet := func() int64 {
			var seen int64
			Eventually(func(g Gomega) {
				seen = passes.count.Load()
				g.Consistently(passes.count.Load, 500*time.Millisecond).Should(Equal(seen))
			}, 15*time.Second).Should(Succeed())
			return seen
		}

		// when only the condition, and then only the annotation changes
		before := quiet()
		apimeta.SetStatusCondition(&tenant.Status.Conditions, identityModeRecorded("NewTenant"))
		Expect(envTest.Status().Update(ctx, tenant)).To(Succeed())
		// then
		Eventually(passes.count.Load, 5*time.Second).Should(BeNumerically(">", before))

		before = quiet()
		setMapValue(&tenant.Annotations, tenantreconcile.AnnotationUseOIDCSub, "false")
		Expect(envTest.Update(ctx, tenant)).To(Succeed())
		Eventually(passes.count.Load, 5*time.Second).Should(BeNumerically(">", before))
	})
})

// tenantConfigReads counts how often a MaasTenantConfig is read.
type tenantConfigReads struct {
	client.Client

	count atomic.Int64
}

func (c *tenantConfigReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*maasv1alpha1.MaasTenantConfig); ok {
		c.count.Add(1)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
