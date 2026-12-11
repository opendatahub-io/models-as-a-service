package tenantreconcile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	netwv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// PlatformParams holds resolved runtime values for PostRender patching.
type PlatformParams struct {
	AppNamespace             string
	ControllerNamespace      string
	GatewayNamespace         string
	GatewayName              string
	GatewayBodyBufferLimitMB int64
	ClusterAudience          string
	SubscriptionNamespace    string
	// ModelNamespace is the tenant namespace containing ExternalModels and their HTTPRoutes.
	ModelNamespace string
	ExternalOIDC   *maasv1alpha1.TenantExternalOIDCConfig

	// TenantIdentifier is the tenant name used for per-tenant resource naming.
	// Empty string ("") for default/legacy tenant, non-empty (e.g., "redteam") for AITenant-managed tenants.
	TenantIdentifier string

	MaaSAPIImage           string
	PayloadProcessingImage string
	MaaSAPIKeyCleanupImage string

	APIKeyMaxExpirationDays     string
	APIKeyDeletionRetentionDays string

	// MaaSAPIReplicas overrides the maas-api Deployment replica count when non-nil.
	MaaSAPIReplicas *int32
	// MaaSAPIResources overrides resource requests/limits for the maas-api container.
	// Full replacement: when set, the entire resources block is replaced (not merged with base manifest).
	MaaSAPIResources *corev1.ResourceRequirements
	// PayloadProcessingReplicas overrides the payload-processing Deployment replica count when non-nil.
	// When PayloadProcessingAutoscaling is true, this value becomes the HPA minReplicas instead.
	PayloadProcessingReplicas *int32

	// PayloadProcessingAutoscaling enables HPA for payload-processing pods when true.
	PayloadProcessingAutoscaling bool
	// PayloadProcessingMaxReplicas is the HPA maxReplicas (default 10, only used when autoscaling is true).
	PayloadProcessingMaxReplicas int32
	// PayloadProcessingTargetCPU is the HPA target CPU utilization percentage (default 70).
	PayloadProcessingTargetCPU int32
	// PayloadProcessingTargetMemory is the HPA target memory utilization percentage (default 80).
	PayloadProcessingTargetMemory int32

	// PayloadPreProcessingReplicas overrides the payload-pre-processing Deployment replica count when non-nil.
	// When PayloadPreProcessingAutoscaling is true, this value becomes the HPA minReplicas instead.
	PayloadPreProcessingReplicas *int32

	// PayloadPreProcessingAutoscaling enables HPA for payload-pre-processing pods when true.
	PayloadPreProcessingAutoscaling bool
	// PayloadPreProcessingMaxReplicas is the HPA maxReplicas (default 10, only used when autoscaling is true).
	PayloadPreProcessingMaxReplicas int32
	// PayloadPreProcessingTargetCPU is the HPA target CPU utilization percentage (default 70).
	PayloadPreProcessingTargetCPU int32
	// PayloadPreProcessingTargetMemory is the HPA target memory utilization percentage (default 80).
	PayloadPreProcessingTargetMemory int32

	// MonitoringNamespace is the namespace where the platform monitoring stack (OTLP collector) runs.
	MonitoringNamespace string

	// LokiReadEndpoint is injected as LOKI_READ_ENDPOINT on the maas-api
	// container, enabling the read-only Loki proxy (GET /v1/logs*). It defaults
	// to the LokiStack gateway in the monitoring namespace and can be overridden
	// by the usage-logs-loki Secret; see resolveLokiReadEndpoint.
	LokiReadEndpoint string

	// LokiReadTokenFromSecret injects LOKI_READ_TOKEN on the maas-api container
	// as a secretKeyRef to the usage-logs-loki Secret, authenticating proxied
	// upstream requests with its service account token. False leaves the env
	// var out of the render (and the SSA apply removes any previously applied
	// value). See resolveLokiReadEndpoint.
	LokiReadTokenFromSecret bool

	// LokiReadUseServiceAccountToken injects
	// LOKI_READ_USE_SERVICE_ACCOUNT_TOKEN on the maas-api container. It is only
	// enabled for the default in-cluster Loki endpoint and when no Secret token
	// is configured, so maas-api's projected token is never sent to a custom
	// endpoint override.
	LokiReadUseServiceAccountToken bool

	// LokiReadScopeOrgID injects LOKI_READ_SCOPE_ORG_ID on the maas-api
	// container. The default LokiStack endpoint selects the application tenant;
	// custom endpoint overrides set an explicitly empty value to disable the
	// LokiStack tenant header.
	LokiReadScopeOrgID string

	// LokiReadCAFromSecret injects LOKI_READ_CA on the maas-api container as a
	// secretKeyRef to the usage-logs-loki Secret, appending the PEM bundle to
	// the system trust pool for proxied upstream requests. False leaves the env
	// var out of the render (and the SSA apply removes any previously applied
	// value). See resolveLokiReadEndpoint.
	LokiReadCAFromSecret bool

	// PayloadProcessingRouterExtProcFallback enables router-anchored ext_proc patches when
	// Kuadrant WASM auth is absent on the gateway (avoids duplicate ext_proc when WASM exists).
	PayloadProcessingRouterExtProcFallback bool

	// SkipIPP is true when the tenant uses the praxis payload-processing dataplane
	// and maas-controller should not render or apply IPP resources.
	SkipIPP bool

	// IPPResponseOff renders ext_proc.ipp with response SKIP/NONE/SKIP because no profile in
	// the tenant's plugins ConfigMap processes responses. Next to the EPP, which also streams
	// the response body, a streamed ipp response leaves bodies empty or stalled on Envoy
	// without envoyproxy/envoy#45355 (envoyproxy/envoy#47449).
	IPPResponseOff bool

	// PayloadProcessingResources overrides resource requests/limits for the payload-processing container.
	// Full replacement: when set, the entire resources block is replaced (not merged with base manifest).
	PayloadProcessingResources *corev1.ResourceRequirements

	// PayloadPreProcessingResources overrides resource requests/limits for the payload-pre-processing container.
	// Full replacement: when set, the entire resources block is replaced (not merged with base manifest).
	PayloadPreProcessingResources *corev1.ResourceRequirements

	// Warnings collects non-fatal issues found during param resolution (e.g. invalid annotations).
	Warnings []string

	// KuadrantDetectionWarning is set when Kuadrant auth on the gateway could not be verified
	// and the Kuadrant anchors were kept.
	KuadrantDetectionWarning string

	// MaaSAPIEgressRules replaces the default maas-api egress block when non-empty.
	MaaSAPIEgressRules []netwv1.NetworkPolicyEgressRule
	// MaaSAPILokiEgressRule allows maas-api to reach the default LokiStack
	// gateway when the read-only Loki proxy uses its default endpoint.
	MaaSAPILokiEgressRule *netwv1.NetworkPolicyEgressRule
	// MaaSAPIAdditionalEgressRules are appended after the base egress block.
	MaaSAPIAdditionalEgressRules []netwv1.NetworkPolicyEgressRule
	// MaaSAPIEgressNetworkPolicyDisabled omits maas-api-egress-restrict from the
	// rendered set and deletes any Config-owned instance on reconcile.
	MaaSAPIEgressNetworkPolicyDisabled bool
	// MaaSAPIPreserveEgressOnUpgrade keeps the live restrictive egress block when
	// networkPolicyEgressRules is unset and the operand policy has no allow-all rule.
	MaaSAPIPreserveEgressOnUpgrade bool
	// MaaSAPIPreservedEgressRules is the live egress slice (allow-all stripped) used
	// when MaaSAPIPreserveEgressOnUpgrade is true.
	MaaSAPIPreservedEgressRules []any
}

