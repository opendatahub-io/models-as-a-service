package tenantreconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"runtime"
	"strings"
	"testing"

	matchingv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/common/matching/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"

	_ "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/common/matcher/action/v3"
	_ "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/header_to_metadata/v3"
)

const (
	envoyPreAuthFilter       = "envoy.filters.http.header_to_metadata.request-id"
	envoyCompressorFilter    = "envoy.filters.http.compressor"
	envoyDecompressorFilter  = "envoy.filters.http.decompressor"
	envoyIdentityStripFilter = "envoy.filters.http.header_to_metadata.llm-d-identity"
	envoyRouterFilter        = "envoy.filters.http.router"
)

func TestGatewayContentEncodingEnvoyFilterName(t *testing.T) {
	assert.Equal(t, "maas-gateway-encoding", GatewayContentEncodingEnvoyFilterName(""))
	assert.Equal(t, "maas-gateway-encoding-redteam", GatewayContentEncodingEnvoyFilterName("redteam"))

	// AITenant names are capped at 41 characters so every per-tenant name fits in 63.
	longest := strings.Repeat("a", 41)
	assert.LessOrEqual(t, len(GatewayContentEncodingEnvoyFilterName(longest)), 63)
}

// The compressor and decompressor only work around every other HTTP filter, so their
// EnvoyFilter has to be applied after every other one this repo ships. Istio orders equal
// priorities by creation time, which differs between a fresh install and an upgrade.
func TestGatewayContentEncodingEnvoyFilterIsAppliedLast(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	manifests := os.DirFS(filepath.Join(filepath.Dir(currentFile), "..", "..", "..", "..", "deployment"))

	priorities := map[string]int64{}
	err := fs.WalkDir(manifests, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		data, err := fs.ReadFile(manifests, path)
		if err != nil || !bytes.Contains(data, []byte("kind: EnvoyFilter")) {
			return err
		}
		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		for {
			var doc struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					Priority int64 `json:"priority"`
				} `json:"spec"`
			}
			err = decoder.Decode(&doc)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			if doc.Kind == "EnvoyFilter" {
				priorities[doc.Metadata.Name] = doc.Spec.Priority
			}
		}
	})
	require.NoError(t, err)

	// The manifest, rendered without the controller, has to say what the controller writes.
	require.Contains(t, priorities, GatewayContentEncodingEnvoyFilterBaseName)
	assert.Equal(t, GatewayContentEncodingEnvoyFilterPriority, priorities[GatewayContentEncodingEnvoyFilterBaseName])
	delete(priorities, GatewayContentEncodingEnvoyFilterBaseName)

	// The two that insert HTTP filters first and in front of the router.
	require.Contains(t, priorities, PayloadProcessingName)
	require.Contains(t, priorities, baseUsageLogsEnvoyFilterName)
	for name, priority := range priorities {
		assert.Less(t, priority, GatewayContentEncodingEnvoyFilterPriority,
			"EnvoyFilter %s needs a lower priority than %s", name, GatewayContentEncodingEnvoyFilterBaseName)
	}
}

