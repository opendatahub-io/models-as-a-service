package webhook_test

import (
	"path/filepath"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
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
})
