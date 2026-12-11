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
	"strings"
	"testing"

	routv1 "github.com/openshift/api/route/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	eventrecorder "k8s.io/client-go/tools/events"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

func TestLLMISvcGetModelEndpointFallsBackToOpenShiftRoute(t *testing.T) {
	model := newMaaSModelRefForLLMISvc("test-model", "default", "test-llmisvc")
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"

	r, _ := newTestReconcilerWithMapper(
		model,
		newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local"),
		newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway"),
		newAdmittedRoute("tenant-gateway-route-http", "tenant-ingress", "z-maas.apps.example.com", "tenant-gateway-service", false),
		newAdmittedRoute("tenant-gateway-route-https", "tenant-ingress", "a-maas.apps.example.com", "tenant-gateway-service", true),
	)
	handler := &llmisvcHandler{r: r}

	endpoint, err := handler.GetModelEndpoint(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err != nil {
		t.Fatalf("GetModelEndpoint: unexpected error: %v", err)
	}
	if endpoint != "https://a-maas.apps.example.com/test-model" {
		t.Errorf("GetModelEndpoint = %q, want %q", endpoint, "https://a-maas.apps.example.com/test-model")
	}
}

func TestLLMISvcStatusFallsBackToOpenShiftRoute(t *testing.T) {
	model := newMaaSModelRefForLLMISvc("test-model", "default", "test-llmisvc")
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	llmisvc := newReadyLLMISvc("test-llmisvc", "default", []duckv1.Addressable{{
		Name: strPtr("gateway-external"),
		URL:  mustParseURL("http://tenant-gateway.tenant-ingress.svc.cluster.local/test-model"),
	}})
	llmisvc.Status.Conditions = duckv1.Conditions{{Type: "Ready", Status: "True"}}

	r, _ := newTestReconcilerWithMapper(
		model,
		llmisvc,
		newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local"),
		newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway"),
		newAdmittedRoute("tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true),
	)
	handler := &llmisvcHandler{r: r}

	endpoint, ready, err := handler.Status(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err != nil {
		t.Fatalf("Status: unexpected error: %v", err)
	}
	if !ready {
		t.Fatal("Status: ready = false, want true")
	}
	if endpoint != "https://maas.apps.example.com/test-model" {
		t.Errorf("Status endpoint = %q, want %q", endpoint, "https://maas.apps.example.com/test-model")
	}
}

func TestLLMISvcStatusMarksRouteLookupUnknownWhenNotReady(t *testing.T) {
	model := newMaaSModelRefForLLMISvc("test-model", "default", "test-llmisvc")
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1,
	}}
	llmisvc := newLLMISvc("test-llmisvc", "default")

	r, _ := newTestReconcilerWithMapper(model, llmisvc)
	handler := &llmisvcHandler{r: r}

	endpoint, ready, err := handler.Status(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err != nil {
		t.Fatalf("Status: unexpected error: %v", err)
	}
	if ready || endpoint != "" {
		t.Fatalf("Status = (%q, %t), want empty endpoint and not ready", endpoint, ready)
	}
	routeCondition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		!strings.Contains(routeCondition.Message, "LLMInferenceService is not ready") {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown with backend reason", routeCondition)
	}
}

func TestLLMISvcStatusPreservesGetFailedAcrossRepeatedNotReadyCalls(t *testing.T) {
	model := newMaaSModelRefForLLMISvc("test-model", "default", "test-llmisvc")
	model.Generation = 1
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionFalse, Reason: string(maasv1alpha1.ReasonGetFailed),
		Message: "OpenShift Route lookup failed", ObservedGeneration: 1,
	}}
	llmisvc := newLLMISvc("test-llmisvc", "default")

	r, client := newTestReconcilerWithMapper(
		model,
		llmisvc,
		newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local"),
		newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway"),
		newAdmittedRoute("tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true),
	)
	handler := &llmisvcHandler{r: r}

	for attempt := 1; attempt <= 2; attempt++ {
		endpoint, ready, err := handler.Status(context.Background(), zap.New(zap.UseDevMode(true)), model)
		if err != nil {
			t.Fatalf("Status attempt %d: unexpected error: %v", attempt, err)
		}
		if ready || endpoint != "" {
			t.Fatalf("Status attempt %d = (%q, %t), want empty endpoint and not ready", attempt, endpoint, ready)
		}
		routeCondition := apimeta.FindStatusCondition(
			model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
		if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
			routeCondition.Reason != string(maasv1alpha1.ReasonGetFailed) {
			t.Fatalf("OpenShift Route lookup condition after attempt %d = %+v, want Unknown/GetFailed",
				attempt, routeCondition)
		}
		if !strings.Contains(routeCondition.Message, "OpenShift Route lookup previously failed") {
			t.Fatalf("OpenShift Route lookup message after attempt %d = %q, want retained failure context",
				attempt, routeCondition.Message)
		}
	}

	readyLLMISvc := newReadyLLMISvc("test-llmisvc", "default", []duckv1.Addressable{{
		Name: strPtr("gateway-external"),
		URL:  mustParseURL("http://tenant-gateway.tenant-ingress.svc.cluster.local/test-model"),
	}})
	readyLLMISvc.Status.Conditions = duckv1.Conditions{{Type: "Ready", Status: "True"}}
	readyLLMISvc.ResourceVersion = llmisvc.ResourceVersion
	if err := client.Update(context.Background(), readyLLMISvc); err != nil {
		t.Fatalf("Update ready LLMInferenceService: %v", err)
	}

	endpoint, ready, err := handler.Status(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err != nil {
		t.Fatalf("Status after recovery: unexpected error: %v", err)
	}
	if !ready || endpoint != "https://maas.apps.example.com/test-model" {
		t.Fatalf("Status after recovery = (%q, %t), want recovered endpoint", endpoint, ready)
	}
	routeCondition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionTrue {
		t.Fatalf("OpenShift Route lookup condition after recovery = %+v, want True", routeCondition)
	}
}

func TestLLMISvcGetModelEndpointKeepsClusterLocalHTTPRouteHostname(t *testing.T) {
	model := newMaaSModelRefForLLMISvc("test-model", "default", "test-llmisvc")
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	model.Status.HTTPRouteHostnames = []string{"tenant-gateway.tenant-ingress.svc.cluster.local"}

	r, _ := newTestReconcilerWithMapper(
		model,
		newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local"),
		newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway"),
		newAdmittedRoute("tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true),
	)
	handler := &llmisvcHandler{r: r}

	endpoint, err := handler.GetModelEndpoint(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err != nil {
		t.Fatalf("GetModelEndpoint: unexpected error: %v", err)
	}
	if endpoint != "https://tenant-gateway.tenant-ingress.svc.cluster.local/test-model" {
		t.Errorf("GetModelEndpoint = %q, want %q", endpoint, "https://tenant-gateway.tenant-ingress.svc.cluster.local/test-model")
	}
	routeCondition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		!strings.Contains(routeCondition.Message, "HTTPRoute hostname is used directly") {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown with direct-hostname reason", routeCondition)
	}
}

func TestExternalModelGetModelEndpointFallsBackToOpenShiftRoute(t *testing.T) {
	model := newExternalModel("shared", "default", "", "")
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"

	r, _ := newTestReconcilerWithMapper(
		model,
		newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local"),
		newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway"),
		newAdmittedRoute("tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true),
	)
	handler := &externalModelHandler{r: r}

	endpoint, err := handler.GetModelEndpoint(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err != nil {
		t.Fatalf("GetModelEndpoint: unexpected error: %v", err)
	}
	if endpoint != "https://maas.apps.example.com" {
		t.Errorf("GetModelEndpoint = %q, want %q", endpoint, "https://maas.apps.example.com")
	}
}

func TestExternalModelStatusRuntimeNotReadyOnEndpointFailure(t *testing.T) {
	model := newExternalModel("shared", "default", "", "")
	model.Status.HTTPRouteName = "model-route"
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	model.Status.Conditions = []metav1.Condition{{
		Type:   maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1,
	}}

	r, _ := newTestReconcilerWithMapper(model)
	handler := &externalModelHandler{r: r}

	endpoint, ready, err := handler.Status(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err == nil {
		t.Fatal("Status error = nil, want Gateway lookup error")
	}
	if ready || endpoint != "" {
		t.Fatalf("Status = (%q, %t), want empty endpoint with ready=false", endpoint, ready)
	}
	routeCondition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		!strings.Contains(routeCondition.Message, "Gateway is unavailable") {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown with Gateway reason", routeCondition)
	}
}

func TestExternalModelGetModelEndpointKeepsClusterLocalHTTPRouteHostname(t *testing.T) {
	model := newExternalModel("shared", "default", "", "")
	model.Status.HTTPRouteGatewayName = "tenant-gateway"
	model.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	model.Status.HTTPRouteHostnames = []string{"tenant-gateway.tenant-ingress.svc.cluster.local"}

	r, _ := newTestReconcilerWithMapper(
		model,
		newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local"),
		newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway"),
		newAdmittedRoute("tenant-gateway-route", "tenant-ingress", "other.apps.example.com", "tenant-gateway-service", true),
	)
	handler := &externalModelHandler{r: r}

	endpoint, err := handler.GetModelEndpoint(context.Background(), zap.New(zap.UseDevMode(true)), model)
	if err != nil {
		t.Fatalf("GetModelEndpoint: unexpected error: %v", err)
	}
	if endpoint != "https://tenant-gateway.tenant-ingress.svc.cluster.local" {
		t.Errorf("GetModelEndpoint = %q, want %q", endpoint, "https://tenant-gateway.tenant-ingress.svc.cluster.local")
	}
	routeCondition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		!strings.Contains(routeCondition.Message, "HTTPRoute hostname is used directly") {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown with direct-hostname reason", routeCondition)
	}
}

func TestOpenShiftRouteFallbackRejectsAlternateBackends(t *testing.T) {
	route := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	alternateWeight := int32(100)
	route.Spec.AlternateBackends = []routv1.RouteTargetReference{{
		Kind:   "Service",
		Name:   "other-service",
		Weight: &alternateWeight,
	}}

	if endpoint, ok := admittedHostOnlyRouteEndpoint(
		*route, map[string]struct{}{"tenant-gateway-service": {}}); ok {
		t.Fatalf("admittedHostOnlyRouteEndpoint = %+v, want rejected", endpoint)
	}
}

func TestOpenShiftRouteFallbackRejectsRouteWithoutTLS(t *testing.T) {
	route := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", false)

	if endpoint, ok := admittedHostOnlyRouteEndpoint(
		*route, map[string]struct{}{"tenant-gateway-service": {}}); ok {
		t.Fatalf("admittedHostOnlyRouteEndpoint = %+v, want rejected without TLS", endpoint)
	}
}

func TestOpenShiftRouteFallbackKeepsValidNonClusterLocalEndpointWithoutRouteLookup(t *testing.T) {
	r := &MaaSModelRefReconciler{APIReader: errorReader{}}
	model := newMaaSModelRefForLLMISvc("test-model", "default", "test-llmisvc")

	endpoint, err := r.withOpenShiftRouteFallback(
		context.Background(), zap.New(zap.UseDevMode(true)), model,
		"https://external.example.com/model", "gateway", "ingress")
	if err != nil {
		t.Fatalf("withOpenShiftRouteFallback: unexpected error: %v", err)
	}
	if endpoint != "https://external.example.com/model" {
		t.Fatalf("withOpenShiftRouteFallback = %q, want the non-cluster-local endpoint unchanged", endpoint)
	}
	routeCondition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionUnknown ||
		routeCondition.Reason != string(maasv1alpha1.ReasonNotApplicable) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown/NotApplicable", routeCondition)
	}
}

func TestOpenShiftRouteFallbackPropagatesEndpointParseError(t *testing.T) {
	r := &MaaSModelRefReconciler{}
	model := newMaaSModelRefForLLMISvc("test-model", "default", "test-llmisvc")

	_, err := r.withOpenShiftRouteFallback(
		context.Background(), zap.New(zap.UseDevMode(true)), model, "://external.example.com", "gateway", "ingress")
	if err == nil {
		t.Fatal("withOpenShiftRouteFallback error = nil, want parse error")
	}
}

func TestOpenShiftRouteFallbackRejectsInsecureTLS(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*routv1.Route)
	}{
		{
			name: "edge termination",
			mutate: func(route *routv1.Route) {
				route.Spec.TLS.Termination = routv1.TLSTerminationEdge
			},
		},
		{
			name: "insecure connections allowed",
			mutate: func(route *routv1.Route) {
				route.Spec.TLS.InsecureEdgeTerminationPolicy = routv1.InsecureEdgeTerminationPolicyAllow
			},
		},
		{
			name: "passthrough termination",
			mutate: func(route *routv1.Route) {
				route.Spec.TLS.Termination = routv1.TLSTerminationPassthrough
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			route := newAdmittedRoute(
				"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
			test.mutate(route)

			if endpoint, ok := admittedHostOnlyRouteEndpoint(
				*route, map[string]struct{}{"tenant-gateway-service": {}}); ok {
				t.Fatalf("admittedHostOnlyRouteEndpoint = %+v, want rejected", endpoint)
			}
		})
	}
}

func TestOpenShiftRouteFallbackUsesLegacyRouteWhenLabeledRouteIsNotAdmitted(t *testing.T) {
	labeledRoute := newAdmittedRoute(
		"tenant-gateway-route-labeled", "tenant-ingress", "pending.apps.example.com", "tenant-gateway-service", true)
	labeledRoute.Status.Ingress = nil
	legacyRoute := newAdmittedRoute(
		"tenant-gateway-route-legacy", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	legacyRoute.Labels = nil

	r, _ := newTestReconcilerWithMapper(
		newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local"),
		newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway"),
		labeledRoute,
		legacyRoute,
	)

	endpoint, found, err := r.openShiftRouteEndpoint(
		context.Background(), zap.New(zap.UseDevMode(true)), "tenant-gateway", "tenant-ingress")
	if err != nil {
		t.Fatalf("openShiftRouteEndpoint: unexpected error: %v", err)
	}
	if !found {
		t.Fatal("openShiftRouteEndpoint found = false, want true")
	}
	if endpoint.Protocol != "https" || endpoint.Host != "maas.apps.example.com" {
		t.Fatalf("openShiftRouteEndpoint = %+v, want https://maas.apps.example.com", endpoint)
	}
}

func TestOpenShiftRouteCacheHitAvoidsDirectAPIReads(t *testing.T) {
	service := newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway")
	route := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	cacheReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(service, route).
		Build()

	r := &MaaSModelRefReconciler{
		gatewayResourceCache: cacheReader,
		APIReader:            errorReader{},
	}
	endpoint, found, err := r.openShiftRouteEndpoint(
		context.Background(), zap.New(zap.UseDevMode(true)), "tenant-gateway", "tenant-ingress")
	if err != nil {
		t.Fatalf("openShiftRouteEndpoint: unexpected error: %v", err)
	}
	if !found || endpoint.Protocol != "https" || endpoint.Host != "maas.apps.example.com" {
		t.Fatalf("openShiftRouteEndpoint = (%+v, %t), want https://maas.apps.example.com", endpoint, found)
	}
}

// The cached Route has no TLS, so the cache has no eligible Route and the lookup
// falls back to the legacy Route read from the API.
func TestOpenShiftRouteFallsBackToLegacyRouteWhenCacheHasNoEligibleRoute(t *testing.T) {
	cacheService := newGatewayService("cache-gateway-service", "tenant-ingress", "tenant-gateway")
	cacheRoute := newAdmittedRoute(
		"tenant-gateway-route-http", "tenant-ingress", "http.apps.example.com", "cache-gateway-service", false)
	cacheReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cacheService, cacheRoute).
		Build()

	legacyService := newGatewayService("legacy-gateway-service", "tenant-ingress", "tenant-gateway")
	legacyService.Labels = nil
	legacyRoute := newAdmittedRoute(
		"tenant-gateway-route-https", "tenant-ingress", "https.apps.example.com", "legacy-gateway-service", true)
	legacyRoute.Labels = nil
	apiReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(legacyService, legacyRoute).
		Build()

	r := &MaaSModelRefReconciler{
		gatewayResourceCache: cacheReader,
		APIReader:            apiReader,
	}
	endpoint, found, err := r.openShiftRouteEndpoint(
		context.Background(), zap.New(zap.UseDevMode(true)), "tenant-gateway", "tenant-ingress")
	if err != nil {
		t.Fatalf("openShiftRouteEndpoint: unexpected error: %v", err)
	}
	if !found || endpoint.Protocol != "https" || endpoint.Host != "https.apps.example.com" {
		t.Fatalf("openShiftRouteEndpoint = (%+v, %t), want https://https.apps.example.com", endpoint, found)
	}
}

func TestOpenShiftRouteDirectFallbackIgnoresCachedServiceNames(t *testing.T) {
	cacheService := newGatewayService("cache-gateway-service", "tenant-ingress", "tenant-gateway")
	cacheRoute := newAdmittedRoute(
		"tenant-gateway-route-http", "tenant-ingress", "http.apps.example.com", "cache-gateway-service", false)
	cacheReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cacheService, cacheRoute).
		Build()

	directRoute := newAdmittedRoute(
		"tenant-gateway-route-https", "tenant-ingress", "https.apps.example.com", "cache-gateway-service", true)
	directRoute.Labels = nil
	apiReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(directRoute).
		Build()

	r := &MaaSModelRefReconciler{
		gatewayResourceCache: cacheReader,
		APIReader:            apiReader,
	}
	endpoint, found, err := r.openShiftRouteEndpoint(
		context.Background(), zap.New(zap.UseDevMode(true)), "tenant-gateway", "tenant-ingress")
	if err != nil {
		t.Fatalf("openShiftRouteEndpoint: unexpected error: %v", err)
	}
	if found {
		t.Fatalf("openShiftRouteEndpoint = (%+v, true), want not found without a direct Service", endpoint)
	}
}

func TestGatewayResourceEventMapsOnlyModelsUsingGateway(t *testing.T) {
	matchingModel := newMaaSModelRefForLLMISvc("matching-model", "default", "matching-provider")
	matchingModel.Status.HTTPRouteGatewayName = "tenant-gateway"
	matchingModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	defaultModel := newMaaSModelRefForLLMISvc("default-model", "default", "default-provider")
	otherModel := newMaaSModelRefForLLMISvc("other-model", "default", "other-provider")
	otherModel.Status.HTTPRouteGatewayName = "other-gateway"
	otherModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	otherNamespaceModel := newMaaSModelRefForLLMISvc("other-namespace-model", "default", "other-provider")
	otherNamespaceModel.Status.HTTPRouteGatewayName = "tenant-gateway"
	otherNamespaceModel.Status.HTTPRouteGatewayNamespace = "other-ingress"

	r, _ := newTestReconcilerWithMapper(matchingModel, defaultModel, otherModel, otherNamespaceModel)
	r.GatewayName = "tenant-gateway"
	r.GatewayNamespace = "tenant-ingress"
	route := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	service := newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway")

	routeRequests := r.mapGatewayResourceToMaaSModelRefs(context.Background(), route)
	serviceRequests := r.mapGatewayResourceToMaaSModelRefs(context.Background(), service)
	want := map[reconcile.Request]struct{}{
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "matching-model"}}: {},
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "default-model"}}:  {},
	}
	assertRequestSet(t, routeRequests, want)
	assertRequestSet(t, serviceRequests, want)

	unlabeledRoute := route.DeepCopy()
	unlabeledRoute.Labels = nil
	if requests := r.mapGatewayResourceToMaaSModelRefs(context.Background(), unlabeledRoute); len(requests) != 0 {
		t.Fatalf("mapGatewayResourceToMaaSModelRefs() for unlabeled Route = %v, want empty", requests)
	}
}

func TestGatewayResourceLabelChangeMapsBothGateways(t *testing.T) {
	gatewayAModel := newMaaSModelRefForLLMISvc("gateway-a-model", "default", "provider-a")
	gatewayAModel.Status.HTTPRouteGatewayName = "gateway-a"
	gatewayAModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	gatewayBModel := newMaaSModelRefForLLMISvc("gateway-b-model", "default", "provider-b")
	gatewayBModel.Status.HTTPRouteGatewayName = "gateway-b"
	gatewayBModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"

	r, _ := newTestReconcilerWithMapper(gatewayAModel, gatewayBModel)
	oldRoute := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	oldRoute.Labels[gatewayNameLabel] = "gateway-a"
	newRoute := oldRoute.DeepCopy()
	newRoute.Labels[gatewayNameLabel] = "gateway-b"

	requests := r.mapGatewayResourceUpdateToMaaSModelRefs(context.Background(), oldRoute, newRoute)
	want := map[reconcile.Request]struct{}{
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "gateway-a-model"}}: {},
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "gateway-b-model"}}: {},
	}
	assertRequestSet(t, requests, want)
}

