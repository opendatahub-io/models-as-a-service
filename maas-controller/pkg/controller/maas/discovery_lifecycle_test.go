//nolint:testpackage
package maas

import (
	"context"
	"path/filepath"
	goruntime "runtime"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"

	. "github.com/onsi/gomega"
)

func discoveryManifestPath(t *testing.T) string {
	t.Helper()
	_, testFile, _, ok := goruntime.Caller(0)
	if !ok {
		t.Fatal("resolve discovery test file path")
	}
	return filepath.Join(filepath.Dir(testFile), "../../../../deployment/base/maas-discovery")
}

func TestEnsureDiscoveryService(t *testing.T) {
	const (
		controllerNS = "opendatahub"
		discoveryNS  = "odh-ai-gateway-infra"
		aitenantNS   = "ai-tenants"
		gatewayNS    = "openshift-ingress"
		testImage    = "quay.io/test/odh-maas-discovery:v1"
	)

	gvkDeployment := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	gvkService := schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Service"}
	gvkRole := schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"}
	gvkRoleBinding := schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"}
	gvkNetworkPolicy := schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}
	gvkServiceMonitor := schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}
	// Distinct from the manifest's default monitoring namespace (opendatahub)
	// so the render-time patch is observable.
	const monitoringNS = "maas-monitoring"

	manifestPath := discoveryManifestPath(t)

	t.Run("skips when manifest path is empty", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cl := newSSAFakeClientBuilder(s).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DiscoveryManifestPath: "",
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("skips when Config does not exist", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      true,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("enabled applies resources with correct namespace", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      true,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkDeployment)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryDeploymentName, Namespace: discoveryNS}, got)).
			To(Succeed(), "Deployment should be created in discovery namespace")

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkService)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryDeploymentName, Namespace: discoveryNS}, got)).
			To(Succeed(), "Service should be created in discovery namespace")
	})

	t.Run("enabled patches image correctly", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      true,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkDeployment)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryDeploymentName, Namespace: discoveryNS}, got)).To(Succeed())

		containers, found, err := unstructured.NestedSlice(got.Object, "spec", "template", "spec", "containers")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(containers).NotTo(BeEmpty())
		cm, ok := containers[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		g.Expect(cm["image"]).To(Equal(testImage))
	})

	t.Run("enabled patches replicas when configured", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		replicas := int32(5)
		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      true,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
			DiscoveryReplicas:     &replicas,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkDeployment)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryDeploymentName, Namespace: discoveryNS}, got)).To(Succeed())

		gotReplicas, found, err := unstructured.NestedInt64(got.Object, "spec", "replicas")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(gotReplicas).To(Equal(int64(5)))
	})

	t.Run("enabled creates cross-namespace RBAC", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      true,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkRole)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryAITenantRBAC, Namespace: aitenantNS}, got)).
			To(Succeed(), "Role should be created in ai-tenants namespace")

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkRoleBinding)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryAITenantRBAC, Namespace: aitenantNS}, got)).
			To(Succeed(), "RoleBinding should be created in ai-tenants namespace")

		subjects, found, err := unstructured.NestedSlice(got.Object, "subjects")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(subjects).NotTo(BeEmpty())
		subj, ok := subjects[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		g.Expect(subj["namespace"]).To(Equal(discoveryNS))

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkRole)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryGatewayRBAC, Namespace: gatewayNS}, got)).
			To(Succeed(), "Role should be created in gateway namespace")

		// The gateway Role must include core Services read access: the
		// discovery service watches Services to match Routes to Gateways via
		// the gateway-name selector label.
		gatewayRules, found, err := unstructured.NestedSlice(got.Object, "rules")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		hasServicesRule := false
		for _, rule := range gatewayRules {
			ruleMap, ok := rule.(map[string]any)
			g.Expect(ok).To(BeTrue())
			resources, _, _ := unstructured.NestedStringSlice(ruleMap, "resources")
			for _, res := range resources {
				if res == "services" {
					hasServicesRule = true
				}
			}
		}
		g.Expect(hasServicesRule).To(BeTrue(), "gateway Role must grant get/list/watch on services")

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkRoleBinding)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryGatewayRBAC, Namespace: gatewayNS}, got)).
			To(Succeed(), "RoleBinding should be created in gateway namespace")
	})

	t.Run("enabled renders ServiceMonitor and patches monitoring namespace", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      true,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
			MonitoringNamespace:   monitoringNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		// The ServiceMonitor lands in the monitoring namespace (where the
		// scraping Prometheus discovers it), with the scrape TLS serverName
		// pointing at the discovery namespace of the scraped Service.
		sm := &unstructured.Unstructured{}
		sm.SetGroupVersionKind(gvkServiceMonitor)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryServiceMonitorName, Namespace: monitoringNS}, sm)).
			To(Succeed(), "ServiceMonitor should be created in the monitoring namespace")

		endpoints, found, err := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		endpoint, ok := endpoints[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		serverName, found, err := unstructured.NestedString(endpoint, "tlsConfig", "serverName")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(serverName).To(Equal(discoveryMetricsServiceName + "." + discoveryNS + ".svc"))

		scheme, found, err := unstructured.NestedString(endpoint, "scheme")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(scheme).To(Equal("https"), "the scrape must be secure")

		// The NetworkPolicy's metrics-scrape rule must follow the
		// configured monitoring namespace instead of the manifest default.
		np := &unstructured.Unstructured{}
		np.SetGroupVersionKind(gvkNetworkPolicy)
		g.Expect(cl.Get(context.Background(), client.ObjectKey{Name: discoveryNetworkPolicyName, Namespace: discoveryNS}, np)).
			To(Succeed())
		ingressRules, found, err := unstructured.NestedSlice(np.Object, "spec", "ingress")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		metricsRule, ok := ingressRules[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		from, found, err := unstructured.NestedSlice(metricsRule, "from")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		firstPeer, ok := from[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		allowedNS, found, err := unstructured.NestedString(firstPeer,
			"namespaceSelector", "matchLabels", "kubernetes.io/metadata.name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(allowedNS).To(Equal(monitoringNS), "metrics ingress must allow the configured monitoring namespace")
	})

	t.Run("disabled deletes owned resources", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		ownedDep := &unstructured.Unstructured{}
		ownedDep.SetGroupVersionKind(gvkDeployment)
		ownedDep.SetName(discoveryDeploymentName)
		ownedDep.SetNamespace(discoveryNS)
		ownedDep.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "maas.opendatahub.io/v1alpha1",
			Kind:       "Config",
			Name:       maasv1alpha1.ConfigInstanceName,
			UID:        cfg.UID,
			Controller: ptr.To(true),
		}})

		ownedRole := &unstructured.Unstructured{}
		ownedRole.SetGroupVersionKind(gvkRole)
		ownedRole.SetName(discoveryAITenantRBAC)
		ownedRole.SetNamespace(aitenantNS)
		ownedRole.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "maas.opendatahub.io/v1alpha1",
			Kind:       "Config",
			Name:       maasv1alpha1.ConfigInstanceName,
			UID:        cfg.UID,
			Controller: ptr.To(true),
		}})

		// The metrics Service and ingress NetworkPolicy from the rendered
		// bundle: disabling discovery must tear them down too, or the
		// Service keeps requesting its service-ca Secret and the stale
		// NetworkPolicy keeps selecting any future pod with the discovery
		// label.
		ownedMetricsSvc := &unstructured.Unstructured{}
		ownedMetricsSvc.SetGroupVersionKind(gvkService)
		ownedMetricsSvc.SetName(discoveryMetricsServiceName)
		ownedMetricsSvc.SetNamespace(discoveryNS)
		ownedMetricsSvc.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "maas.opendatahub.io/v1alpha1",
			Kind:       "Config",
			Name:       maasv1alpha1.ConfigInstanceName,
			UID:        cfg.UID,
			Controller: ptr.To(true),
		}})

		ownedNP := &unstructured.Unstructured{}
		ownedNP.SetGroupVersionKind(gvkNetworkPolicy)
		ownedNP.SetName(discoveryNetworkPolicyName)
		ownedNP.SetNamespace(discoveryNS)
		ownedNP.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "maas.opendatahub.io/v1alpha1",
			Kind:       "Config",
			Name:       maasv1alpha1.ConfigInstanceName,
			UID:        cfg.UID,
			Controller: ptr.To(true),
		}})

		ownedSM := &unstructured.Unstructured{}
		ownedSM.SetGroupVersionKind(gvkServiceMonitor)
		ownedSM.SetName(discoveryServiceMonitorName)
		ownedSM.SetNamespace(monitoringNS)
		ownedSM.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "maas.opendatahub.io/v1alpha1",
			Kind:       "Config",
			Name:       maasv1alpha1.ConfigInstanceName,
			UID:        cfg.UID,
			Controller: ptr.To(true),
		}})

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg, ownedDep, ownedRole, ownedMetricsSvc, ownedNP, ownedSM).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      false,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
			MonitoringNamespace:   monitoringNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkDeployment)
		err = cl.Get(context.Background(), client.ObjectKey{Name: discoveryDeploymentName, Namespace: discoveryNS}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "owned Deployment should be deleted")

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkRole)
		err = cl.Get(context.Background(), client.ObjectKey{Name: discoveryAITenantRBAC, Namespace: aitenantNS}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "owned Role should be deleted")

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkService)
		err = cl.Get(context.Background(), client.ObjectKey{Name: discoveryMetricsServiceName, Namespace: discoveryNS}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "owned metrics Service should be deleted")

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkNetworkPolicy)
		err = cl.Get(context.Background(), client.ObjectKey{Name: discoveryNetworkPolicyName, Namespace: discoveryNS}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "owned ingress NetworkPolicy should be deleted")

		got = &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkServiceMonitor)
		err = cl.Get(context.Background(), client.ObjectKey{Name: discoveryServiceMonitorName, Namespace: monitoringNS}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "owned ServiceMonitor should be deleted")
	})

	t.Run("disabled preserves unowned resources", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		foreignDep := &unstructured.Unstructured{}
		foreignDep.SetGroupVersionKind(gvkDeployment)
		foreignDep.SetName(discoveryDeploymentName)
		foreignDep.SetNamespace(discoveryNS)

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg, foreignDep).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      false,
			DiscoveryManifestPath: manifestPath,
			DiscoveryImage:        testImage,
			DiscoveryNamespace:    discoveryNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkDeployment)
		err = cl.Get(context.Background(), client.ObjectKey{Name: discoveryDeploymentName, Namespace: discoveryNS}, got)
		g.Expect(err).NotTo(HaveOccurred(), "foreign Deployment should be preserved (CWE-284)")
	})

	t.Run("disabled does not render manifests", func(t *testing.T) {
		g := NewWithT(t)
		s := lifecycleTestScheme(t)

		cfg := &maasv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
		}

		ownedDep := &unstructured.Unstructured{}
		ownedDep.SetGroupVersionKind(gvkDeployment)
		ownedDep.SetName(discoveryDeploymentName)
		ownedDep.SetNamespace(discoveryNS)
		ownedDep.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: "maas.opendatahub.io/v1alpha1",
			Kind:       "Config",
			Name:       maasv1alpha1.ConfigInstanceName,
			UID:        cfg.UID,
			Controller: ptr.To(true),
		}})

		cl := newSSAFakeClientBuilder(s).WithStatusSubresource(&maasv1alpha1.Config{}).WithObjects(cfg, ownedDep).Build()
		r := &LifecycleReconciler{
			Client:                cl,
			Scheme:                s,
			DeploymentNS:          controllerNS,
			AITenantNamespace:     aitenantNS,
			GatewayNamespace:      gatewayNS,
			DiscoveryEnabled:      false,
			DiscoveryManifestPath: filepath.Join(t.TempDir(), "missing-discovery-manifests"),
			DiscoveryNamespace:    discoveryNS,
		}

		err := r.ensureDiscoveryService(context.Background(), ctrl.Log)
		g.Expect(err).NotTo(HaveOccurred())

		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkDeployment)
		err = cl.Get(context.Background(), client.ObjectKey{Name: discoveryDeploymentName, Namespace: discoveryNS}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "owned Deployment should be deleted when discovery is disabled")
	})
}