// BuildPlatformParams resolves all runtime parameters from the tenant config object,
// platform context, cluster state, and RELATED_IMAGE_* env vars. No disk I/O.
func BuildPlatformParams(tenant client.Object, platformContext PlatformContext, appNamespace, controllerNamespace, clusterAudience, monitoringNamespace string, log logr.Logger) (PlatformParams, error) {
	tenantID, err := TenantIdentifierFor(tenant)
	if err != nil {
		return PlatformParams{}, fmt.Errorf("resolve tenant identifier: %w", err)
	}

	params := PlatformParams{
		AppNamespace:                appNamespace,
		ControllerNamespace:         controllerNamespace,
		GatewayNamespace:            platformContext.GatewayRef.Namespace,
		GatewayName:                 platformContext.GatewayRef.Name,
		GatewayBodyBufferLimitMB:    DefaultGatewayBodyBufferLimitMB,
		ClusterAudience:             clusterAudience,
		MonitoringNamespace:         monitoringNamespace,
		SubscriptionNamespace:       tenant.GetNamespace(),
		ModelNamespace:              tenant.GetNamespace(),
		ExternalOIDC:                platformContext.ExternalOIDC.DeepCopy(),
		TenantIdentifier:            tenantID,
		MaaSAPIImage:                firstNonEmpty(os.Getenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE"), DefaultMaaSAPIImage),
		PayloadProcessingImage:      firstNonEmpty(os.Getenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE"), DefaultPayloadProcessingImage),
		MaaSAPIKeyCleanupImage:      firstNonEmpty(os.Getenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE"), DefaultMaaSAPIKeyCleanupImage),
		APIKeyMaxExpirationDays:     resolveAPIKeyMaxExpirationDays(tenant),
		APIKeyDeletionRetentionDays: resolveAPIKeyDeletionRetentionDays(tenant),
		SkipIPP:                     platformContext.SkipIPP,
	}

	params.MaaSAPIReplicas, params.PayloadProcessingReplicas, params.PayloadPreProcessingReplicas, params.Warnings = resolveReplicaAnnotations(tenant, log)

	maasAPIReplicas, maasAPIResources := resolveMaasAPIConfig(tenant, log)
	params.MaaSAPIResources = maasAPIResources
	if maasAPIReplicas != nil {
		params.MaaSAPIReplicas = maasAPIReplicas
	}

	var ppReplicas *int32
	var resourceWarnings []string
	params.PayloadProcessingAutoscaling,
		ppReplicas,
		params.PayloadProcessingMaxReplicas,
		params.PayloadProcessingTargetCPU,
		params.PayloadProcessingTargetMemory,
		params.PayloadProcessingResources,
		resourceWarnings = resolvePayloadProcessingConfig(tenant, log)
	params.Warnings = append(params.Warnings, resourceWarnings...)

	// Spec-based replicas take precedence over annotation-based replicas for payload-processing.
	if ppReplicas != nil {
		params.PayloadProcessingReplicas = ppReplicas
	}

	// Validate minReplicas <= maxReplicas when autoscaling is enabled.
	// An invalid combination (e.g. replicas=20, max-replicas=10) would produce an HPA
	// that the Kubernetes API rejects, blocking tenant reconciliation.
	if params.PayloadProcessingAutoscaling && params.PayloadProcessingReplicas != nil {
		if *params.PayloadProcessingReplicas > params.PayloadProcessingMaxReplicas {
			params.Warnings = append(params.Warnings, fmt.Sprintf(
				"spec.payloadProcessing.replicas (%d) exceeds spec.payloadProcessing.autoscaling.maxReplicas (%d); clamping maxReplicas to match",
				*params.PayloadProcessingReplicas, params.PayloadProcessingMaxReplicas))
			params.PayloadProcessingMaxReplicas = *params.PayloadProcessingReplicas
			log.Info("Clamped spec.payloadProcessing.autoscaling.maxReplicas to match replicas",
				"minReplicas", *params.PayloadProcessingReplicas,
				"maxReplicas", params.PayloadProcessingMaxReplicas)
		}
	}

	var preReplicas *int32
	var preResourceWarnings []string
	params.PayloadPreProcessingAutoscaling,
		preReplicas,
		params.PayloadPreProcessingMaxReplicas,
		params.PayloadPreProcessingTargetCPU,
		params.PayloadPreProcessingTargetMemory,
		params.PayloadPreProcessingResources,
		preResourceWarnings = resolvePayloadPreProcessingConfig(tenant, log)
	params.Warnings = append(params.Warnings, preResourceWarnings...)

	if preReplicas != nil {
		params.PayloadPreProcessingReplicas = preReplicas
	}

	if params.PayloadPreProcessingAutoscaling && params.PayloadPreProcessingReplicas != nil {
		if *params.PayloadPreProcessingReplicas > params.PayloadPreProcessingMaxReplicas {
			params.Warnings = append(params.Warnings, fmt.Sprintf(
				"spec.payloadPreProcessing.replicas (%d) exceeds spec.payloadPreProcessing.autoscaling.maxReplicas (%d); clamping maxReplicas to match",
				*params.PayloadPreProcessingReplicas, params.PayloadPreProcessingMaxReplicas))
			params.PayloadPreProcessingMaxReplicas = *params.PayloadPreProcessingReplicas
			log.Info("Clamped spec.payloadPreProcessing.autoscaling.maxReplicas to match replicas",
				"minReplicas", *params.PayloadPreProcessingReplicas,
				"maxReplicas", params.PayloadPreProcessingMaxReplicas)
		}
	}

	log.V(1).Info("Built platform params",
		"tenant", tenant.GetNamespace()+"/"+tenant.GetName(),
		"tenantID", tenantID,
		"subscriptionNamespace", params.SubscriptionNamespace,
		"gatewayName", params.GatewayName)

	return params, nil
}

// ResolveGatewayBodyBufferLimitMB reads the experimental Gateway annotation.
// Invalid or out-of-range values fall back to the safe default and return a
// warning for inclusion in tenant status.
func ResolveGatewayBodyBufferLimitMB(gateway *gwapiv1.Gateway) (int64, string) {
	if gateway == nil || gateway.Annotations == nil {
		return DefaultGatewayBodyBufferLimitMB, ""
	}
	raw, ok := gateway.Annotations[AnnotationGatewayBodyBufferLimitMB]
	if !ok || strings.TrimSpace(raw) == "" {
		return DefaultGatewayBodyBufferLimitMB, ""
	}
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value < 1 || value > MaxGatewayBodyBufferLimitMB {
		return DefaultGatewayBodyBufferLimitMB, fmt.Sprintf(
			"Gateway %s/%s has invalid %s=%q; using %d MB",
			gateway.Namespace, gateway.Name, AnnotationGatewayBodyBufferLimitMB, raw, DefaultGatewayBodyBufferLimitMB)
	}
	return value, ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// resolveReplicaAnnotations reads replica-count annotations from the tenant object
// and returns parsed values (nil if not set) plus any validation warnings.
func resolveReplicaAnnotations(tenant client.Object, log logr.Logger) (maasAPIReplicas, payloadProcessingReplicas, payloadPreProcessingReplicas *int32, warnings []string) {
	annotations := tenant.GetAnnotations()
	if annotations == nil {
		return nil, nil, nil, nil
	}

	var w []string
	if v, ok := annotations[AnnotationMaaSAPIReplicas]; ok {
		r, warn := parseReplicaAnnotation(AnnotationMaaSAPIReplicas, v)
		if warn != "" {
			w = append(w, warn)
			log.Info("Invalid replica annotation", "annotation", AnnotationMaaSAPIReplicas, "value", v, "warning", warn)
		} else {
			maasAPIReplicas = r
			log.Info("Resolved maas-api replicas from annotation", "replicas", *r)
		}
	}
	if v, ok := annotations[AnnotationPayloadProcessingReplicas]; ok {
		r, warn := parseReplicaAnnotation(AnnotationPayloadProcessingReplicas, v)
		if warn != "" {
			w = append(w, warn)
			log.Info("Invalid replica annotation", "annotation", AnnotationPayloadProcessingReplicas, "value", v, "warning", warn)
		} else {
			payloadProcessingReplicas = r
			log.Info("Resolved payload-processing replicas from annotation", "replicas", *r)
		}
	}
	if v, ok := annotations[AnnotationPayloadPreProcessingReplicas]; ok {
		r, warn := parseReplicaAnnotation(AnnotationPayloadPreProcessingReplicas, v)
		if warn != "" {
			w = append(w, warn)
			log.Info("Invalid replica annotation", "annotation", AnnotationPayloadPreProcessingReplicas, "value", v, "warning", warn)
		} else {
			payloadPreProcessingReplicas = r
			log.Info("Resolved payload-pre-processing replicas from annotation", "replicas", *r)
		}
	}
	return maasAPIReplicas, payloadProcessingReplicas, payloadPreProcessingReplicas, w
}

const maxReplicaCount = 100

const (
	defaultMaxReplicas  int32 = 10
	defaultTargetCPU    int32 = 70
	defaultTargetMemory int32 = 80
)

func parseReplicaAnnotation(annotationKey, value string) (*int32, string) {
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return nil, fmt.Sprintf("annotation %s has invalid value %q: must be a positive integer; remove the annotation to use the default replica count", annotationKey, value)
	}
	if n < 1 {
		return nil, fmt.Sprintf("annotation %s has invalid value %q: must be >= 1; remove the annotation to use the default replica count", annotationKey, value)
	}
	if n > maxReplicaCount {
		return nil, fmt.Sprintf("annotation %s has invalid value %q: must be <= %d; remove the annotation to use the default replica count", annotationKey, value, maxReplicaCount)
	}
	r := int32(n)
	return &r, ""
}

// resolvePayloadProcessingConfig reads autoscaling and resource configuration from the
// tenant spec and returns resolved values with defaults applied.
func resolvePayloadProcessingConfig(tenant client.Object, log logr.Logger) (
	enabled bool,
	replicas *int32,
	maxReplicas, targetCPU, targetMemory int32,
	resources *corev1.ResourceRequirements,
	warnings []string,
) {
	return resolveIPPWorkloadConfig(payloadProcessingConfigFor(tenant), "spec.payloadProcessing", "Payload-processing", log)
}

// resolvePayloadPreProcessingConfig reads autoscaling and resource configuration for
// payload-pre-processing from the tenant spec.
func resolvePayloadPreProcessingConfig(tenant client.Object, log logr.Logger) (
	enabled bool,
	replicas *int32,
	maxReplicas, targetCPU, targetMemory int32,
	resources *corev1.ResourceRequirements,
	warnings []string,
) {
	return resolveIPPWorkloadConfig(payloadPreProcessingConfigFor(tenant), "spec.payloadPreProcessing", "Payload-pre-processing", log)
}

func resolveIPPWorkloadConfig(
	cfg *maasv1alpha1.TenantPayloadProcessingConfig,
	fieldPath, logLabel string,
	log logr.Logger,
) (
	enabled bool,
	replicas *int32,
	maxReplicas, targetCPU, targetMemory int32,
	resources *corev1.ResourceRequirements,
	warnings []string,
) {
	maxReplicas = defaultMaxReplicas
	targetCPU = defaultTargetCPU
	targetMemory = defaultTargetMemory

	if cfg == nil {
		return false, nil, maxReplicas, targetCPU, targetMemory, nil, nil
	}

	replicas = cfg.Replicas
	resourceWarnings, resources := validatePayloadProcessingResources(cfg, fieldPath)
	if len(resourceWarnings) > 0 {
		warnings = append(warnings, resourceWarnings...)
	}

	if resources != nil {
		log.Info(logLabel + " resource overrides configured")
	}

	if cfg.Autoscaling == nil {
		return false, replicas, maxReplicas, targetCPU, targetMemory, resources, warnings
	}

	enabled = true
	log.Info(logLabel + " autoscaling enabled")

	if cfg.Autoscaling.MaxReplicas != nil {
		maxReplicas = *cfg.Autoscaling.MaxReplicas
	}
	if cfg.Autoscaling.TargetCPUUtilization != nil {
		targetCPU = *cfg.Autoscaling.TargetCPUUtilization
	}
	if cfg.Autoscaling.TargetMemoryUtilization != nil {
		targetMemory = *cfg.Autoscaling.TargetMemoryUtilization
	}

	return enabled, replicas, maxReplicas, targetCPU, targetMemory, resources, warnings
}

func validatePayloadProcessingResources(cfg *maasv1alpha1.TenantPayloadProcessingConfig, fieldPath string) (warnings []string, resources *corev1.ResourceRequirements) {
	if cfg.Resources == nil {
		return nil, nil
	}

	resources = tenantResourcesToCorev1(cfg.Resources)
	if resources == nil {
		return nil, nil
	}

	if cfg.Autoscaling != nil {
		if resources.Requests == nil {
			return []string{
				fieldPath + ".resources.requests is required when autoscaling is enabled; " +
					"specify both cpu and memory requests or remove " + fieldPath + ".resources to use manifest defaults",
			}, nil
		}
		if _, ok := resources.Requests[corev1.ResourceCPU]; !ok {
			return []string{
				fieldPath + ".resources.requests.cpu is required when autoscaling is enabled",
			}, nil
		}
		if _, ok := resources.Requests[corev1.ResourceMemory]; !ok {
			return []string{
				fieldPath + ".resources.requests.memory is required when autoscaling is enabled",
			}, nil
		}
	}

	return nil, resources
}

func resolveMaasAPIConfig(tenant client.Object, log logr.Logger) (replicas *int32, resources *corev1.ResourceRequirements) {
	cfg := maasAPIConfigFor(tenant)
	if cfg == nil {
		return nil, nil
	}

	if cfg.Replicas != nil {
		replicas = cfg.Replicas
		log.Info("Resolved maas-api replicas from spec", "replicas", *replicas)
	}
	if cfg.Resources != nil {
		resources = tenantResourcesToCorev1(cfg.Resources)
		if resources != nil {
			log.Info("maas-api resource overrides configured")
		}
	}

	return replicas, resources
}

func maasAPIConfigFor(tenant client.Object) *maasv1alpha1.TenantMaasAPIConfig {
	switch t := tenant.(type) {
	case *maasv1alpha1.MaasTenantConfig:
		return t.Spec.MaasAPI
	case *maasv1alpha1.Tenant:
		return t.Spec.MaasAPI
	default:
		return nil
	}
}

func tenantResourcesToCorev1(in *maasv1alpha1.TenantResourceRequirements) *corev1.ResourceRequirements {
	if in == nil {
		return nil
	}
	return &corev1.ResourceRequirements{
		Requests: in.Requests,
		Limits:   in.Limits,
	}
}

func payloadProcessingConfigFor(tenant client.Object) *maasv1alpha1.TenantPayloadProcessingConfig {
	switch t := tenant.(type) {
	case *maasv1alpha1.MaasTenantConfig:
		return t.Spec.PayloadProcessing
	case *maasv1alpha1.Tenant:
		return t.Spec.PayloadProcessing
	default:
		return nil
	}
}

func payloadPreProcessingConfigFor(tenant client.Object) *maasv1alpha1.TenantPayloadProcessingConfig {
	switch t := tenant.(type) {
	case *maasv1alpha1.MaasTenantConfig:
		return t.Spec.PayloadPreProcessing
	case *maasv1alpha1.Tenant:
		return t.Spec.PayloadPreProcessing
	default:
		return nil
	}
}

func resolveAPIKeyMaxExpirationDays(tenant client.Object) string {
	cfg := apiKeysConfigFor(tenant)
	if cfg != nil && cfg.MaxExpirationDays != nil {
		return strconv.FormatInt(int64(*cfg.MaxExpirationDays), 10)
	}
	return DefaultAPIKeyMaxExpirationDays
}

func resolveAPIKeyDeletionRetentionDays(tenant client.Object) string {
	cfg := apiKeysConfigFor(tenant)
	if cfg != nil && cfg.DeletionRetentionDays != nil {
		return strconv.FormatInt(int64(*cfg.DeletionRetentionDays), 10)
	}
	return DefaultAPIKeyDeletionRetentionDays
}

func apiKeysConfigFor(tenant client.Object) *maasv1alpha1.TenantAPIKeysConfig {
	switch t := tenant.(type) {
	case *maasv1alpha1.MaasTenantConfig:
		return t.Spec.APIKeys
	case *maasv1alpha1.Tenant:
		return t.Spec.APIKeys
	default:
		return nil
	}
}

func telemetryConfigFor(tenant client.Object) *maasv1alpha1.TenantTelemetryConfig {
	switch t := tenant.(type) {
	case *maasv1alpha1.MaasTenantConfig:
		return t.Spec.Telemetry
	case *maasv1alpha1.Tenant:
		return t.Spec.Telemetry
	default:
		return nil
	}
}

// applyPlatformParams patches all dynamic values into rendered resources.
func applyPlatformParams(log logr.Logger, resources []unstructured.Unstructured, params PlatformParams) error {
	for i := range resources {
		if err := patchResource(log, &resources[i], params); err != nil {
			return err
		}
	}
	return nil
}

// patchResource applies tenant-specific patches to a single resource.
func patchResource(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	gvk := r.GroupVersionKind()
	name := r.GetName()
	tenantID := params.TenantIdentifier

	switch {
	case gvk == GVKDeployment && name == baseMaaSAPIDeploymentName:
		// Rename and patch maas-api Deployment for this tenant
		r.SetName(MaaSAPIDeploymentName(tenantID))
		return patchMaaSAPIDeployment(log, r, params)
	case gvk == GVKDeployment && name == PayloadProcessingName:
		r.SetName(PayloadProcessingDeploymentName(tenantID))
		return patchPayloadProcessingDeployment(log, r, params)
	case gvk == GVKCronJob && name == baseMaaSAPIKeyCleanupCronJobName:
		// Rename and patch cleanup CronJob for this tenant
		r.SetName(MaaSAPIKeyCleanupCronJobName(tenantID))
		return patchCleanupCronJobImage(log, r, params)
	case gvk == GVKHTTPRoute && name == baseMaaSAPIRouteName:
		// Rename and patch HTTPRoute for this tenant
		r.SetName(MaaSAPIRouteName(tenantID))
		return patchHTTPRoute(log, r, params)
	case gvk == GVKDestinationRule && name == baseGatewayDestinationRuleName:
		// Rename and patch DestinationRule for this tenant
		r.SetName(GatewayDestinationRuleName(tenantID))
		return patchMaaSAPIDestinationRule(log, r, params)
	case gvk == GVKDestinationRule && (name == PayloadProcessingName || name == PayloadPreProcessingName):
		if name == PayloadPreProcessingName {
			r.SetName(PayloadPreProcessingDeploymentName(tenantID))
		} else {
			r.SetName(PayloadProcessingDeploymentName(tenantID))
		}
		return patchPayloadDestinationRule(log, r, params)
	case gvk == GVKEnvoyFilter && name == PayloadProcessingName:
		r.SetName(PayloadProcessingEnvoyFilterName(tenantID))
		return patchPayloadProcessingEnvoyFilter(log, r, params)
	case gvk == GVKEnvoyFilter && name == GatewayBodyBufferLimitEnvoyFilterBaseName:
		r.SetName(GatewayBodyBufferLimitEnvoyFilterName(tenantID))
		return patchGatewayBodyBufferLimit(r, params)
	case gvk == GVKEnvoyFilter && name == GatewayContentEncodingEnvoyFilterBaseName:
		r.SetName(GatewayContentEncodingEnvoyFilterName(tenantID))
		return patchGatewayContentEncoding(r, params)
	case gvk == GVKDeployment && name == PayloadPreProcessingName:
		r.SetName(PayloadPreProcessingDeploymentName(tenantID))
		return patchPreProcessingDeployment(log, r, params)
	case gvk == GVKService && name == baseMaaSAPIServiceName:
		// Rename and patch maas-api Service for this tenant
		r.SetName(MaaSAPIServiceName(tenantID))
		return patchMaaSAPIService(log, r, params)
	case gvk == GVKService && (name == PayloadProcessingName || name == PayloadPreProcessingName):
		if name == PayloadPreProcessingName {
			r.SetName(PayloadPreProcessingServiceName(tenantID))
			return patchPayloadPreProcessingService(log, r, params)
		}
		r.SetName(PayloadProcessingServiceName(tenantID))
		return patchPayloadProcessingService(log, r, params)
	case gvk == GVKServiceAccount && name == PayloadProcessingName:
		r.SetName(PayloadProcessingServiceAccountName(tenantID))
		r.SetNamespace(params.GatewayNamespace)
	case gvk == GVKConfigMap && name == PayloadProcessingPluginsConfigMapName:
		r.SetName(PayloadProcessingPluginsConfigMapForTenant(tenantID))
		r.SetNamespace(params.GatewayNamespace)
	case gvk == GVKNetworkPolicy:
		return patchNetworkPolicyResource(log, r, name, params)
	case gvk == GVKClusterRoleBinding && name == PayloadProcessingReaderClusterRoleBindingName:
		r.SetName(PayloadProcessingReaderClusterRoleBindingNameForTenant(tenantID))
		return patchPayloadProcessingClusterRoleBinding(r, params)
	case gvk == GVKCertificate && name == baseMaaSAPIServingCertName:
		return patchMaaSAPIServingCert(log, r, params)
	}
	return nil
}

func patchGatewayBodyBufferLimit(r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)
	limitMB := params.GatewayBodyBufferLimitMB
	if limitMB < 1 || limitMB > MaxGatewayBodyBufferLimitMB {
		limitMB = DefaultGatewayBodyBufferLimitMB
	}
	if err := unstructured.SetNestedStringMap(r.Object,
		map[string]string{"gateway.networking.k8s.io/gateway-name": params.GatewayName},
		"spec", "workloadSelector", "labels"); err != nil {
		return fmt.Errorf("write gateway buffer workloadSelector: %w", err)
	}
	patches, found, err := unstructured.NestedSlice(r.Object, "spec", "configPatches")
	if err != nil {
		return fmt.Errorf("read gateway buffer configPatches: %w", err)
	}
	if !found || len(patches) == 0 {
		return errors.New("gateway buffer configPatches is empty")
	}
	patch, ok := patches[0].(map[string]any)
	if !ok {
		return errors.New("gateway buffer configPatches[0] is not an object")
	}
	patchBody, ok := patch["patch"].(map[string]any)
	if !ok {
		return errors.New("gateway buffer configPatches[0].patch is not an object")
	}
	value, ok := patchBody["value"].(map[string]any)
	if !ok {
		return errors.New("gateway buffer configPatches[0].patch.value is not an object")
	}
	value["per_connection_buffer_limit_bytes"] = limitMB * 1024 * 1024
	patchBody["value"] = value
	patch["patch"] = patchBody
	patches[0] = patch
	return unstructured.SetNestedSlice(r.Object, patches, "spec", "configPatches")
}

// patchGatewayContentEncoding points the compressor/decompressor EnvoyFilter at the
// tenant's Gateway. The priority is written from the constant rather than trusted from
// the manifest: it is what puts the decompressor behind every other filter.
func patchGatewayContentEncoding(r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)
	if err := unstructured.SetNestedField(r.Object, GatewayContentEncodingEnvoyFilterPriority, "spec", "priority"); err != nil {
		return fmt.Errorf("write gateway content-encoding priority: %w", err)
	}
	if err := unstructured.SetNestedStringMap(r.Object,
		map[string]string{"gateway.networking.k8s.io/gateway-name": params.GatewayName},
		"spec", "workloadSelector", "labels"); err != nil {
		return fmt.Errorf("write gateway content-encoding workloadSelector: %w", err)
	}
	return nil
}

func patchNetworkPolicyResource(
	log logr.Logger,
	r *unstructured.Unstructured,
	name string,
	params PlatformParams,
) error {
	switch name {
	case baseMaaSAPIGatewayNetworkPolicyName:
		r.SetName(MaaSAPIGatewayNetworkPolicyName(params.TenantIdentifier))
		return patchMaaSAPIGatewayNetworkPolicy(r, params)
	case baseMaaSAPIDeploymentNSNetworkPolicyName:
		return patchMaaSAPIDeploymentNSNetworkPolicy(r, params)
	case baseMaaSAPIEgressRestrictNetworkPolicyName:
		return patchMaaSAPIEgressRestrictNetworkPolicy(r, params)
	case baseMaaSAPIMonitoringNetworkPolicyName:
		return patchMaaSAPIMonitoringNetworkPolicy(r, params)
	case PayloadProcessingName:
		r.SetName(PayloadProcessingNetworkPolicyName(params.TenantIdentifier))
		return patchPayloadProcessingNetworkPolicy(log, r, params)
	default:
		return nil
	}
}

// patchMaaSAPIGatewayNetworkPolicy restricts maas-api ingress to the exact
// Gateway workload selected by the rendered HTTPRoute.
func patchMaaSAPIGatewayNetworkPolicy(r *unstructured.Unstructured, params PlatformParams) error {
	ingress, found, err := unstructured.NestedSlice(r.Object, "spec", "ingress")
	if err != nil {
		return fmt.Errorf("read maas-api gateway NetworkPolicy ingress: %w", err)
	}
	if !found {
		return errors.New("maas-api gateway NetworkPolicy ingress is missing")
	}
	if len(ingress) == 0 {
		return errors.New("maas-api gateway NetworkPolicy ingress is empty")
	}
	if params.GatewayNamespace == "" || params.GatewayName == "" {
		return errors.New("gateway namespace and name are required for maas-api ingress policy")
	}
	rule, ok := ingress[0].(map[string]any)
	if !ok {
		return errors.New("maas-api gateway NetworkPolicy ingress[0] is not an object")
	}
	from, ok := rule["from"].([]any)
	if !ok || len(from) == 0 {
		return errors.New("maas-api gateway NetworkPolicy peer not found")
	}
	peer, ok := from[0].(map[string]any)
	if !ok {
		return errors.New("maas-api gateway NetworkPolicy from[0] is not an object")
	}
	nsSelector, ok := peer["namespaceSelector"].(map[string]any)
	if !ok {
		return errors.New("maas-api gateway NetworkPolicy namespaceSelector not found")
	}
	nsSelector["matchLabels"] = map[string]any{
		"kubernetes.io/metadata.name": params.GatewayNamespace,
	}
	peer["namespaceSelector"] = nsSelector
	peer["podSelector"] = map[string]any{
		"matchLabels": map[string]any{
			"gateway.networking.k8s.io/gateway-name": params.GatewayName,
		},
	}
	podSelector, found, err := unstructured.NestedMap(r.Object, "spec", "podSelector")
	if err != nil {
		return fmt.Errorf("read maas-api gateway NetworkPolicy podSelector: %w", err)
	}
	if !found {
		return errors.New("maas-api gateway NetworkPolicy podSelector is missing")
	}
	matchLabels, ok := podSelector["matchLabels"].(map[string]any)
	if !ok {
		matchLabels = map[string]any{}
	}
	matchLabels[LabelTenantInstance] = MaaSAPIDeploymentName(params.TenantIdentifier)
	podSelector["matchLabels"] = matchLabels
	if err := unstructured.SetNestedMap(r.Object, podSelector, "spec", "podSelector"); err != nil {
		return fmt.Errorf("set maas-api gateway NetworkPolicy podSelector: %w", err)
	}
	from[0] = peer
	rule["from"] = from
	ingress[0] = rule
	return unstructured.SetNestedSlice(r.Object, ingress, "spec", "ingress")
}

func patchMaaSAPIDeploymentNSNetworkPolicy(r *unstructured.Unstructured, params PlatformParams) error {
	ingress, found, err := unstructured.NestedSlice(r.Object, "spec", "ingress")
	if err != nil {
		return fmt.Errorf("read maas-api deployment-namespace NetworkPolicy ingress: %w", err)
	}
	if !found || len(ingress) == 0 {
		return errors.New("maas-api deployment-namespace NetworkPolicy ingress is empty")
	}
	if params.ControllerNamespace == "" {
		return errors.New("controller namespace is required for maas-api deployment-namespace ingress policy")
	}
	ingress = []any{map[string]any{
		"from": []any{
			maasAPIDeploymentNamespacePeer(params.ControllerNamespace, "control-plane", "maas-controller"),
			maasAPIDeploymentNamespacePeerIn(params.ControllerNamespace, "deployment", maasAPIDashboardDeploymentLabelValues),
			maasAPIDeploymentNamespacePeer(params.ControllerNamespace, "maas-api-e2e-probe", "true"),
		},
		"ports": []any{map[string]any{
			"protocol": "TCP",
			"port":     int64(8443),
		}},
	}}
	return unstructured.SetNestedSlice(r.Object, ingress, "spec", "ingress")
}

func maasAPIDeploymentNamespacePeer(controllerNamespace, labelKey, labelValue string) map[string]any {
	return map[string]any{
		"namespaceSelector": map[string]any{
			"matchLabels": map[string]any{
				"kubernetes.io/metadata.name": controllerNamespace,
			},
		},
		"podSelector": map[string]any{
			"matchLabels": map[string]any{
				labelKey: labelValue,
			},
		},
	}
}

func maasAPIDeploymentNamespacePeerIn(controllerNamespace, labelKey string, labelValues []string) map[string]any {
	values := make([]any, len(labelValues))
	for i, v := range labelValues {
		values[i] = v
	}
	return map[string]any{
		"namespaceSelector": map[string]any{
			"matchLabels": map[string]any{
				"kubernetes.io/metadata.name": controllerNamespace,
			},
		},
		"podSelector": map[string]any{
			"matchExpressions": []any{
				map[string]any{
					"key":      labelKey,
					"operator": "In",
					"values":   values,
				},
			},
		},
	}
}

// patchMaaSAPIMonitoringNetworkPolicy points the Perses ingress rule at the
// configured monitoring namespace instead of a kustomize-time default.
func patchMaaSAPIMonitoringNetworkPolicy(r *unstructured.Unstructured, params PlatformParams) error {
	ingress, found, err := unstructured.NestedSlice(r.Object, "spec", "ingress")
	if err != nil {
		return fmt.Errorf("read maas-api monitoring NetworkPolicy ingress: %w", err)
	}
	if !found || len(ingress) == 0 {
		return errors.New("maas-api monitoring NetworkPolicy ingress is missing")
	}
	if params.MonitoringNamespace == "" {
		return nil
	}

	patched := false
	for ruleIndex, ruleValue := range ingress {
		rule, ok := ruleValue.(map[string]any)
		if !ok {
			return fmt.Errorf("maas-api monitoring NetworkPolicy ingress[%d] is not an object", ruleIndex)
		}
		ports, _, err := unstructured.NestedSlice(rule, "ports")
		if err != nil {
			return fmt.Errorf("read maas-api monitoring NetworkPolicy ingress[%d] ports: %w", ruleIndex, err)
		}
		allowsHTTPS := false
		for _, portValue := range ports {
			port, ok := portValue.(map[string]any)
			if !ok {
				continue
			}
			protocol, _, _ := unstructured.NestedString(port, "protocol")
			portNumber, _, _ := unstructured.NestedInt64(port, "port")
			if (protocol == "" || protocol == "TCP") && portNumber == 8443 {
				allowsHTTPS = true
				break
			}
		}
		if !allowsHTTPS {
			continue
		}
		from, found, err := unstructured.NestedSlice(rule, "from")
		if err != nil {
			return fmt.Errorf("read maas-api monitoring NetworkPolicy ingress[%d] from: %w", ruleIndex, err)
		}
		if !found || len(from) == 0 {
			return fmt.Errorf("maas-api monitoring NetworkPolicy ingress[%d] has no peers", ruleIndex)
		}
		patchedPeer := false
		for peerIndex, peerValue := range from {
			peer, ok := peerValue.(map[string]any)
			if !ok {
				return fmt.Errorf("maas-api monitoring NetworkPolicy ingress[%d] peer[%d] is not an object", ruleIndex, peerIndex)
			}
			managedBy, _, _ := unstructured.NestedString(peer, "podSelector", "matchLabels", "app.kubernetes.io/managed-by")
			if managedBy != "perses-operator" {
				continue
			}
			if err := unstructured.SetNestedField(peer, params.MonitoringNamespace,
				"namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); err != nil {
				return fmt.Errorf("write maas-api monitoring NetworkPolicy ingress[%d] peer[%d] namespace: %w", ruleIndex, peerIndex, err)
			}
			from[peerIndex] = peer
			patchedPeer = true
		}
		if !patchedPeer {
			continue
		}
		rule["from"] = from
		ingress[ruleIndex] = rule
		patched = true
	}
	if !patched {
		return errors.New("maas-api monitoring NetworkPolicy is missing the Perses HTTPS rule")
	}
	return unstructured.SetNestedSlice(r.Object, ingress, "spec", "ingress")
}

// patchMaaSAPIEgressRestrictNetworkPolicy applies maasconfig egress overrides to
// maas-api-egress-restrict. Default: DNS + API + allow-all. networkPolicyEgressRules
// on Config replaces the default block; networkPolicyAdditionalEgressRules appends.
func patchMaaSAPIEgressRestrictNetworkPolicy(r *unstructured.Unstructured, params PlatformParams) error {
	egress, found, err := unstructured.NestedSlice(r.Object, "spec", "egress")
	if err != nil {
		return fmt.Errorf("read maas-api egress NP egress rules: %w", err)
	}
	if !found {
		return errors.New("maas-api egress NP missing egress rules")
	}

	restrictiveBase := len(params.MaaSAPIEgressRules) > 0

	switch {
	case restrictiveBase:
		if err := validateRestrictedEgressRules(params.MaaSAPIEgressRules); err != nil {
			return fmt.Errorf("validate custom maas-api egress rules: %w", err)
		}
		egress, err = networkPolicyEgressRulesToUnstructured(params.MaaSAPIEgressRules)
		if err != nil {
			return fmt.Errorf("convert custom maas-api egress rules: %w", err)
		}
	case params.MaaSAPIPreserveEgressOnUpgrade:
		egress = params.MaaSAPIPreservedEgressRules
	default:
		egress = removeAllowAllEgressRules(egress)
		egress = append(egress, map[string]any{})
	}

	if len(params.MaaSAPIAdditionalEgressRules) > 0 {
		if restrictiveBase || params.MaaSAPIPreserveEgressOnUpgrade {
			if err := validateRestrictedEgressRules(params.MaaSAPIAdditionalEgressRules); err != nil {
				return fmt.Errorf("validate additional maas-api egress rules: %w", err)
			}
		}
		additional, err := networkPolicyEgressRulesToUnstructured(params.MaaSAPIAdditionalEgressRules)
		if err != nil {
			return fmt.Errorf("convert additional maas-api egress rules: %w", err)
		}
		egress = append(egress, additional...)
	}

	if params.MaaSAPILokiEgressRule != nil {
		lokiRules, err := networkPolicyEgressRulesToUnstructured([]netwv1.NetworkPolicyEgressRule{*params.MaaSAPILokiEgressRule})
		if err != nil {
			return fmt.Errorf("convert maas-api Loki egress rule: %w", err)
		}
		for _, rule := range lokiRules {
			if !egressRuleInList(rule, egress) {
				egress = append(egress, rule)
			}
		}
	}

	return unstructured.SetNestedSlice(r.Object, egress, "spec", "egress")
}

func networkPolicyDeclaresEgress(np *unstructured.Unstructured) bool {
	policyTypes, found, err := unstructured.NestedStringSlice(np.Object, "spec", "policyTypes")
	if err != nil || !found {
		return false
	}
	return slices.Contains(policyTypes, "Egress")
}

func renderedMaaSAPIEgressBaseline(rendered []unstructured.Unstructured) ([]any, error) {
	for i := range rendered {
		if rendered[i].GroupVersionKind() != GVKNetworkPolicy || rendered[i].GetName() != baseMaaSAPIEgressRestrictNetworkPolicyName {
			continue
		}
		egress, found, err := unstructured.NestedSlice(rendered[i].Object, "spec", "egress")
		if err != nil {
			return nil, err
		}
		if !found {
			return []any{}, nil
		}
		return removeAllowAllEgressRules(egress), nil
	}
	return []any{}, nil
}

// composePreservedMaaSAPIEgressRules builds a stable pre-configuration baseline from
// the live operand policy. Rules matching networkPolicyAdditionalEgressRules are
// excluded here and re-applied during patch to avoid duplicates on reconcile.
func composePreservedMaaSAPIEgressRules(liveEgress []any, baseline []any, additional []netwv1.NetworkPolicyEgressRule) []any {
	additionalUnstructured, err := networkPolicyEgressRulesToUnstructured(additional)
	if err != nil {
		return liveEgress
	}

	liveWithoutAdditional := removeMatchingEgressRules(liveEgress, additionalUnstructured)
	preserved := make([]any, 0, len(baseline)+len(liveWithoutAdditional))
	for _, rule := range baseline {
		if !egressRuleInList(rule, preserved) {
			preserved = append(preserved, rule)
		}
	}
	for _, rule := range liveWithoutAdditional {
		if egressRuleInList(rule, baseline) || egressRuleInList(rule, additionalUnstructured) {
			continue
		}
		if !egressRuleInList(rule, preserved) {
			preserved = append(preserved, rule)
		}
	}
	return preserved
}

func removeMatchingEgressRules(egress []any, rulesToRemove []any) []any {
	if len(rulesToRemove) == 0 {
		return egress
	}
	filtered := make([]any, 0, len(egress))
	for _, ruleRaw := range egress {
		if egressRuleInList(ruleRaw, rulesToRemove) {
			continue
		}
		filtered = append(filtered, ruleRaw)
	}
	return filtered
}

func egressRuleInList(rule any, rules []any) bool {
	for _, candidate := range rules {
		if egressRulesEqual(rule, candidate) {
			return true
		}
	}
	return false
}

func egressRulesEqual(a, b any) bool {
	aJSON, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bJSON, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(aJSON) == string(bJSON)
}

func hasAllowAllEgressRule(egress []any) bool {
	for _, ruleRaw := range egress {
		rule, ok := ruleRaw.(map[string]any)
		if ok && len(rule) == 0 {
			return true
		}
	}
	return false
}

func removeAllowAllEgressRules(egress []any) []any {
	filtered := make([]any, 0, len(egress))
	for _, ruleRaw := range egress {
		rule, ok := ruleRaw.(map[string]any)
		if !ok {
			filtered = append(filtered, ruleRaw)
			continue
		}
		if len(rule) == 0 {
			continue
		}
		filtered = append(filtered, ruleRaw)
	}
	return filtered
}

// validateRestrictedEgressRules enforces ODH-ADR-Operator-0016 restricted egress:
// each rule must specify both destinations and ports, except the documented
// Kubernetes API port-only rule (TCP 443 and 6443 with no to peers).
func validateRestrictedEgressRules(rules []netwv1.NetworkPolicyEgressRule) error {
	for i, rule := range rules {
		if isKubernetesAPIPortOnlyEgressRule(rule) {
			continue
		}
		if len(rule.To) == 0 {
			return fmt.Errorf("egress rule %d: restricted rules require at least one destination (to)", i)
		}
		if len(rule.Ports) == 0 {
			return fmt.Errorf("egress rule %d: restricted rules require at least one port", i)
		}
	}
	return nil
}

func isKubernetesAPIPortOnlyEgressRule(rule netwv1.NetworkPolicyEgressRule) bool {
	if len(rule.To) > 0 {
		return false
	}
	if len(rule.Ports) != 2 {
		return false
	}
	has443, has6443 := false, false
	for _, p := range rule.Ports {
		if p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP {
			return false
		}
		if p.Port == nil {
			return false
		}
		switch p.Port.IntValue() {
		case 443:
			has443 = true
		case 6443:
			has6443 = true
		default:
			return false
		}
	}
	return has443 && has6443
}

func networkPolicyEgressRulesToUnstructured(rules []netwv1.NetworkPolicyEgressRule) ([]any, error) {
	out := make([]any, 0, len(rules))
	for _, rule := range rules {
		data, err := json.Marshal(rule)
		if err != nil {
			return nil, err
		}
		var converted map[string]any
		if err := json.Unmarshal(data, &converted); err != nil {
			return nil, err
		}
		out = append(out, converted)
	}
	return out, nil
}

// patchMaaSAPIServingCert remaps the Certificate's secretName and dnsNames to use
// the actual infra namespace (replacing the kustomize overlay's hardcoded "opendatahub"
// placeholder). This makes the controller self-sufficient for TLS — no dependency on
// the Helm chart hook to create the cert in the correct namespace.
func patchMaaSAPIServingCert(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	tenantID := params.TenantIdentifier
	certName := MaaSAPIServingCertName(tenantID)
	r.SetName(certName)

	secretName := certName
	if err := unstructured.SetNestedField(r.Object, secretName, "spec", "secretName"); err != nil {
		return fmt.Errorf("patch Certificate secretName: %w", err)
	}

	serviceName := MaaSAPIServiceName(tenantID)
	newDNSNames := []any{
		fmt.Sprintf("%s.%s.svc", serviceName, params.AppNamespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, params.AppNamespace),
	}
	if err := unstructured.SetNestedSlice(r.Object, newDNSNames, "spec", "dnsNames"); err != nil {
		return fmt.Errorf("patch Certificate dnsNames: %w", err)
	}

	log.V(4).Info("Patched maas-api serving Certificate",
		"name", certName, "secretName", secretName,
		"dnsNames", newDNSNames, "namespace", params.AppNamespace)
	return nil
}

func patchMaaSAPIDeployment(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	if params.MaaSAPIReplicas != nil {
		if err := unstructured.SetNestedField(r.Object, int64(*params.MaaSAPIReplicas), "spec", "replicas"); err != nil {
			return fmt.Errorf("patch maas-api replicas: %w", err)
		}
		log.V(4).Info("Patching maas-api replicas", "replicas", *params.MaaSAPIReplicas)
	}

	log.V(4).Info("Patching maas-api image", "image", params.MaaSAPIImage)
	if err := setContainerImage(r, "maas-api", params.MaaSAPIImage); err != nil {
		return fmt.Errorf("patch maas-api image: %w", err)
	}
	if err := setOrAddEnvVar(r, "maas-api", "GATEWAY_NAMESPACE", params.GatewayNamespace); err != nil {
		return fmt.Errorf("patch GATEWAY_NAMESPACE: %w", err)
	}
	if err := setOrAddEnvVar(r, "maas-api", "GATEWAY_NAME", params.GatewayName); err != nil {
		return fmt.Errorf("patch GATEWAY_NAME: %w", err)
	}
	if err := setOrAddEnvVar(r, "maas-api", "MAAS_SUBSCRIPTION_NAMESPACE", params.SubscriptionNamespace); err != nil {
		return fmt.Errorf("patch MAAS_SUBSCRIPTION_NAMESPACE: %w", err)
	}
	if err := setOrAddEnvVar(r, "maas-api", "API_KEY_MAX_EXPIRATION_DAYS", params.APIKeyMaxExpirationDays); err != nil {
		return fmt.Errorf("patch API_KEY_MAX_EXPIRATION_DAYS: %w", err)
	}
	deletionRetentionDays := firstNonEmpty(params.APIKeyDeletionRetentionDays, DefaultAPIKeyDeletionRetentionDays)
	if err := setOrAddEnvVar(r, "maas-api", "API_KEY_DELETION_RETENTION_DAYS", deletionRetentionDays); err != nil {
		return fmt.Errorf("patch API_KEY_DELETION_RETENTION_DAYS: %w", err)
	}
	// LOKI_READ_ENDPOINT enables the read-only Loki proxy; an empty value
	// disables it. The base manifest never sets it, so leaving it out of the
	// render (and the SSA apply config) removes any previously applied value.
	if params.LokiReadEndpoint != "" {
		if err := setOrAddEnvVar(r, "maas-api", "LOKI_READ_ENDPOINT", params.LokiReadEndpoint); err != nil {
			return fmt.Errorf("patch LOKI_READ_ENDPOINT: %w", err)
		}
		// The token is referenced via secretKeyRef rather than copied into the
		// Deployment spec, so the value stays out of the manifest and rotations
		// only need a pod restart. Omitted when the Secret has no token key;
		// the SSA apply then removes any previously applied reference.
		if params.LokiReadTokenFromSecret {
			if err := setOrAddEnvVarFromSecret(r, "maas-api", "LOKI_READ_TOKEN", LokiReadSecretName, LokiReadTokenSecretKey); err != nil {
				return fmt.Errorf("patch LOKI_READ_TOKEN: %w", err)
			}
		}
		if params.LokiReadUseServiceAccountToken {
			if err := setOrAddEnvVar(r, "maas-api", "LOKI_READ_USE_SERVICE_ACCOUNT_TOKEN", "true"); err != nil {
				return fmt.Errorf("patch LOKI_READ_USE_SERVICE_ACCOUNT_TOKEN: %w", err)
			}
		}
		// Always set this value when the proxy is enabled: an empty value must
		// override maas-api's application-tenant default for custom endpoints.
		if err := setOrAddEnvVar(r, "maas-api", "LOKI_READ_SCOPE_ORG_ID", params.LokiReadScopeOrgID); err != nil {
			return fmt.Errorf("patch LOKI_READ_SCOPE_ORG_ID: %w", err)
		}
		// The CA bundle follows the same secretKeyRef pattern. Omitted when the
		// Secret has no CA key; the SSA apply then removes any previously applied
		// reference and maas-api uses the system trust pool alone.
		if params.LokiReadCAFromSecret {
			if err := setOrAddEnvVarFromSecret(r, "maas-api", "LOKI_READ_CA", LokiReadSecretName, LokiReadCASecretKey); err != nil {
				return fmt.Errorf("patch LOKI_READ_CA: %w", err)
			}
		}
		log.V(4).Info("Patched maas-api LOKI_READ_ENDPOINT")
	}
	if params.MaaSAPIResources != nil {
		if err := setContainerResources(r, "maas-api", params.MaaSAPIResources); err != nil {
			return fmt.Errorf("patch maas-api resources: %w", err)
		}
		log.V(4).Info("Patching maas-api resources")
	}

	// Set TENANT_NAME environment variable for per-tenant maas-api instances.
	// This value is used by maas-api for database queries (WHERE tenant = $TENANT_NAME)
	// and for validating the X-MaaS-Tenant header from Authorino.
	// Value: "models-as-a-service" for default tenant, tenant name (e.g., "redteam") for AITenant-managed tenants.
	// Note: TenantIdentifier is "" for default tenant (used for resource naming),
	// but TENANT_NAME must be "models-as-a-service" for DB consistency.
	tenantName := params.TenantIdentifier
	if tenantName == "" {
		// Default tenant: resource names use empty string (e.g., "maas-api"),
		// but TENANT_NAME must match DB default and AuthPolicy header value
		tenantName = "models-as-a-service"
	}
	if err := setOrAddEnvVar(r, "maas-api", "TENANT_NAME", tenantName); err != nil {
		return fmt.Errorf("patch TENANT_NAME: %w", err)
	}

	// Add tenant-instance label to pod template for unique Service selector matching.
	// This ensures each tenant's Service only routes to its own pods.
	// Use deployment name as the label value since it's already unique per tenant.
	deploymentName := MaaSAPIDeploymentName(params.TenantIdentifier)
	if err := addPodTemplateLabel(r, "maas.opendatahub.io/tenant-instance", deploymentName); err != nil {
		return fmt.Errorf("patch tenant-instance label: %w", err)
	}

	return nil
}

func patchMaaSAPIService(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	// Add tenant-instance label to Service selector to ensure it only routes to its own pods.
	// This matches the label we added to the Deployment's pod template.
	deploymentName := MaaSAPIDeploymentName(params.TenantIdentifier)
	if err := addServiceSelectorLabel(r, "maas.opendatahub.io/tenant-instance", deploymentName); err != nil {
		return fmt.Errorf("patch tenant-instance selector: %w", err)
	}
	return nil
}

func patchPayloadProcessingDeployment(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)
	deploymentName := PayloadProcessingDeploymentName(params.TenantIdentifier)

	// When autoscaling is enabled, remove spec.replicas so the HPA has sole ownership.
	// SSA would otherwise reset the HPA-selected count on every reconciliation.
	// When autoscaling is disabled, apply the annotation override normally.
	if params.PayloadProcessingAutoscaling {
		unstructured.RemoveNestedField(r.Object, "spec", "replicas")
		log.V(4).Info("Removed spec.replicas from payload-processing (HPA manages replicas)", "deployment", deploymentName)
	} else if params.PayloadProcessingReplicas != nil {
		if err := unstructured.SetNestedField(r.Object, int64(*params.PayloadProcessingReplicas), "spec", "replicas"); err != nil {
			return fmt.Errorf("patch payload-processing replicas: %w", err)
		}
		log.V(4).Info("Patching payload-processing replicas", "deployment", deploymentName, "replicas", *params.PayloadProcessingReplicas)
	}

	log.V(4).Info("Patching payload-processing image", "deployment", deploymentName, "image", params.PayloadProcessingImage)
	if err := setContainerImage(r, "payload-processing", params.PayloadProcessingImage); err != nil {
		return fmt.Errorf("patch payload-processing image: %w", err)
	}
	if err := setIPPTenantEnv(r, PayloadProcessingName, params); err != nil {
		return err
	}
	if err := addPodTemplateLabel(r, LabelTenantInstance, deploymentName); err != nil {
		return fmt.Errorf("patch tenant-instance label: %w", err)
	}
	if err := patchIPPDeploymentSelector(r, params.TenantIdentifier, PayloadProcessingName, deploymentName); err != nil {
		return fmt.Errorf("patch deployment selector: %w", err)
	}
	if err := patchDeploymentServiceAccountName(r, PayloadProcessingServiceAccountName(params.TenantIdentifier)); err != nil {
		return fmt.Errorf("patch serviceAccountName: %w", err)
	}
	if err := patchConfigMapVolumeRef(r, "plugins-config-volume", PayloadProcessingPluginsConfigMapForTenant(params.TenantIdentifier)); err != nil {
		return fmt.Errorf("patch plugins ConfigMap volume: %w", err)
	}
	if err := patchPayloadProcessingTracing(log, r, params); err != nil {
		return fmt.Errorf("patch payload-processing tracing: %w", err)
	}
	if params.PayloadProcessingResources != nil {
		if err := setContainerResources(r, "payload-processing", params.PayloadProcessingResources); err != nil {
			return fmt.Errorf("patch payload-processing resources: %w", err)
		}
		log.V(4).Info("Patched payload-processing resources", "deployment", deploymentName)
	}
	return nil
}