func TestGatewayEventMapsOnlyModelsUsingGateway(t *testing.T) {
	matchingModel := newMaaSModelRefForLLMISvc("matching-model", "default", "matching-provider")
	matchingModel.Status.HTTPRouteGatewayName = "tenant-gateway"
	matchingModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	defaultModel := newMaaSModelRefForLLMISvc("default-model", "default", "default-provider")
	otherModel := newMaaSModelRefForLLMISvc("other-model", "default", "other-provider")
	otherModel.Status.HTTPRouteGatewayName = "other-gateway"
	otherModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	sameNameOtherNamespaceModel := newMaaSModelRefForLLMISvc("same-name-other-namespace-model", "default", "same-name-provider")
	sameNameOtherNamespaceModel.Status.HTTPRouteGatewayName = "tenant-gateway"
	sameNameOtherNamespaceModel.Status.HTTPRouteGatewayNamespace = "other-ingress"

	r, _ := newTestReconcilerWithMapper(matchingModel, defaultModel, otherModel, sameNameOtherNamespaceModel)
	r.GatewayName = "tenant-gateway"
	r.GatewayNamespace = "tenant-ingress"
	gateway := newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local")

	requests := r.mapGatewayToMaaSModelRefs(context.Background(), gateway)
	want := map[reconcile.Request]struct{}{
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "matching-model"}}: {},
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "default-model"}}:  {},
	}
	assertRequestSet(t, requests, want)
}

