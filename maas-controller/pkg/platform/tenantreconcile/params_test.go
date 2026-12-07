package tenantreconcile

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

func TestBuildPlatformParams(t *testing.T) {
	t.Run("if values are not set for optional fields, fall back to defaults", func(t *testing.T) {
		t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "")
		t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "")
		t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "")

		tenant := &maasv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Namespace: "model-ns"},
			Spec: maasv1alpha1.TenantSpec{
				GatewayRef: maasv1alpha1.TenantGatewayRef{
					Namespace: "openshift-ingress",
					Name:      "maas-default-gateway",
				},
			},
		}

		platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
			Namespace: "openshift-ingress",
			Name:      "maas-default-gateway",
		}}
		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		assert.NoError(t, err)

		assert.Equal(t, "opendatahub", got.AppNamespace)
		assert.Equal(t, "model-ns", got.ModelNamespace)
		assert.Equal(t, "opendatahub", got.ControllerNamespace)
		assert.Equal(t, "openshift-ingress", got.GatewayNamespace)
		assert.Equal(t, "maas-default-gateway", got.GatewayName)
		assert.Equal(t, "https://kubernetes.default.svc", got.ClusterAudience)
		assert.Equal(t, "opendatahub", got.MonitoringNamespace)
		assert.Equal(t, DefaultMaaSAPIImage, got.MaaSAPIImage)
		assert.Equal(t, DefaultPayloadProcessingImage, got.PayloadProcessingImage)
		assert.Equal(t, DefaultMaaSAPIKeyCleanupImage, got.MaaSAPIKeyCleanupImage)
		assert.Equal(t, DefaultAPIKeyMaxExpirationDays, got.APIKeyMaxExpirationDays)
		assert.Equal(t, DefaultAPIKeyDeletionRetentionDays, got.APIKeyDeletionRetentionDays)
	})

	t.Run("if values are set for optional fields, they should prevail", func(t *testing.T) {
		t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "quay.io/example/maas-api:test")
		t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "quay.io/example/payload:test")
		t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "quay.io/example/cleanup:test")

		maxExpirationDays := int32(45)
		deletionRetentionDays := int32(30)
		tenant := &maasv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Namespace: "model-ns"},
			Spec: maasv1alpha1.TenantSpec{
				GatewayRef: maasv1alpha1.TenantGatewayRef{
					Namespace: "gateway-ns",
					Name:      "gateway-name",
				},
				APIKeys: &maasv1alpha1.TenantAPIKeysConfig{
					MaxExpirationDays:     &maxExpirationDays,
					DeletionRetentionDays: &deletionRetentionDays,
				},
			},
		}

		platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
			Namespace: "gateway-ns",
			Name:      "gateway-name",
		}}
		got, err := BuildPlatformParams(tenant, platformContext, "tenant-ns", "controller-ns", "cluster-audience", "opendatahub", logr.Discard())
		assert.NoError(t, err)

		assert.Equal(t, "tenant-ns", got.AppNamespace)
		assert.Equal(t, "model-ns", got.ModelNamespace)
		assert.Equal(t, "gateway-ns", got.GatewayNamespace)
		assert.Equal(t, "gateway-name", got.GatewayName)
		assert.Equal(t, "cluster-audience", got.ClusterAudience)
		assert.Equal(t, "quay.io/example/maas-api:test", got.MaaSAPIImage)
		assert.Equal(t, "quay.io/example/payload:test", got.PayloadProcessingImage)
		assert.Equal(t, "quay.io/example/cleanup:test", got.MaaSAPIKeyCleanupImage)
		assert.Equal(t, "45", got.APIKeyMaxExpirationDays)
		assert.Equal(t, "30", got.APIKeyDeletionRetentionDays)
	})
}

func TestResolveGatewayBodyBufferLimitMB(t *testing.T) {
	tests := []struct {
		name       string
		annotation string
		want       int64
		wantWarn   bool
	}{
		{name: "default", want: DefaultGatewayBodyBufferLimitMB},
		{name: "valid", annotation: "32", want: 32},
		{name: "maximum", annotation: "64", want: 64},
		{name: "zero", annotation: "0", want: DefaultGatewayBodyBufferLimitMB, wantWarn: true},
		{name: "too large", annotation: "65", want: DefaultGatewayBodyBufferLimitMB, wantWarn: true},
		{name: "not an integer", annotation: "64Mi", want: DefaultGatewayBodyBufferLimitMB, wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gateway := &gatewayapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{
				Namespace: "openshift-ingress",
				Name:      "test-gateway",
			}}
			if tt.annotation != "" {
				gateway.Annotations = map[string]string{AnnotationGatewayBodyBufferLimitMB: tt.annotation}
			}
			got, warning := ResolveGatewayBodyBufferLimitMB(gateway)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantWarn, warning != "")
		})
	}
}

func TestPatchGatewayBodyBufferLimit(t *testing.T) {
	filter := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.istio.io/v1alpha3",
		"kind":       "EnvoyFilter",
		"metadata": map[string]any{
			"name": "maas-gateway-body-buffer-limit",
		},
		"spec": map[string]any{
			"configPatches": []any{map[string]any{
				"patch": map[string]any{
					"value": map[string]any{
						"per_connection_buffer_limit_bytes": DefaultGatewayBodyBufferLimitMB * 1024 * 1024,
					},
				},
			}},
		},
	}}
	filter.SetGroupVersionKind(GVKEnvoyFilter)
	params := PlatformParams{
		GatewayNamespace:         "gateway-ns",
		GatewayName:              "team-gateway",
		TenantIdentifier:         "team-a",
		GatewayBodyBufferLimitMB: 32,
	}

	require.NoError(t, patchResource(logr.Discard(), filter, params))
	assert.Equal(t, "maas-gateway-buffer-team-a", filter.GetName())
	assert.Equal(t, "gateway-ns", filter.GetNamespace())
	labels, found, err := unstructured.NestedStringMap(filter.Object, "spec", "workloadSelector", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "team-gateway", labels["gateway.networking.k8s.io/gateway-name"])
	patches, found, err := unstructured.NestedSlice(filter.Object, "spec", "configPatches")
	require.NoError(t, err)
	require.True(t, found)
	patch, ok := patches[0].(map[string]any)
	require.True(t, ok)
	patchBody, ok := patch["patch"].(map[string]any)
	require.True(t, ok)
	value, ok := patchBody["value"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, int64(32*1024*1024), value["per_connection_buffer_limit_bytes"])
}

func TestBuildPlatformParams_ReplicaAnnotations(t *testing.T) {
	t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "")
	t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "")
	t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "")

	platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "maas-default-gateway",
	}}

	t.Run("no annotations leaves replicas nil", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.MaaSAPIReplicas)
		assert.Nil(t, got.PayloadProcessingReplicas)
		assert.Empty(t, got.Warnings)
	})

	t.Run("valid annotations set replica counts", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationMaaSAPIReplicas:           "3",
			AnnotationPayloadProcessingReplicas: "2",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.MaaSAPIReplicas)
		assert.Equal(t, int32(3), *got.MaaSAPIReplicas)
		require.NotNil(t, got.PayloadProcessingReplicas)
		assert.Equal(t, int32(2), *got.PayloadProcessingReplicas)
		assert.Empty(t, got.Warnings)
	})

	t.Run("invalid annotation produces warning and nil replicas", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationMaaSAPIReplicas: "not-a-number",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.MaaSAPIReplicas)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "invalid value")
		assert.Contains(t, got.Warnings[0], AnnotationMaaSAPIReplicas)
	})

	t.Run("zero replica count produces warning", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationPayloadProcessingReplicas: "0",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.PayloadProcessingReplicas)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "must be >= 1")
	})

	t.Run("negative replica count produces warning", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationMaaSAPIReplicas: "-1",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.MaaSAPIReplicas)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "must be >= 1")
	})

	t.Run("replica count exceeding max produces warning", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationMaaSAPIReplicas: "101",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.MaaSAPIReplicas)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "must be <= 100")
	})
}

func TestParseReplicaAnnotation(t *testing.T) {
	tests := []struct {
		name        string
		value       string
		wantVal     *int32
		wantWarning bool
	}{
		{"valid 1", "1", int32Ptr(1), false},
		{"valid 3", "3", int32Ptr(3), false},
		{"valid 100", "100", int32Ptr(100), false},
		{"exceeds max", "101", nil, true},
		{"very large", "2000000000", nil, true},
		{"zero", "0", nil, true},
		{"negative", "-1", nil, true},
		{"non-numeric", "abc", nil, true},
		{"float", "1.5", nil, true},
		{"empty", "", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, warn := parseReplicaAnnotation("test-annotation", tt.value)
			if tt.wantWarning {
				assert.NotEmpty(t, warn)
				assert.Nil(t, got)
			} else {
				assert.Empty(t, warn)
				require.NotNil(t, got)
				assert.Equal(t, *tt.wantVal, *got)
			}
		})
	}
}

func int32Ptr(i int32) *int32 { return &i }

