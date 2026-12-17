package tenantreconcile

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

func boolPtr(b bool) *bool { return &b }

func TestBuildTelemetryLabels(t *testing.T) {
	telemetryTenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "models-as-a-service",
			Labels: map[string]string{
				LabelTenantName:      "models-as-a-service",
				LabelTenantNamespace: "models-as-a-service",
			},
		},
	}
	tests := []struct {
		name           string
		config         *maasv1alpha1.TenantTelemetryConfig
		expectedLabels map[string]any
		absentKeys     []string
	}{
		{
			name:   "nil config uses defaults",
			config: nil,
			expectedLabels: map[string]any{
				"tenant_name":                 `"models-as-a-service"`,
				"tenant_namespace":            `"models-as-a-service"`,
				"subscription":                "auth.identity.selected_subscription",
				"cost_center":                 `has(auth.identity.subscription_info.costCenter) ? auth.identity.subscription_info.costCenter : ""`,
				"priority_class":              telemetryPriorityClassCEL,
				"identity_resolution_outcome": telemetryIdentityResolutionCEL,
				"organization_id":             `has(auth.identity.subscription_info.organizationId) ? auth.identity.subscription_info.organizationId : ""`,
				"model":                       "responseBodyJSON(\"/model\")",
			},
			absentKeys: []string{"user", "group", "subscription_namespace"},
		},
		{
			name: "captureGroup true emits groups_str path",
			config: &maasv1alpha1.TenantTelemetryConfig{
				Metrics: &maasv1alpha1.TenantMetricsConfig{
					CaptureGroup: boolPtr(true),
				},
			},
			expectedLabels: map[string]any{
				"group": "auth.identity.groups_str",
			},
		},
		{
			name: "captureGroup false omits group label",
			config: &maasv1alpha1.TenantTelemetryConfig{
				Metrics: &maasv1alpha1.TenantMetricsConfig{
					CaptureGroup: boolPtr(false),
				},
			},
			absentKeys: []string{"group"},
		},
		{
			name: "captureUser true emits userid path",
			config: &maasv1alpha1.TenantTelemetryConfig{
				Metrics: &maasv1alpha1.TenantMetricsConfig{
					CaptureUser: boolPtr(true),
				},
			},
			expectedLabels: map[string]any{
				"user": "auth.identity.userid",
			},
		},
		{
			name: "captureOrganization false omits organization_id",
			config: &maasv1alpha1.TenantTelemetryConfig{
				Metrics: &maasv1alpha1.TenantMetricsConfig{
					CaptureOrganization: boolPtr(false),
				},
			},
			absentKeys: []string{"organization_id"},
		},
		{
			name: "captureModelUsage false omits model",
			config: &maasv1alpha1.TenantTelemetryConfig{
				Metrics: &maasv1alpha1.TenantMetricsConfig{
					CaptureModelUsage: boolPtr(false),
				},
			},
			absentKeys: []string{"model"},
		},
		{
			name: "all flags enabled",
			config: &maasv1alpha1.TenantTelemetryConfig{
				Metrics: &maasv1alpha1.TenantMetricsConfig{
					CaptureGroup:        boolPtr(true),
					CaptureUser:         boolPtr(true),
					CaptureOrganization: boolPtr(true),
					CaptureModelUsage:   boolPtr(true),
				},
			},
			expectedLabels: map[string]any{
				"tenant_name":                 `"models-as-a-service"`,
				"tenant_namespace":            `"models-as-a-service"`,
				"subscription":                "auth.identity.selected_subscription",
				"cost_center":                 `has(auth.identity.subscription_info.costCenter) ? auth.identity.subscription_info.costCenter : ""`,
				"priority_class":              telemetryPriorityClassCEL,
				"identity_resolution_outcome": telemetryIdentityResolutionCEL,
				"organization_id":             `has(auth.identity.subscription_info.organizationId) ? auth.identity.subscription_info.organizationId : ""`,
				"user":                        "auth.identity.userid",
				"group":                       "auth.identity.groups_str",
				"model":                       "responseBodyJSON(\"/model\")",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labels := buildTelemetryLabels(logr.Discard(), tt.config, telemetryTenant)

			for k, v := range tt.expectedLabels {
				assert.Equal(t, v, labels[k], "label %q", k)
			}
			for _, k := range tt.absentKeys {
				assert.NotContains(t, labels, k, "label %q should be absent", k)
			}
		})
	}
}