func TestGatewayContentEncodingEnvoyFilterRendered(t *testing.T) {
	tests := []struct {
		name     string
		tenantID string
		wantName string
	}{
		{name: "default tenant", tenantID: "", wantName: "maas-gateway-encoding"},
		{name: "AITenant", tenantID: "redteam", wantName: "maas-gateway-encoding-redteam"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resources := renderOverlayResources(t, "tenant-ns")
			params := PlatformParams{ //nolint:gosec // APIKeyMaxExpirationDays is a duration setting, not a secret
				AppNamespace:            "tenant-ns",
				ControllerNamespace:     "controller-ns",
				GatewayNamespace:        "gateway-ns",
				GatewayName:             "custom-gateway",
				TenantIdentifier:        tt.tenantID,
				SubscriptionNamespace:   "tenant-ns",
				MaaSAPIImage:            "quay.io/example/maas-api:test",
				PayloadProcessingImage:  "quay.io/example/payload:test",
				MaaSAPIKeyCleanupImage:  "quay.io/example/cleanup:test",
				APIKeyMaxExpirationDays: "45",
			}
			require.NoError(t, applyPlatformParams(logr.Discard(), resources, params))

			filter := requireResource(t, resources, GVKEnvoyFilter, tt.wantName)
			assert.Equal(t, "gateway-ns", filter.GetNamespace())

			labels, found, err := unstructured.NestedStringMap(filter.Object, "spec", "workloadSelector", "labels")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, map[string]string{"gateway.networking.k8s.io/gateway-name": "custom-gateway"}, labels)

			priority, found, err := unstructured.NestedInt64(filter.Object, "spec", "priority")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, GatewayContentEncodingEnvoyFilterPriority, priority)

			// Against what is applied, not the manifests: the controller writes the
			// payload-processing priority itself.
			others := 0
			for i := range resources {
				other := &resources[i]
				if other.GroupVersionKind() != GVKEnvoyFilter || other.GetName() == tt.wantName {
					continue
				}
				others++
				otherPriority, _, err := unstructured.NestedInt64(other.Object, "spec", "priority")
				require.NoError(t, err)
				assert.Less(t, otherPriority, priority,
					"EnvoyFilter %s would be applied after %s", other.GetName(), tt.wantName)
			}
			assert.NotZero(t, others, "no other EnvoyFilter was rendered to compare with")

			patches, found, err := unstructured.NestedSlice(filter.Object, "spec", "configPatches")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, patches, 4)

			var filterNames []string
			for _, patchValue := range patches {
				patch, ok := patchValue.(map[string]any)
				require.True(t, ok, "config patch is not an object")
				name, _, err := unstructured.NestedString(patch, "patch", "value", "name")
				require.NoError(t, err)
				filterNames = append(filterNames, name)
			}
			assert.Equal(t, []string{
				envoyPreAuthFilter,
				envoyCompressorFilter,
				envoyDecompressorFilter,
				envoyIdentityStripFilter,
			}, filterNames)

			// Although this pre-auth patch is declared first, its INSERT_FIRST operation is
			// followed by the compressor's INSERT_FIRST, leaving compressor -> pre-auth.
			preAuth := requireHTTPFilterPatch(t, patches, envoyPreAuthFilter)
			assert.Equal(t, "INSERT_FIRST", nestedString(t, preAuth, "patch", "operation"))
			_, preAuthAnchor, err := unstructured.NestedMap(
				preAuth, "match", "listener", "filterChain", "filter", "subFilter")
			require.NoError(t, err)
			assert.False(t, preAuthAnchor, "pre-auth normalization must not depend on another filter's name")
			preAuthRules, found, err := unstructured.NestedSlice(
				preAuth, "patch", "value", "typed_config", "request_rules")
			require.NoError(t, err)
			require.True(t, found)
			requestIDRule, ok := preAuthRules[0].(map[string]any)
			require.True(t, ok, "request-ID rule is not an object")
			assert.Equal(t, "X-Request-ID", nestedString(t, requestIDRule, "header"))
			assert.Equal(t, `^([A-Za-z0-9._-]{1,128})(,.*)?$`, nestedString(
				t, requestIDRule, "on_header_present", "regex_value_rewrite", "pattern", "regex"))
			assert.Equal(t, int64(1024), nestedInt64(
				t, requestIDRule, "on_header_present", "regex_value_rewrite", "pattern", "google_re2", "max_program_size"))
			assert.LessOrEqual(t, int64(regexpProgramSize(t, `^([A-Za-z0-9._-]{1,128})(,.*)?$`)), int64(1024),
				"request-ID regex must fit within the configured RE2 program budget")
			assert.Equal(t, `\1`, nestedString(
				t, requestIDRule, "on_header_present", "regex_value_rewrite", "substitution"))
			preAuthRemovedHeaders := map[string]bool{}
			for _, ruleValue := range preAuthRules[1:] {
				rule, ok := ruleValue.(map[string]any)
				require.True(t, ok, "pre-auth request rule is not an object")
				header, _, err := unstructured.NestedString(rule, "header")
				require.NoError(t, err)
				remove, found, err := unstructured.NestedBool(rule, "remove")
				require.NoError(t, err)
				require.True(t, found, "pre-auth rule %s has no remove setting", header)
				action, hasAction, err := unstructured.NestedMap(rule, "on_header_present")
				require.NoError(t, err)
				require.True(t, hasAction, "pre-auth removal rule %s has no action", header)
				assert.Equal(t, "envoy.filters.http.header_to_metadata.pre-auth-strip",
					nestedString(t, action, "metadata_namespace"),
					"pre-auth rule %s must use the isolated strip namespace", header)
				assert.NotEmpty(t, nestedString(t, action, "key"),
					"pre-auth rule %s has no metadata key", header)
				assert.Equal(t, "removed", nestedString(t, action, "value"),
					"pre-auth rule %s must not store the client-supplied value", header)
				preAuthRemovedHeaders[header] = remove
			}
			for _, header := range []string{
				"X-LLM-D-Inference-Priority-Class",
				"X-Gateway-Inference-Fairness-Id",
				"X-LLM-D-Inference-Fairness-Id",
				"X-MaaS-Identity-Resolution-Outcome",
			} {
				assert.True(t, preAuthRemovedHeaders[header], "pre-auth filter does not remove %s", header)
			}
			for _, header := range []string{
				"X-MaaS-Group",
				"X-MaaS-KeyName",
				"X-MaaS-Cost-Center",
				"X-MaaS-Username",
				"X-MaaS-Organization-Id",
			} {
				assert.NotContains(t, preAuthRemovedHeaders, header,
					"pre-auth filter must let Authorino deny client-supplied %s", header)
			}
			assert.NotContains(t, preAuthRemovedHeaders, "X-MaaS-Subscription",
				"token requests must retain their explicit subscription selector")

			// The compressor goes first in the chain, so it is the last filter to see a
			// response. It must not be anchored on a filter whose name another component owns.
			compressor := requireHTTPFilterPatch(t, patches, envoyCompressorFilter)
			assert.Equal(t, "INSERT_FIRST", nestedString(t, compressor, "patch", "operation"))
			_, anchored, err := unstructured.NestedMap(compressor, "match", "listener", "filterChain", "filter", "subFilter")
			require.NoError(t, err)
			assert.False(t, anchored, "INSERT_FIRST must not depend on another filter's name")
			assert.Equal(t,
				"type.googleapis.com/envoy.extensions.compression.gzip.compressor.v3.Gzip",
				nestedString(t, compressor, "patch", "value", "typed_config", "compressor_library", "typed_config", "@type"))
			// Without this the provider still sees the client's Accept-Encoding and may
			// answer with an encoding the decompressor cannot decode.
			assert.True(t, nestedBool(t, compressor,
				"patch", "value", "typed_config", "response_direction_config", "remove_accept_encoding_header"))

			// The decompressor goes right in front of the router, so it is the first filter
			// to see a response.
			decompressor := requireHTTPFilterPatch(t, patches, envoyDecompressorFilter)
			assert.Equal(t, "INSERT_BEFORE", nestedString(t, decompressor, "patch", "operation"))
			assert.Equal(t, envoyRouterFilter,
				nestedString(t, decompressor, "match", "listener", "filterChain", "filter", "subFilter", "name"))
			assert.Equal(t,
				"type.googleapis.com/envoy.extensions.compression.gzip.decompressor.v3.Gzip",
				nestedString(t, decompressor, "patch", "value", "typed_config", "decompressor_library", "typed_config", "@type"))
			assert.True(t, nestedBool(t, decompressor,
				"patch", "value", "typed_config", "response_direction_config", "common_config", "ignore_no_transform_header"))
			// Envoy's default of 100 truncates a long, highly repetitive completion.
			inflateRatio, found, err := unstructured.NestedInt64(decompressor,
				"patch", "value", "typed_config", "decompressor_library", "typed_config", "max_inflate_ratio")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, int64(1032), inflateRatio)
			// The provider is not asked for gzip: RHCL 1.4 does not count a response the
			// decompressor decoded.
			assert.False(t, nestedBool(t, decompressor,
				"patch", "value", "typed_config", "request_direction_config", "advertise_accept_encoding"))
			// Request bodies stay as the client sent them.
			assert.False(t, nestedBool(t, decompressor,
				"patch", "value", "typed_config", "request_direction_config", "common_config", "enabled", "default_value"))

			// The identity strip runs after the EPP and immediately before the router,
			// so tenant identity reaches llm-d but not the selected provider.
			identityStrip := requireHTTPFilterPatch(t, patches, envoyIdentityStripFilter)
			assert.Equal(t, "INSERT_BEFORE", nestedString(t, identityStrip, "patch", "operation"))
			assert.Equal(t, envoyRouterFilter,
				nestedString(t, identityStrip, "match", "listener", "filterChain", "filter", "subFilter", "name"))
			assert.Equal(t, "type.googleapis.com/envoy.extensions.common.matching.v3.ExtensionWithMatcher",
				nestedString(t, identityStrip, "patch", "value", "typed_config", "@type"))
			typedConfig, found, err := unstructured.NestedMap(
				identityStrip, "patch", "value", "typed_config")
			require.NoError(t, err)
			require.True(t, found)
			delete(typedConfig, "@type")
			typedConfigJSON, err := json.Marshal(typedConfig)
			require.NoError(t, err)
			var extensionWithMatcher matchingv3.ExtensionWithMatcher
			require.NoError(t, protojson.Unmarshal(typedConfigJSON, &extensionWithMatcher),
				"identity strip config: %s", typedConfigJSON)
			require.NoError(t, extensionWithMatcher.ValidateAll())
			rules, found, err := unstructured.NestedSlice(
				identityStrip, "patch", "value", "typed_config", "extension_config", "typed_config", "request_rules")
			require.NoError(t, err)
			require.True(t, found)
			removedHeaders := map[string]bool{}
			for _, ruleValue := range rules {
				rule, ok := ruleValue.(map[string]any)
				require.True(t, ok, "identity strip request rule is not an object")
				header, _, err := unstructured.NestedString(rule, "header")
				require.NoError(t, err)
				remove, found, err := unstructured.NestedBool(rule, "remove")
				require.NoError(t, err)
				require.True(t, found, "identity strip rule %s has no remove setting", header)
				removedHeaders[header] = remove
			}
			for _, header := range []string{
				"X-LLM-D-Inference-Objective",
				"X-Gateway-Inference-Objective",
				"X-LLM-D-Inference-Fairness-Id",
				"X-Gateway-Inference-Fairness-Id",
				"X-LLM-D-Inference-Priority-Class",
				"X-MaaS-Identity-Resolution-Outcome",
				"X-MaaS-Group",
				"X-MaaS-KeyName",
				"X-MaaS-Cost-Center",
				"X-MaaS-Username",
				"X-MaaS-Organization-Id",
				"X-MaaS-Subscription",
			} {
				assert.True(t, removedHeaders[header], "identity strip does not remove %s", header)
			}
			matches, found, err := unstructured.NestedSlice(
				identityStrip, "patch", "value", "typed_config", "xds_matcher", "matcher_list", "matchers")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, matches, 1)
			matcher, ok := matches[0].(map[string]any)
			require.True(t, ok, "identity-strip matcher is not an object")
			assert.Equal(t, "skip-filter", nestedString(t, matcher, "on_match", "action", "name"))
			assert.Equal(t,
				"type.googleapis.com/envoy.extensions.filters.common.matcher.action.v3.SkipFilter",
				nestedString(t, matcher, "on_match", "action", "typed_config", "@type"))
			pathRegex := nestedString(
				t, matcher, "predicate", "single_predicate", "value_match", "safe_regex", "regex")
			assert.Equal(t,
				`^/(?:maas-api(?:/v1(?:/.*)?|/health)?|v1/(?:models|subscriptions|api-keys|me)(?:/.*)?)(?:\?.*)?$`,
				pathRegex)
			_, hasEngine, err := unstructured.NestedMap(
				matcher, "predicate", "single_predicate", "value_match", "safe_regex", "google_re2")
			require.NoError(t, err)
			require.True(t, hasEngine, "identity-strip path regex must select Google RE2")
			compiledPathRegex, err := regexp.Compile(pathRegex)
			require.NoError(t, err)
			for _, path := range []string{
				"/maas-api",
				"/maas-api/v1",
				"/maas-api/v1/models?stream=true",
				"/maas-api/health",
				"/v1/models",
				"/v1/subscriptions?organization_id=123",
				"/v1/api-keys/key-123",
				"/v1/me",
			} {
				assert.True(t, compiledPathRegex.MatchString(path),
					"maas-api skip predicate must match %s", path)
			}
			for _, path := range []string{
				"/model-namespace/model-name/anything",
				"/model-namespace/model-name/v1/chat/completions?stream=true",
				"/model-namespace/model-name/v1/completions",
				"/model-namespace/model-name/v1/embeddings",
				"/model-namespace/model-name/v1/rerank",
			} {
				assert.False(t, compiledPathRegex.MatchString(path),
					"provider path must not match the maas-api skip predicate: %s", path)
			}
		})
	}
}