func patchPreProcessingDeployment(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)
	deploymentName := PayloadPreProcessingDeploymentName(params.TenantIdentifier)

	// When autoscaling is enabled, remove spec.replicas so the HPA has sole ownership.
	// SSA would otherwise reset the HPA-selected count on every reconciliation.
	if params.PayloadPreProcessingAutoscaling {
		unstructured.RemoveNestedField(r.Object, "spec", "replicas")
		log.V(4).Info("Removed spec.replicas from payload-pre-processing (HPA manages replicas)", "deployment", deploymentName)
	} else if params.PayloadPreProcessingReplicas != nil {
		if err := unstructured.SetNestedField(r.Object, int64(*params.PayloadPreProcessingReplicas), "spec", "replicas"); err != nil {
			return fmt.Errorf("patch payload-pre-processing replicas: %w", err)
		}
		log.V(4).Info("Patching payload-pre-processing replicas", "deployment", deploymentName, "replicas", *params.PayloadPreProcessingReplicas)
	}

	if params.PayloadProcessingImage != "" {
		if err := setContainerImage(r, PayloadPreProcessingName, params.PayloadProcessingImage); err != nil {
			return fmt.Errorf("patch payload-pre-processing image: %w", err)
		}
	}
	if err := setIPPTenantEnv(r, PayloadPreProcessingName, params); err != nil {
		return err
	}
	if err := addPodTemplateLabel(r, LabelTenantInstance, deploymentName); err != nil {
		return fmt.Errorf("patch tenant-instance label: %w", err)
	}
	if err := patchIPPDeploymentSelector(r, params.TenantIdentifier, PayloadPreProcessingName, deploymentName); err != nil {
		return fmt.Errorf("patch deployment selector: %w", err)
	}
	if err := patchDeploymentServiceAccountName(r, PayloadProcessingServiceAccountName(params.TenantIdentifier)); err != nil {
		return fmt.Errorf("patch serviceAccountName: %w", err)
	}
	if err := patchConfigMapVolumeRef(r, "plugins-config-volume", PayloadProcessingPluginsConfigMapForTenant(params.TenantIdentifier)); err != nil {
		return fmt.Errorf("patch plugins ConfigMap volume: %w", err)
	}
	if params.PayloadPreProcessingResources != nil {
		if err := setContainerResources(r, PayloadPreProcessingName, params.PayloadPreProcessingResources); err != nil {
			return fmt.Errorf("patch payload-pre-processing resources: %w", err)
		}
		log.V(4).Info("Patched payload-pre-processing resources", "deployment", deploymentName)
	}
	return nil
}

