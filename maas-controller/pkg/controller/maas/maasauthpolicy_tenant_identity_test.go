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
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func tenantIdentityGatewaySpec(t *testing.T) map[string]any {
	t.Helper()
	r := &MaaSAuthPolicyReconciler{
		InfraNamespace:   "models-as-a-service",
		GatewayNamespace: "openshift-ingress",
		GatewayName:      "maas-default-gateway",
		ClusterAudience:  "https://kubernetes.default.svc",
		MetadataCacheTTL: 60,
		AuthzCacheTTL:    60,
	}
	return r.buildGatewayAuthPolicySpec(nil, false, "", "models-as-a-service",
		"openshift-ingress", "maas-default-gateway", nil)
}

func TestGatewayAuthPolicySubscriptionCallbackPreservesRequestBodyContract(t *testing.T) {
	spec := tenantIdentityGatewaySpec(t)
	httpConfig, ok, err := unstructured.NestedMap(spec, "defaults", "rules", "metadata", "subscription-info", "http")
	if !ok {
		t.Fatalf("subscription-info HTTP config missing (err=%v): %#v", err, spec)
	}

	body, ok := httpConfig["body"].(map[string]any)
	if !ok {
		t.Fatalf("subscription-info body is not a map: %#v", httpConfig["body"])
	}
	expression, _ := body["expression"].(string)
	if !ok {
		t.Fatalf("subscription-info body expression is not a string: %#v", body["expression"])
	}
	for _, field := range []string{"groups", "username", "requestedSubscription", "requestedModel"} {
		if !contains(expression, `"`+field+`"`) {
			t.Errorf("callback body lost required field %q: %s", field, expression)
		}
	}
	if contains(expression, "requestID") {
		t.Errorf("callback body must not add requestID; older maas-api decoders reject unknown fields: %s", expression)
	}

	headers, ok := httpConfig["headers"].(map[string]any)
	if !ok {
		t.Fatalf("subscription-info headers are not a map: %#v", httpConfig["headers"])
	}
	requestIDHeader, ok := headers["X-Request-ID"].(map[string]any)
	if !ok {
		t.Fatalf("X-Request-ID callback header missing: %#v", headers)
	}
	if requestIDHeader["expression"] != celRequestID {
		t.Errorf("X-Request-ID expression = %#v, want %q", requestIDHeader["expression"], celRequestID)
	}
}

func TestGatewayAuthPolicyAPIKeyCallbackPreservesRequestID(t *testing.T) {
	spec := tenantIdentityGatewaySpec(t)
	httpConfig, ok, err := unstructured.NestedMap(spec, "defaults", "rules", "metadata", "apiKeyValidation", "http")
	if !ok {
		t.Fatalf("apiKeyValidation HTTP config missing (err=%v): %#v", err, spec)
	}

	headers, ok := httpConfig["headers"].(map[string]any)
	if !ok {
		t.Fatalf("apiKeyValidation headers are not a map: %#v", httpConfig["headers"])
	}
	requestIDHeader, ok := headers["X-Request-ID"].(map[string]any)
	if !ok {
		t.Fatalf("X-Request-ID callback header missing: %#v", headers)
	}
	if requestIDHeader["expression"] != celRequestID {
		t.Errorf("X-Request-ID expression = %#v, want %q", requestIDHeader["expression"], celRequestID)
	}
}

func TestGatewayAuthPolicyInvalidRequestIDHasBoundedMetrics(t *testing.T) {
	spec := tenantIdentityGatewaySpec(t)
	rule, ok, err := unstructured.NestedMap(
		spec, "defaults", "rules", "authorization", "reject-invalid-request-id")
	if !ok {
		t.Fatalf("reject-invalid-request-id rule missing (err=%v): %#v", err, spec)
	}
	metrics, found, err := unstructured.NestedBool(rule, "metrics")
	if err != nil || !found || !metrics {
		t.Fatalf("reject-invalid-request-id metrics = (%v, %v, %v), want true", metrics, found, err)
	}
}

