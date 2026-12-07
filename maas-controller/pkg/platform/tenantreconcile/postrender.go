package tenantreconcile

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// PostRender mutates rendered resources after kustomize build. It patches all
// dynamic values (images, gateway config, namespace, audience, env vars) and
// applies OIDC, telemetry, and managed-annotation customizations.
func PostRender(ctx context.Context, log logr.Logger, tenant client.Object, resources []unstructured.Unstructured, params PlatformParams) ([]unstructured.Unstructured, error) {
	gatewayNamespace := params.GatewayNamespace
	gatewayName := params.GatewayName
	tenantID := params.TenantIdentifier

	var filteredResources []unstructured.Unstructured
	for i := range resources {
		resource := &resources[i]
		if resource.GetKind() == "ServiceMonitor" && resource.GetName() == "maas-controller-metrics" &&
			params.TenantIdentifier != "" {
			// The controller is shared by all tenants. Scrape it once from the
			// default tenant's admitted application namespace.
			continue
		}

		if params.SkipIPP && isIPPResource(resource.GroupVersionKind(), resource.GetName()) {
			log.V(1).Info("Skipping IPP resource for praxis tenant",
				"kind", resource.GetKind(), "name", resource.GetName(), "namespace", resource.GetNamespace())
			continue
		}

		if params.MaaSAPIEgressNetworkPolicyDisabled &&
			resource.GroupVersionKind() == GVKNetworkPolicy &&
			resource.GetName() == baseMaaSAPIEgressRestrictNetworkPolicyName {
			log.V(1).Info("Skipping maas-api egress NetworkPolicy; maasApiEgressNetworkPolicy is Disabled",
				"name", resource.GetName(), "namespace", resource.GetNamespace())
			continue
		}

		annotations := resource.GetAnnotations()
		if annotations != nil && annotations[AnnotationManaged] == "false" {
			log.V(2).Info("Skipping resource due to opendatahub.io/managed=false annotation",
				"kind", resource.GetKind(), "name", resource.GetName(), "namespace", resource.GetNamespace())
			continue
		}

		gvk := resource.GroupVersionKind()
		switch {
		case gvk == GVKTokenRateLimitPolicy && resource.GetName() == baseGatewayTokenRateLimitDefaultDenyPolicyName:
			if err := configureTokenRateLimitPolicy(log, resource, gatewayNamespace, gatewayName, tenantID); err != nil {
				return nil, err
			}
		case gvk == GVKDestinationRule && resource.GetName() == baseGatewayDestinationRuleName:
			configureDestinationRule(log, resource, gatewayNamespace)
		case gvk.Group == "" && gvk.Kind == "Service" && resource.GetName() == "maas-api":
			// Make TLS secret name unique per tenant
			if err := configureMaaSAPIService(log, resource, tenantID); err != nil {
				return nil, err
			}
		case gvk.Group == "apps" && gvk.Kind == "Deployment" && resource.GetName() == "maas-api":
			// Update Deployment to mount tenant-specific TLS secret
			if err := configureMaaSAPIDeployment(log, resource, tenantID); err != nil {
				return nil, err
			}
		case gvk == GVKHTTPRoute && resource.GetName() == "maas-api-route":
			// Configure per-tenant HTTPRoute
			if err := configureMaaSAPIHTTPRoute(log, resource, gatewayNamespace, gatewayName, params); err != nil {
				return nil, err
			}
		case gvk == GVKServiceMonitor && resource.GetName() == "maas-controller-metrics":
			if err := configureControllerMetricsServiceMonitor(resource, params.ControllerNamespace); err != nil {
				return nil, err
			}
		}

		filteredResources = append(filteredResources, *resource)
	}

	if err := configureExternalOIDC(log, params); err != nil {
		return nil, err
	}
	if err := configureTelemetryPolicyResources(log, tenant, &filteredResources, params); err != nil {
		return nil, err
	}
	if err := configureIstioTelemetryResources(log, tenant, &filteredResources, params); err != nil {
		return nil, err
	}
	if !params.SkipIPP {
		if err := configurePayloadProcessingHPA(log, &filteredResources, params); err != nil {
			return nil, err
		}
		if err := configurePayloadPreProcessingHPA(log, &filteredResources, params); err != nil {
			return nil, err
		}
	}
	if err := applyPlatformParams(log, filteredResources, params); err != nil {
		return nil, err
	}
	_ = ctx
	return filteredResources, nil
}