func TestGatewayEventFallsBackToAPIWhenCacheListFails(t *testing.T) {
	matchingModel := newMaaSModelRefForLLMISvc("matching-model", "default", "matching-provider")
	matchingModel.Status.HTTPRouteGatewayName = "tenant-gateway"
	matchingModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"
	defaultModel := newMaaSModelRefForLLMISvc("default-model", "default", "default-provider")
	otherModel := newMaaSModelRefForLLMISvc("other-model", "default", "other-provider")
	otherModel.Status.HTTPRouteGatewayName = "other-gateway"
	otherModel.Status.HTTPRouteGatewayNamespace = "tenant-ingress"

	r, backing := newTestReconcilerWithMapper(matchingModel, defaultModel, otherModel)
	r.GatewayName = "tenant-gateway"
	r.GatewayNamespace = "tenant-ingress"
	r.Client = &failingListClient{Client: backing, err: errors.New("cache list failed")}
	r.APIReader = backing
	gateway := newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "tenant-gateway.tenant-ingress.svc.cluster.local")

	requests := r.mapGatewayToMaaSModelRefs(context.Background(), gateway)
	want := map[reconcile.Request]struct{}{
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "matching-model"}}: {},
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "default-model"}}:  {},
	}
	assertRequestSet(t, requests, want)
}