func TestGatewayAuthPolicyInferenceIdentityHeaders(t *testing.T) {
	spec := tenantIdentityGatewaySpec(t)
	headers, ok, err := unstructured.NestedMap(spec, "defaults", "rules", "response", "success", "headers")
	if !ok {
		t.Fatalf("gateway success headers missing (err=%v): %#v", err, spec)
	}

	for header, field := range map[string]string{
		"x-llm-d-inference-objective":        "objective",
		"x-gateway-inference-objective":      "objective",
		"x-llm-d-inference-fairness-id":      "fairnessId",
		"x-gateway-inference-fairness-id":    "fairnessId",
		"x-llm-d-inference-priority-class":   "priorityClass",
		"x-maas-identity-resolution-outcome": "identityResolutionOutcome",
	} {
		config, ok := headers[header].(map[string]any)
		if !ok {
			t.Errorf("header %q missing from gateway response", header)
			continue
		}
		if _, hasWhen := config["when"]; hasWhen {
			t.Errorf("header %q must apply to every authorized request", header)
		}
		if _, hasKey := config["key"]; hasKey {
			t.Errorf("header %q must replace its own canonical name", header)
		}
		expression, _, err := unstructured.NestedString(config, "plain", "expression")
		if err != nil || expression == "" {
			t.Errorf("header %q has no expression", header)
		}
		if !contains(expression, field) {
			t.Errorf("header %q does not read subscription-info field %q: %s", header, field, expression)
		}
	}
}

func TestSubscriptionCallbackRequestIDExpression(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("request", cel.DynType), ext.Strings())
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	ast, issues := env.Compile(celRequestID)
	if issues.Err() != nil {
		t.Fatalf("Compile: %v", issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("Program: %v", err)
	}

	tests := []struct {
		name   string
		header any
		want   string
	}{
		{name: "missing", want: ""},
		{name: "single", header: "request-a_1.2-3", want: "request-a_1.2-3"},
		{name: "envoy merged duplicates", header: "request-a,request-b", want: "request-a"},
		{name: "invalid characters are not forwarded", header: "request\a\nb", want: ""},
		{name: "oversized value is not forwarded", header: "request-" + strings.Repeat("a", 128), want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := map[string]any{"headers": map[string]any{}}
			if tt.header != nil {
				headers, ok := request["headers"].(map[string]any)
				if !ok {
					t.Fatal("request headers fixture has invalid type")
				}
				headers["x-request-id"] = tt.header
			}
			out, _, err := program.Eval(map[string]any{"request": request})
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if got, ok := out.Value().(string); !ok || got != tt.want {
				t.Errorf("value = %#v, want %q", out.Value(), tt.want)
			}
		})
	}
}

func TestSubscriptionCallbackRequestIDValidation(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("request", cel.DynType), ext.Strings())
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	ast, issues := env.Compile(celRequestIDInvalid)
	if issues.Err() != nil {
		t.Fatalf("Compile: %v", issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("Program: %v", err)
	}

	tests := []struct {
		name   string
		header any
		want   bool
	}{
		{name: "missing is allowed", want: false},
		{name: "valid is allowed", header: "request-a", want: false},
		{name: "invalid is rejected", header: "request\a", want: true},
		{name: "oversized is rejected", header: "request-" + strings.Repeat("a", 128), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := map[string]any{"headers": map[string]any{}}
			if tt.header != nil {
				headers, ok := request["headers"].(map[string]any)
				if !ok {
					t.Fatal("request headers fixture has invalid type")
				}
				headers["x-request-id"] = tt.header
			}
			out, _, err := program.Eval(map[string]any{"request": request})
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if got, ok := out.Value().(bool); !ok || got != tt.want {
				t.Errorf("value = %#v, want %v", out.Value(), tt.want)
			}
		})
	}
}