func TestApplyPlatformParamsWithRenderedOverlay(t *testing.T) {
	resources := renderOverlayResources(t, "tenant-ns")
	params := PlatformParams{ //nolint:gosec // APIKeyMaxExpirationDays is a duration setting, not a secret
		AppNamespace:                           "tenant-ns",
		ControllerNamespace:                    "controller-ns",
		GatewayNamespace:                       "gateway-ns",
		GatewayName:                            "custom-gateway",
		ClusterAudience:                        "openshift-custom",
		MonitoringNamespace:                    "redhat-ods-monitoring",
		PayloadProcessingRouterExtProcFallback: false,
		SubscriptionNamespace:                  "tenant-ns",
		MaaSAPIImage:                           "quay.io/example/maas-api:test",
		PayloadProcessingImage:                 "quay.io/example/payload:test",
		MaaSAPIKeyCleanupImage:                 "quay.io/example/cleanup:test",
		APIKeyMaxExpirationDays:                "45",
		APIKeyDeletionRetentionDays:            "30",
	}

	err := applyPlatformParams(logr.Discard(), resources, params)
	require.NoError(t, err)

	tenantID := params.TenantIdentifier
	maasAPIDeployment := requireResource(t, resources, GVKDeployment, MaaSAPIDeploymentName(tenantID))
	assert.Equal(t, params.MaaSAPIImage, requireContainerImage(t, maasAPIDeployment, "spec", "template", "spec", "containers"))
	assert.Equal(t, params.GatewayNamespace, requireEnvVarValue(t, maasAPIDeployment, "maas-api", "GATEWAY_NAMESPACE"))
	assert.Equal(t, params.GatewayName, requireEnvVarValue(t, maasAPIDeployment, "maas-api", "GATEWAY_NAME"))
	assert.Equal(t, params.APIKeyMaxExpirationDays, requireEnvVarValue(t, maasAPIDeployment, "maas-api", "API_KEY_MAX_EXPIRATION_DAYS"))
	assert.Equal(t, params.APIKeyDeletionRetentionDays, requireEnvVarValue(t, maasAPIDeployment, "maas-api", "API_KEY_DELETION_RETENTION_DAYS"))
	// TENANT_NAME is "models-as-a-service" for default tenant (empty tenantID), otherwise tenantID
	expectedTenantName := tenantID
	if expectedTenantName == "" {
		expectedTenantName = "models-as-a-service"
	}
	assert.Equal(t, expectedTenantName, requireEnvVarValue(t, maasAPIDeployment, "maas-api", "TENANT_NAME"))

	payloadDeployment := requireResource(t, resources, GVKDeployment, PayloadProcessingDeploymentName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadDeployment.GetNamespace())
	assert.Equal(t, params.PayloadProcessingImage, requireContainerImage(t, payloadDeployment, "spec", "template", "spec", "containers"))
	assert.Equal(t, params.GatewayNamespace, requireEnvVarValue(t, payloadDeployment, "payload-processing", "GATEWAY_NAMESPACE"))
	assert.Equal(t, params.GatewayName, requireEnvVarValue(t, payloadDeployment, "payload-processing", "GATEWAY_NAME"))
	assert.Equal(t, params.SubscriptionNamespace, requireEnvVarValue(t, payloadDeployment, "payload-processing", "TENANT_NAMESPACE"))
	assertDeploymentSelectorLabelAbsent(t, payloadDeployment, LabelTenantInstance)
	assert.Equal(t, PayloadProcessingDeploymentName(tenantID), requirePodTemplateLabel(t, payloadDeployment, LabelTenantInstance))
	assertContainerArg(t, payloadDeployment, "payload-processing", "--tracing=true")
	assert.Equal(t, "otlp", requireEnvVarValue(t, payloadDeployment, "payload-processing", "OTEL_TRACES_EXPORTER"))
	wantOTLPEndpoint := "http://data-science-collector-collector.redhat-ods-monitoring.svc:4317"
	assert.Equal(t, wantOTLPEndpoint, requireEnvVarValue(t, payloadDeployment, "payload-processing", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	assert.Equal(t, wantOTLPEndpoint, requireEnvVarValue(t, payloadDeployment, "payload-processing", "OTEL_EXPORTER_OTLP_ENDPOINT"))
	assert.Equal(t, DefaultOTELTracesSampler, requireEnvVarValue(t, payloadDeployment, "payload-processing", "OTEL_TRACES_SAMPLER"))
	assert.Equal(t, DefaultOTELTracesSamplerArg, requireEnvVarValue(t, payloadDeployment, "payload-processing", "OTEL_TRACES_SAMPLER_ARG"))
	// Default tenant (empty TenantIdentifier) must NOT have DISABLE_EXTERNAL_MODEL_CONTROLLER
	assertEnvVarAbsent(t, payloadDeployment, "payload-processing", "DISABLE_EXTERNAL_MODEL_CONTROLLER")

	if cleanupCronJob := findResource(resources, GVKCronJob, MaaSAPIKeyCleanupCronJobName(tenantID)); cleanupCronJob != nil {
		assert.Equal(t, params.MaaSAPIKeyCleanupImage, requireContainerImage(t, cleanupCronJob, "spec", "jobTemplate", "spec", "template", "spec", "containers"))
	}

	httpRoute := requireResource(t, resources, GVKHTTPRoute, MaaSAPIRouteName(tenantID))
	parentRefs, found, err := unstructured.NestedSlice(httpRoute.Object, "spec", "parentRefs")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, parentRefs)
	firstParentRef, ok := parentRefs[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, params.GatewayNamespace, firstParentRef["namespace"])
	assert.Equal(t, params.GatewayName, firstParentRef["name"])

	// maas-api-auth-policy is no longer rendered by kustomize; auth for maas-api-route
	// is handled by the singleton maas-gateway-auth AuthPolicy (managed by the controller).

	maasAPIDestinationRule := requireResource(t, resources, GVKDestinationRule, GatewayDestinationRuleName(tenantID))
	assert.Equal(t, params.GatewayNamespace, maasAPIDestinationRule.GetNamespace())
	maasAPIHost, found, err := unstructured.NestedString(maasAPIDestinationRule.Object, "spec", "host")
	require.NoError(t, err)
	require.True(t, found)
	assert.Contains(t, maasAPIHost, "."+params.AppNamespace+".")

	payloadDestinationRule := requireResource(t, resources, GVKDestinationRule, PayloadProcessingDeploymentName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadDestinationRule.GetNamespace())
	payloadHost, found, err := unstructured.NestedString(payloadDestinationRule.Object, "spec", "host")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, fmt.Sprintf("%s.%s.svc.cluster.local", PayloadProcessingDeploymentName(tenantID), params.GatewayNamespace), payloadHost)

	payloadBeforeDestinationRule := requireResource(t, resources, GVKDestinationRule, PayloadPreProcessingDeploymentName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadBeforeDestinationRule.GetNamespace())
	preProcessingHost, found, err := unstructured.NestedString(payloadBeforeDestinationRule.Object, "spec", "host")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, fmt.Sprintf("%s.%s.svc.cluster.local", PayloadPreProcessingDeploymentName(tenantID), params.GatewayNamespace), preProcessingHost)

	payloadService := requireResource(t, resources, GVKService, PayloadProcessingServiceName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadService.GetNamespace())
	assert.Equal(t, PayloadProcessingDeploymentName(tenantID), requireServiceSelectorLabel(t, payloadService, LabelTenantInstance))

	payloadServiceAccount := requireResource(t, resources, GVKServiceAccount, PayloadProcessingServiceAccountName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadServiceAccount.GetNamespace())

	payloadPluginsConfigMap := requireResource(t, resources, GVKConfigMap, PayloadProcessingPluginsConfigMapForTenant(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadPluginsConfigMap.GetNamespace())

	payloadEnvoyFilter := requireResource(t, resources, GVKEnvoyFilter, PayloadProcessingEnvoyFilterName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadEnvoyFilter.GetNamespace())
	priority, found, err := unstructured.NestedInt64(payloadEnvoyFilter.Object, "spec", "priority")
	require.NoError(t, err)
	require.True(t, found, "EnvoyFilter spec.priority must be set so RHCL wasm anchors apply after Kuadrant")
	assert.Equal(t, PayloadProcessingEnvoyFilterPriority, priority)
	wsLabels, found, err := unstructured.NestedStringMap(payloadEnvoyFilter.Object, "spec", "workloadSelector", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, params.GatewayName, wsLabels["gateway.networking.k8s.io/gateway-name"])
	_, targetRefsFound, err := unstructured.NestedSlice(payloadEnvoyFilter.Object, "spec", "targetRefs")
	require.NoError(t, err)
	assert.False(t, targetRefsFound, "targetRefs must be cleared; mutually exclusive with workloadSelector")

	// Verify dual-stage filter chain with dual WASM anchors (router fallback omitted when Kuadrant WASM present):
	//   [0..3] WasmPlugin + RHCL wasm, [4..9] per-route disable MERGE on maas-api-route rules 0–5,
	//   [10..11] EPP reorder.
	configPatches, found, err := unstructured.NestedSlice(payloadEnvoyFilter.Object, "spec", "configPatches")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, configPatches, 12, "expected twelve configPatches (4x filter insert + 6x MERGE + 2x EPP reorder)")

	wantWasmPluginAnchor := wasmpluginAnchorName(params.GatewayNamespace, params.GatewayName)
	wantBeforeCluster := grpcClusterName(PayloadPreProcessingDeploymentName(tenantID), params.GatewayNamespace, 9004)
	wantAfterCluster := grpcClusterName(PayloadProcessingDeploymentName(tenantID), params.GatewayNamespace, 9004)
	wantWasmOps := []string{"INSERT_BEFORE", "INSERT_AFTER", "INSERT_BEFORE", "INSERT_AFTER"}
	wantWasmAnchors := []string{wantWasmPluginAnchor, wantWasmPluginAnchor, rhclWasmFilterName, rhclWasmFilterName}
	wantWasmClusters := []string{wantBeforeCluster, wantAfterCluster, wantBeforeCluster, wantAfterCluster}

	for i, raw := range configPatches[:4] {
		cp, ok := raw.(map[string]any)
		require.True(t, ok, "configPatches[%d] should be a map", i)

		op, _, _ := unstructured.NestedString(cp, "patch", "operation")
		assert.Equal(t, wantWasmOps[i], op, "configPatches[%d] operation", i)

		anchor, _, _ := unstructured.NestedString(cp, "match", "listener", "filterChain", "filter", "subFilter", "name")
		assert.Equal(t, wantWasmAnchors[i], anchor, "configPatches[%d] subFilter.name", i)

		cluster, _, _ := unstructured.NestedString(cp, "patch", "value", "typed_config", "grpc_service", "envoy_grpc", "cluster_name")
		assert.Equal(t, wantWasmClusters[i], cluster, "configPatches[%d] grpc cluster_name", i)
	}

	// Verify per-route ext_proc disable on maas-api-route rules 0–5.
	for i := 4; i < 10; i++ {
		cp, ok := configPatches[i].(map[string]any)
		require.True(t, ok, "configPatches[%d] should be a map", i)

		op, _, _ := unstructured.NestedString(cp, "patch", "operation")
		assert.Equal(t, "MERGE", op, "configPatches[%d] operation", i)

		routeName, _, _ := unstructured.NestedString(cp, "match", "routeConfiguration", "vhost", "route", "name")
		wantRouteName := fmt.Sprintf("%s.%s.%d", params.AppNamespace, MaaSAPIRouteName(params.TenantIdentifier), i-4)
		assert.Equal(t, wantRouteName, routeName, "configPatches[%d] route name", i)

		disabled, found, err := unstructured.NestedBool(cp, "patch", "value", "typed_per_filter_config", "envoy.filters.http.ext_proc.ipp-pre", "disabled")
		require.NoError(t, err, "configPatches[%d] ipp-pre disabled field", i)
		require.True(t, found, "configPatches[%d] ipp-pre disabled field should exist", i)
		assert.True(t, disabled, "configPatches[%d] ipp-pre should be disabled", i)

		ippDisabled, found, err := unstructured.NestedBool(cp, "patch", "value", "typed_per_filter_config", "envoy.filters.http.ext_proc.ipp", "disabled")
		require.NoError(t, err, "configPatches[%d] ipp disabled field", i)
		require.True(t, found, "configPatches[%d] ipp disabled field should exist", i)
		assert.True(t, ippDisabled, "configPatches[%d] ipp should be disabled", i)
	}

	requireEPPReorderPatches(t, configPatches)

	// Verify payload-pre-processing Deployment and Service are present and namespaced correctly.
	payloadBeforeDeployment := requireResource(t, resources, GVKDeployment, PayloadPreProcessingDeploymentName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadBeforeDeployment.GetNamespace())
	assert.Equal(t, params.PayloadProcessingImage, requireContainerImage(t, payloadBeforeDeployment, "spec", "template", "spec", "containers"))
	assert.Equal(t, PayloadPreProcessingDeploymentName(tenantID), requirePodTemplateLabel(t, payloadBeforeDeployment, LabelTenantInstance))
	assertDeploymentSelectorLabelAbsent(t, payloadBeforeDeployment, LabelTenantInstance)
	// The pre-auth IPP runs the same binary and is scoped like the post-auth one.
	assert.Equal(t, params.GatewayNamespace, requireEnvVarValue(t, payloadBeforeDeployment, PayloadPreProcessingName, "GATEWAY_NAMESPACE"))
	assert.Equal(t, params.GatewayName, requireEnvVarValue(t, payloadBeforeDeployment, PayloadPreProcessingName, "GATEWAY_NAME"))
	assert.Equal(t, params.SubscriptionNamespace, requireEnvVarValue(t, payloadBeforeDeployment, PayloadPreProcessingName, "TENANT_NAMESPACE"))
	assertEnvVarAbsent(t, payloadBeforeDeployment, PayloadPreProcessingName, "DISABLE_EXTERNAL_MODEL_CONTROLLER")

	payloadBeforeService := requireResource(t, resources, GVKService, PayloadPreProcessingServiceName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadBeforeService.GetNamespace())
	assert.Equal(t, PayloadPreProcessingDeploymentName(tenantID), requireServiceSelectorLabel(t, payloadBeforeService, LabelTenantInstance))

	payloadClusterRoleBinding := requireResource(t, resources, GVKClusterRoleBinding, PayloadProcessingReaderClusterRoleBindingNameForTenant(tenantID))
	subjects, found, err := unstructured.NestedSlice(payloadClusterRoleBinding.Object, "subjects")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, subjects)
	firstSubject, ok := subjects[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, params.GatewayNamespace, firstSubject["namespace"])
	assert.Equal(t, PayloadProcessingServiceAccountName(tenantID), firstSubject["name"])

	payloadNetworkPolicy := requireResource(t, resources, GVKNetworkPolicy, PayloadProcessingNetworkPolicyName(tenantID))
	assert.Equal(t, params.GatewayNamespace, payloadNetworkPolicy.GetNamespace())
	podSelector, found, err := unstructured.NestedMap(payloadNetworkPolicy.Object, "spec", "podSelector")
	require.NoError(t, err)
	require.True(t, found)
	matchExpressions, ok := podSelector["matchExpressions"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, matchExpressions)

	egress, found, err := unstructured.NestedSlice(payloadNetworkPolicy.Object, "spec", "egress")
	require.NoError(t, err)
	require.True(t, found)
	var otlpRule map[string]any
	for _, ruleRaw := range egress {
		rule, ok := ruleRaw.(map[string]any)
		require.True(t, ok)
		ports, _ := rule["ports"].([]any)
		for _, portRaw := range ports {
			port, ok := portRaw.(map[string]any)
			require.True(t, ok)
			if p, ok := nestedPortNumber(port["port"]); ok && p == int64(DefaultOTLPCollectorPort) {
				otlpRule = rule
				break
			}
		}
	}
	require.NotNil(t, otlpRule, "expected OTLP egress rule on port %d", DefaultOTLPCollectorPort)
	otlpTo, ok := otlpRule["to"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, otlpTo)
	otlpPeer, ok := otlpTo[0].(map[string]any)
	require.True(t, ok)
	otlpNSSelector, ok := otlpPeer["namespaceSelector"].(map[string]any)
	require.True(t, ok)
	otlpMatchLabels, ok := otlpNSSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, params.MonitoringNamespace, otlpMatchLabels["kubernetes.io/metadata.name"])
	otlpPodSelector, ok := otlpPeer["podSelector"].(map[string]any)
	require.True(t, ok)
	otlpPodMatchLabels, ok := otlpPodSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, DefaultOTLPCollectorService, otlpPodMatchLabels[DefaultOTLPCollectorPodLabelKey])
	assert.Equal(t, DefaultOTLPCollectorComponentLabelValue, otlpPodMatchLabels[DefaultOTLPCollectorComponentLabelKey])

	deploymentNSPolicy := requireResource(t, resources, GVKNetworkPolicy, baseMaaSAPIDeploymentNSNetworkPolicyName)
	assert.Equal(t, params.AppNamespace, deploymentNSPolicy.GetNamespace())
	deploymentIngress, ingressFound, err := unstructured.NestedSlice(deploymentNSPolicy.Object, "spec", "ingress")
	require.NoError(t, err)
	require.True(t, ingressFound)
	require.Len(t, deploymentIngress, 1)
	deploymentRule, ok := deploymentIngress[0].(map[string]any)
	require.True(t, ok)
	deploymentPeers, ok := deploymentRule["from"].([]any)
	require.True(t, ok)
	require.Len(t, deploymentPeers, 3)

	assertDeploymentNSPeerMatchLabels(t, deploymentPeers[0], params.ControllerNamespace, map[string]any{
		"control-plane": "maas-controller",
	})
	assertDeploymentNSPeerMatchExpressionsIn(t, deploymentPeers[1], params.ControllerNamespace, "deployment", maasAPIDashboardDeploymentLabelValues)
	assertDeploymentNSPeerMatchLabels(t, deploymentPeers[2], params.ControllerNamespace, map[string]any{
		"maas-api-e2e-probe": "true",
	})

	gatewayPolicy := requireResource(t, resources, GVKNetworkPolicy, MaaSAPIGatewayNetworkPolicyName(tenantID))
	assert.Equal(t, params.AppNamespace, gatewayPolicy.GetNamespace())
	gatewayIngress, found, err := unstructured.NestedSlice(gatewayPolicy.Object, "spec", "ingress")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, gatewayIngress, 1)
	gatewayRule, ok := gatewayIngress[0].(map[string]any)
	require.True(t, ok)
	from, ok := gatewayRule["from"].([]any)
	require.True(t, ok)
	require.Len(t, from, 1)
	peer, ok := from[0].(map[string]any)
	require.True(t, ok)
	nsSelector, ok := peer["namespaceSelector"].(map[string]any)
	require.True(t, ok)
	nsMatchLabels, ok := nsSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, params.GatewayNamespace, nsMatchLabels["kubernetes.io/metadata.name"])
	gatewayPodSelector, ok := peer["podSelector"].(map[string]any)
	require.True(t, ok)
	gatewayPodMatchLabels, ok := gatewayPodSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, params.GatewayName, gatewayPodMatchLabels["gateway.networking.k8s.io/gateway-name"])
	gatewayTargetSelector, found, err := unstructured.NestedMap(gatewayPolicy.Object, "spec", "podSelector")
	require.NoError(t, err)
	require.True(t, found)
	gatewayTargetLabels, ok := gatewayTargetSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, MaaSAPIDeploymentName(tenantID), gatewayTargetLabels[LabelTenantInstance])

	authorinoPolicy := requireResource(t, resources, GVKNetworkPolicy, "maas-authorino-allow")
	assert.Equal(t, params.AppNamespace, authorinoPolicy.GetNamespace())
	authorinoIngress, found, err := unstructured.NestedSlice(authorinoPolicy.Object, "spec", "ingress")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, authorinoIngress, 1, "expected exactly one Authorino ingress rule")
	authorinoRule, ok := authorinoIngress[0].(map[string]any)
	require.True(t, ok)
	authorinoPeers, ok := authorinoRule["from"].([]any)
	require.True(t, ok)
	require.Len(t, authorinoPeers, 1, "expected exactly one Authorino ingress peer")
	authorinoPeer, ok := authorinoPeers[0].(map[string]any)
	require.True(t, ok)
	authorinoNSSelector, ok := authorinoPeer["namespaceSelector"].(map[string]any)
	require.True(t, ok)
	matchExpressions, ok = authorinoNSSelector["matchExpressions"].([]any)
	require.True(t, ok)
	require.Len(t, matchExpressions, 1, "expected exactly one Authorino namespace match expression")
	namespaceExpression, ok := matchExpressions[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "kubernetes.io/metadata.name", namespaceExpression["key"])
	assert.Equal(t, "In", namespaceExpression["operator"])
	assert.ElementsMatch(t, []any{"kuadrant-system", "openshift-operators", "rh-connectivity-link"}, namespaceExpression["values"])
}

