package models_test

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/models"
)

func newMaaSModelRefUnstructured(endpoint string, hostnames []string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "maas.opendatahub.io",
		Version: "v1alpha1",
		Kind:    "MaaSModelRef",
	})
	u.SetName("test-model")
	u.SetNamespace("default")
	u.SetCreationTimestamp(metav1.NewTime(time.Unix(1700000000, 0)))
	_ = unstructured.SetNestedField(u.Object, endpoint, "status", "endpoint")
	_ = unstructured.SetNestedField(u.Object, "Ready", "status", "phase")
	_ = unstructured.SetNestedField(u.Object, "llmisvc", "spec", "modelRef", "kind")
	if len(hostnames) > 0 {
		hostnameInterfaces := make([]any, len(hostnames))
		for i, h := range hostnames {
			hostnameInterfaces[i] = h
		}
		_ = unstructured.SetNestedSlice(u.Object, hostnameInterfaces, "status", "httpRouteHostnames")
	}
	return u
}

// The Ready condition lists the same models as the phase that maas-controller writes in the
// same update, also when the last reported status is for an older generation.
func TestMaasModelRefToModel_ReadyConditionMatchesPhase(t *testing.T) {
	readyFromPhase := func(u *unstructured.Unstructured) bool {
		phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
		return phase == "Ready"
	}

	tests := []struct{ phase, status, reason string }{
		{"Ready", "True", "Reconciled"},
		{"Pending", "False", "BackendNotReady"},
		{"Pending", "False", "GovernanceEvaluationFailed"},
		{"Pending", "False", "GovernanceParentMissing"},
		{"Pending", "False", "GovernanceParentTerminating"},
		{"Pending", "False", "GovernanceTenantMismatch"},
		{"Unhealthy", "False", "BackendNotReady"},
		{"Failed", "False", "ReconcileFailed"},
		{"Failed", "False", "Unsupported"},
		{"Invalid", "False", "InvalidSpec"},
		{}, // not reconciled
	}
	for _, tt := range tests {
		for _, observedGeneration := range []int64{2, 1} {
			t.Run(fmt.Sprintf("%s/%s/observedGeneration=%d", tt.phase, tt.reason, observedGeneration), func(t *testing.T) {
				u := newMaaSModelRefUnstructured("https://maas.example.com", nil)
				u.SetGeneration(2)
				conditions := []any{map[string]any{"type": "RuntimeReady", "status": "True", "reason": "RuntimeHealthy"}}
				if tt.status != "" {
					conditions = append(conditions, map[string]any{
						"type": "Ready", "status": tt.status, "reason": tt.reason, "observedGeneration": observedGeneration,
					})
				}
				_ = unstructured.SetNestedSlice(u.Object, conditions, "status", "conditions")
				_ = unstructured.SetNestedField(u.Object, tt.phase, "status", "phase")

				want := readyFromPhase(u)
				if got := models.MaasModelRefToModel(u).Ready; got != want {
					t.Errorf("Ready = %t, want %t", got, want)
				}
				unstructured.RemoveNestedField(u.Object, "status", "phase")
				if got := models.MaasModelRefToModel(u).Ready; got != want {
					t.Errorf("Ready without status.phase = %t, want %t", got, want)
				}
			})
		}
	}
}

func TestMaasModelRefToModel_MissingReady(t *testing.T) {
	u := newMaaSModelRefUnstructured("https://maas.example.com", nil)
	if models.MaasModelRefToModel(u).Ready {
		t.Error("phase alone made the model ready")
	}
	unstructured.RemoveNestedField(u.Object, "status")
	if models.MaasModelRefToModel(u).Ready {
		t.Error("model without status was ready")
	}
}