func configureControllerMetricsServiceMonitor(resource *unstructured.Unstructured, controllerNamespace string) error {
	if controllerNamespace == "" {
		return errors.New("controller namespace is required for metrics ServiceMonitor")
	}
	if err := unstructured.SetNestedStringSlice(resource.Object, []string{controllerNamespace},
		"spec", "namespaceSelector", "matchNames"); err != nil {
		return fmt.Errorf("set controller metrics namespace selector: %w", err)
	}
	endpoints, found, err := unstructured.NestedSlice(resource.Object, "spec", "endpoints")
	if err != nil {
		return fmt.Errorf("read controller metrics endpoint: %w", err)
	}
	if !found || len(endpoints) != 1 {
		return errors.New("controller metrics ServiceMonitor requires one endpoint")
	}
	endpoint, ok := endpoints[0].(map[string]any)
	if !ok {
		return errors.New("controller metrics ServiceMonitor endpoint is not an object")
	}
	if err := unstructured.SetNestedField(endpoint,
		fmt.Sprintf("maas-controller-metrics.%s.svc", controllerNamespace), "tlsConfig", "serverName"); err != nil {
		return fmt.Errorf("set controller metrics TLS server name: %w", err)
	}
	endpoints[0] = endpoint
	if err := unstructured.SetNestedSlice(resource.Object, endpoints, "spec", "endpoints"); err != nil {
		return fmt.Errorf("set controller metrics endpoint: %w", err)
	}
	return nil
}

func configureTokenRateLimitPolicy(log logr.Logger, resource *unstructured.Unstructured, gatewayNamespace, gatewayName, tenantID string) error {
	// Generate unique per-tenant name to avoid conflicts when multiple tenants share the same gateway namespace
	newName := GatewayTokenRateLimitDefaultDenyPolicyName(tenantID)
	log.V(4).Info("Configuring TokenRateLimitPolicy",
		"oldName", resource.GetName(),
		"newName", newName,
		"namespace", gatewayNamespace,
		"targetGateway", gatewayName)

	resource.SetName(newName)
	resource.SetNamespace(gatewayNamespace)
	if err := unstructured.SetNestedField(resource.Object, gatewayName, "spec", "targetRef", "name"); err != nil {
		return fmt.Errorf("failed to set spec.targetRef.name on TokenRateLimitPolicy: %w", err)
	}
	return nil
}

func configureDestinationRule(log logr.Logger, resource *unstructured.Unstructured, gatewayNamespace string) {
	log.V(4).Info("Configuring DestinationRule", "name", resource.GetName(), "newNamespace", gatewayNamespace)
	resource.SetNamespace(gatewayNamespace)
}

func configureMaaSAPIService(log logr.Logger, resource *unstructured.Unstructured, tenantID string) error {
	// For default tenant (tenantID=""), use "maas-api-serving-cert"
	// For other tenants, use "maas-api-{tenantID}-serving-cert"
	secretName := "maas-api-serving-cert"
	if tenantID != "" {
		secretName = fmt.Sprintf("maas-api-%s-serving-cert", tenantID)
	}

	annotations := resource.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations["service.beta.openshift.io/serving-cert-secret-name"] = secretName
	resource.SetAnnotations(annotations)

	log.V(4).Info("Configured maas-api Service TLS secret", "tenantID", tenantID, "secretName", secretName)
	return nil
}