// setIPPTenantEnv scopes an IPP container to its tenant's Gateway and namespace.
// Both IPP Deployments run the same binary, which falls back to
// maas-default-gateway without GATEWAY_NAME and runs its cluster-wide
// ExternalModel and ExternalProvider controllers unless
// DISABLE_EXTERNAL_MODEL_CONTROLLER=true. ExternalModels on IPP are
// default-tenant only, so every other tenant's IPP disables them.
func setIPPTenantEnv(r *unstructured.Unstructured, containerName string, params PlatformParams) error {
	if err := setOrAddEnvVar(r, containerName, "GATEWAY_NAMESPACE", params.GatewayNamespace); err != nil {
		return fmt.Errorf("patch GATEWAY_NAMESPACE: %w", err)
	}
	if err := setOrAddEnvVar(r, containerName, "GATEWAY_NAME", params.GatewayName); err != nil {
		return fmt.Errorf("patch GATEWAY_NAME: %w", err)
	}
	if err := setOrAddEnvVar(r, containerName, "TENANT_NAMESPACE", params.SubscriptionNamespace); err != nil {
		return fmt.Errorf("patch TENANT_NAMESPACE: %w", err)
	}
	if params.TenantIdentifier != "" {
		if err := setOrAddEnvVar(r, containerName, "DISABLE_EXTERNAL_MODEL_CONTROLLER", "true"); err != nil {
			return fmt.Errorf("patch DISABLE_EXTERNAL_MODEL_CONTROLLER: %w", err)
		}
	}
	return nil
}