// The cleanup image runs as root. OpenShift's restricted SCC assigns a non-root UID
// (and rejects an explicit UID outside the namespace range), while xKS has no SCC, so
// only the xKS overlay may pin runAsUser — without it the kubelet refuses the container.
func TestAPIKeyCleanupCronJobUserPerPlatform(t *testing.T) {
	for _, tc := range []struct {
		overlay  string
		wantUser any
	}{
		{overlay: "odh", wantUser: nil},
		{overlay: "xks", wantUser: int64(1001)},
	} {
		t.Run(tc.overlay, func(t *testing.T) {
			resources := renderPlatformOverlayResources(t, tc.overlay, "tenant-ns")
			cronJob := requireResource(t, resources, GVKCronJob, MaaSAPIKeyCleanupCronJobName(""))
			podSecurity, found, err := unstructured.NestedMap(cronJob.Object,
				"spec", "jobTemplate", "spec", "template", "spec", "securityContext")
			require.NoError(t, err)
			require.True(t, found)

			assert.Equal(t, true, podSecurity["runAsNonRoot"])
			assert.EqualValues(t, tc.wantUser, podSecurity["runAsUser"])
		})
	}
}

// postRenderTenant renders overlay into maas-infra and post-renders it for the
// default tenant (tenantID "") or the AITenant called tenantID.
func postRenderTenant(t *testing.T, overlay, tenantID string) []unstructured.Unstructured {
	t.Helper()
	tenant := &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
		Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "models-as-a-service",
	}}
	if tenantID != "" {
		tenant.Namespace = "ai-tenant-" + tenantID
		tenant.Labels = map[string]string{LabelManagedByAITenant: "true", LabelTenantName: tenantID}
	}
	resources, err := PostRender(context.Background(), logr.Discard(), tenant,
		renderPlatformOverlayResources(t, overlay, "maas-infra"), PlatformParams{ //nolint:gosec // MaaSAPIKeyCleanupImage is an image reference, not a credential
			AppNamespace:           "maas-infra",
			ControllerNamespace:    "controller-ns",
			GatewayNamespace:       "openshift-ingress",
			GatewayName:            "gateway-" + tenant.Namespace,
			SubscriptionNamespace:  tenant.Namespace,
			TenantIdentifier:       tenantID,
			MaaSAPIImage:           "quay.io/example/maas-api:test",
			PayloadProcessingImage: "quay.io/example/payload:test",
			MaaSAPIKeyCleanupImage: "quay.io/example/cleanup:test",
		})
	require.NoError(t, err)
	return resources
}

// The maas-api serving certificate covers <service>.<namespace>.svc, not the short
// Service name, so the cleanup job must call that name or curl fails verification.
func TestAPIKeyCleanupCronJobCallsServiceOnCertificate(t *testing.T) {
	for _, overlay := range []string{"odh", "xks"} {
		for tenantID, service := range map[string]string{"": "maas-api", "redteam": "maas-api-redteam"} {
			t.Run(overlay+"/tenant="+tenantID, func(t *testing.T) {
				resources := postRenderTenant(t, overlay, tenantID)
				cronJob := requireResource(t, resources, GVKCronJob, MaaSAPIKeyCleanupCronJobName(tenantID))
				containers, _, err := unstructured.NestedSlice(cronJob.Object, cronJobContainersPath...)
				require.NoError(t, err)
				require.Len(t, containers, 1)
				container, ok := containers[0].(map[string]any)
				require.True(t, ok)
				assert.Contains(t, container["env"], map[string]any{"name": "MAAS_API_SERVICE", "value": service})
				assert.Contains(t, container["env"], map[string]any{
					"name": "NAMESPACE", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.namespace"}},
				})
				assert.Contains(t, fmt.Sprint(container["command"]), `"https://${MAAS_API_SERVICE}.${NAMESPACE}.svc:8443/internal/v1/api-keys/cleanup"`)

				// That host must be on the certificate maas-api serves.
				svc := requireResource(t, resources, GVKService, service)
				assert.Equal(t, cronJob.GetNamespace(), svc.GetNamespace())
				if overlay == "odh" { // OpenShift service-ca issues it for <service>.<namespace>.svc.
					assert.Equal(t, service+"-serving-cert", svc.GetAnnotations()["service.beta.openshift.io/serving-cert-secret-name"])
					return
				}
				cert := requireResource(t, resources, GVKCertificate, MaaSAPIServingCertName(tenantID))
				dnsNames, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
				require.NoError(t, err)
				assert.Contains(t, dnsNames, service+".maas-infra.svc")
			})
		}
	}
}