func configureMaaSAPIDeployment(log logr.Logger, resource *unstructured.Unstructured, tenantID string) error {
	// Update the Deployment to mount the correct tenant-specific TLS secret
	secretName := "maas-api-serving-cert"
	if tenantID != "" {
		secretName = fmt.Sprintf("maas-api-%s-serving-cert", tenantID)
	}

	// Navigate to spec.template.spec.volumes and find the tls-cert volume
	volumes, found, err := unstructured.NestedSlice(resource.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		return fmt.Errorf("failed to get volumes: %w", err)
	}
	if !found {
		return errors.New("no volumes found in deployment")
	}

	// Find and update the maas-api-tls volume's secret name
	for i, vol := range volumes {
		volMap, ok := vol.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(volMap, "name")
		if name == "maas-api-tls" {
			if err := unstructured.SetNestedField(volMap, secretName, "secret", "secretName"); err != nil {
				return fmt.Errorf("failed to set maas-api-tls secret name: %w", err)
			}
			volumes[i] = volMap
			break
		}
	}

	if err := unstructured.SetNestedSlice(resource.Object, volumes, "spec", "template", "spec", "volumes"); err != nil {
		return fmt.Errorf("failed to set volumes: %w", err)
	}

	log.V(4).Info("Configured maas-api Deployment TLS secret volume", "tenantID", tenantID, "secretName", secretName)
	return nil
}

func configureExternalOIDC(log logr.Logger, params PlatformParams) error {
	if params.ExternalOIDC == nil {
		return nil
	}
	// OIDC is configured in the singleton maas-gateway-auth AuthPolicy managed by
	// maas-controller (see MaaSAuthPolicyReconciler.buildGatewayAuthPolicySpec).
	// The route-level maas-api-auth-policy has been removed, so there is nothing
	// to patch in the kustomize-rendered resources here.
	log.V(1).Info("external OIDC configured via gateway-level AuthPolicy; no kustomize resources to patch")
	return nil
}

func IsTelemetryEnabled(t *maasv1alpha1.TenantTelemetryConfig) bool {
	return t == nil || ptr.Deref(t.Enabled, true)
}

func configureTelemetryPolicyResources(log logr.Logger, tenant client.Object, resources *[]unstructured.Unstructured, params PlatformParams) error {
	telemetry := telemetryConfigFor(tenant)
	if !IsTelemetryEnabled(telemetry) {
		return nil
	}
	// Caller should have checked CRD; still skip if API missing at apply time.
	gatewayNamespace := params.GatewayNamespace
	gatewayName := params.GatewayName
	tenantID := params.TenantIdentifier
	metricLabels := buildTelemetryLabels(log, telemetry, tenant)
	tp := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "extensions.kuadrant.io/v1alpha1",
			"kind":       "TelemetryPolicy",
			"metadata": map[string]any{
				"name":      TelemetryPolicyName(tenantID),
				"namespace": gatewayNamespace,
				"labels": map[string]any{
					"app.kubernetes.io/part-of": "maas-observability",
					LabelTenantName:             tenantTrackingName(tenant),
					LabelTenantNamespace:        tenant.GetNamespace(),
				},
			},
			"spec": map[string]any{
				"targetRef": map[string]any{
					"group": "gateway.networking.k8s.io",
					"kind":  "Gateway",
					"name":  gatewayName,
				},
				"metrics": map[string]any{
					"default": map[string]any{
						"labels": metricLabels,
					},
				},
			},
		},
	}
	telemetryPolicyName := TelemetryPolicyName(tenantID)
	log.V(2).Info("Appending TelemetryPolicy", "name", telemetryPolicyName, "namespace", gatewayNamespace)
	*resources = append(*resources, *tp)
	return nil
}

func configureIstioTelemetryResources(log logr.Logger, tenant client.Object, resources *[]unstructured.Unstructured, params PlatformParams) error {
	telemetry := telemetryConfigFor(tenant)
	if !IsTelemetryEnabled(telemetry) {
		return nil
	}
	gatewayNamespace := params.GatewayNamespace
	gatewayName := params.GatewayName
	tenantID := params.TenantIdentifier
	tagOverrides := buildIstioTelemetryTagOverrides(tenant, telemetry)
	istioTelemetry := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "telemetry.istio.io/v1",
			"kind":       "Telemetry",
			"metadata": map[string]any{
				"name":      IstioTelemetryName(tenantID),
				"namespace": gatewayNamespace,
				"labels": map[string]any{
					"app.kubernetes.io/part-of": "maas-observability",
					LabelTenantName:             tenantTrackingName(tenant),
					LabelTenantNamespace:        tenant.GetNamespace(),
				},
			},
			"spec": map[string]any{
				"selector": map[string]any{
					"matchLabels": map[string]any{
						"gateway.networking.k8s.io/gateway-name": gatewayName,
					},
				},
				"metrics": []any{
					map[string]any{
						"providers": []any{map[string]any{"name": "prometheus"}},
						"overrides": []any{
							map[string]any{
								"match":        map[string]any{"metric": "REQUEST_DURATION", "mode": "CLIENT_AND_SERVER"},
								"tagOverrides": tagOverrides,
							},
						},
					},
				},
			},
		},
	}
	istioTelemetryName := IstioTelemetryName(tenantID)
	log.V(2).Info("Appending Istio Telemetry", "name", istioTelemetryName, "namespace", gatewayNamespace)
	*resources = append(*resources, *istioTelemetry)
	return nil
}