// patchIPPDeploymentSelector sets the Deployment pod selector for per-tenant IPP stacks.
// Default-tenant Deployments are left unchanged because spec.selector is immutable on
// upgrade; pod-template and Service selectors carry tenant-instance instead (same
// pattern as per-tenant maas-api). Suffixed tenant Deployments are created fresh with
// both labels in the selector.
func patchIPPDeploymentSelector(r *unstructured.Unstructured, tenantID, appLabel, deploymentName string) error {
	if tenantID == "" {
		// Never mutate default Deployment spec.selector: it is immutable and may
		// already be {app} or {app, tenant-instance} depending on release history.
		return nil
	}
	return setDeploymentSelectorMatchLabels(r, map[string]string{
		"app":               appLabel,
		LabelTenantInstance: deploymentName,
	})
}

func patchPayloadProcessingService(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)
	deploymentName := PayloadProcessingDeploymentName(params.TenantIdentifier)
	if err := setServiceSelectorMatchLabels(r, map[string]string{
		"app":               PayloadProcessingName,
		LabelTenantInstance: deploymentName,
	}); err != nil {
		return fmt.Errorf("patch payload-processing service selector: %w", err)
	}
	log.V(4).Info("Configured payload-processing Service selector", "deployment", deploymentName)
	return nil
}