// The maas-api ClusterRoles carry an OpenShift-only rule (config.openshift.io/apiservers)
// for honoring the cluster-wide TLS security profile. That API group does not exist on
// xKS, so the maas-controller SA can never hold the permission and the RBAC escalation
// guard denies the server-side apply of the ClusterRole, failing every tenant platform
// reconcile. Only the OpenShift overlay may carry the rule.
func TestMaasAPIClusterRoleOpenshiftRulesPerPlatform(t *testing.T) {
	clusterRoleGVK := schema.GroupVersionKind{
		Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole",
	}
	for _, tc := range []struct {
		overlay  string
		wantRule bool
	}{
		{overlay: "odh", wantRule: true},
		{overlay: "xks", wantRule: false},
	} {
		t.Run(tc.overlay, func(t *testing.T) {
			resources := renderPlatformOverlayResources(t, tc.overlay, "tenant-ns")
			for _, name := range []string{"maas-api", "maas-api-supplemental"} {
				role := requireResource(t, resources, clusterRoleGVK, name)
				assert.Equal(t, tc.wantRule, clusterRoleHasAPIGroup(t, role, "config.openshift.io"),
					"ClusterRole %s must %s the config.openshift.io rule on the %s overlay",
					name, map[bool]string{true: "keep", false: "drop"}[tc.wantRule], tc.overlay)
			}
		})
	}
}

func clusterRoleHasAPIGroup(t *testing.T, role *unstructured.Unstructured, group string) bool {
	t.Helper()
	rules, found, err := unstructured.NestedSlice(role.Object, "rules")
	require.NoError(t, err)
	require.True(t, found)
	for _, rule := range rules {
		ruleMap, ok := rule.(map[string]any)
		require.True(t, ok)
		groups, found, err := unstructured.NestedStringSlice(ruleMap, "apiGroups")
		require.NoError(t, err)
		if found && slices.Contains(groups, group) {
			return true
		}
	}
	return false
}

func TestApplyPlatformParamsWithReplicaOverrides(t *testing.T) {
	resources := renderOverlayResources(t, "tenant-ns")
	maasReplicas := int32(3)
	payloadReplicas := int32(2)
	params := PlatformParams{ //nolint:gosec // APIKeyMaxExpirationDays is a duration setting, not a secret
		AppNamespace:              "tenant-ns",
		ControllerNamespace:       "controller-ns",
		GatewayNamespace:          "gateway-ns",
		GatewayName:               "custom-gateway",
		ClusterAudience:           "openshift-custom",
		MaaSAPIImage:              "quay.io/example/maas-api:test",
		PayloadProcessingImage:    "quay.io/example/payload:test",
		MaaSAPIKeyCleanupImage:    "quay.io/example/cleanup:test",
		APIKeyMaxExpirationDays:   "45",
		MaaSAPIReplicas:           &maasReplicas,
		PayloadProcessingReplicas: &payloadReplicas,
	}

	err := applyPlatformParams(logr.Discard(), resources, params)
	require.NoError(t, err)

	maasAPIDeployment := requireResource(t, resources, GVKDeployment, MaaSAPIDeploymentName(""))
	replicas, found, err := unstructured.NestedInt64(maasAPIDeployment.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(3), replicas)

	payloadDeployment := requireResource(t, resources, GVKDeployment, PayloadProcessingName)
	payloadReplicasVal, found, err := unstructured.NestedInt64(payloadDeployment.Object, "spec", "replicas")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(2), payloadReplicasVal)
}

// TestPostRender_ProcessingAndPreProcessingCustomization verifies that distinct
// payloadProcessing and payloadPreProcessing specs both resolve and apply without
// cross-contaminating replica counts, resources, or HPA targets.
func TestPostRender_ProcessingAndPreProcessingCustomization(t *testing.T) {
	t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "quay.io/example/maas-api:test")
	t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "quay.io/example/payload:test")
	t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "quay.io/example/cleanup:test")

	ppReplicas := int32(3)
	ppMaxReplicas := int32(12)
	ppCPU := int32(55)
	preReplicas := int32(2)
	preMaxReplicas := int32(8)
	preCPU := int32(65)

	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "models-as-a-service",
		},
		Spec: maasv1alpha1.MaasTenantConfigSpec{
			PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
				Replicas: &ppReplicas,
				Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{
					MaxReplicas:          &ppMaxReplicas,
					TargetCPUUtilization: &ppCPU,
				},
				Resources: &maasv1alpha1.TenantResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("300m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
			},
			PayloadPreProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
				Replicas: &preReplicas,
				Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{
					MaxReplicas:          &preMaxReplicas,
					TargetCPUUtilization: &preCPU,
				},
				Resources: &maasv1alpha1.TenantResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("150m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					},
				},
			},
		},
	}

	platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "gateway-ns",
		Name:      "custom-gateway",
	}}
	params, err := BuildPlatformParams(tenant, platformContext, "tenant-ns", "controller-ns", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
	require.NoError(t, err)
	require.Empty(t, params.Warnings)

	// Distinct resolved params for each workload.
	require.NotNil(t, params.PayloadProcessingReplicas)
	assert.Equal(t, int32(3), *params.PayloadProcessingReplicas)
	assert.True(t, params.PayloadProcessingAutoscaling)
	assert.Equal(t, int32(12), params.PayloadProcessingMaxReplicas)
	assert.Equal(t, int32(55), params.PayloadProcessingTargetCPU)
	require.NotNil(t, params.PayloadProcessingResources)
	assert.Equal(t, resource.MustParse("300m"), params.PayloadProcessingResources.Requests[corev1.ResourceCPU])

	require.NotNil(t, params.PayloadPreProcessingReplicas)
	assert.Equal(t, int32(2), *params.PayloadPreProcessingReplicas)
	assert.True(t, params.PayloadPreProcessingAutoscaling)
	assert.Equal(t, int32(8), params.PayloadPreProcessingMaxReplicas)
	assert.Equal(t, int32(65), params.PayloadPreProcessingTargetCPU)
	require.NotNil(t, params.PayloadPreProcessingResources)
	assert.Equal(t, resource.MustParse("150m"), params.PayloadPreProcessingResources.Requests[corev1.ResourceCPU])

	rendered := renderOverlayResources(t, "tenant-ns")
	resources, err := PostRender(context.Background(), logr.Discard(), tenant, rendered, params)
	require.NoError(t, err)

	// Replicas are owned by HPA when autoscaling is enabled.
	ppDep := requireResource(t, resources, GVKDeployment, PayloadProcessingName)
	_, found, err := unstructured.NestedInt64(ppDep.Object, "spec", "replicas")
	require.NoError(t, err)
	assert.False(t, found, "payload-processing replicas should be HPA-owned")
	ppRequests, ppLimits := requireContainerResources(t, ppDep)
	assert.Equal(t, "300m", ppRequests["cpu"])
	assert.Equal(t, "512Mi", ppRequests["memory"])
	assert.Equal(t, "1", ppLimits["cpu"])
	assert.Equal(t, "2Gi", ppLimits["memory"])

	preDep := requireResource(t, resources, GVKDeployment, PayloadPreProcessingName)
	_, found, err = unstructured.NestedInt64(preDep.Object, "spec", "replicas")
	require.NoError(t, err)
	assert.False(t, found, "payload-pre-processing replicas should be HPA-owned")
	preRequests, preLimits := requireContainerResources(t, preDep)
	assert.Equal(t, "150m", preRequests["cpu"])
	assert.Equal(t, "256Mi", preRequests["memory"])
	assert.Equal(t, "500m", preLimits["cpu"])
	assert.Equal(t, "1Gi", preLimits["memory"])

	ppHPA := requireResource(t, resources, GVKHPA, PayloadProcessingHPAName(""))
	ppTarget, _, _ := unstructured.NestedString(ppHPA.Object, "spec", "scaleTargetRef", "name")
	assert.Equal(t, PayloadProcessingName, ppTarget)
	ppMin, _, _ := unstructured.NestedInt64(ppHPA.Object, "spec", "minReplicas")
	ppMax, _, _ := unstructured.NestedInt64(ppHPA.Object, "spec", "maxReplicas")
	assert.Equal(t, int64(3), ppMin)
	assert.Equal(t, int64(12), ppMax)

	preHPA := requireResource(t, resources, GVKHPA, PayloadPreProcessingHPAName(""))
	preTarget, _, _ := unstructured.NestedString(preHPA.Object, "spec", "scaleTargetRef", "name")
	assert.Equal(t, PayloadPreProcessingName, preTarget)
	preMin, _, _ := unstructured.NestedInt64(preHPA.Object, "spec", "minReplicas")
	preMax, _, _ := unstructured.NestedInt64(preHPA.Object, "spec", "maxReplicas")
	assert.Equal(t, int64(2), preMin)
	assert.Equal(t, int64(8), preMax)
}

