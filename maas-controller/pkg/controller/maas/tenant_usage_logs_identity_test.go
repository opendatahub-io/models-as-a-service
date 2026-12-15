/*
Copyright 2026.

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
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

func TestTenantEnsureUsageLogsEnvoyFilter_CapturesInferenceIdentity(t *testing.T) {
	g := NewWithT(t)
	s := tenantTestScheme(t)

	cfg := usageLogsConfig(true)
	tenant := usageLogsTenantConfig(usageLogsTestDefaultTenant,
		tenantreconcile.DefaultAITenantName, usageLogsTestAITenantNS)
	tenant.Spec.Telemetry = &maasv1alpha1.TenantTelemetryConfig{
		Enabled: ptr.To(true),
		Logs: &maasv1alpha1.TenantLogsConfig{
			CaptureUser:         ptr.To(true),
			CaptureOrganization: ptr.To(true),
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cfg, tenant).Build()
	reconciler := newUsageLogsReconciler(t, s, k8sClient, func(r *TenantReconciler) {
		r.UsageLogsManifestPath = testUsageLogsManifestPath(t)
	})

	_, err := reconciler.ensureUsageLogsEnvoyFilter(context.Background(), ctrl.Log, tenant,
		defaultUsageLogsPlatformContext(), cfg)
	g.Expect(err).NotTo(HaveOccurred())

	ef := &unstructured.Unstructured{}
	ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	g.Expect(k8sClient.Get(context.Background(), types.NamespacedName{
		Name:      tenantreconcile.UsageLogsEnvoyFilterName(""),
		Namespace: usageLogsTestGatewayNS,
	}, ef)).To(Succeed())

	patches, found, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())

	var identityFilters []map[string]any
	for _, patchValue := range patches {
		patch, ok := patchValue.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(patch, "patch", "value", "name")
		if name != "envoy.filters.http.header_to_metadata.identity" {
			continue
		}
		filter, ok := patch["patch"].(map[string]any)
		if !ok {
			continue
		}
		identityFilters = append(identityFilters, filter)
	}
	g.Expect(identityFilters).NotTo(BeEmpty(), "usage-log identity capture filter not rendered")

	var requestIDFilters []map[string]any
	for _, patchValue := range patches {
		patch, ok := patchValue.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(patch, "patch", "value", "name")
		if name != "envoy.filters.http.header_to_metadata.request-id" {
			continue
		}
		filter, ok := patch["patch"].(map[string]any)
		if !ok {
			continue
		}
		requestIDFilters = append(requestIDFilters, filter)
	}
	g.Expect(requestIDFilters).To(BeEmpty(),
		"pre-auth normalization belongs to the always-installed gateway filter")

	wantRules := map[string]string{
		"X-LLM-D-Inference-Fairness-Id":      "fairness_id",
		"X-LLM-D-Inference-Priority-Class":   "priority_class",
		"X-MaaS-Identity-Resolution-Outcome": "identity_resolution_outcome",
		"X-MaaS-Subscription":                "subscription",
		"X-Request-ID":                       "request_id",
	}
	for _, filter := range identityFilters {
		rules, found, err := unstructured.NestedSlice(filter, "value", "typed_config", "request_rules")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())

		gotRules := map[string]string{}
		for _, ruleValue := range rules {
			rule, ok := ruleValue.(map[string]any)
			if !ok {
				continue
			}
			header, _, _ := unstructured.NestedString(rule, "header")
			key, _, _ := unstructured.NestedString(rule, "on_header_present", "key")
			if header != "" && key != "" {
				gotRules[header] = key
			}
		}
		for header, key := range wantRules {
			g.Expect(gotRules).To(HaveKeyWithValue(header, key),
				"identity capture filter missing %s -> %s", header, key)
		}
	}

	for key, wantFallback := range map[string]string{
		"fairness_id":                 `"unattributed"`,
		"priority_class":              `"critical"`,
		"identity_resolution_outcome": `"unattributed"`,
	} {
		value, err := usageLogsAttribute(ef, key)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.Contains(value, "metadata.filter_metadata")).To(BeTrue(),
			"%s access-log attribute must prefer captured metadata: %s", key, value)
		g.Expect(strings.Contains(value, "response.code == 429")).To(BeTrue(),
			"%s raw-header fallback must be limited to local 429 replies: %s", key, value)
		g.Expect(strings.Contains(value, ": "+wantFallback)).To(BeTrue(),
			"%s access-log attribute does not fail closed to %s: %s", key, wantFallback, value)
	}

	evaluateExpression := func(attribute string, metadata map[string]any,
		requestHeaders map[string]any, responseCode int64) any {
		expression := strings.TrimSuffix(strings.TrimPrefix(attribute, "%CEL("), ")%")
		env, err := cel.NewEnv(
			cel.Variable("metadata", cel.DynType),
			cel.Variable("request", cel.DynType),
			cel.Variable("response", cel.DynType),
		)
		g.Expect(err).NotTo(HaveOccurred())
		ast, issues := env.Compile(expression)
		g.Expect(issues.Err()).NotTo(HaveOccurred())
		program, err := env.Program(ast)
		g.Expect(err).NotTo(HaveOccurred())
		out, _, err := program.Eval(map[string]any{
			"metadata": metadata,
			"request":  map[string]any{"headers": requestHeaders},
			"response": map[string]any{"code": responseCode},
		})
		g.Expect(err).NotTo(HaveOccurred())
		return out.Value()
	}

	for key, wantFallback := range map[string]string{
		"fairness_id":                 "unattributed",
		"priority_class":              "critical",
		"identity_resolution_outcome": "unattributed",
	} {
		value, err := usageLogsAttribute(ef, key)
		g.Expect(err).NotTo(HaveOccurred())
		rawHeader := map[string]string{
			"fairness_id":                 "x-llm-d-inference-fairness-id",
			"priority_class":              "x-llm-d-inference-priority-class",
			"identity_resolution_outcome": "x-maas-identity-resolution-outcome",
		}[key]
		rawValue := map[string]string{
			"fairness_id":                 "tenant-a",
			"priority_class":              "sheddable",
			"identity_resolution_outcome": "subscription",
		}[key]
		wantMetadata := map[string]string{
			"fairness_id":                 "tenant-a",
			"priority_class":              "sheddable",
			"identity_resolution_outcome": "subscription",
		}[key]

		metadata := map[string]any{
			"filter_metadata": map[string]any{
				"envoy.filters.http.header_to_metadata": map[string]any{
					key: wantMetadata,
				},
			},
		}
		emptyMetadata := map[string]any{"filter_metadata": map[string]any{}}
		headers := map[string]any{rawHeader: rawValue}

		g.Expect(evaluateExpression(value, metadata, nil, int64(200))).To(Equal(wantMetadata))
		g.Expect(evaluateExpression(value, emptyMetadata, headers, int64(429))).To(Equal(rawValue),
			"local 429 must retain the identity Authorino injected before the capture filter")
		g.Expect(evaluateExpression(value, emptyMetadata, headers, int64(200))).To(Equal(wantFallback))
		g.Expect(evaluateExpression(value, emptyMetadata, headers, int64(403))).To(Equal(wantFallback))
	}

	for key, rawHeader := range map[string]string{
		"subscription": "x-maas-subscription",
		"groups":       "x-maas-group",
		"key_name":     "x-maas-keyname",
		"cost_center":  "x-maas-cost-center",
	} {
		value, err := usageLogsAttribute(ef, key)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.Contains(value, "response.code == 429")).To(BeTrue(),
			"%s raw-header fallback must be limited to local 429 replies: %s", key, value)
		metadata := map[string]any{"filter_metadata": map[string]any{
			"envoy.filters.http.header_to_metadata": map[string]any{
				key: "trusted-" + key,
			},
		}}
		g.Expect(evaluateExpression(value, metadata, nil, int64(200))).To(Equal("trusted-" + key))
		g.Expect(evaluateExpression(
			value,
			map[string]any{"filter_metadata": map[string]any{}},
			map[string]any{rawHeader: "trusted-" + key + "-429"},
			int64(429),
		)).To(Equal("trusted-"+key+"-429"),
			"local 429 must retain the identity Authorino injected before the capture filter")
		g.Expect(evaluateExpression(
			value,
			map[string]any{"filter_metadata": map[string]any{}},
			map[string]any{rawHeader: "spoofed-" + key},
			int64(403),
		)).To(BeEmpty(), "%s must fail closed without trusted metadata", key)
	}

	for _, key := range []string{"user_id", "organization_id"} {
		value, err := usageLogsAttribute(ef, key)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.Contains(value, "response.code == 429")).To(BeTrue(),
			"%s raw-header fallback must be limited to local 429 replies: %s", key, value)
		metadata := map[string]any{"filter_metadata": map[string]any{
			"envoy.filters.http.header_to_metadata": map[string]any{
				key: "trusted-" + key,
			},
		}}
		g.Expect(evaluateExpression(value, metadata, nil, int64(200))).To(Equal("trusted-" + key))
		fallbackHeader := map[string]string{
			"user_id":         "x-maas-username",
			"organization_id": "x-maas-organization-id",
		}[key]
		g.Expect(evaluateExpression(
			value,
			map[string]any{"filter_metadata": map[string]any{}},
			map[string]any{fallbackHeader: "trusted-" + key + "-429"},
			int64(429),
		)).To(Equal("trusted-"+key+"-429"),
			"local 429 must retain the identity Authorino injected before the capture filter")
		g.Expect(evaluateExpression(
			value,
			map[string]any{"filter_metadata": map[string]any{}},
			nil,
			int64(403),
		)).To(BeEmpty(), "%s must fail closed without trusted metadata", key)
	}

	selectedMetadata := map[string]any{"filter_metadata": map[string]any{
		"envoy.filters.http.header_to_metadata": map[string]any{
			"subscription": "team-subscription",
		},
	}}
	priorityClass, err := usageLogsAttribute(ef, "priority_class")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(evaluateExpression(priorityClass, selectedMetadata, nil, int64(200))).To(Equal("unknown"),
		"mixed-version selected traffic must not be labeled critical")
	resolutionOutcome, err := usageLogsAttribute(ef, "identity_resolution_outcome")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(evaluateExpression(resolutionOutcome, selectedMetadata, nil, int64(200))).To(Equal("subscription"),
		"mixed-version selected traffic must be attributed to the subscription")

	emptyMetadata := map[string]any{"filter_metadata": map[string]any{}}
	g.Expect(evaluateExpression(
		priorityClass,
		emptyMetadata,
		map[string]any{"x-maas-identity-resolution-outcome": "subscription"},
		int64(429),
	)).To(Equal("unknown"),
		"mixed-version selected traffic on a local 429 must not be labeled critical")
	g.Expect(evaluateExpression(priorityClass, emptyMetadata, nil, int64(429))).To(Equal("critical"),
		"unattributed local 429 traffic must fail closed to critical")

	invalidIdentity := map[string]any{"filter_metadata": map[string]any{
		"envoy.filters.http.header_to_metadata": map[string]any{
			"subscription":                "team-subscription",
			"priority_class":              "spoofed",
			"identity_resolution_outcome": "spoofed",
		},
	}}
	g.Expect(evaluateExpression(priorityClass, invalidIdentity, nil, int64(200))).To(Equal("unknown"))
	g.Expect(evaluateExpression(resolutionOutcome, invalidIdentity, nil, int64(200))).To(Equal("subscription"))

	requestID, err := usageLogsAttribute(ef, "request_id")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(strings.Contains(requestID, "metadata.filter_metadata")).To(BeTrue(),
		"request_id access-log attribute must prefer captured metadata: %s", requestID)
	g.Expect(strings.Contains(requestID, "response.code == 429")).To(BeFalse(),
		"request_id must remain available on auth-generated failures: %s", requestID)
	g.Expect(strings.Contains(requestID, ".matches(")).To(BeFalse(),
		"request_id must use normalized pre-auth metadata instead of listener CEL regexes: %s", requestID)
	g.Expect(strings.Contains(requestID, ".split(")).To(BeFalse(),
		"request_id must use Envoy core CEL; the strings extension is unavailable: %s", requestID)
	g.Expect(strings.Contains(requestID, "header_to_metadata.request-id")).To(BeTrue(),
		"request_id must prefer normalized pre-auth metadata: %s", requestID)

	g.Expect(evaluateExpression(
		requestID,
		map[string]any{"filter_metadata": map[string]any{}},
		map[string]any{"x-request-id": "request-403"},
		int64(403),
	)).To(BeEmpty(),
		"request_id must not bypass normalized pre-auth metadata: %s", requestID)

	preAuthMetadata := map[string]any{"filter_metadata": map[string]any{
		"envoy.filters.http.header_to_metadata.request-id": map[string]any{"request_id": "request-403"},
	}}
	g.Expect(evaluateExpression(
		requestID,
		preAuthMetadata,
		map[string]any{"x-request-id": "request-403,spoofed"},
		int64(403),
	)).To(Equal("request-403"),
		"request_id must use the first safe component of repeated headers: %s", requestID)

	mixedRequestIDMetadata := map[string]any{"filter_metadata": map[string]any{
		"envoy.filters.http.header_to_metadata": map[string]any{
			"request_id": "post-auth,unsafe",
		},
		"envoy.filters.http.header_to_metadata.request-id": map[string]any{
			"request_id": "pre-auth-403",
		},
	}}
	g.Expect(evaluateExpression(
		requestID,
		mixedRequestIDMetadata,
		nil,
		int64(403),
	)).To(Equal("pre-auth-403"),
		"request_id must prefer validated pre-auth metadata over post-auth metadata: %s", requestID)

	emptyPreAuthMetadata := map[string]any{"filter_metadata": map[string]any{
		"envoy.filters.http.header_to_metadata.request-id": map[string]any{"request_id": ""},
	}}
	g.Expect(evaluateExpression(
		requestID,
		emptyPreAuthMetadata,
		map[string]any{"x-request-id": "request-403"},
		int64(403),
	)).To(BeEmpty(),
		"request_id must be omitted when pre-auth normalization did not produce a value: %s", requestID)
}