func buildIstioTelemetryTagOverrides(
	tenant client.Object,
	config *maasv1alpha1.TenantTelemetryConfig,
) map[string]any {
	captureOrganization := true
	if config != nil && config.Metrics != nil && config.Metrics.CaptureOrganization != nil {
		captureOrganization = *config.Metrics.CaptureOrganization
	}
	overrides := map[string]any{
		"tenant_name": map[string]any{
			"operation": "UPSERT",
			"value":     fmt.Sprintf("%q", tenantTrackingName(tenant)),
		},
		"tenant_namespace": map[string]any{
			"operation": "UPSERT",
			"value":     fmt.Sprintf("%q", tenant.GetNamespace()),
		},
		"subscription": map[string]any{
			"operation": "UPSERT",
			"value":     `request.headers["x-maas-subscription"]`,
		},
	}
	if captureOrganization {
		overrides["organization_id"] = map[string]any{
			"operation": "UPSERT",
			"value":     `request.headers["x-maas-organization-id"]`,
		}
	}
	return overrides
}

// configurePayloadProcessingHPA appends an HPA for payload-processing when autoscaling is enabled.
// The HPA is generated in PostRender (not from kustomize) to avoid name-reference conflicts
// with the pre-processing Deployment that shares the same base name.
func configurePayloadProcessingHPA(log logr.Logger, resources *[]unstructured.Unstructured, params PlatformParams) error {
	if !params.PayloadProcessingAutoscaling {
		return nil
	}
	return appendIPPWorkloadHPA(log, resources, ippHPAConfig{
		name:        PayloadProcessingHPAName(params.TenantIdentifier),
		deployment:  PayloadProcessingDeploymentName(params.TenantIdentifier),
		namespace:   params.GatewayNamespace,
		minReplicas: params.PayloadProcessingReplicas,
		// Outlier detection only ejects an endpoint while another one keeps
		// serving: Envoy skips an ejection that would exceed maxEjectionPercent.
		// An autoscaled tenant that does not set replicas would otherwise run a
		// single endpoint, where the policy does nothing.
		defaultMinReplicas: 2,
		maxReplicas:        params.PayloadProcessingMaxReplicas,
		targetCPU:          params.PayloadProcessingTargetCPU,
		targetMemory:       params.PayloadProcessingTargetMemory,
		logLabel:           "payload-processing",
	})
}

// configurePayloadPreProcessingHPA appends an HPA for payload-pre-processing when autoscaling is enabled.
func configurePayloadPreProcessingHPA(log logr.Logger, resources *[]unstructured.Unstructured, params PlatformParams) error {
	if !params.PayloadPreProcessingAutoscaling {
		return nil
	}
	return appendIPPWorkloadHPA(log, resources, ippHPAConfig{
		name:        PayloadPreProcessingHPAName(params.TenantIdentifier),
		deployment:  PayloadPreProcessingDeploymentName(params.TenantIdentifier),
		namespace:   params.GatewayNamespace,
		minReplicas: params.PayloadPreProcessingReplicas,
		// The pre-processor is fail-open and ejects its only endpoint by design,
		// so a single replica remains the right floor here.
		defaultMinReplicas: 1,
		maxReplicas:        params.PayloadPreProcessingMaxReplicas,
		targetCPU:          params.PayloadPreProcessingTargetCPU,
		targetMemory:       params.PayloadPreProcessingTargetMemory,
		logLabel:           "payload-pre-processing",
	})
}