func TestApplyPlatformParamsWithRenderedOverlay_AITenant(t *testing.T) {
	tenantID := "engineering-data-science-west-coast"
	collidingTenantID := "engineering-data-scien-d1ba1fef"
	appNamespace := "ai-tenant-" + tenantID
	resources := renderOverlayResources(t, appNamespace)
	params := PlatformParams{ //nolint:gosec // APIKeyMaxExpirationDays is a duration setting, not a secret
		AppNamespace:            appNamespace,
		ControllerNamespace:     "controller-ns",
		GatewayNamespace:        "gateway-ns",
		GatewayName:             "tenant-gateway",
		ClusterAudience:         "openshift-custom",
		TenantIdentifier:        tenantID,
		SubscriptionNamespace:   appNamespace,
		MaaSAPIImage:            "quay.io/example/maas-api:test",
		PayloadProcessingImage:  "quay.io/example/payload:test",
		MaaSAPIKeyCleanupImage:  "quay.io/example/cleanup:test",
		APIKeyMaxExpirationDays: "45",
	}

	err := applyPlatformParams(logr.Discard(), resources, params)
	require.NoError(t, err)

	assert.Nil(t, findResource(resources, GVKDeployment, PayloadProcessingName), "base deployment name should be renamed")
	requireResource(t, resources, GVKDeployment, PayloadProcessingDeploymentName(tenantID))
	requireResource(t, resources, GVKEnvoyFilter, PayloadProcessingEnvoyFilterName(tenantID))

	payloadDeployment := requireResource(t, resources, GVKDeployment, PayloadProcessingDeploymentName(tenantID))
	assert.Equal(t, "tenant-gateway", requireEnvVarValue(t, payloadDeployment, "payload-processing", "GATEWAY_NAME"))
	assert.Equal(t, appNamespace, requireEnvVarValue(t, payloadDeployment, "payload-processing", "TENANT_NAMESPACE"))
	// Non-default tenant must have DISABLE_EXTERNAL_MODEL_CONTROLLER=true
	assert.Equal(t, "true", requireEnvVarValue(t, payloadDeployment, "payload-processing", "DISABLE_EXTERNAL_MODEL_CONTROLLER"))
	assert.Equal(t, PayloadProcessingDeploymentName(tenantID), requireDeploymentSelectorLabel(t, payloadDeployment, LabelTenantInstance))

	payloadBeforeDeployment := requireResource(t, resources, GVKDeployment, PayloadPreProcessingDeploymentName(tenantID))
	assert.Equal(t, PayloadPreProcessingDeploymentName(tenantID), requireDeploymentSelectorLabel(t, payloadBeforeDeployment, LabelTenantInstance))
	assert.Equal(t, "gateway-ns", requireEnvVarValue(t, payloadBeforeDeployment, PayloadPreProcessingName, "GATEWAY_NAMESPACE"))
	assert.Equal(t, "tenant-gateway", requireEnvVarValue(t, payloadBeforeDeployment, PayloadPreProcessingName, "GATEWAY_NAME"))
	assert.Equal(t, appNamespace, requireEnvVarValue(t, payloadBeforeDeployment, PayloadPreProcessingName, "TENANT_NAMESPACE"))
	// The pre-auth IPP of a non-default tenant must not run the cluster-wide ExternalModel controller either.
	assert.Equal(t, "true", requireEnvVarValue(t, payloadBeforeDeployment, PayloadPreProcessingName, "DISABLE_EXTERNAL_MODEL_CONTROLLER"))

	cronJob := requireResource(t, resources, GVKCronJob, MaaSAPIKeyCleanupCronJobName(tenantID))
	assert.Equal(t, "batch/v1", cronJob.GetAPIVersion())
	assert.Equal(t, "CronJob", cronJob.GetKind())
	assert.LessOrEqual(t, len(cronJob.GetName()), maxCronJobNameLength)
	assert.Equal(t, "maas-api-key-cleanup--engineering-data-scie-d1ba1fef", cronJob.GetName())

	// The short tenant name is the name that would have collided with the
	// previous bounded form. Render both tenants to ensure each has its own
	// cleanup CronJob in the shared application namespace.
	collidingResources := renderOverlayResources(t, appNamespace)
	collidingParams := params
	collidingParams.TenantIdentifier = collidingTenantID
	require.NoError(t, applyPlatformParams(logr.Discard(), collidingResources, collidingParams))
	collidingCronJob := requireResource(t, collidingResources, GVKCronJob, "maas-api-key-cleanup-engineering-data-scien-d1ba1fef")
	assert.NotEqual(t, cronJob.GetName(), collidingCronJob.GetName())

	gatewayPolicy := requireResource(t, resources, GVKNetworkPolicy, MaaSAPIGatewayNetworkPolicyName(tenantID))
	gatewayTargetSelector, found, err := unstructured.NestedMap(gatewayPolicy.Object, "spec", "podSelector")
	require.NoError(t, err)
	require.True(t, found)
	gatewayTargetLabels, ok := gatewayTargetSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, MaaSAPIDeploymentName(tenantID), gatewayTargetLabels[LabelTenantInstance])
}

func TestPatchMaaSAPIGatewayNetworkPolicyMissingIngressFailsClosed(t *testing.T) {
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata": map[string]any{
			"name": baseMaaSAPIGatewayNetworkPolicyName,
		},
		"spec": map[string]any{},
	}}

	err := patchMaaSAPIGatewayNetworkPolicy(policy, PlatformParams{
		GatewayNamespace: "gateway-ns",
		GatewayName:      "gateway-name",
	})

	require.ErrorContains(t, err, "ingress is missing")
}

func TestBuildPlatformParams_SkipIPPForPraxis(t *testing.T) {
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "ai-tenant-praxis",
			Labels: map[string]string{
				LabelManagedByAITenant: "true",
				LabelTenantName:        "praxis-team",
			},
		},
	}
	platformContext := PlatformContext{
		GatewayRef: maasv1alpha1.TenantGatewayRef{
			Namespace: "openshift-ingress",
			Name:      "praxis-gateway",
		},
		SkipIPP: true,
		Source:  "aitenant",
	}

	got, err := BuildPlatformParams(tenant, platformContext, "ai-tenant-praxis", "controller-ns", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
	require.NoError(t, err)
	assert.True(t, got.SkipIPP)
}

func TestPostRender_SkipIPPForPraxisTenant(t *testing.T) {
	rendered := renderOverlayResources(t, "ai-tenant-praxis")
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "ai-tenant-praxis",
			Labels: map[string]string{
				LabelManagedByAITenant: "true",
				LabelTenantName:        "praxis-team",
			},
		},
	}
	params := PlatformParams{ //nolint:gosec // APIKeyMaxExpirationDays is a duration setting, not a secret
		AppNamespace:                 "ai-tenant-praxis",
		ControllerNamespace:          "controller-ns",
		GatewayNamespace:             "openshift-ingress",
		GatewayName:                  "praxis-gateway",
		ClusterAudience:              "openshift-custom",
		TenantIdentifier:             "praxis-team",
		SubscriptionNamespace:        "ai-tenant-praxis",
		MaaSAPIImage:                 "quay.io/example/maas-api:test",
		PayloadProcessingImage:       "quay.io/example/payload:test",
		MaaSAPIKeyCleanupImage:       "quay.io/example/cleanup:test",
		APIKeyMaxExpirationDays:      "45",
		SkipIPP:                      true,
		PayloadProcessingAutoscaling: true,
	}

	resources, err := PostRender(context.Background(), logr.Discard(), tenant, rendered, params)
	require.NoError(t, err)

	requireResource(t, resources, GVKDeployment, "maas-api-praxis-team")
	requireResource(t, resources, GVKHTTPRoute, "maas-api-route-praxis-team")

	for _, r := range resources {
		if isIPPResource(r.GroupVersionKind(), r.GetName()) {
			t.Fatalf("unexpected IPP resource in praxis output: %s/%s", r.GetKind(), r.GetName())
		}
		if r.GroupVersionKind() == GVKHPA && strings.HasPrefix(r.GetName(), PayloadProcessingName) {
			t.Fatalf("unexpected payload-processing HPA in praxis output: %s", r.GetName())
		}
	}
}

func TestRenderKustomizeRemapsServiceMonitorServerName(t *testing.T) {
	const appNamespace = "odh-ai-gateway-infra"
	resources := renderOverlayResources(t, appNamespace)

	smGVK := schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}
	sm := requireResource(t, resources, smGVK, "maas-api-metrics")
	assert.Equal(t, appNamespace, sm.GetNamespace())

	endpoints, found, err := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, endpoints)
	ep, ok := endpoints[0].(map[string]any)
	require.True(t, ok)
	tlsCfg, ok := ep["tlsConfig"].(map[string]any)
	require.True(t, ok)
	got, ok := tlsCfg["serverName"].(string)
	require.True(t, ok)
	assert.Equal(t, "maas-api-metrics."+appNamespace+".svc", got)
}

func TestRenderKustomizeMetricsScraper(t *testing.T) {
	const appNamespace = "redhat-ai-gateway-infra"
	resources := renderOverlayResources(t, appNamespace)

	secret := requireResource(t, resources, schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, "maas-metrics-scraper-token")
	assert.Equal(t, appNamespace, secret.GetNamespace())
	assert.Equal(t, "kubernetes.io/service-account-token", secret.Object["type"])
	assert.Equal(t, "maas-metrics-scraper", secret.GetAnnotations()["kubernetes.io/service-account.name"])
	account := requireResource(t, resources, GVKServiceAccount, "maas-metrics-scraper")
	assert.Equal(t, appNamespace, account.GetNamespace())
	accountIndex, secretIndex := -1, -1
	for i := range resources {
		if resources[i].GetName() == account.GetName() && resources[i].GroupVersionKind() == GVKServiceAccount {
			accountIndex = i
		}
		if resources[i].GetName() == secret.GetName() && resources[i].GetKind() == "Secret" {
			secretIndex = i
		}
	}
	require.NotEqual(t, -1, accountIndex)
	require.NotEqual(t, -1, secretIndex)
	assert.Less(t, accountIndex, secretIndex, "the token controller needs the ServiceAccount before its Secret")

	for _, name := range []string{"maas-api-metrics", "maas-controller-metrics"} {
		monitor := requireResource(t, resources, GVKServiceMonitor, name)
		assert.Equal(t, appNamespace, monitor.GetNamespace())
		endpoints, found, err := unstructured.NestedSlice(monitor.Object, "spec", "endpoints")
		require.NoError(t, err)
		require.True(t, found)
		require.Len(t, endpoints, 1)
		endpoint, ok := endpoints[0].(map[string]any)
		require.True(t, ok)
		_, hasFile := endpoint["bearerTokenFile"]
		assert.False(t, hasFile)
		tokenName, found, err := unstructured.NestedString(endpoint, "authorization", "credentials", "name")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, secret.GetName(), tokenName)
		key, found, err := unstructured.NestedString(endpoint, "authorization", "credentials", "key")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "token", key)
	}
	controllerMonitor := requireResource(t, resources, GVKServiceMonitor, "maas-controller-metrics")
	selector, found, err := unstructured.NestedStringMap(controllerMonitor.Object, "spec", "selector", "matchLabels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, map[string]string{"control-plane": "maas-controller", "app": "maas-controller"}, selector)

	assert.Nil(t, findResource(resources, GVKClusterRoleBinding, "maas-metrics-scraper"))
}

func TestControllerMetricsMonitorTargetsControllerNamespace(t *testing.T) {
	const appNamespace = "redhat-ai-gateway-infra"
	resources := renderOverlayResources(t, appNamespace)
	monitor := requireResource(t, resources, GVKServiceMonitor, "maas-controller-metrics")
	disabled := false
	defaultTenant := &maasv1alpha1.MaasTenantConfig{Spec: maasv1alpha1.MaasTenantConfigSpec{
		Telemetry: &maasv1alpha1.TenantTelemetryConfig{Enabled: &disabled},
	}}

	configured, err := PostRender(context.Background(), logr.Discard(), defaultTenant,
		[]unstructured.Unstructured{*monitor}, PlatformParams{ControllerNamespace: "redhat-ods-applications"})
	require.NoError(t, err)
	require.Len(t, configured, 1)
	assert.Equal(t, appNamespace, configured[0].GetNamespace())
	matchNames, found, err := unstructured.NestedStringSlice(configured[0].Object, "spec", "namespaceSelector", "matchNames")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, []string{"redhat-ods-applications"}, matchNames)
	endpoints, found, err := unstructured.NestedSlice(configured[0].Object, "spec", "endpoints")
	require.NoError(t, err)
	require.True(t, found)
	endpoint, ok := endpoints[0].(map[string]any)
	require.True(t, ok)
	serverName, found, err := unstructured.NestedString(endpoint, "tlsConfig", "serverName")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "maas-controller-metrics.redhat-ods-applications.svc", serverName)

	teamTenant := &maasv1alpha1.Tenant{Spec: maasv1alpha1.TenantSpec{
		Telemetry: &maasv1alpha1.TenantTelemetryConfig{Enabled: &disabled},
	}}
	otherTenant, err := PostRender(context.Background(), logr.Discard(), teamTenant,
		[]unstructured.Unstructured{*monitor}, PlatformParams{ControllerNamespace: "redhat-ods-applications", TenantIdentifier: "team"})
	require.NoError(t, err)
	assert.Empty(t, otherTenant, "the shared controller must be scraped only once")
}

