package webhook_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/controller/maas"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/webhook"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/webhook/fixture"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestAITenantAdmission(t *testing.T) {
	// The test installs a cluster-wide webhook pointing at a temporary local server.
	t.Setenv("USE_EXISTING_CLUSTER", "false")
	RegisterFailHandler(Fail)
	RunSpecs(t, "AITenant admission")
}

var _ = Describe("AITenant admission", func() {
	It("allows deleting one of two tenants already referencing the same Gateway", func(ctx SpecContext) {
		c := pkgtest.Configure(
			pkgtest.WithScheme(clientgoscheme.AddToScheme, maasv1alpha1.AddToScheme),
			pkgtest.WithCRDs(filepath.Join(pkgtest.ProjectRoot(), "deployment/base/maas-controller/crd/bases/maas.opendatahub.io_aitenants.yaml")),
		).Start()
		ns := pkgtest.NewTestNamespace(ctx, c).Name

		By("creating a duplicate pair before installing the webhook")
		peer := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: ns}}
		tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-b", Namespace: ns}}
		tenant.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: peer.Name}
		other := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-c", Namespace: ns}}
		Expect(c.Create(ctx, peer)).To(Succeed())
		Expect(c.Create(ctx, tenant)).To(Succeed())
		Expect(c.Create(ctx, other)).To(Succeed())

		validator := &webhook.AITenantValidator{Client: c, AITenantNamespace: ns, GatewayNamespace: "openshift-ingress"}
		fixture.InstallAITenantWebhook(ctx, c.Client, admission.WithValidator(c.Client.Scheme(), validator))

		By("waiting until UPDATE admission refuses a new conflict")
		Eventually(func() error {
			move := other.DeepCopy()
			move.Spec.Gateway = tenant.Spec.Gateway
			return c.Update(ctx, move, client.DryRunAll)
		}, 10*time.Second).Should(MatchError(ContainSubstring("is already in use by AITenant")))

		By("adding the controller finalizer while the duplicate exists")
		const finalizer = "maas.opendatahub.io/aitenant-cleanup"
		base := tenant.DeepCopy()
		tenant.Finalizers = []string{finalizer}
		Expect(c.Patch(ctx, tenant, client.MergeFrom(base))).To(Succeed())

		By("removing the finalizer while the peer still references the Gateway")
		key := client.ObjectKeyFromObject(tenant)
		Expect(c.Delete(ctx, tenant)).To(Succeed())
		Expect(c.Get(ctx, key, tenant)).To(Succeed())
		Expect(tenant.DeletionTimestamp).NotTo(BeNil())
		Expect(tenant.Finalizers).To(ContainElement(finalizer))
		base = tenant.DeepCopy()
		tenant.Finalizers = nil
		Expect(c.Patch(ctx, tenant, client.MergeFrom(base))).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, key, tenant))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(peer), peer)).To(Succeed())
	})

	It("does not hold back an existing tenant whose OIDC identity mode is recorded after an upgrade", func(ctx SpecContext) {
		c := pkgtest.Configure(
			pkgtest.WithScheme(clientgoscheme.AddToScheme, maasv1alpha1.AddToScheme, gatewayapiv1.Install),
			pkgtest.WithCRDs(
				filepath.Join(pkgtest.ProjectRoot(), "deployment/base/maas-controller/crd/bases"),
				filepath.Join(pkgtest.ModuleDir(ctx, "sigs.k8s.io/gateway-api"), "config/crd/standard/gateway.networking.k8s.io_gateways.yaml"),
			),
		).Start()
		ns := pkgtest.NewTestNamespace(ctx, c).Name

		By("creating tenants of an earlier release before installing the webhook")
		existingTenant := func(name string) *maasv1alpha1.AITenant {
			namespace := tenantreconcile.TenantNamespaceForAITenant(name, "")
			Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
			Expect(c.Create(ctx, &maasv1alpha1.MaasTenantConfig{
				ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: namespace},
			})).To(Succeed())
			tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: ns, Finalizers: []string{"maas.opendatahub.io/aitenant-cleanup"},
			}}
			tenant.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: "shared"}
			Expect(c.Create(ctx, tenant)).To(Succeed())
			return tenant
		}
		duplicate, rejected := existingTenant("team-a"), existingTenant("team-b")
		Expect(c.Create(ctx, &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-c", Namespace: ns}})).To(Succeed())

		validator := rejectingValidator{
			AITenantValidator: &webhook.AITenantValidator{Client: c, AITenantNamespace: ns, GatewayNamespace: "openshift-ingress"},
			rejected:          rejected.Name,
		}
		fixture.InstallAITenantWebhook(ctx, c.Client, admission.WithValidator(c.Client.Scheme(), validator))
		Eventually(func() error {
			update := rejected.DeepCopy()
			update.Labels = map[string]string{"changed": "true"}
			return c.Update(ctx, update, client.DryRunAll)
		}, 10*time.Second).Should(MatchError(ContainSubstring(errRejected.Error())))

		r := &maas.AITenantReconciler{
			Client: c.Client, APIReader: c.Client, Scheme: c.Client.Scheme(), AITenantNamespace: ns, GatewayNamespace: "openshift-ingress",
		}
		condition := func(tenant *maasv1alpha1.AITenant, conditionType string) *metav1.Condition {
			Expect(c.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
			return apimeta.FindStatusCondition(tenant.Status.Conditions, conditionType)
		}

		By("recording the mode of a tenant whose Gateway another tenant references too")
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(duplicate)})
		Expect(err).NotTo(HaveOccurred())
		Expect(condition(duplicate, tenantreconcile.ConditionOIDCIdentityModeDefaulted)).To(HaveField("Reason", "PreExistingTenant"))
		Expect(duplicate.Annotations).To(HaveKeyWithValue(tenantreconcile.AnnotationUseOIDCSub, "false"))

		By("going on with a tenant that admission rejects, up to its missing Gateway")
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rejected)})
		Expect(err).To(MatchError(ContainSubstring(errRejected.Error())))
		Expect(condition(rejected, maasv1alpha1.AITenantConditionReady)).To(HaveField("Reason", "GatewayCheckFailed"))
		Expect(condition(rejected, tenantreconcile.ConditionOIDCIdentityModeDefaulted)).To(BeNil())
	})
})

var errRejected = errors.New("rejected by a newer rule")

// rejectingValidator rejects every update of one tenant, as a rule added after the tenant
// was created does.
type rejectingValidator struct {
	*webhook.AITenantValidator

	rejected string
}

func (v rejectingValidator) ValidateUpdate(ctx context.Context, oldAITenant, newAITenant *maasv1alpha1.AITenant) (admission.Warnings, error) {
	if newAITenant.Name == v.rejected {
		return nil, errRejected
	}
	return v.AITenantValidator.ValidateUpdate(ctx, oldAITenant, newAITenant)
}
