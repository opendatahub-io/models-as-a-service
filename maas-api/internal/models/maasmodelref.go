package models

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/openai/openai-go/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"knative.dev/pkg/apis"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
)

const (
	maasGroup    = "maas.opendatahub.io"
	maasVersion  = "v1alpha1"
	maasResource = "maasmodelrefs"

	// kindExternalModel and kindLLMISvc are the two valid values of MaaSModelRef spec.modelRef.kind.
	// An empty kind defaults to kindLLMISvc ("llmisvc").
	kindExternalModel    = "ExternalModel"
	kindLLMISvc          = "llmisvc"
	kindLLMISvcAlternate = "LLMInferenceService"
)

// MaaSModelRefLister lists MaaSModelRef CRs from a cache (e.g. informer-backed). Used for GET /v1/models.
type MaaSModelRefLister interface {
	// List returns all MaaSModelRef unstructured items from all namespaces.
	List() ([]*unstructured.Unstructured, error)
}

// ListFromMaaSModelRefLister converts cached MaaSModelRef items to API models. Uses status.endpoint and the Ready condition.
func ListFromMaaSModelRefLister(lister MaaSModelRefLister) ([]Model, error) {
	if lister == nil {
		return nil, nil
	}
	items, err := lister.List()
	if err != nil {
		return nil, err
	}
	out := make([]Model, 0, len(items))
	for _, u := range items {
		m := maasModelRefToModel(u)
		if m != nil {
			out = append(out, *m)
		}
	}
	return out, nil
}

// GVR returns the GroupVersionResource for MaaSModelRef CRs.
func GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: maasGroup, Version: maasVersion, Resource: maasResource}
}

// ReadyCondition returns the last reported Ready status and reason, or two
// empty strings if absent. Keep serving during reconciliation of a new generation.
func ReadyCondition(u *unstructured.Unstructured) (metav1.ConditionStatus, string) {
	rawConditions, _, _ := unstructured.NestedFieldNoCopy(u.Object, "status", "conditions")
	conditions, _ := rawConditions.([]any)
	for _, raw := range conditions {
		if condition, ok := raw.(map[string]any); ok && condition["type"] == string(apis.ConditionReady) {
			status, _ := condition["status"].(string)
			reason, _ := condition["reason"].(string)
			return metav1.ConditionStatus(status), reason
		}
	}
	return "", ""
}

