package maas

import (
	"context"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/modelnaming"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("MaaSModelRef Gateway claims", func() {
	It("follows the holder when the claim and tenant status arrive separately", func(ctx SpecContext) {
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
		c, err := client.New(envTest.Config, client.Options{Scheme: s})
		Expect(err).NotTo(HaveOccurred())
		infra := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("infra")).Name
		ns := pkgtest.NewTestNamespace(ctx, envTest).Name
		owner := defaultTestAITenant()
		owner.Namespace = infra
		ref := owner.Status.GatewayRef
		Expect(c.Create(ctx, owner)).To(Succeed())
		owner.Status = defaultTestAITenant().Status
		Expect(c.Status().Update(ctx, owner)).To(Succeed())
		tenants := AITenantReconciler{Client: c, APIReader: c, Scheme: s, AITenantNamespace: infra}
		Expect(tenants.ensureGatewayClaim(ctx, owner, ref)).To(Succeed())

		other := namedTestAITenant("other", "other-ns")
		other.Namespace = infra
		Expect(c.Create(ctx, other)).To(Succeed())
		By("letting the API server default the failed tenant's empty Gateway")
		setAITenantPhase(other, "Failed", "LegacyTenantMigrationFailed", "migration failed")
		Expect(c.Status().Update(ctx, other)).To(Succeed())
		Expect(other.Status.GatewayRef).To(Equal(ref))

		model := createGovernedExternalModel(ctx, c, ns, ref)
		mgr, err := ctrl.NewManager(envTest.Config, ctrl.Options{
			Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(mgr.GetFieldIndexer().IndexField(ctx, &maasv1alpha1.MaaSSubscription{}, modelRefIndexKey, subscriptionModelRefIndexer)).To(Succeed())
		r := MaaSModelRefReconciler{
			Client: mgr.GetClient(), Scheme: s, AITenantNamespace: infra, DefaultTenantNamespace: ns,
			GatewayName: "another-default", GatewayNamespace: ref.Namespace,
		}
		Expect(r.SetupWithManager(mgr)).To(Succeed())
		runCtx, cancel := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(runCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(stopped, 10*time.Second).Should(Receive(BeNil()))
		})

		status := func(g Gomega) []string {
			var m maasv1alpha1.MaaSModelRef
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(model), &m)).To(Succeed())
			return []string{m.Status.Phase, m.Status.ResolvedTenantRef, m.Status.Endpoint}
		}
		ready := []string{"Ready", owner.Name, "https://model.example.com"}
		pending := []string{"Pending", other.Name, ""}
		Eventually(status, 15*time.Second).Should(Equal(ready))
		Consistently(status, time.Second, 100*time.Millisecond).Should(Equal(ready))

		By("changing only the claim owner while the model is Ready")
		var claim corev1.ConfigMap
		Expect(c.Get(ctx, client.ObjectKey{Namespace: infra, Name: gatewayClaimName(ref)}, &claim)).To(Succeed())
		claim.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(other, maasv1alpha1.GroupVersion.WithKind("AITenant"))}
		claim.Annotations[aitenantNameAnnotation] = other.Name
		Expect(c.Update(ctx, &claim)).To(Succeed())
		Eventually(status, 5*time.Second).Should(Equal(pending))

		By("observing the new holder's Gateway after its claim")
		other.Status.GatewayRef.Name = "previous"
		Expect(c.Status().Update(ctx, other)).To(Succeed())
		Eventually(status, 5*time.Second).Should(Equal(ready))
		Consistently(status, time.Second, 100*time.Millisecond).Should(Equal(ready))
		other.Status.GatewayRef = ref
		Expect(c.Status().Update(ctx, other)).To(Succeed())
		Eventually(status, 5*time.Second).Should(Equal(pending))

		By("clearing the association when neither tenant can prove ownership")
		Expect(c.Delete(ctx, &claim)).To(Succeed())
		Eventually(status, 5*time.Second).Should(Equal([]string{"Failed", "", ""}))
	})
})

func createGovernedExternalModel(ctx context.Context, c client.Client, ns string, ref maasv1alpha1.TenantGatewayRef) *maasv1alpha1.MaaSModelRef {
	GinkgoHelper()
	const name = "model"
	route := newHTTPRouteWithGateway(modelnaming.ExternalModelResourceName(name), ns, ref.Name, ref.Namespace)
	route.Spec.Hostnames = []gatewayapiv1.Hostname{"model.example.com"}
	status := route.Status
	Expect(c.Create(ctx, route)).To(Succeed())
	route.Status = status
	route.Status.Parents[0].ControllerName = "example.com/controller"
	for i := range route.Status.Parents[0].Conditions {
		cond := &route.Status.Parents[0].Conditions[i]
		cond.ObservedGeneration = route.Generation
		cond.Reason = "Ready"
		cond.LastTransitionTime = metav1.Now()
	}
	Expect(c.Status().Update(ctx, route)).To(Succeed())
	em := newExternalModelCR(name, ns, "openai", "api.openai.com")
	em.Spec.TargetModel = name
	Expect(c.Create(ctx, em)).To(Succeed())
	Expect(c.Create(ctx, newMaaSSubscription("sub", ns, "team", name, 100))).To(Succeed())
	Expect(c.Create(ctx, newMaaSAuthPolicy("auth", ns, "team", maasv1alpha1.ModelRef{Name: name, Namespace: ns}))).To(Succeed())
	model := newExternalModel(name, ns, "openai", "api.openai.com")
	Expect(c.Create(ctx, model)).To(Succeed())
	return model
}
