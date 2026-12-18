package models

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/openai/openai-go/v2"
	"knative.dev/pkg/apis"
)

// Details contains additional metadata from LLMInferenceService annotations.
type Details struct {
	GenAIUseCase            string   `json:"genaiUseCase,omitempty"`
	Description             string   `json:"description,omitempty"`
	DisplayName             string   `json:"displayName,omitempty"`
	ContextWindow           string   `json:"contextWindow,omitempty"`
	ModelCapabilities       []string `json:"modelCapabilities,omitempty"`
	SupportedRateLimitTypes []string `json:"supportedRateLimitTypes,omitempty"`
}

// supportsTokenAccounting reports whether a single capability can be governed
// by token-based quotas. Everything not listed here is request-only: the
// conservative default, so an unrecognised or future capability is never
// advertised as token-capable on the strength of a guess.
//
// Reranking resolves to request-only through that default, which is the intended
// result for the first use case: rerank endpoints are governed by request counts
// until reliable end-to-end token accounting is established. Both the canonical
// value "reranking" (odh-dashboard shared registry; added by RHAI-91065) and the
// shorter "rerank" land there, and tests pin both so the behaviour cannot drift.
//
// The canonical registry defines "text-generation" (the default capability),
// "embedding" (singular), "vision" and "audio-transcription". This function
// recognizes both canonical and common aliases to support token accounting where
// applicable: "text-generation" and both "embedding"/"embeddings" can account tokens.
// "rerank" and other request-only capabilities always return false, ensuring
// multi-capability models preserve safe intersection semantics.
func supportsTokenAccounting(capability string) bool {
	switch capability {
	case "chat-completions", "embeddings", "embedding", "text-generation":
		return true
	default:
		return false
	}
}

// GetSupportedRateLimitTypes derives the quota mechanisms a model can be
// governed by, from its opendatahub.io/model-capabilities annotation.
//
// Semantics are an INTERSECTION over the declared capabilities: a mechanism is
// advertised only if every capability the model declares can support it. For a
// multi-capability model this is the safe direction -- a chat+rerank model
// advertises ["request"] only, because its rerank path cannot account tokens
// even though its chat path can. Advertising the union would over-promise on
// the weaker path, and `supportedRateLimitTypes` describes what the endpoint can
// *enforce*, not what the model can do.
//
// The result is therefore independent of the order capabilities appear in the
// annotation: the computation is a logical AND over a set.
//
//   - ["chat-completions"]          → ["token", "request"]
//   - ["embeddings"] or ["embedding"] → ["token", "request"]
//   - ["text-generation"]           → ["token", "request"]
//   - ["rerank"]                    → ["request"]
//   - ["chat-completions","rerank"] → ["request"]  (intersection; order-independent)
//   - []  / unrecognised            → ["request"]  (documented default)
//
// "request" is supported by every capability, so the result is never empty --
// an empty list would mean "no advertised quota mechanism", which is a
// different and stronger statement than this function should ever make.
func GetSupportedRateLimitTypes(capabilities []string) []string {
	token := len(capabilities) > 0
	for _, capability := range capabilities {
		if !supportsTokenAccounting(capability) {
			token = false
			break
		}
	}

	if token {
		return []string{"token", "request"}
	}
	return []string{"request"}
}

// SubscriptionInfo contains metadata about which subscription provides access to a model.
type SubscriptionInfo struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
}

// Model extends openai.Model with additional fields.
//
// The ID field contains the canonical model identifier, which is used for metrics,
// billing, and API responses. When a model server returns multiple model names
// (e.g., vLLM served model names), the first discovered model becomes the canonical ID.
// Alternative model names are stored in the Aliases field.
type Model struct {
	openai.Model `json:",inline"`

	// Kind is the model reference kind (e.g. "llmisvc" from MaaSModelRef spec.modelRef.kind).
	// Used when validating access; default is "llmisvc" if unset.
	Kind          string             `json:"kind,omitempty"`
	URL           *apis.URL          `json:"url,omitempty"`
	Ready         bool               `json:"ready"`
	Details       *Details           `json:"modelDetails,omitempty"`
	Aliases       []string           `json:"aliases,omitempty"`
	Subscriptions []SubscriptionInfo `json:"subscriptions,omitempty"` // Subscriptions providing access to this model
}

// UnmarshalJSON implements custom JSON unmarshalling to work around openai.Model's
// custom unmarshalling that captures all unknown fields.
func (m *Model) UnmarshalJSON(data []byte) error {
	if err := m.Model.UnmarshalJSON(data); err != nil {
		return err
	}

	return m.extractFieldsFromExtraFields()
}

// extractFieldsFromExtraFields uses reflection to automatically populate all
// additional fields (beyond openai.Model) from the ExtraFields map.
func (m *Model) extractFieldsFromExtraFields() error {
	modelValue := reflect.ValueOf(m).Elem()
	modelType := modelValue.Type()

	for i := range modelType.NumField() {
		field := modelType.Field(i)
		fieldValue := modelValue.Field(i)

		// Skip the embedded openai.Model field and unexported fields
		if field.Name == "Model" || !fieldValue.CanSet() {
			continue
		}

		jsonTag := field.Tag.Get("json")
		if jsonTag == "" || jsonTag == "-" {
			continue
		}

		jsonFieldName := strings.Split(jsonTag, ",")[0]
		if jsonFieldName == "" {
			jsonFieldName = strings.ToLower(field.Name)
		}

		if extraField, exists := m.JSON.ExtraFields[jsonFieldName]; exists {
			if err := m.setFieldFromExtraField(fieldValue, field.Type, extraField); err != nil {
				return fmt.Errorf("failed setting %s: %w", jsonFieldName, err)
			}
		}
	}

	return nil
}

func (m *Model) setFieldFromExtraField(fieldValue reflect.Value, fieldType reflect.Type, extraField any) error {
	rawValue := ""
	if rf, ok := extraField.(interface{ Raw() string }); ok {
		rawValue = rf.Raw()
	}

	newValue := reflect.New(fieldType)
	if err := json.Unmarshal([]byte(rawValue), newValue.Interface()); err != nil {
		return err
	}
	fieldValue.Set(newValue.Elem())

	return nil
}