// ai-gateway-controller owns the ext_proc EnvoyFilter of a praxis tenant, but the token
// counter is Kuadrant's on every tenant: the compressor/decompressor is not an IPP resource.
func TestPostRender_KeepsGatewayContentEncodingForPraxisTenant(t *testing.T) {
	assert.False(t, isIPPResource(GVKEnvoyFilter, GatewayContentEncodingEnvoyFilterBaseName))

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
		AppNamespace:            "ai-tenant-praxis",
		ControllerNamespace:     "controller-ns",
		GatewayNamespace:        "openshift-ingress",
		GatewayName:             "praxis-gateway",
		ClusterAudience:         "openshift-custom",
		TenantIdentifier:        "praxis-team",
		SubscriptionNamespace:   "ai-tenant-praxis",
		MaaSAPIImage:            "quay.io/example/maas-api:test",
		PayloadProcessingImage:  "quay.io/example/payload:test",
		MaaSAPIKeyCleanupImage:  "quay.io/example/cleanup:test",
		APIKeyMaxExpirationDays: "45",
		SkipIPP:                 true,
	}

	resources, err := PostRender(context.Background(), logr.Discard(), tenant, rendered, params)
	require.NoError(t, err)

	filter := requireResource(t, resources, GVKEnvoyFilter, "maas-gateway-encoding-praxis-team")
	assert.Equal(t, "openshift-ingress", filter.GetNamespace())
	labels, found, err := unstructured.NestedStringMap(filter.Object, "spec", "workloadSelector", "labels")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "praxis-gateway", labels["gateway.networking.k8s.io/gateway-name"])
}

