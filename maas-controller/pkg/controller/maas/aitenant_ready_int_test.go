package maas

import (
	"path/filepath"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
	pkgtest "github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("AITenant Ready", func() {
	It("reports a maas-api pod that keeps crashing while the previous one serves", func(ctx SpecContext) {
		const tenantName = "crashing"
		_, err := envtest.InstallCRDs(envTest.Config, envtest.CRDInstallOptions{
			Paths: []string{filepath.Join(pkgtest.ModuleDir(ctx, "sigs.k8s.io/gateway-api"), "config", "crd", "standard")},
			CRDs: []*apiextensionsv1.CustomResourceDefinition{
				schemalessCRD(tenantreconcile.GVKAuthConfig, "authconfigs"),
				schemalessCRD(tenantreconcile.GVKAuthPolicy, "authpolicies"),
				schemalessCRD(tenantreconcile.GVKDestinationRule, "destinationrules"),
				schemalessCRD(tenantreconcile.GVKEnvoyFilter, "envoyfilters"),
				schemalessCRD(tenantreconcile.GVKIstioTelemetry, "telemetries"),
				schemalessCRD(tenantreconcile.GVKServiceMonitor, "servicemonitors"),
				schemalessCRD(tenantreconcile.GVKTelemetryPolicy, "telemetrypolicies"),
				schemalessCRD(tenantreconcile.GVKTokenRateLimitPolicy, "tokenratelimitpolicies"),
			},
		})
		Expect(err).NotTo(HaveOccurred())
		s := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(s)).To(Succeed())
		Expect(maasv1alpha1.AddToScheme(s)).To(Succeed())
		Expect(gatewayapiv1.Install(s)).To(Succeed())
		c, err := client.New(envTest.Config, client.Options{Scheme: s})
		Expect(err).NotTo(HaveOccurred())

		By("creating the tenant and what its platform needs")
		aitenants := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("aitenants")).Name
		infra := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("infra")).Name
		gateways := pkgtest.NewTestNamespace(ctx, envTest, pkgtest.WithNameSuffix("gateways")).Name
		config := &maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName}}
		envoyFilter := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"priority": tenantreconcile.PayloadProcessingEnvoyFilterPriority,
			"workloadSelector": map[string]any{"labels": map[string]any{
				"gateway.networking.k8s.io/gateway-name": tenantName,
			}},
		}}}
		envoyFilter.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
		envoyFilter.SetNamespace(gateways)
		envoyFilter.SetName(tenantreconcile.PayloadProcessingEnvoyFilterName(tenantName))
		tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: tenantName, Namespace: aitenants}}
		for _, obj := range []client.Object{
			config, envoyFilter, tenant,
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.MaaSDBSecretName, Namespace: infra},
				StringData: map[string]string{tenantreconcile.MaaSDBSecretKey: "postgres://db.example.com/maas"},
			},
			&gatewayapiv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{Name: tenantName, Namespace: gateways},
				Spec: gatewayapiv1.GatewaySpec{
					GatewayClassName: "test",
					Listeners:        []gatewayapiv1.Listener{{Name: "http", Port: 80, Protocol: gatewayapiv1.HTTPProtocolType}},
				},
			},
		} {
			Expect(c.Create(ctx, obj)).To(Succeed())
		}
		DeferCleanup(func(ctx SpecContext) { Expect(c.Delete(ctx, config)).To(Succeed()) })

		aitenantReconciler := &AITenantReconciler{
			Client: c, APIReader: c, Scheme: s,
			AppNamespace: infra, AITenantNamespace: aitenants, GatewayNamespace: gateways, TenantNamespace: "models-as-a-service",
		}
		tenantReconciler := &TenantReconciler{
			Client: c, APIReader: c, Scheme: s,
			AppNamespace: infra, AITenantNamespace: aitenants, GatewayNamespace: gateways, TenantNamespace: "models-as-a-service",
			ControllerNamespace:             infra,
			ManifestPath:                    filepath.Join(pkgtest.ProjectRoot(), "maas-api", "deploy", "overlays", "odh"),
			TenantNamespaceDiscoveryEnabled: true,
			MonitoringNamespace:             "monitoring",
			UsageLogsManifestPath:           filepath.Join(pkgtest.ProjectRoot(), "deployment", "components", "observability", "usage-logs"),
		}
		tenantConfig := &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
			Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantreconcile.TenantNamespaceForAITenant(tenantName, "models-as-a-service"),
		}}
		// reconcile runs one check of the platform and what its status change triggers.
		reconcile := func() (*metav1.Condition, time.Duration) {
			GinkgoHelper()
			result, err := tenantReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenantConfig)})
			Expect(err).NotTo(HaveOccurred())
			_, err = aitenantReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(tenant), tenant)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(tenantConfig), tenantConfig)).To(Succeed())
			return apimeta.FindStatusCondition(tenant.Status.Conditions, maasv1alpha1.AITenantConditionReady), result.RequeueAfter
		}
		for range 4 { // finalizer, namespace, MaasTenantConfig, platform
			_, err := aitenantReconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tenant)})
			Expect(err).NotTo(HaveOccurred())
		}
		reconcile()

		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.MaaSAPIDeploymentName(tenantName), Namespace: infra}}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)).To(Succeed(), "%v", tenantConfig.Status.Conditions)
		reportDeployment := func(status appsv1.DeploymentStatus) {
			GinkgoHelper()
			Expect(c.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)).To(Succeed())
			status.ObservedGeneration = deployment.Generation
			deployment.Status = status
			Expect(c.Status().Update(ctx, deployment)).To(Succeed())
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "maas-api-new", Namespace: infra, Labels: deployment.Spec.Template.Labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "maas-api", Image: "maas-api"}}},
		}
		Expect(c.Create(ctx, pod)).To(Succeed())
		reportPod := func(ready bool, restarts int32) {
			GinkgoHelper()
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name: "maas-api", Image: "maas-api", Ready: ready, RestartCount: restarts,
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 1, Reason: "Error", Message: "the database schema could not be applied",
				}},
			}}
			Expect(c.Status().Update(ctx, pod)).To(Succeed())
		}

		captureUser := func(enabled bool) {
			GinkgoHelper()
			tenantConfig.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{Logs: &maasv1alpha1.TenantLogsConfig{CaptureUser: &enabled}}
			Expect(c.Update(ctx, tenantConfig)).To(Succeed())
		}
		usageLogsFilter := func() string {
			GinkgoHelper()
			filter := &unstructured.Unstructured{}
			filter.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
			Expect(c.Get(ctx, client.ObjectKey{Namespace: gateways, Name: tenantreconcile.UsageLogsEnvoyFilterName(tenantName)}, filter)).To(Succeed())
			text, err := filter.MarshalJSON()
			Expect(err).NotTo(HaveOccurred())
			return string(text)
		}

		By("restarting once during a rollout")
		captureUser(true)
		reportDeployment(appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, UnavailableReplicas: 1})
		reportPod(false, 1)
		ready, recheck := reconcile()
		Expect(ready).To(HaveField("Status", metav1.ConditionTrue), "%v", tenantConfig.Status.Conditions)
		Expect(recheck).To(Equal(20 * time.Second))
		Expect(usageLogsFilter()).To(ContainSubstring("user_id"))

		By("crashing again")
		reportPod(false, 2)
		ready, recheck = reconcile()
		Expect(ready).To(HaveField("Status", metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("TenantConfigNotReady"))
		Expect(ready.Message).To(Equal("waiting for MaasTenantConfig to report Ready: " +
			"the previous maas-api pods still serve, the new ones don't start: " +
			"pod " + infra + "/maas-api-new restarted and isn't ready, last exit code 1: the database schema could not be applied"))
		Expect(recheck).To(Equal(time.Minute))
		Expect(tenantConfig.Status.Phase).To(Equal("Pending"))

		By("following the tenant's usage log settings during the crash")
		captureUser(false)
		reconcile()
		Expect(usageLogsFilter()).NotTo(ContainSubstring("user_id"))
		Expect(apimeta.IsStatusConditionTrue(tenantConfig.Status.Conditions, tenantreconcile.ConditionUsageLogsAvailable)).To(BeTrue())
		Expect(apimeta.IsStatusConditionTrue(tenantConfig.Status.Conditions, tenantreconcile.ConditionDeploymentsAvailable)).To(BeTrue())
		Expect(apimeta.IsStatusConditionFalse(tenantConfig.Status.Conditions, tenantreconcile.ReadyConditionType)).To(BeTrue())

		By("crashing more often, which writes no status")
		tenantVersion, configVersion := tenant.ResourceVersion, tenantConfig.ResourceVersion
		reportPod(false, 3)
		reconcile()
		Expect(tenant.ResourceVersion).To(Equal(tenantVersion))
		Expect(tenantConfig.ResourceVersion).To(Equal(configVersion))

		By("recovering")
		reportPod(true, 4)
		reportDeployment(appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1})
		ready, recheck = reconcile()
		Expect(ready).To(HaveField("Status", metav1.ConditionTrue))
		Expect(recheck).To(Equal(5 * time.Minute))
	})
})