func TestPatchDiscoveryImage(t *testing.T) {
	t.Run("patches maas-discovery container image", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": discoveryContainerName, "image": "placeholder"},
						},
					},
				},
			},
		}}

		err := patchDiscoveryImage(dep, "quay.io/test/discovery:v2")
		g.Expect(err).NotTo(HaveOccurred())

		containers, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
		cm, ok := containers[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		g.Expect(cm["image"]).To(Equal("quay.io/test/discovery:v2"))
	})

	t.Run("uses default when image is empty", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": discoveryContainerName, "image": "placeholder"},
						},
					},
				},
			},
		}}

		err := patchDiscoveryImage(dep, "")
		g.Expect(err).NotTo(HaveOccurred())

		containers, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
		cm, ok := containers[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		g.Expect(cm["image"]).To(Equal(DefaultMaaSDiscoveryImage))
	})

	t.Run("skips non-deployment resources", func(t *testing.T) {
		g := NewWithT(t)

		svc := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
		}}

		err := patchDiscoveryImage(svc, "quay.io/test/discovery:v2")
		g.Expect(err).NotTo(HaveOccurred())
	})
}

func TestPatchDiscoveryArgs(t *testing.T) {
	t.Run("patches namespace args and appends log-level when missing", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name": discoveryContainerName,
								"args": []any{
									"--tls-cert=/tls/tls.crt",
									"--aitenant-namespace=old-ai-tenants",
									"--gateway-namespace=old-gateway",
								},
							},
						},
					},
				},
			},
		}}

		err := patchDiscoveryArgs(dep, "ai-tenants", "openshift-ingress", "debug")
		g.Expect(err).NotTo(HaveOccurred())

		containers, found, err := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		cm, ok := containers[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		args, ok := cm["args"].([]any)
		g.Expect(ok).To(BeTrue())

		g.Expect(args).To(ContainElement("--aitenant-namespace=ai-tenants"))
		g.Expect(args).To(ContainElement("--gateway-namespace=openshift-ingress"))
		g.Expect(args).To(ContainElement("--log-level=debug"))
	})

	t.Run("replaces existing log-level", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name": discoveryContainerName,
								"args": []any{
									"--aitenant-namespace=ai-tenants",
									"--gateway-namespace=openshift-ingress",
									"--log-level=info",
								},
							},
						},
					},
				},
			},
		}}

		err := patchDiscoveryArgs(dep, "ai-tenants", "openshift-ingress", "error")
		g.Expect(err).NotTo(HaveOccurred())

		containers, found, err := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		cm, ok := containers[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		args, ok := cm["args"].([]any)
		g.Expect(ok).To(BeTrue())

		g.Expect(args).To(ContainElement("--log-level=error"))
		g.Expect(args).NotTo(ContainElement("--log-level=info"))
	})

	t.Run("adds args when missing", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": discoveryContainerName},
						},
					},
				},
			},
		}}

		err := patchDiscoveryArgs(dep, "ai-tenants", "openshift-ingress", "debug")
		g.Expect(err).NotTo(HaveOccurred())

		containers, found, err := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		cm, ok := containers[0].(map[string]any)
		g.Expect(ok).To(BeTrue())
		args, ok := cm["args"].([]any)
		g.Expect(ok).To(BeTrue())

		g.Expect(args).To(ContainElement("--aitenant-namespace=ai-tenants"))
		g.Expect(args).To(ContainElement("--gateway-namespace=openshift-ingress"))
		g.Expect(args).To(ContainElement("--log-level=debug"))
	})

	t.Run("fails when args has unexpected type", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{
							map[string]any{
								"name": discoveryContainerName,
								"args": "--aitenant-namespace=ai-tenants",
							},
						},
					},
				},
			},
		}}

		err := patchDiscoveryArgs(dep, "ai-tenants", "openshift-ingress", "debug")
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("unexpected type"))
	})
}

