package tenantreconcile_test

import (
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile/fixture"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Tenant operands", func() {
	DescribeTableSubtree("rendered for the default tenant",
		func(opts ...fixture.RenderOption) {
			var (
				appNamespace string
				operands     []unstructured.Unstructured
			)

			BeforeEach(func(ctx SpecContext) {
				appNamespace = pkgtest.NewTestNamespace(ctx, envTest).Name
				gatewayNamespace := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("gateway")).Name
				operands = fixture.RenderDefaultTenant(ctx, append(opts, fixture.InNamespaces(appNamespace, gatewayNamespace))...)
			})

			It("contain no empty lists", func() {
				// The API server stores an empty list as absent. Kinds whose update strategy
				// compares specs literally, NetworkPolicy among them, then bump generation on
				// every apply of unchanged content.
				for _, obj := range operands {
					Expect(fixture.EmptyListPaths(obj)).To(BeEmpty(), "%s %s", obj.GetKind(), obj.GetName())
				}
			})

			It("give the payload-processing DestinationRule outlier detection", func() {
				// The gateway reaches payload-processing over the Istio cluster this
				// DestinationRule configures. Without outlier detection a terminated
				// pod stays in the endpoint list until kubelet removes it, and every
				// inference request fails with 500 (ext_proc_error_gRPC_error_14)
				// for that window. The policy has to survive tenant post-rendering,
				// which rewrites the name and host of this object.
				var dr *unstructured.Unstructured
				for i := range operands {
					if operands[i].GetKind() != "DestinationRule" {
						continue
					}
					host, _, _ := unstructured.NestedString(operands[i].Object, "spec", "host")
					if strings.HasPrefix(host, "payload-processing.") {
						dr = &operands[i]
						break
					}
				}
				Expect(dr).NotTo(BeNil(), "payload-processing DestinationRule was not rendered")

				outlierDetection, found, err := unstructured.NestedMap(dr.Object, "spec", "trafficPolicy", "outlierDetection")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue(), "outlierDetection missing from %s", dr.GetName())

				Expect(outlierDetection).To(HaveKeyWithValue("splitExternalLocalOriginErrors", true))
				Expect(outlierDetection).To(HaveKeyWithValue("consecutiveLocalOriginFailures", int64(3)))
				Expect(outlierDetection).To(HaveKeyWithValue("consecutive5xxErrors", int64(5)))
				Expect(outlierDetection).To(HaveKeyWithValue("interval", "5s"))
				Expect(outlierDetection).To(HaveKeyWithValue("baseEjectionTime", "10s"))
				// Fail-closed: never eject every replica at once. Envoy skips an
				// ejection that would exceed this cap, so the deployment has to run
				// more than one replica for this policy to do anything.
				Expect(outlierDetection).To(HaveKeyWithValue("maxEjectionPercent", int64(50)))

				// The pre-processor shares the manifest but is fail-open and runs a
				// single replica, so it needs the dead host out on the first failure.
				var preProcessing *unstructured.Unstructured
				for i := range operands {
					if operands[i].GetKind() != "DestinationRule" {
						continue
					}
					host, _, _ := unstructured.NestedString(operands[i].Object, "spec", "host")
					if strings.HasPrefix(host, "payload-pre-processing.") {
						preProcessing = &operands[i]
						break
					}
				}
				Expect(preProcessing).NotTo(BeNil(), "payload-pre-processing DestinationRule was not rendered")

				preOutlierDetection, found, err := unstructured.NestedMap(preProcessing.Object, "spec", "trafficPolicy", "outlierDetection")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue(), "outlierDetection missing from %s", preProcessing.GetName())
				Expect(preOutlierDetection).To(HaveKeyWithValue("consecutiveLocalOriginFailures", int64(1)))
				Expect(preOutlierDetection).To(HaveKeyWithValue("maxEjectionPercent", int64(100)))
				Expect(preOutlierDetection).To(HaveKeyWithValue("baseEjectionTime", "10s"))
			})

			When("applied again without changes", func() {
				It("leaves every object untouched", func(ctx SpecContext) {
					// The tenant reconciler watches what it applies, so an object the API server
					// rewrites here re-triggers the reconcile in a loop. Custom resources whose
					// CRDs envtest does not install are stored as sent and cannot move.
					served := slices.DeleteFunc(slices.Clone(operands), func(obj unstructured.Unstructured) bool {
						return !envTest.Serves(obj.GroupVersionKind())
					})
					Expect(served).NotTo(BeEmpty())

					apply := func() {
						Expect(tenantreconcile.ApplyRendered(ctx, envTest.Client, envTest.Environment.Scheme,
							fixture.DefaultTenantConfig(), appNamespace, fixture.ConfigAnchor(), served)).To(Succeed())
					}

					apply()
					applied := fixture.ResourceVersions(ctx, envTest.Client, served)
					apply()

					Expect(changedSince(applied, fixture.ResourceVersions(ctx, envTest.Client, served))).To(BeEmpty(),
						"re-applying unchanged manifests changed these objects")
				})
			})
		},
		Entry("from the OpenShift overlay", fixture.WithOverlay("odh")),
		Entry("from the Kubernetes overlay", fixture.WithOverlay("xks")),
		Entry("with an emptied egress policy", fixture.WithEmptiedEgressPolicy()),
	)

	It("applies a cleanup CronJob with a bounded name for a long AITenant identifier", func(ctx SpecContext) {
		tenantID := strings.Repeat("a", 35)
		appNamespace := pkgtest.NewTestNamespace(ctx, envTest).Name
		gatewayNamespace := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("gateway")).Name
		tenant := &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: appNamespace,
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        tenantID,
			},
		}}
		operands := fixture.RenderTenant(ctx, tenant,
			fixture.WithTenantIdentifier(tenantID),
			fixture.InNamespaces(appNamespace, gatewayNamespace),
		)
		served := slices.DeleteFunc(slices.Clone(operands), func(obj unstructured.Unstructured) bool {
			return !envTest.Serves(obj.GroupVersionKind())
		})

		Expect(tenantreconcile.ApplyRendered(ctx, envTest.Client, envTest.Environment.Scheme,
			tenant, appNamespace, fixture.ConfigAnchor(), served)).To(Succeed())

		cronJob := &unstructured.Unstructured{}
		cronJob.SetGroupVersionKind(tenantreconcile.GVKCronJob)
		cronJob.SetNamespace(appNamespace)
		cronJob.SetName(tenantreconcile.MaaSAPIKeyCleanupCronJobName(tenantID))
		Expect(envTest.Client.Get(ctx, client.ObjectKeyFromObject(cronJob), cronJob)).To(Succeed())
		Expect(cronJob.GetName()).To(HaveLen(52))
	})
})

func changedSince(before, after map[string]string) []string {
	var changed []string
	for key, rv := range before {
		if after[key] != rv {
			changed = append(changed, key)
		}
	}
	slices.Sort(changed)
	return changed
}
