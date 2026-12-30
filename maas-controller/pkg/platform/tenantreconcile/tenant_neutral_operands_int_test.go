package tenantreconcile_test

import (
	"slices"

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

// Every tenant applies the maas-api-metrics Service under one name, and istiod pushes
// to every gateway whenever a Service changes. Its render is the same for every tenant
// (TestTenantNeutralOperandsRenderIdenticallyForEveryTenant), so without tenant labels
// tenants applying in turn leave it untouched.
var _ = Describe("The shared maas-api-metrics Service", func() {
	It("drops the tenant labels an earlier release set and is then left untouched", func(ctx SpecContext) {
		appNamespace := pkgtest.NewTestNamespace(ctx, envTest).Name
		gatewayNamespace := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("gateway")).Name
		operands := fixture.RenderDefaultTenant(ctx, fixture.InNamespaces(appNamespace, gatewayNamespace))
		i := slices.IndexFunc(operands, func(obj unstructured.Unstructured) bool {
			return obj.GroupVersionKind() == tenantreconcile.GVKService && obj.GetName() == "maas-api-metrics"
		})
		Expect(i).NotTo(Equal(-1))
		service := operands[i : i+1]
		apply := func(tenant client.Object) *unstructured.Unstructured {
			GinkgoHelper()
			Expect(tenantreconcile.ApplyRendered(ctx, envTest.Client, envTest.Environment.Scheme,
				tenant, appNamespace, fixture.ConfigAnchor(), service)).To(Succeed())
			live := &unstructured.Unstructured{}
			live.SetGroupVersionKind(tenantreconcile.GVKService)
			Expect(envTest.Client.Get(ctx, client.ObjectKeyFromObject(&service[0]), live)).To(Succeed())
			return live
		}

		// Earlier releases applied it with the last applier's tracking labels.
		labeled := service[0].DeepCopy()
		labels := labeled.GetLabels()
		labels[tenantreconcile.LabelTenantName] = "redteam"
		labels[tenantreconcile.LabelTenantNamespace] = "ai-tenant-redteam"
		labeled.SetLabels(labels)
		Expect(envTest.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(labeled),
			client.FieldOwner("maas-controller"), client.ForceOwnership)).To(Succeed())

		applied := apply(fixture.DefaultTenantConfig())
		Expect(applied.GetLabels()).NotTo(HaveKey(tenantreconcile.LabelTenantName))
		Expect(applied.GetLabels()).NotTo(HaveKey(tenantreconcile.LabelTenantNamespace))

		Expect(apply(redteamConfig()).GetResourceVersion()).To(Equal(applied.GetResourceVersion()))
	})
})

// TenantReconciler watches NetworkPolicies and enqueues tenants for every write, so a
// policy that each tenant's apply rewrites keeps all tenants reconciling without pause.
var _ = Describe("The NetworkPolicies of two tenants", func() {
	DescribeTable("drop the tenant labels an earlier release set on shared ones and are then left untouched",
		func(ctx SpecContext, overlay string) {
			appNamespace := pkgtest.NewTestNamespace(ctx, envTest).Name
			gatewayNamespace := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("gateway")).Name
			defaultTenant, redteam := fixture.DefaultTenantConfig(), redteamConfig()
			render := func(tenant *maasv1alpha1.MaasTenantConfig, tenantID string) []unstructured.Unstructured {
				operands := fixture.RenderTenant(ctx, tenant, fixture.WithOverlay(overlay),
					fixture.WithTenantIdentifier(tenantID), fixture.InNamespaces(appNamespace, gatewayNamespace))
				return slices.DeleteFunc(operands, func(obj unstructured.Unstructured) bool {
					return obj.GroupVersionKind() != tenantreconcile.GVKNetworkPolicy
				})
			}
			apply := func(tenant client.Object, policies []unstructured.Unstructured) {
				GinkgoHelper()
				Expect(tenantreconcile.ApplyRendered(ctx, envTest.Client, envTest.Environment.Scheme,
					tenant, appNamespace, fixture.ConfigAnchor(), policies)).To(Succeed())
			}
			live := func(policy unstructured.Unstructured) *unstructured.Unstructured {
				GinkgoHelper()
				obj := &unstructured.Unstructured{}
				obj.SetGroupVersionKind(tenantreconcile.GVKNetworkPolicy)
				Expect(envTest.Client.Get(ctx, client.ObjectKeyFromObject(&policy), obj)).To(Succeed())
				return obj
			}

			defaultPolicies, redteamPolicies := render(defaultTenant, ""), render(redteam, "redteam")
			var shared, perTenant []unstructured.Unstructured
			for _, policy := range redteamPolicies {
				if slices.ContainsFunc(defaultPolicies, func(other unstructured.Unstructured) bool {
					return client.ObjectKeyFromObject(&other) == client.ObjectKeyFromObject(&policy)
				}) {
					shared = append(shared, policy)
				} else {
					perTenant = append(perTenant, policy)
				}
			}
			Expect(shared).NotTo(BeEmpty())
			Expect(perTenant).NotTo(BeEmpty())

			// Earlier releases applied them with the last applier's tracking labels.
			generations := map[string]int64{}
			for _, policy := range shared {
				labeled := policy.DeepCopy()
				labels := labeled.GetLabels()
				labels[tenantreconcile.LabelTenantName] = "redteam"
				labels[tenantreconcile.LabelTenantNamespace] = redteam.Namespace
				labeled.SetLabels(labels)
				Expect(envTest.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(labeled),
					client.FieldOwner("maas-controller"), client.ForceOwnership)).To(Succeed())
				generations[policy.GetName()] = live(policy).GetGeneration()
			}

			apply(defaultTenant, defaultPolicies)
			applied := fixture.ResourceVersions(ctx, envTest.Client, shared)
			apply(redteam, redteamPolicies)
			apply(defaultTenant, defaultPolicies)

			Expect(changedSince(applied, fixture.ResourceVersions(ctx, envTest.Client, shared))).To(BeEmpty(),
				"tenants applying in turn changed these shared policies")
			for _, policy := range shared {
				Expect(live(policy).GetLabels()).NotTo(HaveKey(tenantreconcile.LabelTenantName), policy.GetName())
				Expect(live(policy).GetLabels()).NotTo(HaveKey(tenantreconcile.LabelTenantNamespace), policy.GetName())
				Expect(live(policy).GetGeneration()).To(Equal(generations[policy.GetName()]), policy.GetName())
			}
			for _, policy := range perTenant {
				Expect(live(policy).GetLabels()).To(HaveKeyWithValue(tenantreconcile.LabelTenantName, "redteam"), policy.GetName())
				Expect(live(policy).GetLabels()).To(HaveKeyWithValue(tenantreconcile.LabelTenantNamespace, redteam.Namespace), policy.GetName())
			}
		},
		Entry("from the OpenShift overlay", "odh"),
		Entry("from the Kubernetes overlay", "xks"),
	)
})

func redteamConfig() *maasv1alpha1.MaasTenantConfig {
	return &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: "ai-tenant-redteam",
		Labels:    map[string]string{tenantreconcile.LabelManagedByAITenant: "true", tenantreconcile.LabelTenantName: "redteam"},
	}}
}