func TestXKSOverlayExcludesMetricsScraper(t *testing.T) {
	resources := renderPlatformOverlayResources(t, "xks", "opendatahub")
	assert.Nil(t, findResource(resources, GVKServiceMonitor, "maas-controller-metrics"))
	assert.Nil(t, findResource(resources, GVKServiceAccount, "maas-metrics-scraper"))
	assert.Nil(t, findResource(resources, schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, "maas-metrics-scraper-token"))
}

func renderOverlayResources(t *testing.T, appNamespace string) []unstructured.Unstructured {
	t.Helper()

	return renderPlatformOverlayResources(t, "odh", appNamespace)
}

func renderPlatformOverlayResources(t *testing.T, overlay, appNamespace string) []unstructured.Unstructured {
	t.Helper()

	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)

	overlayDir := filepath.Clean(filepath.Join(
		filepath.Dir(currentFile),
		"..", "..", "..", "..",
		"maas-api", "deploy", "overlays", overlay,
	))

	resources, err := RenderKustomize(overlayDir, appNamespace)
	require.NoError(t, err)

	return resources
}

func requireResource(t *testing.T, resources []unstructured.Unstructured, gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	t.Helper()

	if r := findResource(resources, gvk, name); r != nil {
		return r
	}

	t.Fatalf("resource %s %q not found", gvk.String(), name)
	return nil
}

func findResource(resources []unstructured.Unstructured, gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	for i := range resources {
		if resources[i].GroupVersionKind() == gvk && resources[i].GetName() == name {
			return &resources[i]
		}
	}
	return nil
}

func requireContainerImage(t *testing.T, r *unstructured.Unstructured, fields ...string) string {
	t.Helper()

	containers, found, err := unstructured.NestedSlice(r.Object, fields...)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, containers)

	firstContainer, ok := containers[0].(map[string]any)
	require.True(t, ok)

	image, ok := firstContainer["image"].(string)
	require.True(t, ok)
	return image
}

func requireContainerResources(t *testing.T, dep *unstructured.Unstructured) (requests, limits map[string]any) {
	t.Helper()

	containers, found, err := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, containers)

	cm, ok := containers[0].(map[string]any)
	require.True(t, ok)

	resources, ok := cm["resources"].(map[string]any)
	require.True(t, ok)

	if rawRequests, hasRequests := resources["requests"]; hasRequests {
		requests, ok = rawRequests.(map[string]any)
		require.True(t, ok)
	}
	if rawLimits, hasLimits := resources["limits"]; hasLimits {
		limits, ok = rawLimits.(map[string]any)
		require.True(t, ok)
	}
	return requests, limits
}

func requireEnvVarValue(t *testing.T, r *unstructured.Unstructured, containerName, envName string) string {
	t.Helper()

	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)

	for _, c := range containers {
		containerMap, ok := c.(map[string]any)
		require.True(t, ok)
		if containerMap["name"] != containerName {
			continue
		}

		envSlice, _ := containerMap["env"].([]any)
		for _, e := range envSlice {
			envMap, ok := e.(map[string]any)
			require.True(t, ok)
			if envMap["name"] == envName {
				value, ok := envMap["value"].(string)
				require.True(t, ok)
				return value
			}
		}
	}

	t.Fatalf("env var %q not found in container %q", envName, containerName)
	return ""
}

func assertContainerArg(t *testing.T, r *unstructured.Unstructured, containerName, wantArg string) {
	t.Helper()

	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)

	for _, c := range containers {
		containerMap, ok := c.(map[string]any)
		require.True(t, ok)
		if containerMap["name"] != containerName {
			continue
		}

		argsSlice, _ := containerMap["args"].([]any)
		for _, a := range argsSlice {
			arg, ok := a.(string)
			require.True(t, ok)
			if arg == wantArg {
				return
			}
		}
	}

	t.Fatalf("arg %q not found in container %q", wantArg, containerName)
}

func assertEnvVarAbsent(t *testing.T, r *unstructured.Unstructured, containerName, envName string) {
	t.Helper()

	containers, found, err := unstructured.NestedSlice(r.Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)

	containerFound := false
	for _, c := range containers {
		containerMap, ok := c.(map[string]any)
		require.True(t, ok)
		if containerMap["name"] != containerName {
			continue
		}
		containerFound = true

		envSlice, _ := containerMap["env"].([]any)
		for _, e := range envSlice {
			envMap, ok := e.(map[string]any)
			require.True(t, ok)
			assert.NotEqual(t, envName, envMap["name"], "env var %q should not be present in container %q", envName, containerName)
		}
		break
	}
	require.True(t, containerFound, "container %q not found", containerName)
}

func requirePodTemplateLabel(t *testing.T, r *unstructured.Unstructured, key string) string {
	t.Helper()

	labels, found, err := unstructured.NestedStringMap(r.Object, "spec", "template", "metadata", "labels")
	require.NoError(t, err)
	require.True(t, found)
	value, ok := labels[key]
	require.True(t, ok, "label %q not found on pod template", key)
	return value
}

func assertDeploymentNSPeerMatchLabels(t *testing.T, peer any, controllerNamespace string, expectedPodLabels map[string]any) {
	t.Helper()

	peerMap, ok := peer.(map[string]any)
	require.True(t, ok)
	nsSelector, ok := peerMap["namespaceSelector"].(map[string]any)
	require.True(t, ok)
	nsMatchLabels, ok := nsSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, controllerNamespace, nsMatchLabels["kubernetes.io/metadata.name"])
	podSelector, ok := peerMap["podSelector"].(map[string]any)
	require.True(t, ok)
	podMatchLabels, ok := podSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, expectedPodLabels, podMatchLabels)
}

func assertDeploymentNSPeerMatchExpressionsIn(t *testing.T, peer any, controllerNamespace, labelKey string, expectedValues []string) {
	t.Helper()

	peerMap, ok := peer.(map[string]any)
	require.True(t, ok)
	nsSelector, ok := peerMap["namespaceSelector"].(map[string]any)
	require.True(t, ok)
	nsMatchLabels, ok := nsSelector["matchLabels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, controllerNamespace, nsMatchLabels["kubernetes.io/metadata.name"])
	podSelector, ok := peerMap["podSelector"].(map[string]any)
	require.True(t, ok)
	expressions, ok := podSelector["matchExpressions"].([]any)
	require.True(t, ok)
	require.Len(t, expressions, 1)
	expr, ok := expressions[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, labelKey, expr["key"])
	assert.Equal(t, "In", expr["operator"])
	values, ok := expr["values"].([]any)
	require.True(t, ok)
	got := make([]string, len(values))
	for i, v := range values {
		got[i], ok = v.(string)
		require.True(t, ok)
	}
	assert.Equal(t, expectedValues, got)
}

func requireDeploymentSelectorLabel(t *testing.T, r *unstructured.Unstructured, key string) string {
	t.Helper()

	selector, found, err := unstructured.NestedStringMap(r.Object, "spec", "selector", "matchLabels")
	require.NoError(t, err)
	require.True(t, found)
	value, ok := selector[key]
	require.True(t, ok, "selector label %q not found", key)
	_, hasMaasAPIName := selector["app.kubernetes.io/name"]
	assert.False(t, hasMaasAPIName, "IPP deployment selector must not inherit maas-api labels from overlay")
	return value
}

func assertDeploymentSelectorLabelAbsent(t *testing.T, r *unstructured.Unstructured, key string) {
	t.Helper()

	selector, found, err := unstructured.NestedStringMap(r.Object, "spec", "selector", "matchLabels")
	require.NoError(t, err)
	require.True(t, found)
	_, ok := selector[key]
	assert.False(t, ok, "selector label %q should not be set on default IPP deployment", key)
}

func requireServiceSelectorLabel(t *testing.T, r *unstructured.Unstructured, key string) string {
	t.Helper()

	selector, found, err := unstructured.NestedStringMap(r.Object, "spec", "selector")
	require.NoError(t, err)
	require.True(t, found)
	value, ok := selector[key]
	require.True(t, ok, "selector label %q not found", key)
	return value
}

func TestPatchMaaSAPIServingCert_DefaultTenant(t *testing.T) {
	cert := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "Certificate",
		"metadata": map[string]any{
			"name":      "maas-api-serving-cert",
			"namespace": "redhat-ai-gateway-infra",
		},
		"spec": map[string]any{
			"secretName": "maas-api-serving-cert",
			"issuerRef": map[string]any{
				"name":  "rhai-ca-issuer",
				"kind":  "ClusterIssuer",
				"group": "cert-manager.io",
			},
			"dnsNames": []any{
				"maas-api.opendatahub.svc",
				"maas-api.opendatahub.svc.cluster.local",
			},
		},
	}}

	params := PlatformParams{
		AppNamespace:     "redhat-ai-gateway-infra",
		TenantIdentifier: "",
	}

	err := patchMaaSAPIServingCert(logr.Discard(), cert, params)
	require.NoError(t, err)

	assert.Equal(t, "maas-api-serving-cert", cert.GetName())

	secretName, _, _ := unstructured.NestedString(cert.Object, "spec", "secretName")
	assert.Equal(t, "maas-api-serving-cert", secretName)

	dnsNames, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	assert.Equal(t, []string{
		"maas-api.redhat-ai-gateway-infra.svc",
		"maas-api.redhat-ai-gateway-infra.svc.cluster.local",
	}, dnsNames)
}

func TestPatchMaaSAPIServingCert_MultiTenant(t *testing.T) {
	cert := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "Certificate",
		"metadata": map[string]any{
			"name":      "maas-api-serving-cert",
			"namespace": "redhat-ai-gateway-infra",
		},
		"spec": map[string]any{
			"secretName": "maas-api-serving-cert",
			"issuerRef": map[string]any{
				"name":  "rhai-ca-issuer",
				"kind":  "ClusterIssuer",
				"group": "cert-manager.io",
			},
			"dnsNames": []any{
				"maas-api.opendatahub.svc",
				"maas-api.opendatahub.svc.cluster.local",
			},
		},
	}}

	params := PlatformParams{
		AppNamespace:     "redhat-ai-gateway-infra",
		TenantIdentifier: "redteam",
	}

	err := patchMaaSAPIServingCert(logr.Discard(), cert, params)
	require.NoError(t, err)

	assert.Equal(t, "maas-api-serving-cert-redteam", cert.GetName())

	secretName, _, _ := unstructured.NestedString(cert.Object, "spec", "secretName")
	assert.Equal(t, "maas-api-serving-cert-redteam", secretName)

	dnsNames, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	assert.Equal(t, []string{
		"maas-api-redteam.redhat-ai-gateway-infra.svc",
		"maas-api-redteam.redhat-ai-gateway-infra.svc.cluster.local",
	}, dnsNames)
}

