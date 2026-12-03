package models_test

import (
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

// Tests for GetSupportedRateLimitTypes mapping function
func TestGetSupportedRateLimitTypes_ChatCompletions(t *testing.T) {
	caps := []string{"chat-completions"}
	got := models.GetSupportedRateLimitTypes(caps)
	want := []string{"token", "request"}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", caps, got, want)
	}
}

func TestGetSupportedRateLimitTypes_Rerank(t *testing.T) {
	caps := []string{"rerank"}
	got := models.GetSupportedRateLimitTypes(caps)
	want := []string{"request"}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", caps, got, want)
	}
}

func TestGetSupportedRateLimitTypes_Embeddings(t *testing.T) {
	caps := []string{"embeddings"}
	got := models.GetSupportedRateLimitTypes(caps)
	want := []string{"token", "request"}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", caps, got, want)
	}
}

func TestGetSupportedRateLimitTypes_Image(t *testing.T) {
	caps := []string{"image-text-inferencing"}
	got := models.GetSupportedRateLimitTypes(caps)
	want := []string{"request"}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", caps, got, want)
	}
}

func TestGetSupportedRateLimitTypes_Audio(t *testing.T) {
	caps := []string{"audio-speech-recognition"}
	got := models.GetSupportedRateLimitTypes(caps)
	want := []string{"request"}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", caps, got, want)
	}
}

func TestGetSupportedRateLimitTypes_Empty(t *testing.T) {
	caps := []string{}
	got := models.GetSupportedRateLimitTypes(caps)
	want := []string{"request"}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", caps, got, want)
	}
}

func TestGetSupportedRateLimitTypes_Unknown(t *testing.T) {
	caps := []string{"unknown-capability"}
	got := models.GetSupportedRateLimitTypes(caps)
	want := []string{"request"}
	if !stringSlicesEqual(got, want) {
		t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", caps, got, want)
	}
}

// Tests for model details integration with model capabilities
func TestMaasModelRefToModel_SupportedRateLimitTypesFromChatCapability(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://endpoint.local", nil)
	u.SetAnnotations(map[string]string{
		"opendatahub.io/model-capabilities": `["chat-completions"]`,
	})
	m := models.MaasModelRefToModel(u)
	if m == nil || m.Details == nil {
		t.Fatalf("expected model with details")
	}
	want := []string{"token", "request"}
	if !stringSlicesEqual(m.Details.SupportedRateLimitTypes, want) {
		t.Fatalf("SupportedRateLimitTypes = %v, want %v", m.Details.SupportedRateLimitTypes, want)
	}
}

func TestMaasModelRefToModel_SupportedRateLimitTypesFromRerankCapability(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://endpoint.local", nil)
	u.SetAnnotations(map[string]string{
		"opendatahub.io/model-capabilities": `["rerank"]`,
	})
	m := models.MaasModelRefToModel(u)
	if m == nil || m.Details == nil {
		t.Fatalf("expected model with details")
	}
	want := []string{"request"}
	if !stringSlicesEqual(m.Details.SupportedRateLimitTypes, want) {
		t.Fatalf("SupportedRateLimitTypes = %v, want %v", m.Details.SupportedRateLimitTypes, want)
	}
}

func TestMaasModelRefToModel_SupportedRateLimitTypesFromEmbeddingCapability(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://endpoint.local", nil)
	u.SetAnnotations(map[string]string{
		"opendatahub.io/model-capabilities": `["embeddings"]`,
	})
	m := models.MaasModelRefToModel(u)
	if m == nil || m.Details == nil {
		t.Fatalf("expected model with details")
	}
	want := []string{"token", "request"}
	if !stringSlicesEqual(m.Details.SupportedRateLimitTypes, want) {
		t.Fatalf("SupportedRateLimitTypes = %v, want %v", m.Details.SupportedRateLimitTypes, want)
	}
}

func TestMaasModelRefToModel_SupportedRateLimitTypesNoCapabilities(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://endpoint.local", nil)
	m := models.MaasModelRefToModel(u)
	if m == nil {
		t.Fatalf("expected model")
	}
	if m.Details != nil {
		t.Fatalf("expected nil Details when no annotations, got %#v", m.Details)
	}
}

func TestMaasModelRefToModel_SupportedRateLimitTypesInvalidJSON(t *testing.T) {
	u := newMaaSModelRefUnstructured("http://endpoint.local", nil)
	u.SetAnnotations(map[string]string{
		"opendatahub.io/model-capabilities": `invalid-json`,
	})
	m := models.MaasModelRefToModel(u)
	if m == nil {
		t.Fatalf("expected model")
	}
	if m.Details != nil {
		t.Fatalf("expected nil Details when capabilities JSON is invalid, got %#v", m.Details)
	}
}