// maasModelRefToModel converts a MaaSModelRef unstructured to a Model for the API.
//
// For LLMInferenceService-backed models (BBR clusters), the model ID is read from
// status.resolvedModelAlias (the canonical publishers/{ns}/models/{name} form).
// For ExternalModel refs, the client-facing model identity is used: the
// ExternalModel's spec.modelName as mirrored to status.resolvedModelAlias,
// falling back to the ExternalModel CR name when the alias is not yet populated.
// Both kinds advertise the shared gateway base URL from status.httpRouteHostnames[0]
// when present (falling back to status.endpoint).
func maasModelRefToModel(u *unstructured.Unstructured) *Model {
	if u == nil {
		return nil
	}
	name := u.GetName()
	endpoint, _, _ := unstructured.NestedString(u.Object, "status", "endpoint")
	readyStatus, _ := ReadyCondition(u)
	kind, _, _ := unstructured.NestedString(u.Object, "spec", "modelRef", "kind")
	if kind == "" {
		kind = kindLLMISvc
	}

	modelRefName, _, _ := unstructured.NestedString(u.Object, "spec", "modelRef", "name")

	modelID := name
	switch kind {
	case kindExternalModel:
		// For ExternalModel refs, use the client-facing model identity from
		// status.resolvedModelAlias (the ExternalModel's spec.modelName) so
		// GET /v1/models returns the identifier the gateway serves at
		// /{namespace}/{name} and inference requests expect. Falls back to
		// the ExternalModel CR name when the alias is not yet populated or
		// the model declares no client-facing name.
		if alias, _, _ := unstructured.NestedString(u.Object, "status", "resolvedModelAlias"); alias != "" {
			modelID = alias
		} else if modelRefName != "" {
			modelID = modelRefName
		}
	default:
		// For LLMInferenceService-backed models, use status.resolvedModelAlias as the
		// canonical BBR model ID (publishers/{namespace}/models/{model-name}), which is
		// the correct identifier clients must use in the "model" field of inference requests.
		// Falls back to metadata.name when resolvedModelAlias is not yet populated.
		if alias, _, _ := unstructured.NestedString(u.Object, "status", "resolvedModelAlias"); alias != "" {
			modelID = alias
		}
	}

	annotations := u.GetAnnotations()
	var details *Details
	// modelCapabilities is set only when the JSON annotation parses successfully.
	// supportedRateLimitTypes is always set when Details are retained: either from
	// parsed capabilities or as the request-only default when no capabilities are
	// declared. Malformed JSON leaves Details entirely absent; clients must not
	// infer "no quota mechanism" from a missing Details object in that case.
	if annotations != nil {
		d := Details{
			DisplayName:   annotations[constant.AnnotationDisplayName],
			Description:   annotations[constant.AnnotationDescription],
			GenAIUseCase:  annotations[constant.AnnotationGenAIUseCase],
			ContextWindow: annotations[constant.AnnotationContextWindow],
		}
		if raw := annotations[constant.AnnotationModelCapabilities]; raw != "" {
			var caps []string
			if err := json.Unmarshal([]byte(raw), &caps); err == nil {
				d.ModelCapabilities = caps
				d.SupportedRateLimitTypes = GetSupportedRateLimitTypes(caps)
			}
		}
		if d.DisplayName != "" || d.Description != "" || d.GenAIUseCase != "" || d.ContextWindow != "" || len(d.ModelCapabilities) > 0 {
			details = &d
		}
	}

	// Both LLMInferenceService and ExternalModel share the gateway base URL on BBR
	// clusters. Prefer status.httpRouteHostnames[0]; fall back to status.endpoint
	// (already a base URL after controller reconcile) when hostnames are not set yet.
	var urlPtr *apis.URL
	if hostnames, _, _ := unstructured.NestedStringSlice(u.Object, "status", "httpRouteHostnames"); len(hostnames) > 0 {
		if parsed, err := url.Parse("https://" + hostnames[0]); err == nil {
			urlPtr = (*apis.URL)(parsed)
		}
	} else if endpoint != "" {
		normalizedEndpoint := endpoint
		if strings.HasPrefix(normalizedEndpoint, "//") {
			normalizedEndpoint = "https:" + normalizedEndpoint
		} else if !strings.Contains(normalizedEndpoint, "://") && !strings.HasPrefix(normalizedEndpoint, "/") {
			normalizedEndpoint = "https://" + normalizedEndpoint
		}

		parsed, err := url.Parse(normalizedEndpoint)
		if err == nil {
			if strings.EqualFold(parsed.Scheme, "http") {
				parsed.Scheme = "https"
			}
			parsed.Path = ""
			parsed.RawPath = ""
			parsed.RawQuery = ""
			parsed.ForceQuery = false
			parsed.Fragment = ""
			parsed.RawFragment = ""
			urlPtr = (*apis.URL)(parsed)
		}
	}

	created := int64(0)
	if t := u.GetCreationTimestamp(); !t.IsZero() {
		created = t.Unix()
	}

	namespace := u.GetNamespace()
	// OwnedBy includes both namespace and MaaSModelRef name for dashboard display
	ownedBy := namespace + "/" + name
	return &Model{
		Model: openai.Model{
			ID:      modelID,
			Object:  "model",
			Created: created,
			OwnedBy: ownedBy,
		},
		Kind:    kind,
		URL:     urlPtr,
		Ready:   readyStatus == metav1.ConditionTrue,
		Details: details,
	}
}