func TestConfigureTelemetryPolicyResourcesIncludesProducerScope(t *testing.T) {
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "ai-tenant-redteam",
			Labels: map[string]string{
				LabelTenantName:      "redteam",
				LabelTenantNamespace: "ai-tenant-redteam",
			},
		},
	}
	var resources []unstructured.Unstructured
	params := PlatformParams{
		GatewayNamespace: "openshift-ingress",
		GatewayName:      "redteam",
		TenantIdentifier: "redteam",
	}

	require.NoError(t, configureTelemetryPolicyResources(logr.Discard(), tenant, &resources, params))
	require.Len(t, resources, 1)

	labels, found, err := unstructured.NestedMap(resources[0].Object,
		"spec", "metrics", "default", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, `"redteam"`, labels["tenant_name"])
	assert.Equal(t, `"ai-tenant-redteam"`, labels["tenant_namespace"])
	assert.Equal(t, "auth.identity.selected_subscription", labels["subscription"])
	assert.Equal(
		t,
		telemetryPriorityClassCEL,
		labels["priority_class"],
	)
	assert.Equal(
		t,
		telemetryIdentityResolutionCEL,
		labels["identity_resolution_outcome"],
	)
	assert.NotContains(t, labels, "subscription_namespace")
	assert.Contains(t, labels, "organization_id")
}

func TestBuildIstioTelemetryTagOverridesIncludesProducerScope(t *testing.T) {
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "ai-tenant-redteam",
			Labels:    map[string]string{LabelTenantName: "redteam"},
		},
	}
	overrides := buildIstioTelemetryTagOverrides(tenant, nil)
	assert.Equal(t, map[string]any{
		"operation": "UPSERT",
		"value":     `"redteam"`,
	}, overrides["tenant_name"])
	assert.Equal(t, map[string]any{
		"operation": "UPSERT",
		"value":     `"ai-tenant-redteam"`,
	}, overrides["tenant_namespace"])
	assert.Equal(t, map[string]any{
		"operation": "UPSERT",
		"value":     `request.headers["x-maas-subscription"]`,
	}, overrides["subscription"])
	assert.NotContains(t, overrides, "subscription_namespace")
	assert.Equal(t, map[string]any{
		"operation": "UPSERT",
		"value":     `request.headers["x-maas-organization-id"]`,
	}, overrides["organization_id"])
	assert.NotContains(t, overrides, "user")

	overrides = buildIstioTelemetryTagOverrides(tenant, &maasv1alpha1.TenantTelemetryConfig{
		Metrics: &maasv1alpha1.TenantMetricsConfig{CaptureUser: boolPtr(true)},
	})
	assert.NotContains(t, overrides, "user")

	overrides = buildIstioTelemetryTagOverrides(tenant, &maasv1alpha1.TenantTelemetryConfig{
		Metrics: &maasv1alpha1.TenantMetricsConfig{CaptureOrganization: boolPtr(false)},
	})
	assert.NotContains(t, overrides, "organization_id")

	overrides = buildIstioTelemetryTagOverrides(tenant, nil)
	assert.NotContains(t, overrides, "user")
}

func TestConfigurePayloadProcessingHPA(t *testing.T) {
	t.Run("no HPA appended when autoscaling disabled", func(t *testing.T) {
		var resources []unstructured.Unstructured
		params := PlatformParams{
			GatewayNamespace:             "openshift-ingress",
			PayloadProcessingAutoscaling: false,
		}
		err := configurePayloadProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		assert.Empty(t, resources)
	})

	t.Run("HPA appended with correct defaults", func(t *testing.T) {
		var resources []unstructured.Unstructured
		params := PlatformParams{
			GatewayNamespace:              "openshift-ingress",
			PayloadProcessingAutoscaling:  true,
			PayloadProcessingMaxReplicas:  10,
			PayloadProcessingTargetCPU:    70,
			PayloadProcessingTargetMemory: 80,
		}
		err := configurePayloadProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		require.Len(t, resources, 1)

		hpa := resources[0]
		assert.Equal(t, "HorizontalPodAutoscaler", hpa.GetKind())
		assert.Equal(t, "payload-processing", hpa.GetName())
		assert.Equal(t, "openshift-ingress", hpa.GetNamespace())

		targetName, _, _ := unstructured.NestedString(hpa.Object, "spec", "scaleTargetRef", "name")
		assert.Equal(t, "payload-processing", targetName)

		// Two endpoints are the floor: outlier detection cannot eject the only
		// endpoint when the ejection cap is 50%.
		minReplicas, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "minReplicas")
		assert.Equal(t, int64(2), minReplicas)

		maxReplicas, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "maxReplicas")
		assert.Equal(t, int64(10), maxReplicas)
	})

	t.Run("maxReplicas below the floor is raised to it", func(t *testing.T) {
		// A tenant can enable autoscaling without replicas and cap maxReplicas
		// at 1. The floor of 2 would otherwise produce minReplicas > maxReplicas,
		// which the API server rejects.
		var resources []unstructured.Unstructured
		params := PlatformParams{
			GatewayNamespace:              "openshift-ingress",
			PayloadProcessingAutoscaling:  true,
			PayloadProcessingMaxReplicas:  1,
			PayloadProcessingTargetCPU:    70,
			PayloadProcessingTargetMemory: 80,
		}
		err := configurePayloadProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		require.Len(t, resources, 1)

		hpa := resources[0]
		minR, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "minReplicas")
		maxR, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "maxReplicas")
		assert.Equal(t, int64(2), minR)
		assert.Equal(t, int64(2), maxR, "maxReplicas must not stay below minReplicas")
	})

	t.Run("HPA uses replicas as minReplicas", func(t *testing.T) {
		var resources []unstructured.Unstructured
		replicas := int32(3)
		params := PlatformParams{
			GatewayNamespace:              "openshift-ingress",
			PayloadProcessingAutoscaling:  true,
			PayloadProcessingReplicas:     &replicas,
			PayloadProcessingMaxReplicas:  15,
			PayloadProcessingTargetCPU:    60,
			PayloadProcessingTargetMemory: 75,
		}
		err := configurePayloadProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		require.Len(t, resources, 1)

		hpa := resources[0]
		minR, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "minReplicas")
		assert.Equal(t, int64(3), minR)

		maxR, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "maxReplicas")
		assert.Equal(t, int64(15), maxR)
	})

	t.Run("HPA uses tenant-specific names for non-default tenant", func(t *testing.T) {
		var resources []unstructured.Unstructured
		params := PlatformParams{
			GatewayNamespace:              "openshift-ingress",
			TenantIdentifier:              "redteam",
			PayloadProcessingAutoscaling:  true,
			PayloadProcessingMaxReplicas:  10,
			PayloadProcessingTargetCPU:    70,
			PayloadProcessingTargetMemory: 80,
		}
		err := configurePayloadProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		require.Len(t, resources, 1)

		hpa := resources[0]
		assert.Equal(t, "payload-processing-redteam", hpa.GetName())
		targetName, _, _ := unstructured.NestedString(hpa.Object, "spec", "scaleTargetRef", "name")
		assert.Equal(t, "payload-processing-redteam", targetName)
	})
}