func patchPayloadPreProcessingService(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)
	deploymentName := PayloadPreProcessingDeploymentName(params.TenantIdentifier)
	if err := setServiceSelectorMatchLabels(r, map[string]string{
		"app":               PayloadPreProcessingName,
		LabelTenantInstance: deploymentName,
	}); err != nil {
		return fmt.Errorf("patch payload-pre-processing service selector: %w", err)
	}
	log.V(4).Info("Configured payload-pre-processing Service selector", "deployment", deploymentName)
	return nil
}

func patchCleanupCronJobImage(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	log.V(4).Info("Patching cleanup CronJob image", "image", params.MaaSAPIKeyCleanupImage)
	if err := setCronJobContainerImage(r, "cleanup", params.MaaSAPIKeyCleanupImage); err != nil {
		return fmt.Errorf("patch cleanup CronJob image: %w", err)
	}

	// The job calls https://${MAAS_API_SERVICE}.${NAMESPACE}.svc (see the TLS overlay's
	// cronjob-cleanup-patch.yaml), the name on the tenant's serving certificate. NAMESPACE
	// comes from the pod, which runs next to the Service.
	tenantServiceName := MaaSAPIServiceName(params.TenantIdentifier)
	if err := setOrAddEnvVarAt(r, cronJobContainersPath, "cleanup", "MAAS_API_SERVICE", tenantServiceName); err != nil {
		return fmt.Errorf("patch cleanup CronJob MAAS_API_SERVICE: %w", err)
	}
	log.V(4).Info("Patched cleanup CronJob target Service", "service", tenantServiceName)
	return nil
}

func patchHTTPRoute(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	log.V(4).Info("Patching HTTPRoute parentRefs", "namespace", params.GatewayNamespace, "name", params.GatewayName)
	parentRefs, found, err := unstructured.NestedSlice(r.Object, "spec", "parentRefs")
	if err != nil {
		return fmt.Errorf("read HTTPRoute parentRefs: %w", err)
	}
	if !found || len(parentRefs) == 0 {
		return errors.New("HTTPRoute parentRefs not found")
	}
	ref, ok := parentRefs[0].(map[string]any)
	if !ok {
		return errors.New("HTTPRoute parentRefs[0] is not an object")
	}
	ref["namespace"] = params.GatewayNamespace
	ref["name"] = params.GatewayName
	parentRefs[0] = ref
	if err := unstructured.SetNestedSlice(r.Object, parentRefs, "spec", "parentRefs"); err != nil {
		return fmt.Errorf("write HTTPRoute parentRefs: %w", err)
	}

	// Patch backendRefs to point to the per-tenant maas-api Service.
	// The HTTPRoute has multiple rules (for /v1/models and /maas-api paths),
	// and each rule has backendRefs that need to be updated.
	tenantServiceName := MaaSAPIServiceName(params.TenantIdentifier)
	rules, found, err := unstructured.NestedSlice(r.Object, "spec", "rules")
	if err != nil {
		return fmt.Errorf("read HTTPRoute rules: %w", err)
	}
	if !found {
		return errors.New("HTTPRoute rules not found")
	}

	for i, ruleRaw := range rules {
		rule, ok := ruleRaw.(map[string]any)
		if !ok {
			return fmt.Errorf("HTTPRoute rule[%d] is not an object", i)
		}
		backendRefs, found, err := unstructured.NestedSlice(rule, "backendRefs")
		if err != nil {
			return fmt.Errorf("read HTTPRoute rule[%d] backendRefs: %w", i, err)
		}
		if !found {
			return fmt.Errorf("HTTPRoute rule[%d] has no backendRefs", i)
		}
		rewritten := false
		for j, backendRefRaw := range backendRefs {
			backendRef, ok := backendRefRaw.(map[string]any)
			if !ok {
				return fmt.Errorf("HTTPRoute rule[%d] backendRef[%d] is not an object", i, j)
			}
			// Update the Service name to the per-tenant Service
			if name, exists := backendRef["name"]; exists && name == "maas-api" {
				backendRef["name"] = tenantServiceName
				backendRefs[j] = backendRef
				rewritten = true
			}
		}
		if !rewritten {
			return fmt.Errorf("HTTPRoute rule[%d] has no \"maas-api\" backendRef to rewrite", i)
		}
		if err := unstructured.SetNestedSlice(rule, backendRefs, "backendRefs"); err != nil {
			return fmt.Errorf("write HTTPRoute rule[%d] backendRefs: %w", i, err)
		}
		rules[i] = rule
	}

	if err := unstructured.SetNestedSlice(r.Object, rules, "spec", "rules"); err != nil {
		return fmt.Errorf("write HTTPRoute rules: %w", err)
	}

	log.V(4).Info("Patched HTTPRoute backendRefs", "service", tenantServiceName)
	return nil
}

func patchMaaSAPIDestinationRule(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)
	host, found, err := unstructured.NestedString(r.Object, "spec", "host")
	if err != nil {
		return fmt.Errorf("read maas-api DestinationRule host: %w", err)
	}
	if !found {
		return errors.New("maas-api DestinationRule host not found")
	}
	if host != "" {
		newHost := fmt.Sprintf("%s.%s.svc.cluster.local", MaaSAPIServiceName(params.TenantIdentifier), params.AppNamespace)
		log.V(4).Info("Patching maas-api DestinationRule host", "old", host, "new", newHost)
		if err := unstructured.SetNestedField(r.Object, newHost, "spec", "host"); err != nil {
			return fmt.Errorf("write maas-api DestinationRule host: %w", err)
		}
	}
	return nil
}