func TestPatchDiscoveryReplicas(t *testing.T) {
	t.Run("patches replicas when set", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec":       map[string]any{"replicas": int64(2)},
		}}

		r := int32(3)
		patchDiscoveryReplicas(dep, &r)

		gotReplicas, found, err := unstructured.NestedInt64(dep.Object, "spec", "replicas")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(gotReplicas).To(Equal(int64(3)))
	})

	t.Run("preserves default when nil", func(t *testing.T) {
		g := NewWithT(t)

		dep := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": discoveryDeploymentName},
			"spec":       map[string]any{"replicas": int64(2)},
		}}

		patchDiscoveryReplicas(dep, nil)

		gotReplicas, _, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
		g.Expect(gotReplicas).To(Equal(int64(2)))
	})
}

func TestBuildDiscoveryCrossNamespaceRBAC(t *testing.T) {
	g := NewWithT(t)

	resources := buildDiscoveryCrossNamespaceRBAC("opendatahub", "ai-tenants", "openshift-ingress")
	g.Expect(resources).To(HaveLen(4))

	g.Expect(resources[0].GetKind()).To(Equal("Role"))
	g.Expect(resources[0].GetNamespace()).To(Equal("ai-tenants"))

	g.Expect(resources[1].GetKind()).To(Equal("RoleBinding"))
	g.Expect(resources[1].GetNamespace()).To(Equal("ai-tenants"))

	g.Expect(resources[2].GetKind()).To(Equal("Role"))
	g.Expect(resources[2].GetNamespace()).To(Equal("openshift-ingress"))

	g.Expect(resources[3].GetKind()).To(Equal("RoleBinding"))
	g.Expect(resources[3].GetNamespace()).To(Equal("openshift-ingress"))

	subjects, found, err := unstructured.NestedSlice(resources[1].Object, "subjects")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	subj, ok := subjects[0].(map[string]any)
	g.Expect(ok).To(BeTrue())
	g.Expect(subj["namespace"]).To(Equal("opendatahub"))
	g.Expect(subj["name"]).To(Equal(discoveryDeploymentName))

	// The gateway Role must grant read access to Services so discovery can
	// match Routes to Gateways via the gateway-name selector label.
	var gatewayRBAC rbacv1.Role
	g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(resources[2].Object, &gatewayRBAC)).To(Succeed())
	g.Expect(gatewayRBAC.Rules).To(ContainElement(rbacv1.PolicyRule{
		APIGroups: []string{""},
		Resources: []string{"services"},
		Verbs:     []string{"get", "list", "watch"},
	}))

	sameNS := buildDiscoveryCrossNamespaceRBAC("opendatahub", "shared", "shared")
	g.Expect(sameNS).To(HaveLen(4))
	g.Expect(sameNS[0].GetName()).To(Equal(discoveryAITenantRBAC))
	g.Expect(sameNS[1].GetName()).To(Equal(discoveryAITenantRBAC))
	g.Expect(sameNS[2].GetName()).To(Equal(discoveryGatewayRBAC))
	g.Expect(sameNS[3].GetName()).To(Equal(discoveryGatewayRBAC))
}