func TestCleanupPayloadProcessingHPA(t *testing.T) {
	t.Run("no-op when autoscaling is enabled", func(t *testing.T) {
		params := PlatformParams{
			GatewayNamespace:             "openshift-ingress",
			PayloadProcessingAutoscaling: true,
		}
		// Should return nil without attempting any API calls
		err := cleanupPayloadProcessingHPA(context.Background(), nil, params, logr.Discard())
		require.NoError(t, err)
	})
}

func TestConfigurePayloadPreProcessingHPA(t *testing.T) {
	t.Run("no HPA appended when autoscaling disabled", func(t *testing.T) {
		var resources []unstructured.Unstructured
		params := PlatformParams{
			GatewayNamespace:                "openshift-ingress",
			PayloadPreProcessingAutoscaling: false,
		}
		err := configurePayloadPreProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		assert.Empty(t, resources)
	})

	t.Run("HPA appended with correct defaults", func(t *testing.T) {
		var resources []unstructured.Unstructured
		params := PlatformParams{
			GatewayNamespace:                 "openshift-ingress",
			PayloadPreProcessingAutoscaling:  true,
			PayloadPreProcessingMaxReplicas:  10,
			PayloadPreProcessingTargetCPU:    70,
			PayloadPreProcessingTargetMemory: 80,
		}
		err := configurePayloadPreProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		require.Len(t, resources, 1)

		hpa := resources[0]
		assert.Equal(t, "HorizontalPodAutoscaler", hpa.GetKind())
		assert.Equal(t, "payload-pre-processing", hpa.GetName())
		assert.Equal(t, "openshift-ingress", hpa.GetNamespace())

		targetName, _, _ := unstructured.NestedString(hpa.Object, "spec", "scaleTargetRef", "name")
		assert.Equal(t, "payload-pre-processing", targetName)

		minReplicas, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "minReplicas")
		assert.Equal(t, int64(1), minReplicas)

		maxReplicas, _, _ := unstructured.NestedInt64(hpa.Object, "spec", "maxReplicas")
		assert.Equal(t, int64(10), maxReplicas)
	})

	t.Run("HPA uses tenant-specific names for non-default tenant", func(t *testing.T) {
		var resources []unstructured.Unstructured
		params := PlatformParams{
			GatewayNamespace:                 "openshift-ingress",
			TenantIdentifier:                 "redteam",
			PayloadPreProcessingAutoscaling:  true,
			PayloadPreProcessingMaxReplicas:  10,
			PayloadPreProcessingTargetCPU:    70,
			PayloadPreProcessingTargetMemory: 80,
		}
		err := configurePayloadPreProcessingHPA(logr.Discard(), &resources, params)
		require.NoError(t, err)
		require.Len(t, resources, 1)

		hpa := resources[0]
		assert.Equal(t, "payload-pre-processing-redteam", hpa.GetName())
		targetName, _, _ := unstructured.NestedString(hpa.Object, "spec", "scaleTargetRef", "name")
		assert.Equal(t, "payload-pre-processing-redteam", targetName)
	})
}