func TestGatewayChangedForModelRef(t *testing.T) {
	gateway := newGatewayWithStatusAddress("tenant-gateway", "tenant-ingress", "gateway.example.com")
	identical := gateway.DeepCopy()
	if gatewayChangedForModelRef().Update(event.UpdateEvent{ObjectOld: gateway, ObjectNew: identical}) {
		t.Fatal("gatewayChangedForModelRef().Update() = true for identical Gateway")
	}

	hostname := gatewayapiv1.Hostname("changed.example.com")
	listenerChanged := gateway.DeepCopy()
	listenerChanged.Spec.Listeners = []gatewayapiv1.Listener{{
		Name: "https", Hostname: &hostname,
	}}
	if !gatewayChangedForModelRef().Update(event.UpdateEvent{ObjectOld: gateway, ObjectNew: listenerChanged}) {
		t.Fatal("gatewayChangedForModelRef().Update() = false for listener change")
	}

	addressChanged := gateway.DeepCopy()
	addressChanged.Status.Addresses[0].Value = "changed.example.com"
	if !gatewayChangedForModelRef().Update(event.UpdateEvent{ObjectOld: gateway, ObjectNew: addressChanged}) {
		t.Fatal("gatewayChangedForModelRef().Update() = false for status address change")
	}

	conditionChanged := gateway.DeepCopy()
	conditionChanged.Status.Conditions = []metav1.Condition{{
		Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted",
	}}
	if gatewayChangedForModelRef().Update(event.UpdateEvent{ObjectOld: gateway, ObjectNew: conditionChanged}) {
		t.Fatal("gatewayChangedForModelRef().Update() = true for unrelated status condition change")
	}
}

