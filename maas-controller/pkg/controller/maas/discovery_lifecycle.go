/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package maas

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/go-logr/logr"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

const (
	discoveryDeploymentName = "maas-discovery"
	discoveryContainerName  = "maas-discovery"
	discoveryAITenantRBAC   = "maas-discovery-aitenants"
	discoveryGatewayRBAC    = "maas-discovery-gateway"
	// Metrics Service and ingress NetworkPolicy from the rendered
	// manifest bundle; listed here so disabling discovery tears them down
	// instead of leaving orphans (the metrics Service would otherwise keep
	// requesting its service-ca Secret).
	discoveryMetricsServiceName = "maas-discovery-metrics"
	discoveryNetworkPolicyName  = "maas-discovery-allow-ingress"
	// ServiceMonitor rendered into the monitoring namespace; shares the
	// metrics Service's name.
	discoveryServiceMonitorName = "maas-discovery-metrics"
)

func (r *LifecycleReconciler) ensureDiscoveryService(ctx context.Context, log logr.Logger) error {
	if r.DiscoveryManifestPath == "" {
		log.V(1).Info("discovery manifest path not configured; skipping discovery service")
		return nil
	}

	var cfg maasv1alpha1.Config
	if err := r.Get(ctx, client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	discoveryNS := r.DiscoveryNamespace
	if discoveryNS == "" {
		discoveryNS = r.DeploymentNS
	}

	if !r.DiscoveryEnabled {
		resources := buildDiscoveryStaticResources(discoveryNS, r.MonitoringNamespace)
		resources = append(resources, buildDiscoveryCrossNamespaceRBAC(discoveryNS, r.AITenantNamespace, r.GatewayNamespace)...)
		return r.teardownDiscoveryResources(ctx, log, &cfg, resources)
	}

	resources, err := tenantreconcile.RenderKustomize(r.DiscoveryManifestPath, discoveryNS)
	if err != nil {
		return fmt.Errorf("render discovery service: %w", err)
	}

	crossNS := buildDiscoveryCrossNamespaceRBAC(discoveryNS, r.AITenantNamespace, r.GatewayNamespace)
	resources = append(resources, crossNS...)

	for i := range resources {
		res := &resources[i]

		if err := patchDiscoveryImage(res, r.DiscoveryImage); err != nil {
			return fmt.Errorf("patch discovery image: %w", err)
		}
		if err := patchDiscoveryArgs(res, r.AITenantNamespace, r.GatewayNamespace, r.DiscoveryLogLevel); err != nil {
			return fmt.Errorf("patch discovery args: %w", err)
		}
		patchDiscoveryReplicas(res, r.DiscoveryReplicas)
		patchDiscoveryMonitoringNamespace(res, r.MonitoringNamespace)

		if err := controllerutil.SetControllerReference(&cfg, res, r.Scheme); err != nil {
			return fmt.Errorf("set controller reference on %s %s: %w", res.GetKind(), res.GetName(), err)
		}
		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(res), client.ForceOwnership, client.FieldOwner("maas-controller")); err != nil {
			return fmt.Errorf("apply %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}
	}

	log.V(1).Info("discovery service resources applied", "count", len(resources))

	if err := r.ensureDiscoveryServiceMonitor(ctx, log, &cfg, discoveryNS); err != nil {
		return err
	}
	return nil
}

// ensureDiscoveryServiceMonitor renders the discovery monitoring bundle
// (secure ServiceMonitor) into the platform monitoring namespace — the same
// placement as the Limitador ServiceMonitor — so the monitoring stack's
// Prometheus discovers it while the scraped Service stays in the discovery
// namespace. Skipped when no monitoring namespace is configured or the
// ServiceMonitor CRD is not installed (the monitoring stack is optional).
func (r *LifecycleReconciler) ensureDiscoveryServiceMonitor(ctx context.Context, log logr.Logger, cfg *maasv1alpha1.Config, discoveryNS string) error {
	if r.MonitoringNamespace == "" {
		log.V(1).Info("monitoring namespace not configured; skipping discovery ServiceMonitor")
		return nil
	}

	resources, err := tenantreconcile.RenderKustomize(filepath.Join(r.DiscoveryManifestPath, "monitoring"), r.MonitoringNamespace)
	if err != nil {
		return fmt.Errorf("render discovery monitoring: %w", err)
	}

	for i := range resources {
		res := &resources[i]

		patchDiscoveryServiceMonitorServerName(res, discoveryNS)

		if err := controllerutil.SetControllerReference(cfg, res, r.Scheme); err != nil {
			return fmt.Errorf("set controller reference on %s %s: %w", res.GetKind(), res.GetName(), err)
		}
		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(res), client.ForceOwnership, client.FieldOwner("maas-controller")); err != nil {
			if apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
				// ServiceMonitor CRD not installed: monitoring is optional.
				log.V(1).Info("skipping discovery ServiceMonitor: monitoring CRD not available")
				continue
			}
			return fmt.Errorf("apply %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}
	}
	return nil
}

func (r *LifecycleReconciler) teardownDiscoveryResources(ctx context.Context, log logr.Logger, cfg *maasv1alpha1.Config, resources []unstructured.Unstructured) error {
	for _, resource := range resources {
		res := resource.DeepCopy()
		key := client.ObjectKeyFromObject(res)
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(res.GroupVersionKind())

		if err := r.Get(ctx, key, existing); err != nil {
			if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("get %s %s/%s before delete: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}

		if !isOwnedByConfigOrController(existing, cfg.UID) {
			log.V(1).Info("skipping deletion of unowned discovery resource",
				"kind", res.GetKind(), "name", res.GetName(), "namespace", res.GetNamespace())
			continue
		}

		if err := r.Delete(ctx, existing); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("delete %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}
		log.V(1).Info("deleted discovery resource (discovery disabled)",
			"kind", res.GetKind(), "name", res.GetName(), "namespace", res.GetNamespace())
	}
	return nil
}

func patchDiscoveryImage(res *unstructured.Unstructured, image string) error {
	if res.GetKind() != "Deployment" || res.GetName() != discoveryDeploymentName {
		return nil
	}

	if image == "" {
		image = DefaultMaaSDiscoveryImage
	}

	containers, found, err := unstructured.NestedSlice(res.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return fmt.Errorf("read containers in deployment: %w", err)
	}
	if !found {
		return errors.New("containers not found in maas-discovery deployment")
	}

	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != discoveryContainerName {
			continue
		}
		cm["image"] = image
		containers[i] = cm
		return unstructured.SetNestedSlice(res.Object, containers, "spec", "template", "spec", "containers")
	}

	return errors.New("maas-discovery container not found in deployment")
}

func patchDiscoveryArgs(res *unstructured.Unstructured, aitenantNS, gatewayNS, logLevel string) error {
	if res.GetKind() != "Deployment" || res.GetName() != discoveryDeploymentName {
		return nil
	}

	containers, found, err := unstructured.NestedSlice(res.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return fmt.Errorf("read containers in deployment: %w", err)
	}
	if !found {
		return nil
	}

	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != discoveryContainerName {
			continue
		}
		var args []any
		if rawArgs, ok := cm["args"]; ok {
			a, ok := rawArgs.([]any)
			if !ok {
				return errors.New("maas-discovery container args has unexpected type")
			}
			args = a
		}

		args = setOrAppendArg(args, "--aitenant-namespace=", aitenantNS)
		args = setOrAppendArg(args, "--gateway-namespace=", gatewayNS)
		if logLevel != "" {
			args = setOrAppendArg(args, "--log-level=", logLevel)
		}

		cm["args"] = args
		containers[i] = cm
		return unstructured.SetNestedSlice(res.Object, containers, "spec", "template", "spec", "containers")
	}

	return nil
}

func setOrAppendArg(args []any, prefix, value string) []any {
	want := prefix + value
	for j, arg := range args {
		s, ok := arg.(string)
		if !ok {
			continue
		}
		if len(s) > len(prefix) && s[:len(prefix)] == prefix {
			args[j] = want
			return args
		}
	}

	return append(args, want)
}

func patchDiscoveryReplicas(res *unstructured.Unstructured, replicas *int32) {
	if replicas == nil || res.GetKind() != "Deployment" || res.GetName() != discoveryDeploymentName {
		return
	}
	_ = unstructured.SetNestedField(res.Object, int64(*replicas), "spec", "replicas")
}

// patchDiscoveryMonitoringNamespace points the metrics-scrape ingress rule
// (port 9090) of the discovery NetworkPolicy at the configured monitoring
// namespace. The manifest ships with the --monitoring-namespace default;
// clusters running a different namespace (e.g. redhat-ods-monitoring on
// managed OCP) must not have scrapes silently denied.
func patchDiscoveryMonitoringNamespace(res *unstructured.Unstructured, monitoringNS string) {
	if monitoringNS == "" || res.GetKind() != "NetworkPolicy" || res.GetName() != discoveryNetworkPolicyName {
		return
	}
	ingress, found, err := unstructured.NestedSlice(res.Object, "spec", "ingress")
	if err != nil || !found {
		return
	}
	for i, ruleAny := range ingress {
		rule, ok := ruleAny.(map[string]any)
		if !ok {
			continue
		}
		ports, found, err := unstructured.NestedSlice(rule, "ports")
		if err != nil || !found {
			continue
		}
		metricsPort := false
		for _, portAny := range ports {
			port, ok := portAny.(map[string]any)
			if !ok {
				continue
			}
			if portNum, found, _ := unstructured.NestedInt64(port, "port"); found && portNum == 9090 {
				metricsPort = true
			}
		}
		if !metricsPort {
			continue
		}
		from, found, err := unstructured.NestedSlice(rule, "from")
		if err != nil || !found || len(from) == 0 {
			continue
		}
		peer, ok := from[0].(map[string]any)
		if !ok {
			continue
		}
		if err := unstructured.SetNestedField(peer, monitoringNS,
			"namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); err != nil {
			continue
		}
		from[0] = peer
		if err := unstructured.SetNestedSlice(rule, from, "from"); err != nil {
			continue
		}
		ingress[i] = rule
	}
	_ = unstructured.SetNestedSlice(res.Object, ingress, "spec", "ingress")
}

// patchDiscoveryServiceMonitorServerName sets the scrape TLS serverName to
// the discovery namespace of the scanned Service. kustomize cannot rewrite
// it: the namespace is applied at render time by the controller.
func patchDiscoveryServiceMonitorServerName(res *unstructured.Unstructured, discoveryNS string) {
	if res.GetKind() != "ServiceMonitor" || res.GetName() != discoveryServiceMonitorName {
		return
	}
	endpoints, found, err := unstructured.NestedSlice(res.Object, "spec", "endpoints")
	if err != nil || !found || len(endpoints) == 0 {
		return
	}
	endpoint, ok := endpoints[0].(map[string]any)
	if !ok {
		return
	}
	serverName := discoveryMetricsServiceName + "." + discoveryNS + ".svc"
	if err := unstructured.SetNestedField(endpoint, serverName, "tlsConfig", "serverName"); err != nil {
		return
	}
	endpoints[0] = endpoint
	_ = unstructured.SetNestedSlice(res.Object, endpoints, "spec", "endpoints")
}

// buildDiscoveryStaticResources lists every resource the enabled discovery
// bundle can create, for teardown when discovery is disabled. monitoringNS
// may be empty (no monitoring stack configured).
func buildDiscoveryStaticResources(discoveryNS, monitoringNS string) []unstructured.Unstructured {
	resources := []unstructured.Unstructured{
		newDiscoveryResource("apps/v1", "Deployment", discoveryNS, discoveryDeploymentName),
		newDiscoveryResource("v1", "Service", discoveryNS, discoveryDeploymentName),
		newDiscoveryResource("v1", "ServiceAccount", discoveryNS, discoveryDeploymentName),
		newDiscoveryResource("rbac.authorization.k8s.io/v1", "ClusterRole", "", discoveryDeploymentName),
		newDiscoveryResource("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "", discoveryDeploymentName),
		newDiscoveryResource("v1", "Service", discoveryNS, discoveryMetricsServiceName),
		newDiscoveryResource("networking.k8s.io/v1", "NetworkPolicy", discoveryNS, discoveryNetworkPolicyName),
	}
	if monitoringNS != "" {
		resources = append(resources,
			newDiscoveryResource("monitoring.coreos.com/v1", "ServiceMonitor", monitoringNS, discoveryServiceMonitorName))
	}
	return resources
}

func newDiscoveryResource(apiVersion, kind, namespace, name string) unstructured.Unstructured {
	metadata := map[string]any{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}

	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   metadata,
	}}
}

func buildDiscoveryCrossNamespaceRBAC(controllerNS, aitenantNS, gatewayNS string) []unstructured.Unstructured {
	subject := rbacv1.Subject{
		Kind:      "ServiceAccount",
		Name:      discoveryDeploymentName,
		Namespace: controllerNS,
	}

	aiTenantRole := toUnstructured(&rbacv1.Role{
		TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      discoveryAITenantRBAC,
			Namespace: aitenantNS,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{maasv1alpha1.GroupVersion.Group},
				Resources: []string{"aitenants"},
				Verbs:     []string{"get", "list", "watch"},
			},
		},
	})

	aiTenantBinding := toUnstructured(&rbacv1.RoleBinding{
		TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      discoveryAITenantRBAC,
			Namespace: aitenantNS,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     discoveryAITenantRBAC,
		},
		Subjects: []rbacv1.Subject{subject},
	})

	gatewayRole := toUnstructured(&rbacv1.Role{
		TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      discoveryGatewayRBAC,
			Namespace: gatewayNS,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"gateway.networking.k8s.io"},
				Resources: []string{"gateways"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				// Services carrying the gateway-name selector label are used
				// to match Routes to Gateways in the Route fallback.
				APIGroups: []string{""},
				Resources: []string{"services"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"route.openshift.io"},
				Resources: []string{"routes"},
				Verbs:     []string{"get", "list", "watch"},
			},
		},
	})

	gatewayBinding := toUnstructured(&rbacv1.RoleBinding{
		TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      discoveryGatewayRBAC,
			Namespace: gatewayNS,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     discoveryGatewayRBAC,
		},
		Subjects: []rbacv1.Subject{subject},
	})

	return []unstructured.Unstructured{aiTenantRole, aiTenantBinding, gatewayRole, gatewayBinding}
}

func toUnstructured(obj any) unstructured.Unstructured {
	data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		panic(fmt.Sprintf("failed to convert to unstructured: %v", err))
	}
	return unstructured.Unstructured{Object: data}
}