type ippHPAConfig struct {
	name        string
	deployment  string
	namespace   string
	minReplicas *int32
	// defaultMinReplicas applies when the tenant enables autoscaling without
	// setting replicas.
	defaultMinReplicas int64
	maxReplicas        int32
	targetCPU          int32
	targetMemory       int32
	logLabel           string
}

func appendIPPWorkloadHPA(log logr.Logger, resources *[]unstructured.Unstructured, cfg ippHPAConfig) error {
	minReplicas := cfg.defaultMinReplicas
	if minReplicas == 0 {
		minReplicas = 1
	}
	if cfg.minReplicas != nil {
		minReplicas = int64(*cfg.minReplicas)
	}

	// A tenant that enables autoscaling without setting replicas can still cap
	// maxReplicas below the default floor, which would render an HPA with
	// minReplicas greater than maxReplicas. Raise the cap to the floor rather
	// than emit an object the API server rejects.
	maxReplicas := int64(cfg.maxReplicas)
	if maxReplicas < minReplicas {
		log.Info("Raising autoscaling maxReplicas to the minimum replica floor",
			"workload", cfg.logLabel, "requestedMaxReplicas", maxReplicas, "minReplicas", minReplicas)
		maxReplicas = minReplicas
	}

	hpa := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "autoscaling/v2",
			"kind":       "HorizontalPodAutoscaler",
			"metadata": map[string]any{
				"name":      cfg.name,
				"namespace": cfg.namespace,
			},
			"spec": map[string]any{
				"scaleTargetRef": map[string]any{
					"apiVersion": "apps/v1",
					"kind":       "Deployment",
					"name":       cfg.deployment,
				},
				"minReplicas": minReplicas,
				"maxReplicas": maxReplicas,
				"metrics": []any{
					map[string]any{
						"type": "Resource",
						"resource": map[string]any{
							"name": "cpu",
							"target": map[string]any{
								"type":               "Utilization",
								"averageUtilization": int64(cfg.targetCPU),
							},
						},
					},
					map[string]any{
						"type": "Resource",
						"resource": map[string]any{
							"name": "memory",
							"target": map[string]any{
								"type":               "Utilization",
								"averageUtilization": int64(cfg.targetMemory),
							},
						},
					},
				},
				"behavior": map[string]any{
					"scaleDown": map[string]any{
						"stabilizationWindowSeconds": int64(300),
						"policies": []any{
							map[string]any{
								"type":          "Percent",
								"value":         int64(25),
								"periodSeconds": int64(60),
							},
						},
					},
					"scaleUp": map[string]any{
						"stabilizationWindowSeconds": int64(0),
						"policies": []any{
							map[string]any{
								"type":          "Percent",
								"value":         int64(100),
								"periodSeconds": int64(15),
							},
							map[string]any{
								"type":          "Pods",
								"value":         int64(4),
								"periodSeconds": int64(15),
							},
						},
						"selectPolicy": "Max",
					},
				},
			},
		},
	}

	log.V(2).Info("Appending "+cfg.logLabel+" HPA",
		"name", cfg.name,
		"namespace", cfg.namespace,
		"scaleTarget", cfg.deployment,
		"minReplicas", minReplicas,
		"maxReplicas", cfg.maxReplicas,
		"targetCPU", cfg.targetCPU,
		"targetMemory", cfg.targetMemory)
	*resources = append(*resources, *hpa)
	return nil
}