func assertRequestSet(
	t *testing.T,
	requests []reconcile.Request,
	want map[reconcile.Request]struct{},
) {
	t.Helper()
	got := make(map[reconcile.Request]struct{}, len(requests))
	for _, request := range requests {
		got[request] = struct{}{}
	}
	if len(got) != len(want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
	for request := range want {
		if _, ok := got[request]; !ok {
			t.Fatalf("requests = %v, missing %v", requests, request)
		}
	}
}

func TestOpenShiftRouteAdmissionChangeTriggersWatch(t *testing.T) {
	oldRoute := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	oldRoute.Status.Ingress = nil
	newRoute := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)

	changed := openShiftRouteChangedForModelRef().Update(event.TypedUpdateEvent[*routv1.Route]{
		ObjectOld: oldRoute,
		ObjectNew: newRoute,
	})
	if !changed {
		t.Fatal("openShiftRouteChangedForModelRef().Update() = false, want true for admission change")
	}
}

func TestOpenShiftRouteSpecChangeTriggersWatch(t *testing.T) {
	oldRoute := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	newRoute := oldRoute.DeepCopy()
	newRoute.Spec.Host = "new-maas.apps.example.com"

	changed := openShiftRouteChangedForModelRef().Update(event.TypedUpdateEvent[*routv1.Route]{
		ObjectOld: oldRoute,
		ObjectNew: newRoute,
	})
	if !changed {
		t.Fatal("openShiftRouteChangedForModelRef().Update() = false, want true for spec change")
	}
}

func TestOpenShiftRouteUnrelatedUpdateDoesNotTriggerWatch(t *testing.T) {
	oldRoute := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	newRoute := oldRoute.DeepCopy()
	newRoute.Generation = oldRoute.Generation + 1

	changed := openShiftRouteChangedForModelRef().Update(event.TypedUpdateEvent[*routv1.Route]{
		ObjectOld: oldRoute,
		ObjectNew: newRoute,
	})
	if changed {
		t.Fatal("openShiftRouteChangedForModelRef().Update() = true, want false for unrelated update")
	}
}

func TestGatewayServiceSelectorChangeTriggersWatch(t *testing.T) {
	oldService := newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway")
	newService := newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway")
	newService.Spec.Selector = map[string]string{gatewayNameLabel: "new-gateway"}

	changed := gatewayResourceChangedForModelRef().Update(event.TypedUpdateEvent[*corev1.Service]{
		ObjectOld: oldService,
		ObjectNew: newService,
	})
	if !changed {
		t.Fatal("gatewayResourceChangedForModelRef().Update() = false, want true for selector change")
	}
}