// requireHTTPFilterPatch returns the HTTP_FILTER patch that inserts the named filter on
// gateway listeners.
func requireHTTPFilterPatch(t *testing.T, patches []any, filterName string) map[string]any {
	t.Helper()

	for _, item := range patches {
		patch, ok := item.(map[string]any)
		require.True(t, ok)
		name, _, err := unstructured.NestedString(patch, "patch", "value", "name")
		require.NoError(t, err)
		if name != filterName {
			continue
		}
		assert.Equal(t, "HTTP_FILTER", nestedString(t, patch, "applyTo"))
		assert.Equal(t, "GATEWAY", nestedString(t, patch, "match", "context"))
		assert.Equal(t, "envoy.filters.network.http_connection_manager",
			nestedString(t, patch, "match", "listener", "filterChain", "filter", "name"))
		return patch
	}
	require.Failf(t, "missing patch", "no configPatch inserts %s", filterName)
	return nil
}

func nestedString(t *testing.T, obj map[string]any, fields ...string) string {
	t.Helper()

	value, found, err := unstructured.NestedString(obj, fields...)
	require.NoError(t, err)
	require.True(t, found, "%s is not set", strings.Join(fields, "."))
	return value
}

func nestedBool(t *testing.T, obj map[string]any, fields ...string) bool {
	t.Helper()

	value, found, err := unstructured.NestedBool(obj, fields...)
	require.NoError(t, err)
	require.True(t, found, "%s is not set", strings.Join(fields, "."))
	return value
}

func nestedInt64(t *testing.T, obj map[string]any, fields ...string) int64 {
	t.Helper()

	value, found, err := unstructured.NestedInt64(obj, fields...)
	require.NoError(t, err)
	require.True(t, found, "%s is not set", strings.Join(fields, "."))
	return value
}

func regexpProgramSize(t *testing.T, pattern string) int {
	t.Helper()

	parsed, err := syntax.Parse(pattern, syntax.Perl)
	require.NoError(t, err)
	program, err := syntax.Compile(parsed.Simplify())
	require.NoError(t, err)
	return len(program.Inst)
}