func patchPayloadDestinationRule(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	name := r.GetName()
	r.SetNamespace(params.GatewayNamespace)
	newHost := fmt.Sprintf("%s.%s.svc.cluster.local", name, params.GatewayNamespace)
	host, found, err := unstructured.NestedString(r.Object, "spec", "host")
	if err != nil {
		return fmt.Errorf("read %s DestinationRule host: %w", name, err)
	}
	if found && host != newHost {
		log.V(4).Info("Patching payload DestinationRule host", "name", name, "old", host, "new", newHost)
		if err := unstructured.SetNestedField(r.Object, newHost, "spec", "host"); err != nil {
			return fmt.Errorf("write %s DestinationRule host: %w", name, err)
		}
	}
	return nil
}

const rhclWasmFilterName = "envoy.filters.http.wasm"
const routerFilterName = "envoy.filters.http.router"

func payloadProcessingOTLPEndpoint(monitoringNamespace string) string {
	if monitoringNamespace == "" {
		return ""
	}
	return fmt.Sprintf("http://%s.%s.svc:%d", DefaultOTLPCollectorService, monitoringNamespace, DefaultOTLPCollectorPort)
}

func patchPayloadProcessingTracing(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	if params.MonitoringNamespace == "" {
		log.V(4).Info("Monitoring disabled; leaving payload-processing tracing off")
		return setContainerArg(r, "payload-processing", "--tracing=false")
	}

	if err := setContainerArg(r, "payload-processing", "--tracing=true"); err != nil {
		return fmt.Errorf("set --tracing=true: %w", err)
	}

	endpoint := payloadProcessingOTLPEndpoint(params.MonitoringNamespace)
	log.V(4).Info("Patching payload-processing OTLP endpoint", "endpoint", endpoint)
	for _, envName := range []string{
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_TRACES_SAMPLER",
		"OTEL_TRACES_SAMPLER_ARG",
	} {
		value := endpoint
		switch envName {
		case "OTEL_TRACES_SAMPLER":
			value = DefaultOTELTracesSampler
		case "OTEL_TRACES_SAMPLER_ARG":
			value = DefaultOTELTracesSamplerArg
		}
		if err := setOrAddEnvVar(r, "payload-processing", envName, value); err != nil {
			return fmt.Errorf("patch %s: %w", envName, err)
		}
	}
	return nil
}

func nestedPortNumber(v any) (int64, bool) {
	switch p := v.(type) {
	case int64:
		return p, true
	case int:
		return int64(p), true
	case int32:
		return int64(p), true
	case float64:
		if p != float64(int64(p)) {
			return 0, false
		}
		return int64(p), true
	case json.Number:
		n, err := p.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

func otlpCollectorPeerMatchLabels() map[string]any {
	return map[string]any{
		DefaultOTLPCollectorPodLabelKey:       DefaultOTLPCollectorService,
		DefaultOTLPCollectorComponentLabelKey: DefaultOTLPCollectorComponentLabelValue,
	}
}

func patchNetworkPolicyOTLPEgress(r *unstructured.Unstructured, monitoringNamespace string) error {
	if monitoringNamespace == "" {
		return nil
	}
	egress, found, err := unstructured.NestedSlice(r.Object, "spec", "egress")
	if err != nil {
		return fmt.Errorf("read NetworkPolicy egress: %w", err)
	}
	if !found {
		return errors.New("NetworkPolicy egress rules not found")
	}
	for i, ruleRaw := range egress {
		rule, ok := ruleRaw.(map[string]any)
		if !ok {
			continue
		}
		ports, _ := rule["ports"].([]any)
		hasOTLPPort := false
		for _, portRaw := range ports {
			port, ok := portRaw.(map[string]any)
			if !ok {
				continue
			}
			if p, ok := nestedPortNumber(port["port"]); ok && p == int64(DefaultOTLPCollectorPort) {
				hasOTLPPort = true
				break
			}
		}
		if !hasOTLPPort {
			continue
		}
		to, ok := rule["to"].([]any)
		if !ok || len(to) == 0 {
			continue
		}
		peer, ok := to[0].(map[string]any)
		if !ok {
			continue
		}
		nsSelector, ok := peer["namespaceSelector"].(map[string]any)
		if !ok {
			nsSelector = map[string]any{}
			peer["namespaceSelector"] = nsSelector
		}
		nsSelector["matchLabels"] = map[string]any{
			"kubernetes.io/metadata.name": monitoringNamespace,
		}
		peer["podSelector"] = map[string]any{
			"matchLabels": otlpCollectorPeerMatchLabels(),
		}
		to[0] = peer
		rule["to"] = to
		egress[i] = rule
		return unstructured.SetNestedSlice(r.Object, egress, "spec", "egress")
	}
	return fmt.Errorf("NetworkPolicy missing OTLP egress rule for port %d", DefaultOTLPCollectorPort)
}

func wasmpluginAnchorName(gatewayNamespace, gatewayName string) string {
	return fmt.Sprintf("extensions.istio.io/wasmplugin/%s.kuadrant-%s", gatewayNamespace, gatewayName)
}

func grpcClusterName(service, namespace string, port int) string {
	return fmt.Sprintf("outbound|%d||%s.%s.svc.cluster.local", port, service, namespace)
}

func patchPayloadProcessingEnvoyFilter(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)

	// Ensure we patch after Kuadrant's wasm INSERT (priority 0). Without this,
	// RHCL subFilter matches on envoy.filters.http.wasm never fire — especially
	// on secondary tenant gateways whose payload-processing EF is often created
	// before Kuadrant's per-gateway EF (same priority 0 → creationTimestamp order).
	if err := unstructured.SetNestedField(r.Object, PayloadProcessingEnvoyFilterPriority, "spec", "priority"); err != nil {
		return fmt.Errorf("write EnvoyFilter priority: %w", err)
	}

	if err := unstructured.SetNestedStringMap(r.Object,
		map[string]string{"gateway.networking.k8s.io/gateway-name": params.GatewayName},
		"spec", "workloadSelector", "labels"); err != nil {
		return fmt.Errorf("write EnvoyFilter workloadSelector: %w", err)
	}
	// targetRefs and workloadSelector are mutually exclusive (Istio 1.26+). Drop any
	// leftover targetRefs from older manifests so SSA/admission never sees both.
	unstructured.RemoveNestedField(r.Object, "spec", "targetRefs")
	unstructured.RemoveNestedField(r.Object, "spec", "targetRef")

	anchorName := wasmpluginAnchorName(params.GatewayNamespace, params.GatewayName)
	beforeCluster := grpcClusterName(PayloadPreProcessingDeploymentName(params.TenantIdentifier), params.GatewayNamespace, 9004)
	afterCluster := grpcClusterName(PayloadProcessingDeploymentName(params.TenantIdentifier), params.GatewayNamespace, 9004)

	configPatches, found, err := unstructured.NestedSlice(r.Object, "spec", "configPatches")
	if err != nil {
		return fmt.Errorf("read EnvoyFilter configPatches: %w", err)
	}
	const (
		wasmFilterPatchCount     = 4 // WasmPlugin pair + RHCL 1.4 wasm pair
		routerFallbackPatchCount = 2 // router anchor when Kuadrant WASM is absent
		routeDisablePatchCount   = 11
		// Trailing REMOVE + INSERT_BEFORE that move Istio's InferencePool filter in front of
		// the router. Their anchors (Istio's fixed filter name and the router) are the same on
		// every gateway, so no mode rewrites them.
		eppReorderPatchCount = 2
	)
	if !found {
		return errors.New("EnvoyFilter configPatches not found")
	}

	routerStart := wasmFilterPatchCount
	routerEnd := wasmFilterPatchCount + routerFallbackPatchCount
	minPatchCount := routerEnd + routeDisablePatchCount + eppReorderPatchCount
	if len(configPatches) < minPatchCount {
		return fmt.Errorf("EnvoyFilter configPatches: expected at least %d entries, got %d",
			minPatchCount, len(configPatches))
	}

	if params.PayloadProcessingRouterExtProcFallback {
		// Router-only anchoring when kuadrant CRs are absent.
		// Drop wasm-anchored patches to avoid duplicate ext_proc on RHCL gateways that
		// inject envoy.filters.http.wasm without kuadrant-{gateway} CRs.
		configPatches = append(append([]any{}, configPatches[routerStart:routerEnd]...), configPatches[routerEnd:]...)
	} else {
		configPatches = append(append([]any{}, configPatches[:routerStart]...), configPatches[routerEnd:]...)
	}

	filterPatchCount := len(configPatches) - routeDisablePatchCount - eppReorderPatchCount
	routeDisablePatchBase := filterPatchCount
	routeDisablePatchEnd := routeDisablePatchBase + routeDisablePatchCount

	clusterByIndex := []string{beforeCluster, afterCluster, beforeCluster, afterCluster, beforeCluster, afterCluster}
	wasmSubFilters := []string{anchorName, anchorName, rhclWasmFilterName, rhclWasmFilterName}

	switch {
	case params.PayloadProcessingRouterExtProcFallback:
		if filterPatchCount != routerFallbackPatchCount {
			return fmt.Errorf("EnvoyFilter configPatches: expected %d router filter patches, got %d",
				routerFallbackPatchCount, filterPatchCount)
		}
		for i := 0; i < filterPatchCount; i++ {
			patch, ok := configPatches[i].(map[string]any)
			if !ok {
				return fmt.Errorf("EnvoyFilter configPatches[%d] is not an object", i)
			}

			subFilterPath := []string{"match", "listener", "filterChain", "filter", "subFilter", "name"}
			if err := unstructured.SetNestedField(patch, routerFilterName, subFilterPath...); err != nil {
				return fmt.Errorf("write configPatches[%d] subFilter.name: %w", i, err)
			}

			clusterPath := []string{"patch", "value", "typed_config", "grpc_service", "envoy_grpc", "cluster_name"}
			if err := unstructured.SetNestedField(patch, clusterByIndex[i], clusterPath...); err != nil {
				return fmt.Errorf("write configPatches[%d] grpc cluster_name: %w", i, err)
			}

			configPatches[i] = patch
		}
	case filterPatchCount == wasmFilterPatchCount:
		for i, subFilter := range wasmSubFilters {
			patch, ok := configPatches[i].(map[string]any)
			if !ok {
				return fmt.Errorf("EnvoyFilter configPatches[%d] is not an object", i)
			}

			subFilterPath := []string{"match", "listener", "filterChain", "filter", "subFilter", "name"}
			if err := unstructured.SetNestedField(patch, subFilter, subFilterPath...); err != nil {
				return fmt.Errorf("write configPatches[%d] subFilter.name: %w", i, err)
			}

			clusterPath := []string{"patch", "value", "typed_config", "grpc_service", "envoy_grpc", "cluster_name"}
			if err := unstructured.SetNestedField(patch, clusterByIndex[i], clusterPath...); err != nil {
				return fmt.Errorf("write configPatches[%d] grpc cluster_name: %w", i, err)
			}

			configPatches[i] = patch
		}
	default:
		return fmt.Errorf("EnvoyFilter configPatches: expected %d wasm or %d router filter patches, got %d",
			wasmFilterPatchCount, routerFallbackPatchCount, filterPatchCount)
	}

	if params.IPPResponseOff {
		if err := disableIPPResponseProcessing(configPatches[:filterPatchCount]); err != nil {
			return err
		}
	}

	// Route patches disable ext_proc on all non-inference maas-api routes; the EPP reorder
	// patches after them need no rewrite.
	// Route name uses Istio's Gateway API convention: <namespace>.<httproute-name>.<rule-index>.
	// Rule indices: 0=/v1/models, 1=/v1/subscriptions, 2=/v1/api-keys,
	// 3-8=public /maas-api/v1/* prefixes, 9=/maas-api/health, 10=/v1/me
	for i := routeDisablePatchBase; i < routeDisablePatchEnd; i++ {
		patch, ok := configPatches[i].(map[string]any)
		if !ok {
			return fmt.Errorf("EnvoyFilter configPatches[%d] is not an object", i)
		}
		if err := unstructured.SetNestedField(patch,
			fmt.Sprintf("%s.%s.%d", params.AppNamespace, MaaSAPIRouteName(params.TenantIdentifier), i-routeDisablePatchBase),
			"match", "routeConfiguration", "vhost", "route", "name"); err != nil {
			return fmt.Errorf("write configPatches[%d] route name: %w", i, err)
		}
	}

	if err := unstructured.SetNestedSlice(r.Object, configPatches, "spec", "configPatches"); err != nil {
		return fmt.Errorf("write EnvoyFilter configPatches: %w", err)
	}
	return nil
}

func patchPayloadProcessingClusterRoleBinding(r *unstructured.Unstructured, params PlatformParams) error {
	subjects, found, err := unstructured.NestedSlice(r.Object, "subjects")
	if err != nil {
		return fmt.Errorf("read ClusterRoleBinding subjects: %w", err)
	}
	if !found || len(subjects) == 0 {
		return errors.New("ClusterRoleBinding subjects not found")
	}
	subj, ok := subjects[0].(map[string]any)
	if !ok {
		return errors.New("ClusterRoleBinding subjects[0] is not an object")
	}
	subj["namespace"] = params.GatewayNamespace
	subj["name"] = PayloadProcessingServiceAccountName(params.TenantIdentifier)
	subjects[0] = subj
	if err := unstructured.SetNestedSlice(r.Object, subjects, "subjects"); err != nil {
		return fmt.Errorf("write ClusterRoleBinding subjects: %w", err)
	}
	return nil
}

func patchPayloadProcessingNetworkPolicy(log logr.Logger, r *unstructured.Unstructured, params PlatformParams) error {
	r.SetNamespace(params.GatewayNamespace)

	tenantInstances := []any{
		PayloadProcessingDeploymentName(params.TenantIdentifier),
		PayloadPreProcessingDeploymentName(params.TenantIdentifier),
	}
	if err := unstructured.SetNestedField(r.Object, map[string]any{
		"matchExpressions": []any{
			map[string]any{
				"key":      LabelTenantInstance,
				"operator": "In",
				"values":   tenantInstances,
			},
		},
	}, "spec", "podSelector"); err != nil {
		return fmt.Errorf("write NetworkPolicy podSelector: %w", err)
	}

	// Keep the ingress peer selector from the base manifest / ODH overlay
	// (gateway.istio.io/managed). OpenShift managed ingress rejects NetworkPolicies
	// in openshift-ingress that match on gateway.networking.k8s.io/gateway-name.
	if err := patchNetworkPolicyOTLPEgress(r, params.MonitoringNamespace); err != nil {
		return fmt.Errorf("patch OTLP egress namespace: %w", err)
	}
	log.V(4).Info("Configured payload-processing NetworkPolicy podSelector",
		"tenantInstances", tenantInstances)
	return nil
}

func setContainerResources(r *unstructured.Unstructured, containerName string, res *corev1.ResourceRequirements) error {
	if len(res.Claims) > 0 {
		return errors.New("resource claims are not supported")
	}
	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		return errors.New("containers not found")
	}
	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != containerName {
			continue
		}
		resMap := make(map[string]any)
		if res.Requests != nil {
			req := make(map[string]any)
			for k, v := range res.Requests {
				req[string(k)] = v.String()
			}
			resMap["requests"] = req
		}
		if res.Limits != nil {
			lim := make(map[string]any)
			for k, v := range res.Limits {
				lim[string(k)] = v.String()
			}
			resMap["limits"] = lim
		}
		cm["resources"] = resMap
		containers[i] = cm
		return unstructured.SetNestedSlice(r.Object, containers, "spec", "template", "spec", "containers")
	}
	return fmt.Errorf("container %q not found", containerName)
}