// maas-controller never writes a phase that contradicts Ready, so the answer shows which one maas-api reads.
func TestMaasModelRefToModel_ReadyConditionDecidesAgainstPhase(t *testing.T) {
	for _, tt := range []struct {
		phase, status string
		want          bool
	}{
		{phase: "Ready", status: "False", want: false},
		{phase: "Ready", status: "Unknown", want: false},
		{phase: "Failed", status: "True", want: true},
	} {
		t.Run(fmt.Sprintf("phase %s with Ready=%s", tt.phase, tt.status), func(t *testing.T) {
			u := newMaaSModelRefUnstructured("https://maas.example.com", nil)
			_ = unstructured.SetNestedField(u.Object, tt.phase, "status", "phase")
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": tt.status}}, "status", "conditions")

			if got := models.MaasModelRefToModel(u).Ready; got != tt.want {
				t.Errorf("Ready = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestMaasModelRefToModel_HostnamesPreferred(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://internal.svc.cluster.local/model-a", []string{"maas.example.com"})
	m := models.MaasModelRefToModel(u)
	if m == nil || m.URL == nil {
		t.Fatalf("expected non-nil model URL")
	}
	if got, want := m.URL.String(), "https://maas.example.com"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_EndpointFallback_NormalizesToHTTPSBaseURL(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://maas.example.com/v1/chat/completions", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil || m.URL == nil {
		t.Fatalf("expected non-nil model URL")
	}
	if got, want := m.URL.String(), "https://maas.example.com"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_EndpointFallback_ClearsQueryAndFragment(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://maas.example.com/model?x=1#frag", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil || m.URL == nil {
		t.Fatalf("expected non-nil model URL")
	}
	if got, want := m.URL.String(), "https://maas.example.com"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_EndpointFallback_UppercaseHTTP(t *testing.T) {
	u := newMaaSModelRefUnstructured("HTTP://maas.example.com/model", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil || m.URL == nil {
		t.Fatalf("expected non-nil model URL")
	}
	if got, want := m.URL.String(), "https://maas.example.com"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_EndpointFallback_SchemelessEndpoint(t *testing.T) {
	u := newMaaSModelRefUnstructured("maas.example.com/v1/chat/completions", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil || m.URL == nil {
		t.Fatalf("expected non-nil model URL")
	}
	if got, want := m.URL.String(), "https://maas.example.com"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_EndpointFallback_SchemelessEndpointWithPort(t *testing.T) {
	u := newMaaSModelRefUnstructured("maas.example.com:8443/v1/chat/completions", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil || m.URL == nil {
		t.Fatalf("expected non-nil model URL")
	}
	if got, want := m.URL.String(), "https://maas.example.com:8443"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_EndpointFallback_ProtocolRelativeEndpointWithPort(t *testing.T) {
	u := newMaaSModelRefUnstructured("//maas.example.com:8443/v1/chat/completions", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil || m.URL == nil {
		t.Fatalf("expected non-nil model URL")
	}
	if got, want := m.URL.String(), "https://maas.example.com:8443"; got != want {
		t.Fatalf("URL = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_EmptyEndpoint(t *testing.T) {
	u := newMaaSModelRefUnstructured("", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil {
		t.Fatalf("expected non-nil model")
	}
	if m.URL != nil {
		t.Fatalf("URL = %q, want nil", m.URL.String())
	}
}

func TestMaasModelRefToModel_Nil(t *testing.T) {
	if m := models.MaasModelRefToModel(nil); m != nil {
		t.Fatalf("expected nil, got %#v", m)
	}
}

func newExternalModelRefUnstructured(name, modelRefName, resolvedAlias string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "maas.opendatahub.io",
		Version: "v1alpha1",
		Kind:    "MaaSModelRef",
	})
	u.SetName(name)
	u.SetNamespace("default")
	_ = unstructured.SetNestedField(u.Object, "ExternalModel", "spec", "modelRef", "kind")
	_ = unstructured.SetNestedField(u.Object, modelRefName, "spec", "modelRef", "name")
	if resolvedAlias != "" {
		_ = unstructured.SetNestedField(u.Object, resolvedAlias, "status", "resolvedModelAlias")
	}
	return u
}

// The /v1/models ID must be the client-facing model identity the gateway
// serves, not the ExternalModel CR name: renamed and shared models have
// modelRefs whose CR name differs from what clients must send.
func TestMaasModelRefToModel_ExternalModelIDFollowsResolvedAlias(t *testing.T) {
	u := newExternalModelRefUnstructured("modelref-a", "shared-model-cr", "client-facing-name")
	m := models.MaasModelRefToModel(u)
	if m == nil {
		t.Fatalf("expected non-nil model")
	}
	if got, want := m.ID, "client-facing-name"; got != want {
		t.Fatalf("ID = %q, want %q", got, want)
	}
	// OwnedBy keeps pointing at the MaaSModelRef itself for subscription filtering.
	if got, want := m.OwnedBy, "default/modelref-a"; got != want {
		t.Fatalf("OwnedBy = %q, want %q", got, want)
	}
}

func TestMaasModelRefToModel_ExternalModelIDFallsBackToCRName(t *testing.T) {
	u := newExternalModelRefUnstructured("modelref-a", "shared-model-cr", "")
	m := models.MaasModelRefToModel(u)
	if m == nil {
		t.Fatalf("expected non-nil model")
	}
	if got, want := m.ID, "shared-model-cr"; got != want {
		t.Fatalf("ID = %q, want %q", got, want)
	}
}