func TestReadyModelEndpointRefreshesAfterOpenShiftRouteChanges(t *testing.T) {
	ctx := t.Context()
	const (
		modelName   = "ready-model"
		llmisvcName = "ready-provider"
		namespace   = "default"
	)

	model := newMaaSModelRefForLLMISvc(modelName, namespace, llmisvcName)
	model.Generation = 1
	llmisvc := newReadyLLMISvc(llmisvcName, namespace, []duckv1.Addressable{{
		Name: strPtr("gateway-external"),
		URL:  mustParseURL("https://maas-default-gateway.openshift-ingress.svc.cluster.local"),
	}})
	llmisvc.Status.Conditions = duckv1.Conditions{{Type: apis.ConditionReady, Status: corev1.ConditionTrue}}
	route := newLLMISvcRoute(llmisvcName, namespace)
	route.Spec.Hostnames = nil
	gateway := newGatewayWithStatusAddress(
		testGatewayName, testGatewayNamespace, "maas-default-gateway.openshift-ingress.svc.cluster.local")
	service := newGatewayService("tenant-gateway-service", testGatewayNamespace, testGatewayName)
	openShiftRoute := newAdmittedRoute(
		"tenant-gateway-route", testGatewayNamespace, "maas.apps.example.com", service.Name, true)
	openShiftRoute.Labels[gatewayNameLabel] = testGatewayName
	openShiftRoute.Status.Ingress = nil

	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", modelName, 100)
	subscription.Spec.ModelRefs[0].Namespace = namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: modelName, Namespace: namespace})

	reconciler, client := newTestReconcilerWithMapper(
		model, llmisvc, route, gateway, service, openShiftRoute, subscription, authPolicy)
	request := reconcile.Request{
		NamespacedName: types.NamespacedName{Name: modelName, Namespace: namespace},
	}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile (Route not admitted): %v", err)
	}
	currentModel := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model (Route not admitted): %v", err)
	}
	if currentModel.Status.Phase != "Ready" {
		t.Fatalf("Phase (Route not admitted) = %q, want Ready", currentModel.Status.Phase)
	}
	wantClusterLocal := "https://maas-default-gateway.openshift-ingress.svc.cluster.local/ready-model"
	if currentModel.Status.Endpoint != wantClusterLocal {
		t.Fatalf("Endpoint (Route not admitted) = %q, want %q", currentModel.Status.Endpoint, wantClusterLocal)
	}
	routeCondition := apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionFalse ||
		routeCondition.Reason != string(maasv1alpha1.ReasonNotFound) ||
		routeCondition.ObservedGeneration != currentModel.Generation {
		t.Fatalf("OpenShift Route lookup condition (Route not admitted) = %+v, want False/NotFound", routeCondition)
	}

	currentRoute := &routv1.Route{}
	if err := client.Get(ctx, types.NamespacedName{
		Name:      openShiftRoute.Name,
		Namespace: openShiftRoute.Namespace,
	}, currentRoute); err != nil {
		t.Fatalf("Get OpenShift Route: %v", err)
	}
	currentRoute.Status.Ingress = []routv1.RouteIngress{{
		Host: "maas.apps.example.com",
		Conditions: []routv1.RouteIngressCondition{{
			Type:   routv1.RouteAdmitted,
			Status: corev1.ConditionTrue,
		}},
	}}
	if err := client.Update(ctx, currentRoute); err != nil {
		t.Fatalf("Update OpenShift Route to admitted: %v", err)
	}
	updatedRoute := &routv1.Route{}
	if err := client.Get(ctx, types.NamespacedName{
		Name:      openShiftRoute.Name,
		Namespace: openShiftRoute.Namespace,
	}, updatedRoute); err != nil {
		t.Fatalf("Get updated OpenShift Route: %v", err)
	}
	if len(updatedRoute.Status.Ingress) == 0 {
		t.Fatal("OpenShift Route status was not persisted")
	}
	routeEndpoint, found, err := reconciler.openShiftRouteEndpoint(
		ctx, zap.New(zap.UseDevMode(true)), testGatewayName, testGatewayNamespace)
	if err != nil {
		t.Fatalf("openShiftRouteEndpoint after admission: %v", err)
	}
	if !found || routeEndpoint.Host != "maas.apps.example.com" {
		t.Fatalf("openShiftRouteEndpoint after admission = (%+v, %t), want maas.apps.example.com", routeEndpoint, found)
	}

	requests := reconciler.mapGatewayResourceToMaaSModelRefs(ctx, currentRoute)
	if len(requests) != 1 || requests[0] != request {
		t.Fatalf("mapGatewayResourceToMaaSModelRefs() = %v, want [%v]", requests, request)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile (Route admitted): %v", err)
	}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model (Route admitted): %v", err)
	}
	if currentModel.Status.Endpoint != "https://maas.apps.example.com/ready-model" {
		t.Fatalf("Endpoint (Route admitted) = %q, want %q",
			currentModel.Status.Endpoint, "https://maas.apps.example.com/ready-model")
	}
	routeCondition = apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionTrue ||
		routeCondition.Reason != string(maasv1alpha1.ReasonReconciled) ||
		routeCondition.Message != "" ||
		routeCondition.ObservedGeneration != currentModel.Generation {
		t.Fatalf("OpenShift Route lookup condition (Route admitted) = %+v, want full True/Reconciled condition", routeCondition)
	}

	currentRoute.Status.Ingress[0].Host = "new-maas.apps.example.com"
	if err := client.Update(ctx, currentRoute); err != nil {
		t.Fatalf("Update OpenShift Route host: %v", err)
	}
	if !openShiftRouteChangedForModelRef().Update(event.TypedUpdateEvent[*routv1.Route]{
		ObjectOld: updatedRoute,
		ObjectNew: currentRoute,
	}) {
		t.Fatal("openShiftRouteChangedForModelRef().Update() = false, want true for host-only change")
	}
	requests = reconciler.mapGatewayResourceToMaaSModelRefs(ctx, currentRoute)
	if len(requests) != 1 || requests[0] != request {
		t.Fatalf("mapGatewayResourceToMaaSModelRefs() after host change = %v, want [%v]", requests, request)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile (Route host changed): %v", err)
	}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model (Route host changed): %v", err)
	}
	if currentModel.Status.Endpoint != "https://new-maas.apps.example.com/ready-model" {
		t.Fatalf("Endpoint (Route host changed) = %q, want %q",
			currentModel.Status.Endpoint, "https://new-maas.apps.example.com/ready-model")
	}
	routeCondition = apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionTrue ||
		routeCondition.Reason != string(maasv1alpha1.ReasonReconciled) {
		t.Fatalf("OpenShift Route lookup condition (Route host changed) = %+v, want True/Reconciled", routeCondition)
	}
	previousRouteCondition := *routeCondition
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile (unchanged Route): %v", err)
	}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model (unchanged Route): %v", err)
	}
	routeCondition = apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || *routeCondition != previousRouteCondition {
		t.Fatalf("OpenShift Route lookup condition (unchanged Route) = %+v, want unchanged %+v",
			routeCondition, previousRouteCondition)
	}
}