func setContainerImage(r *unstructured.Unstructured, containerName, image string) error {
	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		return errors.New("containers not found")
	}
	for i, c := range containers {
		if cm, ok := c.(map[string]any); ok && cm["name"] == containerName {
			cm["image"] = image
			containers[i] = cm
			return unstructured.SetNestedSlice(r.Object, containers, "spec", "template", "spec", "containers")
		}
	}
	return fmt.Errorf("container %q not found", containerName)
}

func setContainerArg(r *unstructured.Unstructured, containerName, arg string) error {
	prefix := arg
	if before, _, ok := strings.Cut(arg, "="); ok {
		prefix = before
	}
	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		return errors.New("containers not found")
	}
	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != containerName {
			continue
		}
		argsSlice, _ := cm["args"].([]any)
		for j, a := range argsSlice {
			s, ok := a.(string)
			if !ok {
				continue
			}
			if s == prefix || strings.HasPrefix(s, prefix+"=") {
				argsSlice[j] = arg
				cm["args"] = argsSlice
				containers[i] = cm
				return unstructured.SetNestedSlice(r.Object, containers, "spec", "template", "spec", "containers")
			}
		}
		argsSlice = append(argsSlice, arg)
		cm["args"] = argsSlice
		containers[i] = cm
		return unstructured.SetNestedSlice(r.Object, containers, "spec", "template", "spec", "containers")
	}
	return fmt.Errorf("container %q not found", containerName)
}

func setOrAddEnvVar(r *unstructured.Unstructured, containerName, envName, envValue string) error {
	return setOrAddEnvVarAt(r, []string{"spec", "template", "spec", "containers"}, containerName, envName, envValue)
}

// cronJobContainersPath locates the containers of a CronJob's job template.
var cronJobContainersPath = []string{"spec", "jobTemplate", "spec", "template", "spec", "containers"}

// setOrAddEnvVarAt sets or adds a plain env var on the named container of the
// container list at containersPath.
func setOrAddEnvVarAt(r *unstructured.Unstructured, containersPath []string, containerName, envName, envValue string) error {
	containers, found, err := unstructured.NestedSlice(r.Object, containersPath...)
	if err != nil || !found {
		return errors.New("containers not found")
	}
	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != containerName {
			continue
		}
		envSlice, _ := cm["env"].([]any)
		for j, e := range envSlice {
			if em, ok := e.(map[string]any); ok && em["name"] == envName {
				em["value"] = envValue
				delete(em, "valueFrom")
				envSlice[j] = em
				cm["env"] = envSlice
				containers[i] = cm
				return unstructured.SetNestedSlice(r.Object, containers, containersPath...)
			}
		}
		envSlice = append(envSlice, map[string]any{"name": envName, "value": envValue})
		cm["env"] = envSlice
		containers[i] = cm
		return unstructured.SetNestedSlice(r.Object, containers, containersPath...)
	}
	return fmt.Errorf("container %q not found", containerName)
}

// setOrAddEnvVarFromSecret sets or adds an env var on the named container that
// references secretName/secretKey via valueFrom.secretKeyRef. It replaces a
// plain value (and setOrAddEnvVar replaces a valueFrom), so the two helpers
// never leave both fields set on the same env var.
func setOrAddEnvVarFromSecret(r *unstructured.Unstructured, containerName, envName, secretName, secretKey string) error {
	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		return errors.New("containers not found")
	}
	valueFrom := map[string]any{
		"secretKeyRef": map[string]any{"name": secretName, "key": secretKey},
	}
	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != containerName {
			continue
		}
		envSlice, _ := cm["env"].([]any)
		for j, e := range envSlice {
			if em, ok := e.(map[string]any); ok && em["name"] == envName {
				delete(em, "value")
				em["valueFrom"] = valueFrom
				envSlice[j] = em
				cm["env"] = envSlice
				containers[i] = cm
				return unstructured.SetNestedSlice(r.Object, containers, "spec", "template", "spec", "containers")
			}
		}
		envSlice = append(envSlice, map[string]any{"name": envName, "valueFrom": valueFrom})
		cm["env"] = envSlice
		containers[i] = cm
		return unstructured.SetNestedSlice(r.Object, containers, "spec", "template", "spec", "containers")
	}
	return fmt.Errorf("container %q not found", containerName)
}

func setCronJobContainerImage(r *unstructured.Unstructured, containerName, image string) error {
	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "jobTemplate", "spec", "template", "spec", "containers")
	if err != nil || !found {
		return errors.New("containers not found")
	}
	for i, c := range containers {
		if cm, ok := c.(map[string]any); ok && cm["name"] == containerName {
			cm["image"] = image
			containers[i] = cm
			return unstructured.SetNestedSlice(r.Object, containers, "spec", "jobTemplate", "spec", "template", "spec", "containers")
		}
	}
	return fmt.Errorf("container %q not found", containerName)
}

// addPodTemplateLabel adds a label to the Deployment's pod template spec.
// This label will be set on all pods created by the Deployment.
func addPodTemplateLabel(r *unstructured.Unstructured, key, value string) error {
	labels, found, err := unstructured.NestedStringMap(r.Object, "spec", "template", "metadata", "labels")
	if err != nil {
		return fmt.Errorf("read pod template labels: %w", err)
	}
	if !found || labels == nil {
		labels = make(map[string]string)
	}
	labels[key] = value
	return unstructured.SetNestedStringMap(r.Object, labels, "spec", "template", "metadata", "labels")
}

func setDeploymentSelectorMatchLabels(r *unstructured.Unstructured, labels map[string]string) error {
	return unstructured.SetNestedStringMap(r.Object, labels, "spec", "selector", "matchLabels")
}

func setServiceSelectorMatchLabels(r *unstructured.Unstructured, labels map[string]string) error {
	return unstructured.SetNestedStringMap(r.Object, labels, "spec", "selector")
}

func patchDeploymentServiceAccountName(r *unstructured.Unstructured, serviceAccountName string) error {
	return unstructured.SetNestedField(r.Object, serviceAccountName, "spec", "template", "spec", "serviceAccountName")
}

// addServiceSelectorLabel adds a label to the Service selector.
// This ensures the Service only routes to pods with matching labels.
func addServiceSelectorLabel(r *unstructured.Unstructured, key, value string) error {
	selector, found, err := unstructured.NestedStringMap(r.Object, "spec", "selector")
	if err != nil {
		return fmt.Errorf("read service selector: %w", err)
	}
	if !found || selector == nil {
		selector = make(map[string]string)
	}
	selector[key] = value
	return unstructured.SetNestedStringMap(r.Object, selector, "spec", "selector")
}

func patchConfigMapVolumeRef(r *unstructured.Unstructured, volumeName, configMapName string) error {
	volumes, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "volumes")
	if err != nil {
		return fmt.Errorf("read pod volumes: %w", err)
	}
	if !found {
		return nil
	}
	for i, vol := range volumes {
		volMap, ok := vol.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(volMap, "name")
		if name != volumeName {
			continue
		}
		if err := unstructured.SetNestedField(volMap, configMapName, "configMap", "name"); err != nil {
			return fmt.Errorf("write volume %q configMap name: %w", volumeName, err)
		}
		volumes[i] = volMap
		return unstructured.SetNestedSlice(r.Object, volumes, "spec", "template", "spec", "volumes")
	}
	return nil
}