func TestSubscriptionInfoFallbackExpressions(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("auth", cel.DynType))
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}

	tests := []struct {
		field    string
		fallback string
		auth     map[string]any
		want     string
	}{
		{
			field: "fairnessId", fallback: "unattributed",
			auth: map[string]any{"metadata": map[string]any{"subscription-info": map[string]any{}}},
			want: "unattributed",
		},
		{
			field: "fairnessId", fallback: "unattributed",
			auth: map[string]any{"metadata": map[string]any{"subscription-info": map[string]any{"fairnessId": "tenant-a"}}},
			want: "tenant-a",
		},
		{
			field: "priorityClass", fallback: "critical",
			auth: map[string]any{"metadata": map[string]any{"apiKeyValidation": map[string]any{"valid": true}}},
			want: "critical",
		},
		{
			field: "priorityClass", fallback: "critical",
			auth: map[string]any{"metadata": map[string]any{"subscription-info": map[string]any{"priorityClass": "sheddable"}}},
			want: "sheddable",
		},
		{
			field: "identityResolutionOutcome", fallback: "unattributed",
			auth: map[string]any{"identity": map[string]any{}},
			want: "unattributed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.field+"/"+tt.want, func(t *testing.T) {
			ast, issues := env.Compile(subscriptionInfoFieldOrFallbackExpr(tt.field, tt.fallback))
			if issues.Err() != nil {
				t.Fatalf("Compile: %v", issues.Err())
			}
			program, err := env.Program(ast)
			if err != nil {
				t.Fatalf("Program: %v", err)
			}
			out, _, err := program.Eval(map[string]any{"auth": tt.auth})
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if got, ok := out.Value().(string); !ok || got != tt.want {
				t.Errorf("value = %#v, want %q", out.Value(), tt.want)
			}
		})
	}
}

func TestSubscriptionInfoPriorityClassCompatibilityFallback(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("auth", cel.DynType))
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	ast, issues := env.Compile(subscriptionInfoPriorityClassExpr())
	if issues.Err() != nil {
		t.Fatalf("Compile: %v", issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("Program: %v", err)
	}

	tests := []struct {
		name string
		auth map[string]any
		want string
	}{
		{
			name: "new callback reports sheddable",
			auth: map[string]any{"metadata": map[string]any{"subscription-info": map[string]any{
				"name": "sub-a", "priorityClass": "sheddable",
			}}},
			want: "sheddable",
		},
		{
			name: "old callback with a selected subscription does not activate a class",
			auth: map[string]any{"metadata": map[string]any{"subscription-info": map[string]any{
				"name": "sub-a",
			}}},
			want: "",
		},
		{
			name: "no selection uses the unattributed critical fallback",
			auth: map[string]any{"identity": map[string]any{}},
			want: "critical",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]any{"auth": tt.auth})
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if got, ok := out.Value().(string); !ok || got != tt.want {
				t.Errorf("value = %#v, want %q", out.Value(), tt.want)
			}
		})
	}
}

func TestSubscriptionInfoIdentityResolutionOutcomeFallback(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("auth", cel.DynType))
	if err != nil {
		t.Fatalf("NewEnv: %v", err)
	}
	ast, issues := env.Compile(subscriptionInfoIdentityResolutionOutcomeExpr())
	if issues.Err() != nil {
		t.Fatalf("Compile: %v", issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("Program: %v", err)
	}

	tests := []struct {
		name string
		auth map[string]any
		want string
	}{
		{
			name: "new response reports its outcome",
			auth: map[string]any{"metadata": map[string]any{"subscription-info": map[string]any{
				"name": "sub-a", "identityResolutionOutcome": "subscription",
			}}},
			want: "subscription",
		},
		{
			name: "old response with a selected subscription infers subscription",
			auth: map[string]any{"metadata": map[string]any{"subscription-info": map[string]any{
				"name": "sub-a",
			}}},
			want: "subscription",
		},
		{
			name: "no selection is unattributed",
			auth: map[string]any{"identity": map[string]any{}},
			want: "unattributed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]any{"auth": tt.auth})
			if err != nil {
				t.Fatalf("Eval: %v", err)
			}
			if got, ok := out.Value().(string); !ok || got != tt.want {
				t.Errorf("value = %#v, want %q", out.Value(), tt.want)
			}
		})
	}
}