func TestOpenShiftRouteLookupFailureSignalsRecovery(t *testing.T) {
	ctx := t.Context()
	model := newMaaSModelRefForLLMISvc("ready-model", "default", "ready-provider")
	model.Generation = 1
	model.Status.HTTPRouteGatewayName = testGatewayName
	model.Status.HTTPRouteGatewayNamespace = testGatewayNamespace
	model.Status.Phase = "Ready"
	model.Status.Endpoint = "https://maas.apps.example.com/ready-model"
	model.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: "RuntimeHealthy", ObservedGeneration: 1},
		{Type: maasv1alpha1.ConditionGovernanceAttached, Status: metav1.ConditionTrue, Reason: "GovernancePaired", ObservedGeneration: 1},
	}
	wantConditions := append([]metav1.Condition(nil), model.Status.Conditions...)
	wantConditions[0].Status = metav1.ConditionFalse
	wantConditions[0].Reason = "BackendNotReady"
	wantConditions[0].Message = "Backend is healthy but the model endpoint is unavailable"
	wantConditions[1].Status = metav1.ConditionTrue
	wantConditions[1].Reason = string(maasv1alpha1.ReasonRuntimeHealthy)
	wantConditions[1].Message = "Backend is healthy"
	wantConditions[2].Message = "Governance pairing found"
	llmisvc := newReadyLLMISvc("ready-provider", "default", []duckv1.Addressable{{
		Name: strPtr("gateway-external"),
		URL:  mustParseURL("https://maas-default-gateway.openshift-ingress.svc.cluster.local"),
	}})
	llmisvc.Status.Conditions = duckv1.Conditions{{Type: apis.ConditionReady, Status: corev1.ConditionTrue}}
	route := newLLMISvcRoute("ready-provider", "default")
	route.Spec.Hostnames = nil
	gateway := newGatewayWithStatusAddress(
		testGatewayName, testGatewayNamespace, "maas-default-gateway.openshift-ingress.svc.cluster.local")
	service := newGatewayService("tenant-gateway-service", testGatewayNamespace, testGatewayName)
	openShiftRoute := newAdmittedRoute(
		"tenant-gateway-route", testGatewayNamespace, "maas.apps.example.com", service.Name, true)
	openShiftRoute.Labels[gatewayNameLabel] = testGatewayName
	subscription := newMaaSSubscription("sub1", "admin-ns", "team-a", model.Name, 100)
	subscription.Spec.ModelRefs[0].Namespace = model.Namespace
	authPolicy := newMaaSAuthPolicy("auth1", "admin-ns", "team-a",
		maasv1alpha1.ModelRef{Name: model.Name, Namespace: model.Namespace})

	reconciler, client := newTestReconcilerWithMapper(
		model, llmisvc, route, gateway, service, subscription, authPolicy)
	recorder := eventrecorder.NewFakeRecorder(10)
	reconciler.Recorder = recorder
	reconciler.gatewayResourceCache = errorReader{}
	request := reconcile.Request{
		NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace},
	}
	nextEvent := func() string {
		select {
		case event := <-recorder.Events:
			return event
		default:
			return ""
		}
	}

	if _, err := reconciler.Reconcile(ctx, request); !errors.Is(err, errOpenShiftRouteLookup) {
		t.Fatalf("Reconcile error = %v, want OpenShift Route lookup error", err)
	}
	currentModel := &maasv1alpha1.MaaSModelRef{}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model: %v", err)
	}
	if currentModel.Status.Phase != "Unhealthy" || currentModel.Status.Endpoint != "" {
		t.Fatalf("Status = (%q, %q), want Unhealthy with endpoint cleared",
			currentModel.Status.Phase, currentModel.Status.Endpoint)
	}
	for _, want := range wantConditions {
		assertCondition(t, currentModel.Status.Conditions, want.Type, want.Status, want.Reason)
	}
	routeCondition := apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionFalse ||
		routeCondition.Reason != string(maasv1alpha1.ReasonGetFailed) ||
		routeCondition.Message == "" ||
		routeCondition.ObservedGeneration != model.Generation {
		t.Fatalf("OpenShift Route lookup condition = %+v, want False/GetFailed", routeCondition)
	}
	if event := nextEvent(); !strings.Contains(event, "OpenShiftRouteLookupFailed") {
		t.Fatalf("Event = %q, want OpenShiftRouteLookupFailed", event)
	}
	if event := nextEvent(); event != "" {
		t.Fatalf("Unexpected runtime degradation event = %q", event)
	}

	if _, err := reconciler.Reconcile(ctx, request); !errors.Is(err, errOpenShiftRouteLookup) {
		t.Fatalf("Repeated Reconcile error = %v, want OpenShift Route lookup error", err)
	}
	if event := nextEvent(); event != "" {
		t.Fatalf("Repeated failure event = %q, want no duplicate event", event)
	}

	reconciler.gatewayResourceCache = errorReader{err: errors.New("second Route lookup failure")}
	if _, err := reconciler.Reconcile(ctx, request); !errors.Is(err, errOpenShiftRouteLookup) {
		t.Fatalf("Reconcile with changed error = %v, want OpenShift Route lookup error", err)
	}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model after changed error: %v", err)
	}
	routeCondition = apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionFalse ||
		!strings.Contains(routeCondition.Message, "second Route lookup failure") {
		t.Fatalf("OpenShift Route lookup condition after changed error = %+v, want updated message", routeCondition)
	}
	if event := nextEvent(); event != "" {
		t.Fatalf("Changed failure event = %q, want no duplicate event for the same status", event)
	}

	reconciler.gatewayResourceCache = fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(service, openShiftRoute).
		Build()
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("Reconcile after recovery: %v", err)
	}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model after recovery: %v", err)
	}
	if currentModel.Status.Endpoint != "https://maas.apps.example.com/ready-model" {
		t.Fatalf("Endpoint after recovery = %q, want %q",
			currentModel.Status.Endpoint, "https://maas.apps.example.com/ready-model")
	}
	routeCondition = apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionTrue {
		t.Fatalf("OpenShift Route lookup condition after recovery = %+v, want True", routeCondition)
	}
	if routeCondition.Reason != string(maasv1alpha1.ReasonReconciled) ||
		routeCondition.Message != "" ||
		routeCondition.ObservedGeneration != currentModel.Generation {
		t.Fatalf("OpenShift Route lookup condition after recovery = %+v, want full True/Reconciled condition", routeCondition)
	}
	if event := nextEvent(); !strings.Contains(event, "OpenShiftRouteLookupRecovered") {
		t.Fatalf("Event after recovery = %q, want OpenShiftRouteLookupRecovered", event)
	}
	if event := nextEvent(); event != "" {
		t.Fatalf("Unexpected runtime recovery event = %q", event)
	}

	reconciler.gatewayResourceCache = errorReader{}
	if _, err := reconciler.Reconcile(ctx, request); !errors.Is(err, errOpenShiftRouteLookup) {
		t.Fatalf("Reconcile after degradation = %v, want OpenShift Route lookup error", err)
	}
	if err := client.Get(ctx, request.NamespacedName, currentModel); err != nil {
		t.Fatalf("Get model after degradation: %v", err)
	}
	routeCondition = apimeta.FindStatusCondition(
		currentModel.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if routeCondition == nil || routeCondition.Status != metav1.ConditionFalse ||
		routeCondition.Reason != string(maasv1alpha1.ReasonGetFailed) {
		t.Fatalf("OpenShift Route lookup condition after degradation = %+v, want False/GetFailed", routeCondition)
	}
	if event := nextEvent(); !strings.Contains(event, "OpenShiftRouteLookupFailed") {
		t.Fatalf("Event after degradation = %q, want OpenShiftRouteLookupFailed", event)
	}
	if event := nextEvent(); event != "" {
		t.Fatalf("Unexpected runtime degradation event = %q", event)
	}
}

func containsEvent(events []string, substring string) bool {
	for _, event := range events {
		if strings.Contains(event, substring) {
			return true
		}
	}
	return false
}