// --- intersection semantics and order-independence (D2) ---

// TestGetSupportedRateLimitTypes_MultiCapabilityIntersection pins the rule that
// a mechanism is advertised only if EVERY declared capability supports it.
func TestGetSupportedRateLimitTypes_MultiCapabilityIntersection(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
		want []string
	}{
		{"chat+rerank -> request only", []string{"chat-completions", "rerank"}, []string{"request"}},
		{"chat+embeddings -> both", []string{"chat-completions", "embeddings"}, []string{"token", "request"}},
		{"chat+image -> request only", []string{"chat-completions", "image-text-inferencing"}, []string{"request"}},
		{"embeddings+rerank -> request only", []string{"embeddings", "rerank"}, []string{"request"}},
		{"chat+unknown -> request only", []string{"chat-completions", "some-future-capability"}, []string{"request"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := models.GetSupportedRateLimitTypes(tc.caps); !stringSlicesEqual(got, tc.want) {
				t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v", tc.caps, got, tc.want)
			}
		})
	}
}

// TestGetSupportedRateLimitTypes_OrderIndependent is the regression guard for
// the defect this replaced: the previous implementation returned on the first
// matching capability, so the result depended on annotation array order.
func TestGetSupportedRateLimitTypes_OrderIndependent(t *testing.T) {
	for _, caps := range [][]string{
		{"chat-completions", "rerank"},
		{"embeddings", "rerank"},
		{"chat-completions", "image-text-inferencing"},
		{"chat-completions", "embeddings"},
	} {
		forward := models.GetSupportedRateLimitTypes(caps)
		reversed := models.GetSupportedRateLimitTypes([]string{caps[1], caps[0]})
		if !stringSlicesEqual(forward, reversed) {
			t.Fatalf("order-dependent: %v -> %v but reversed -> %v", caps, forward, reversed)
		}
	}
}

// TestGetSupportedRateLimitTypes_AlwaysAdvertisesRequest guards the invariant
// that the result is never empty: an empty list would mean "no advertised quota
// mechanism", a stronger claim than this derivation should ever make.
func TestGetSupportedRateLimitTypes_AlwaysAdvertisesRequest(t *testing.T) {
	for _, caps := range [][]string{
		nil, {}, {"rerank"}, {"chat-completions"}, {"embeddings"},
		{"unknown"}, {"chat-completions", "rerank"}, {"audio-speech-recognition"},
	} {
		got := models.GetSupportedRateLimitTypes(caps)
		found := false
		for _, v := range got {
			if v == "request" {
				found = true
			}
		}
		if !found {
			t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, missing \"request\"", caps, got)
		}
	}
}

// TestGetSupportedRateLimitTypes_CanonicalCapabilityValues pins the derivation
// against the canonical capability vocabulary from the odh-dashboard shared
// registry (packages/gen-ai/bff/internal/constants/capabilities.go), plus the
// values RHAI-91065 adds via the deployment wizard.
//
// Reranking is the first governed use case and must be request-only. The other
// rows record CURRENT behaviour, not desired behaviour: text-generation and
// embedding are token-accountable in principle but are not matched yet, so they
// resolve to the conservative default. If that is ever corrected, these rows
// should change deliberately rather than by accident -- see RHAI-138458.
func TestGetSupportedRateLimitTypes_CanonicalCapabilityValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
		want []string
		note string
	}{
		{"reranking (canonical)", []string{"reranking"}, []string{"request"}, "first use case; request-only by design"},
		{"rerank (short form)", []string{"rerank"}, []string{"request"}, "tolerated alias, same result"},
		{"audio-transcription", []string{"audio-transcription"}, []string{"request"}, "canonical ASR value"},
		{"vision", []string{"vision"}, []string{"request"}, "CURRENT behaviour; vision is a modifier, see RHAI-138458"},
		{"text-generation", []string{"text-generation"}, []string{"request"}, "CURRENT behaviour; token-accountable, not yet matched"},
		{"embedding (canonical)", []string{"embedding"}, []string{"request"}, "CURRENT behaviour; differs from matched \"embeddings\""},
		{"text-generation + vision", []string{"text-generation", "vision"}, []string{"request"}, "CURRENT behaviour"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := models.GetSupportedRateLimitTypes(tc.caps); !stringSlicesEqual(got, tc.want) {
				t.Fatalf("GetSupportedRateLimitTypes(%v) = %v, want %v (%s)", tc.caps, got, tc.want, tc.note)
			}
		})
	}
}

// stringSlicesEqual compares two string slices for equality
func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