func TestBuildPlatformParams_PayloadProcessingSpec(t *testing.T) {
	t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "")
	t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "")
	t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "")

	platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "maas-default-gateway",
	}}

	t.Run("no payloadProcessing spec leaves defaults", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.False(t, got.PayloadProcessingAutoscaling)
		assert.Equal(t, int32(10), got.PayloadProcessingMaxReplicas)
		assert.Equal(t, int32(70), got.PayloadProcessingTargetCPU)
		assert.Equal(t, int32(80), got.PayloadProcessingTargetMemory)
		assert.Empty(t, got.Warnings)
	})

	t.Run("autoscaling enabled with defaults", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.True(t, got.PayloadProcessingAutoscaling)
		assert.Equal(t, int32(10), got.PayloadProcessingMaxReplicas)
		assert.Equal(t, int32(70), got.PayloadProcessingTargetCPU)
		assert.Equal(t, int32(80), got.PayloadProcessingTargetMemory)
		assert.Empty(t, got.Warnings)
	})

	t.Run("autoscaling with custom values", func(t *testing.T) {
		maxReplicas := int32(20)
		targetCPU := int32(60)
		targetMemory := int32(90)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{
						MaxReplicas:             &maxReplicas,
						TargetCPUUtilization:    &targetCPU,
						TargetMemoryUtilization: &targetMemory,
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.True(t, got.PayloadProcessingAutoscaling)
		assert.Equal(t, int32(20), got.PayloadProcessingMaxReplicas)
		assert.Equal(t, int32(60), got.PayloadProcessingTargetCPU)
		assert.Equal(t, int32(90), got.PayloadProcessingTargetMemory)
		assert.Empty(t, got.Warnings)
	})

	t.Run("replicas without autoscaling sets spec.replicas only", func(t *testing.T) {
		replicas := int32(3)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas: &replicas,
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.False(t, got.PayloadProcessingAutoscaling)
		require.NotNil(t, got.PayloadProcessingReplicas)
		assert.Equal(t, int32(3), *got.PayloadProcessingReplicas)
		assert.Empty(t, got.Warnings)
	})

	t.Run("replicas with autoscaling becomes minReplicas", func(t *testing.T) {
		replicas := int32(3)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas:    &replicas,
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.True(t, got.PayloadProcessingAutoscaling)
		require.NotNil(t, got.PayloadProcessingReplicas)
		assert.Equal(t, int32(3), *got.PayloadProcessingReplicas)
		assert.Empty(t, got.Warnings)
	})

	t.Run("minReplicas exceeding maxReplicas clamps max and warns", func(t *testing.T) {
		replicas := int32(20)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas:    &replicas,
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.True(t, got.PayloadProcessingAutoscaling)
		require.NotNil(t, got.PayloadProcessingReplicas)
		assert.Equal(t, int32(20), *got.PayloadProcessingReplicas)
		assert.Equal(t, int32(20), got.PayloadProcessingMaxReplicas, "maxReplicas should be clamped to match minReplicas")
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "exceeds spec.payloadProcessing.autoscaling.maxReplicas")
	})

	t.Run("spec replicas override annotation replicas", func(t *testing.T) {
		specReplicas := int32(5)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas: &specReplicas,
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationPayloadProcessingReplicas: "2",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.PayloadProcessingReplicas)
		assert.Equal(t, int32(5), *got.PayloadProcessingReplicas, "spec replicas should override annotation replicas")
	})
}

func TestBuildPlatformParams_PayloadPreProcessingSpec(t *testing.T) {
	t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "")
	t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "")
	t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "")

	platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "maas-default-gateway",
	}}

	t.Run("no payloadPreProcessing spec leaves defaults", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.False(t, got.PayloadPreProcessingAutoscaling)
		assert.Equal(t, int32(10), got.PayloadPreProcessingMaxReplicas)
		assert.Equal(t, int32(70), got.PayloadPreProcessingTargetCPU)
		assert.Equal(t, int32(80), got.PayloadPreProcessingTargetMemory)
		assert.Nil(t, got.PayloadPreProcessingReplicas)
		assert.Nil(t, got.PayloadPreProcessingResources)
	})

	t.Run("replicas and resources without autoscaling", func(t *testing.T) {
		replicas := int32(2)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadPreProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas: &replicas,
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("200m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.False(t, got.PayloadPreProcessingAutoscaling)
		require.NotNil(t, got.PayloadPreProcessingReplicas)
		assert.Equal(t, int32(2), *got.PayloadPreProcessingReplicas)
		require.NotNil(t, got.PayloadPreProcessingResources)
		assert.Equal(t, resource.MustParse("200m"), got.PayloadPreProcessingResources.Requests[corev1.ResourceCPU])
		assert.Empty(t, got.Warnings)
	})

	t.Run("autoscaling with custom values and clamp", func(t *testing.T) {
		replicas := int32(20)
		maxReplicas := int32(15)
		targetCPU := int32(55)
		targetMemory := int32(85)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadPreProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas: &replicas,
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{
						MaxReplicas:             &maxReplicas,
						TargetCPUUtilization:    &targetCPU,
						TargetMemoryUtilization: &targetMemory,
					},
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.True(t, got.PayloadPreProcessingAutoscaling)
		require.NotNil(t, got.PayloadPreProcessingReplicas)
		assert.Equal(t, int32(20), *got.PayloadPreProcessingReplicas)
		assert.Equal(t, int32(20), got.PayloadPreProcessingMaxReplicas)
		assert.Equal(t, int32(55), got.PayloadPreProcessingTargetCPU)
		assert.Equal(t, int32(85), got.PayloadPreProcessingTargetMemory)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "exceeds spec.payloadPreProcessing.autoscaling.maxReplicas")
	})

	t.Run("spec replicas override annotation replicas", func(t *testing.T) {
		specReplicas := int32(4)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadPreProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas: &specReplicas,
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationPayloadPreProcessingReplicas: "2",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.PayloadPreProcessingReplicas)
		assert.Equal(t, int32(4), *got.PayloadPreProcessingReplicas)
	})
}

func TestPatchPreProcessingDeployment_AutoscalingSkipsReplicas(t *testing.T) {
	replicas := int32(5)
	deployment := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name":      "payload-pre-processing",
			"namespace": "openshift-ingress",
		},
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{
				"matchLabels": map[string]any{"app": "payload-pre-processing"},
			},
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{"app": "payload-pre-processing"},
				},
				"spec": map[string]any{
					"serviceAccountName": "payload-processing",
					"containers": []any{
						map[string]any{
							"name":  "payload-pre-processing",
							"image": "test-image",
						},
					},
					"volumes": []any{
						map[string]any{
							"name": "plugins-config-volume",
							"configMap": map[string]any{
								"name": "payload-processing-plugins",
							},
						},
					},
				},
			},
		},
	}}

	t.Run("without autoscaling replicas are set on deployment", func(t *testing.T) {
		dep := deployment.DeepCopy()
		params := PlatformParams{
			GatewayNamespace:             "openshift-ingress",
			PayloadPreProcessingReplicas: &replicas,
			PayloadProcessingImage:       "test-image",
		}
		err := patchPreProcessingDeployment(logr.Discard(), dep, params)
		require.NoError(t, err)
		r, _, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
		assert.Equal(t, int64(5), r)
	})

	t.Run("with autoscaling replicas are removed from deployment", func(t *testing.T) {
		dep := deployment.DeepCopy()
		params := PlatformParams{
			GatewayNamespace:                "openshift-ingress",
			PayloadPreProcessingReplicas:    &replicas,
			PayloadPreProcessingAutoscaling: true,
			PayloadProcessingImage:          "test-image",
		}
		err := patchPreProcessingDeployment(logr.Discard(), dep, params)
		require.NoError(t, err)
		_, found, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
		assert.False(t, found, "spec.replicas should be removed when autoscaling is enabled")
	})
}

func TestPatchPayloadProcessingDeployment_AutoscalingSkipsReplicas(t *testing.T) {
	replicas := int32(5)
	deployment := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name":      "payload-processing",
			"namespace": "openshift-ingress",
		},
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{
				"matchLabels": map[string]any{"app": "payload-processing"},
			},
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{"app": "payload-processing"},
				},
				"spec": map[string]any{
					"serviceAccountName": "payload-processing",
					"containers": []any{
						map[string]any{
							"name":  "payload-processing",
							"image": "test-image",
						},
					},
					"volumes": []any{
						map[string]any{
							"name": "plugins-config-volume",
							"configMap": map[string]any{
								"name": "payload-processing-plugins",
							},
						},
					},
				},
			},
		},
	}}

	t.Run("without autoscaling replicas are set on deployment", func(t *testing.T) {
		dep := deployment.DeepCopy()
		params := PlatformParams{
			GatewayNamespace:          "openshift-ingress",
			PayloadProcessingReplicas: &replicas,
			PayloadProcessingImage:    "test-image",
		}
		err := patchPayloadProcessingDeployment(logr.Discard(), dep, params)
		require.NoError(t, err)
		r, _, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
		assert.Equal(t, int64(5), r)
	})

	t.Run("with autoscaling replicas are removed from deployment", func(t *testing.T) {
		dep := deployment.DeepCopy()
		params := PlatformParams{
			GatewayNamespace:             "openshift-ingress",
			PayloadProcessingReplicas:    &replicas,
			PayloadProcessingAutoscaling: true,
			PayloadProcessingImage:       "test-image",
		}
		err := patchPayloadProcessingDeployment(logr.Discard(), dep, params)
		require.NoError(t, err)
		// spec.replicas should be absent so the HPA has sole ownership
		_, found, _ := unstructured.NestedInt64(dep.Object, "spec", "replicas")
		assert.False(t, found, "spec.replicas should be removed when autoscaling is enabled")
	})
}

func TestBuildPlatformParams_ResourceOverrides(t *testing.T) {
	t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "")
	t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "")
	t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "")

	platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "maas-default-gateway",
	}}

	t.Run("nil payloadProcessing yields nil resources", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.PayloadProcessingResources)
	})

	t.Run("payloadProcessing without resources yields nil resources", func(t *testing.T) {
		replicas := int32(2)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Replicas: &replicas,
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.PayloadProcessingResources)
	})

	t.Run("resources are resolved from spec", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
							corev1.ResourceCPU:    resource.MustParse("200m"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
							corev1.ResourceCPU:    resource.MustParse("2"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.PayloadProcessingResources)
		assert.Equal(t, resource.MustParse("2Gi"), got.PayloadProcessingResources.Limits[corev1.ResourceMemory])
		assert.Equal(t, resource.MustParse("256Mi"), got.PayloadProcessingResources.Requests[corev1.ResourceMemory])
	})

	t.Run("resources with limits-only", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.PayloadProcessingResources)
		assert.Equal(t, resource.MustParse("1Gi"), got.PayloadProcessingResources.Limits[corev1.ResourceMemory])
	})

	t.Run("resources coexist with autoscaling", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{},
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
							corev1.ResourceCPU:    resource.MustParse("200m"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.True(t, got.PayloadProcessingAutoscaling)
		require.NotNil(t, got.PayloadProcessingResources)
		assert.Equal(t, resource.MustParse("2Gi"), got.PayloadProcessingResources.Limits[corev1.ResourceMemory])
		assert.Empty(t, got.Warnings)
	})

	t.Run("autoscaling rejects limits-only resource override", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{},
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.True(t, got.PayloadProcessingAutoscaling)
		assert.Nil(t, got.PayloadProcessingResources)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "spec.payloadProcessing.resources.requests")
	})

	t.Run("autoscaling rejects missing cpu request", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
					Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{},
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.PayloadProcessingResources)
		require.Len(t, got.Warnings, 1)
		assert.Contains(t, got.Warnings[0], "requests.cpu")
	})
}