func TestCleanupPayloadPreProcessingHPA(t *testing.T) {
	t.Run("no-op when autoscaling is enabled", func(t *testing.T) {
		params := PlatformParams{
			GatewayNamespace:                "openshift-ingress",
			PayloadPreProcessingAutoscaling: true,
		}
		err := cleanupPayloadPreProcessingHPA(context.Background(), nil, params, logr.Discard())
		require.NoError(t, err)
	})
}

func TestIsIPPResource(t *testing.T) {
	tests := []struct {
		name     string
		gvk      schema.GroupVersionKind
		resName  string
		expected bool
	}{
		{name: "payload-processing deployment", gvk: GVKDeployment, resName: PayloadProcessingName, expected: true},
		{name: "payload-pre-processing deployment", gvk: GVKDeployment, resName: PayloadPreProcessingName, expected: true},
		{name: "payload-processing envoy filter", gvk: GVKEnvoyFilter, resName: PayloadProcessingName, expected: true},
		{name: "payload-processing plugins configmap", gvk: GVKConfigMap, resName: PayloadProcessingPluginsConfigMapName, expected: true},
		{name: "maas-api deployment", gvk: GVKDeployment, resName: baseMaaSAPIDeploymentName, expected: false},
		{name: "gateway default deny policy", gvk: GVKTokenRateLimitPolicy, resName: baseGatewayTokenRateLimitDefaultDenyPolicyName, expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isIPPResource(tt.gvk, tt.resName))
		})
	}
}

// defaultDenyApplies compiles the `when` predicate of the gateway-default-deny limit and
// reports whether the zero-token limit applies to a request path. request.path carries
// the query string and request.url_path does not.
func defaultDenyApplies(t *testing.T, policy *unstructured.Unstructured) func(path string) bool {
	t.Helper()

	when, found, err := unstructured.NestedSlice(policy.Object, "spec", "defaults", "limits", "deny-all-by-default", "when")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, when, 1)
	condition, ok := when[0].(map[string]any)
	require.True(t, ok)
	predicate, ok := condition["predicate"].(string)
	require.True(t, ok)

	env, err := cel.NewEnv(cel.Variable("request", cel.DynType))
	require.NoError(t, err)
	ast, issues := env.Compile(predicate)
	require.NoError(t, issues.Err())
	program, err := env.Program(ast)
	require.NoError(t, err)

	return func(path string) bool {
		t.Helper()
		urlPath, _, _ := strings.Cut(path, "?")
		out, _, err := program.Eval(map[string]any{"request": map[string]any{"path": path, "url_path": urlPath}})
		require.NoError(t, err)
		applies, ok := out.Value().(bool)
		require.True(t, ok)
		return applies
	}
}

// batch-gateway serves the Batch API on the MaaS Gateway and its route has no
// TokenRateLimitPolicy of its own, so the zero-token fallback must let its paths through
// on the default Gateway and in each tenant Gateway's renamed copy, with or without a
// query string.
func TestGatewayDefaultDenyExemptsBatchPaths(t *testing.T) {
	for _, overlay := range []string{"odh", "xks"} {
		for _, tenantID := range []string{"", "redteam"} {
			t.Run(overlay+"/tenant="+tenantID, func(t *testing.T) {
				resources := postRenderTenant(t, overlay, tenantID)
				policy := requireResource(t, resources, GVKTokenRateLimitPolicy, GatewayTokenRateLimitDefaultDenyPolicyName(tenantID))
				denied := defaultDenyApplies(t, policy)

				for _, path := range []string{
					"/v1/batches",
					"/v1/batches?limit=20&after=batch_abc",
					"/v1/batches/",
					"/v1/batches/batch_abc",
					"/v1/batches/batch_abc/cancel",
					"/v1/files",
					"/v1/files?purpose=batch",
					"/v1/files/file-abc",
					"/v1/files/file-abc/content",
				} {
					assert.False(t, denied(path), "%s must be exempt", path)
				}
				// Inference without a per-route TokenRateLimitPolicy stays denied. So does
				// a path that only shares a prefix with a batch path, such as a model
				// named filesystem in a namespace named v1.
				for _, path := range []string{
					"/v1/chat/completions",
					"/v1/completions",
					"/v1/embeddings",
					"/v1/responses",
					"/llm/model-a/v1/chat/completions",
					"/v1/batchesx",
					"/v1/batches-archive/v1/chat/completions",
					"/v1/filesystem/v1/chat/completions",
					"/v1/files-summarizer?purpose=batch",
				} {
					assert.True(t, denied(path), "%s must stay denied", path)
				}
			})
		}
	}
}