func buildTelemetryLabels(
	log logr.Logger,
	config *maasv1alpha1.TenantTelemetryConfig,
	tenant client.Object,
) map[string]any {
	captureOrganization := true
	captureUser := false
	captureGroup := false
	captureModelUsage := true
	if config != nil && config.Metrics != nil {
		metrics := config.Metrics
		if metrics.CaptureOrganization != nil {
			captureOrganization = *metrics.CaptureOrganization
		}
		if metrics.CaptureUser != nil {
			captureUser = *metrics.CaptureUser
		}
		if metrics.CaptureGroup != nil {
			captureGroup = *metrics.CaptureGroup
		}
		if metrics.CaptureModelUsage != nil {
			captureModelUsage = *metrics.CaptureModelUsage
		}
	}
	labels := map[string]any{
		"tenant_name":      fmt.Sprintf("%q", tenantTrackingName(tenant)),
		"tenant_namespace": fmt.Sprintf("%q", tenant.GetNamespace()),
		"subscription":     "auth.identity.selected_subscription",
		"cost_center":      `has(auth.identity.subscription_info.costCenter) ? auth.identity.subscription_info.costCenter : ""`,
	}
	if captureOrganization {
		labels["organization_id"] = `has(auth.identity.subscription_info.organizationId) ? auth.identity.subscription_info.organizationId : ""`
	}
	if captureUser {
		log.Info("WARNING: User identity metrics enabled - ensure GDPR/privacy compliance", "field", "captureUser", "value", true)
		labels["user"] = "auth.identity.userid"
	}
	if captureGroup {
		labels["group"] = "auth.identity.groups_str"
	}
	if captureModelUsage {
		labels["model"] = "responseBodyJSON(\"/model\")"
	}
	return labels
}

func configureMaaSAPIHTTPRoute(log logr.Logger, resource *unstructured.Unstructured, gatewayNamespace, gatewayName string, params PlatformParams) error {
	tenantID := params.TenantIdentifier

	// Rename HTTPRoute for non-default tenants
	if tenantID != "" {
		newName := MaaSAPIRouteName(tenantID)
		log.V(4).Info("Renaming maas-api HTTPRoute", "oldName", resource.GetName(), "newName", newName)
		resource.SetName(newName)
	}

	// Get parentRefs array first
	parentRefs, found, err := unstructured.NestedSlice(resource.Object, "spec", "parentRefs")
	if err != nil || !found || len(parentRefs) == 0 {
		return fmt.Errorf("HTTPRoute has no parentRefs: %w", err)
	}

	// Update first parentRef
	parentRefMap, ok := parentRefs[0].(map[string]any)
	if !ok {
		return errors.New("parentRefs[0] is not a map")
	}
	parentRefMap["name"] = gatewayName
	parentRefMap["namespace"] = gatewayNamespace
	parentRefs[0] = parentRefMap

	if err := unstructured.SetNestedSlice(resource.Object, parentRefs, "spec", "parentRefs"); err != nil {
		return fmt.Errorf("failed to set HTTPRoute parentRefs: %w", err)
	}

	// Update backendRefs to point to tenant-specific maas-api service
	serviceName := MaaSAPIServiceName(tenantID)

	// Update both rules (v1/models and /maas-api)
	rules, found, err := unstructured.NestedSlice(resource.Object, "spec", "rules")
	if err != nil {
		return fmt.Errorf("failed to get HTTPRoute rules: %w", err)
	}
	if !found || len(rules) == 0 {
		return errors.New("HTTPRoute has no rules")
	}

	for i := range rules {
		ruleMap, ok := rules[i].(map[string]any)
		if !ok {
			continue
		}
		backendRefs, found, err := unstructured.NestedSlice(ruleMap, "backendRefs")
		if err != nil || !found || len(backendRefs) == 0 {
			continue
		}
		for j := range backendRefs {
			backendMap, ok := backendRefs[j].(map[string]any)
			if !ok {
				continue
			}
			if err := unstructured.SetNestedField(backendMap, serviceName, "name"); err != nil {
				return fmt.Errorf("failed to set backendRefs[%d].name: %w", j, err)
			}
			backendRefs[j] = backendMap
		}
		if err := unstructured.SetNestedSlice(ruleMap, backendRefs, "backendRefs"); err != nil {
			return fmt.Errorf("failed to set rule[%d].backendRefs: %w", i, err)
		}
		rules[i] = ruleMap
	}

	if err := unstructured.SetNestedSlice(resource.Object, rules, "spec", "rules"); err != nil {
		return fmt.Errorf("failed to set HTTPRoute rules: %w", err)
	}

	log.V(4).Info("Configured maas-api HTTPRoute",
		"tenantID", tenantID,
		"gateway", fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName),
		"service", serviceName)
	return nil
}