func TestSetContainerResources(t *testing.T) {
	makeDeployment := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "test-deploy"},
				"spec": map[string]any{
					"template": map[string]any{
						"spec": map[string]any{
							"containers": []any{
								map[string]any{
									"name":  "payload-processing",
									"image": "test-image",
									"resources": map[string]any{
										"requests": map[string]any{"memory": "64Mi", "cpu": "50m"},
										"limits":   map[string]any{"memory": "256Mi", "cpu": "500m"},
									},
								},
							},
						},
					},
				},
			},
		}
	}

	t.Run("full replacement sets all resource fields", func(t *testing.T) {
		dep := makeDeployment()
		res := &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("256Mi"),
				corev1.ResourceCPU:    resource.MustParse("200m"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("2Gi"),
				corev1.ResourceCPU:    resource.MustParse("2"),
			},
		}

		err := setContainerResources(dep, "payload-processing", res)
		require.NoError(t, err)

		requests, limits := requireContainerResources(t, dep)
		assert.Equal(t, "256Mi", requests["memory"])
		assert.Equal(t, "200m", requests["cpu"])
		assert.Equal(t, "2Gi", limits["memory"])
		assert.Equal(t, "2", limits["cpu"])
	})

	t.Run("limits-only replaces entire block", func(t *testing.T) {
		dep := makeDeployment()
		res := &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
		}

		err := setContainerResources(dep, "payload-processing", res)
		require.NoError(t, err)

		requests, limits := requireContainerResources(t, dep)
		assert.Nil(t, requests, "requests should be absent when only limits are set (full replacement)")
		assert.Equal(t, "1Gi", limits["memory"])
	})

	t.Run("container not found returns error", func(t *testing.T) {
		dep := makeDeployment()
		res := &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
		}

		err := setContainerResources(dep, "nonexistent-container", res)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nonexistent-container")
	})

	t.Run("resource claims are rejected", func(t *testing.T) {
		dep := makeDeployment()
		res := &corev1.ResourceRequirements{
			Claims: []corev1.ResourceClaim{{Name: "gpu"}},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
		}

		err := setContainerResources(dep, "payload-processing", res)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resource claims are not supported")
	})
}

func TestPatchPayloadProcessingDeployment_Resources(t *testing.T) {
	makeDeployment := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata": map[string]any{
					"name":      "payload-processing",
					"namespace": "openshift-ingress",
				},
				"spec": map[string]any{
					"replicas": int64(1),
					"selector": map[string]any{
						"matchLabels": map[string]any{"app": "payload-processing"},
					},
					"template": map[string]any{
						"metadata": map[string]any{
							"labels": map[string]any{"app": "payload-processing"},
						},
						"spec": map[string]any{
							"serviceAccountName": "payload-processing",
							"containers": []any{
								map[string]any{
									"name":  "payload-processing",
									"image": "test-image",
									"resources": map[string]any{
										"requests": map[string]any{"memory": "64Mi", "cpu": "50m"},
										"limits":   map[string]any{"memory": "256Mi", "cpu": "500m"},
									},
								},
							},
							"volumes": []any{
								map[string]any{
									"name": "plugins-config-volume",
									"configMap": map[string]any{
										"name": "payload-processing-plugins",
									},
								},
							},
						},
					},
				},
			},
		}
	}

	t.Run("nil resources preserves kustomize defaults", func(t *testing.T) {
		dep := makeDeployment()
		params := PlatformParams{
			GatewayNamespace:       "openshift-ingress",
			PayloadProcessingImage: "test-image",
		}

		err := patchPayloadProcessingDeployment(logr.Discard(), dep, params)
		require.NoError(t, err)

		_, limits := requireContainerResources(t, dep)
		assert.Equal(t, "256Mi", limits["memory"])
	})

	t.Run("resource overrides are applied", func(t *testing.T) {
		dep := makeDeployment()
		params := PlatformParams{
			GatewayNamespace:       "openshift-ingress",
			PayloadProcessingImage: "test-image",
			PayloadProcessingResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("256Mi"),
					corev1.ResourceCPU:    resource.MustParse("200m"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("2Gi"),
					corev1.ResourceCPU:    resource.MustParse("2"),
				},
			},
		}

		err := patchPayloadProcessingDeployment(logr.Discard(), dep, params)
		require.NoError(t, err)

		requests, limits := requireContainerResources(t, dep)
		assert.Equal(t, "2Gi", limits["memory"])
		assert.Equal(t, "2", limits["cpu"])
		assert.Equal(t, "256Mi", requests["memory"])
		assert.Equal(t, "200m", requests["cpu"])
	})
}

func TestBuildPlatformParams_MaasAPIConfig(t *testing.T) {
	t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "")
	t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "")
	t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "")

	platformContext := PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "openshift-ingress",
		Name:      "maas-default-gateway",
	}}

	t.Run("nil maasApi yields nil resources", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.MaaSAPIResources)
	})

	t.Run("resources are resolved from spec", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				MaasAPI: &maasv1alpha1.TenantMaasAPIConfig{
					Resources: &maasv1alpha1.TenantResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
							corev1.ResourceCPU:    resource.MustParse("200m"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("1Gi"),
							corev1.ResourceCPU:    resource.MustParse("1"),
						},
					},
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.MaaSAPIResources)
		assert.Equal(t, resource.MustParse("1Gi"), got.MaaSAPIResources.Limits[corev1.ResourceMemory])
		assert.Equal(t, resource.MustParse("256Mi"), got.MaaSAPIResources.Requests[corev1.ResourceMemory])
	})

	t.Run("spec replicas override annotation", func(t *testing.T) {
		replicas := int32(4)
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				MaasAPI: &maasv1alpha1.TenantMaasAPIConfig{
					Replicas: &replicas,
				},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationMaaSAPIReplicas: "3",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.MaaSAPIReplicas)
		assert.Equal(t, int32(4), *got.MaaSAPIReplicas)
	})

	t.Run("annotation replicas used when spec omits replicas", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{
			Spec: maasv1alpha1.MaasTenantConfigSpec{
				MaasAPI: &maasv1alpha1.TenantMaasAPIConfig{},
			},
		}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")
		tenant.SetAnnotations(map[string]string{
			AnnotationMaaSAPIReplicas: "3",
		})

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		require.NotNil(t, got.MaaSAPIReplicas)
		assert.Equal(t, int32(3), *got.MaaSAPIReplicas)
	})

	t.Run("nil replicas when spec and annotation absent", func(t *testing.T) {
		tenant := &maasv1alpha1.MaasTenantConfig{}
		tenant.SetNamespace("models-as-a-service")
		tenant.SetName("default-tenant")

		got, err := BuildPlatformParams(tenant, platformContext, "opendatahub", "opendatahub", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
		require.NoError(t, err)
		assert.Nil(t, got.MaaSAPIReplicas)
	})
}

func TestPatchMaaSAPIDeployment_Resources(t *testing.T) {
	makeDeployment := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]any{
				"spec": map[string]any{
					"template": map[string]any{
						"spec": map[string]any{
							"containers": []any{
								map[string]any{
									"name": "maas-api",
									"resources": map[string]any{
										"requests": map[string]any{
											"memory": "128Mi",
											"cpu":    "100m",
										},
										"limits": map[string]any{
											"memory": "256Mi",
											"cpu":    "500m",
										},
									},
								},
							},
						},
					},
				},
			},
		}
	}

	t.Run("resource overrides are applied", func(t *testing.T) {
		dep := makeDeployment()
		params := PlatformParams{
			MaaSAPIImage: "quay.io/example/maas-api:test",
			MaaSAPIResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("256Mi"),
					corev1.ResourceCPU:    resource.MustParse("200m"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourceCPU:    resource.MustParse("1"),
				},
			},
		}

		err := patchMaaSAPIDeployment(logr.Discard(), dep, params)
		require.NoError(t, err)

		requests, limits := requireContainerResources(t, dep)
		assert.Equal(t, "1Gi", limits["memory"])
		assert.Equal(t, "1", limits["cpu"])
		assert.Equal(t, "256Mi", requests["memory"])
		assert.Equal(t, "200m", requests["cpu"])
	})
}

// TestAutoscalingWithoutReplicasKeepsASecondEndpoint covers the supported
// configuration where a tenant enables autoscaling but sets no replicas: the
// HPA owns the replica count, so the default minimum decides whether outlier
// detection has a second endpoint to fail over to. The pre-processor is
// fail-open and keeps a single endpoint on purpose.
func TestAutoscalingWithoutReplicasKeepsASecondEndpoint(t *testing.T) {
	t.Setenv("RELATED_IMAGE_ODH_MAAS_API_IMAGE", "quay.io/example/maas-api:test")
	t.Setenv("RELATED_IMAGE_ODH_AI_GATEWAY_PAYLOAD_PROCESSING_IMAGE", "quay.io/example/payload:test")
	t.Setenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE", "quay.io/example/cleanup:test")

	maxReplicas := int32(10)
	cpu := int32(70)

	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "models-as-a-service",
		},
		Spec: maasv1alpha1.MaasTenantConfigSpec{
			PayloadProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
				Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{
					MaxReplicas:          &maxReplicas,
					TargetCPUUtilization: &cpu,
				},
				Resources: &maasv1alpha1.TenantResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("300m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
			},
			PayloadPreProcessing: &maasv1alpha1.TenantPayloadProcessingConfig{
				Autoscaling: &maasv1alpha1.TenantAutoscalingConfig{
					MaxReplicas:          &maxReplicas,
					TargetCPUUtilization: &cpu,
				},
				Resources: &maasv1alpha1.TenantResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("150m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
				},
			},
		},
	}

	params, err := BuildPlatformParams(tenant, PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{
		Namespace: "gateway-ns",
		Name:      "custom-gateway",
	}}, "tenant-ns", "controller-ns", "https://kubernetes.default.svc", "opendatahub", logr.Discard())
	require.NoError(t, err)
	require.Nil(t, params.PayloadProcessingReplicas, "autoscaled tenant with no replicas leaves the count to the HPA")
	require.Nil(t, params.PayloadPreProcessingReplicas)

	var resources []unstructured.Unstructured
	require.NoError(t, configurePayloadProcessingHPA(logr.Discard(), &resources, params))
	require.NoError(t, configurePayloadPreProcessingHPA(logr.Discard(), &resources, params))

	payloadHPA := requireResource(t, resources, GVKHPA, PayloadProcessingHPAName(""))
	payloadMin, _, err := unstructured.NestedInt64(payloadHPA.Object, "spec", "minReplicas")
	require.NoError(t, err)
	assert.Equal(t, int64(2), payloadMin, "payload-processing needs two endpoints so an ejected one has a peer")

	preHPA := requireResource(t, resources, GVKHPA, PayloadPreProcessingHPAName(""))
	preMin, _, err := unstructured.NestedInt64(preHPA.Object, "spec", "minReplicas")
	require.NoError(t, err)
	assert.Equal(t, int64(1), preMin, "the fail-open pre-processor keeps a single endpoint")
}