func TestStripOpenShiftRouteSecretsKeepsTLSProtocol(t *testing.T) {
	route := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	route.Annotations = map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": `{"spec":{"tls":{"key":"private-key"}}}`,
	}
	route.Spec.TLS.Certificate = "client-certificate"
	route.Spec.TLS.Key = "private-key"
	route.Spec.TLS.CACertificate = "ca-certificate"
	route.Spec.TLS.DestinationCACertificate = "destination-ca-certificate"

	transformed, err := stripOpenShiftRouteSecrets(route)
	if err != nil {
		t.Fatalf("stripOpenShiftRouteSecrets: unexpected error: %v", err)
	}
	strippedRoute, ok := transformed.(*routv1.Route)
	if !ok {
		t.Fatalf("stripOpenShiftRouteSecrets returned %T, want *routv1.Route", transformed)
	}
	if strippedRoute.Spec.TLS == nil || strippedRoute.Spec.TLS.Termination != routv1.TLSTerminationReencrypt {
		t.Fatalf("stripOpenShiftRouteSecrets removed TLS termination: %+v", strippedRoute.Spec.TLS)
	}
	if strippedRoute.Spec.TLS.Certificate != "" ||
		strippedRoute.Spec.TLS.Key != "" ||
		strippedRoute.Spec.TLS.CACertificate != "" ||
		strippedRoute.Spec.TLS.DestinationCACertificate != "" {
		t.Fatalf("stripOpenShiftRouteSecrets retained TLS material: %+v", strippedRoute.Spec.TLS)
	}
	if len(strippedRoute.Annotations) != 0 {
		t.Fatalf("stripOpenShiftRouteSecrets retained annotations: %v", strippedRoute.Annotations)
	}
}

func TestOpenShiftRouteLookupNotApplicableDoesNotEmitFailureEvent(t *testing.T) {
	model := newMaaSModelRef("route-not-applicable", "default", "LLMInferenceService", "backend")
	model.Generation = 1
	setOpenShiftRouteLookupCondition(
		model, metav1.ConditionTrue, maasv1alpha1.ReasonReconciled, "")
	recorder := eventrecorder.NewFakeRecorder(1)
	reconciler := &MaaSModelRefReconciler{Recorder: recorder}

	markOpenShiftRouteLookupNotApplicable(
		model, "OpenShift Route lookup is not applicable: the HTTPRoute hostname is used directly")
	reconciler.emitOpenShiftRouteLookupEvent(
		model, metav1.ConditionTrue, maasv1alpha1.ReasonReconciled, true)

	condition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if condition == nil || condition.Status != metav1.ConditionUnknown ||
		condition.Reason != string(maasv1alpha1.ReasonNotApplicable) {
		t.Fatalf("OpenShift Route lookup condition = %+v, want Unknown/NotApplicable", condition)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("Event = %q, want no OpenShiftRouteLookupFailed event", event)
	default:
	}
}

func TestGatewayResourceReadsFallBackToAPIWhenCacheReturnsNotFound(t *testing.T) {
	unlabeledService := newGatewayService("tenant-gateway-service", "tenant-ingress", "tenant-gateway")
	unlabeledService.Labels = nil
	unlabeledRoute := newAdmittedRoute(
		"tenant-gateway-route", "tenant-ingress", "maas.apps.example.com", "tenant-gateway-service", true)
	unlabeledRoute.Labels = nil

	apiReader := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(unlabeledService, unlabeledRoute).
		Build()
	r := &MaaSModelRefReconciler{
		gatewayResourceCache: notFoundReader{},
		APIReader:            apiReader,
	}

	cachedServices, err := r.listGatewayServices(context.Background(), "tenant-ingress", "tenant-gateway", true)
	if err != nil {
		t.Fatalf("cached listGatewayServices: unexpected error: %v", err)
	}
	if len(cachedServices.Items) != 0 {
		t.Fatalf("cached listGatewayServices() returned %d Services, want 0", len(cachedServices.Items))
	}

	services, err := r.listGatewayServices(context.Background(), "tenant-ingress", "tenant-gateway", false)
	if err != nil {
		t.Fatalf("listGatewayServices: unexpected error: %v", err)
	}
	if len(services.Items) != 1 {
		t.Fatalf("listGatewayServices() returned %d Services, want 1", len(services.Items))
	}

	cachedRoutes, err := r.listGatewayRoutes(context.Background(), "tenant-ingress", "tenant-gateway", true)
	if err != nil {
		t.Fatalf("cached listGatewayRoutes: unexpected error: %v", err)
	}
	if len(cachedRoutes.Items) != 0 {
		t.Fatalf("cached listGatewayRoutes() returned %d Routes, want 0", len(cachedRoutes.Items))
	}

	routes, err := r.listGatewayRoutes(context.Background(), "tenant-ingress", "tenant-gateway", false)
	if err != nil {
		t.Fatalf("listGatewayRoutes: unexpected error: %v", err)
	}
	if len(routes.Items) != 1 {
		t.Fatalf("listGatewayRoutes() returned %d Routes, want 1", len(routes.Items))
	}
}

func newGatewayWithStatusAddress(name, namespace, address string) *gatewayapiv1.Gateway {
	addressType := gatewayapiv1.HostnameAddressType
	return &gatewayapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Status: gatewayapiv1.GatewayStatus{
			Addresses: []gatewayapiv1.GatewayStatusAddress{
				{Type: &addressType, Value: address},
			},
		},
	}
}

func newGatewayService(name, namespace, gatewayName string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{gatewayNameLabel: gatewayName},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{gatewayNameLabel: gatewayName},
		},
	}
}

func newAdmittedRoute(name, namespace, host, serviceName string, tlsEnabled bool) *routv1.Route {
	weight := int32(100)
	route := &routv1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{gatewayNameLabel: "tenant-gateway"},
		},
		Spec: routv1.RouteSpec{
			To: routv1.RouteTargetReference{
				Kind:   "Service",
				Name:   serviceName,
				Weight: &weight,
			},
			Port: &routv1.RoutePort{TargetPort: intstr.FromInt32(443)},
		},
		Status: routv1.RouteStatus{
			Ingress: []routv1.RouteIngress{{
				Host: host,
				Conditions: []routv1.RouteIngressCondition{{
					Type:   routv1.RouteAdmitted,
					Status: corev1.ConditionTrue,
				}},
			}},
		},
	}
	if tlsEnabled {
		route.Spec.TLS = &routv1.TLSConfig{Termination: routv1.TLSTerminationReencrypt}
	}
	return route
}

type notFoundReader struct{}

func (notFoundReader) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(schema.GroupResource{Group: "cache", Resource: "gateway-resources"}, "gateway-resources")
}

func (notFoundReader) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return apierrors.NewNotFound(schema.GroupResource{Group: "cache", Resource: "gateway-resources"}, "gateway-resources")
}

type errorReader struct {
	err error
}

func (reader errorReader) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	if reader.err != nil {
		return reader.err
	}
	return errors.New("direct API reader should not be used")
}

func (reader errorReader) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	if reader.err != nil {
		return reader.err
	}
	return errors.New("direct API reader should not be used")
}
