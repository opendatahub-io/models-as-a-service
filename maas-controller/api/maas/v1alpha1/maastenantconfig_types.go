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

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

const (
	// MaasTenantConfigKind is the API kind for MaaS-specific tenant configuration.
	MaasTenantConfigKind = "MaasTenantConfig"
	// MaasTenantConfigInstanceName is the singleton resource name enforced by the API.
	MaasTenantConfigInstanceName = "default-tenant"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'default-tenant'",message="MaasTenantConfig name must be default-tenant"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`,description="Ready"
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`,description="Reason"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="InfraNamespace",type=string,JSONPath=`.status.infraNamespace`,priority=1

// MaasTenantConfig is the namespace-scoped singleton for MaaS-specific tenant settings.
// Platform context such as Gateway and OIDC belongs to AITenant; this object only
// owns MaaS runtime configuration such as API key policy and telemetry settings.
type MaasTenantConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MaasTenantConfigSpec   `json:"spec,omitempty"`
	Status MaasTenantConfigStatus `json:"status,omitempty"`
}

// MaasTenantConfigSpec defines MaaS-owned tenant configuration.
type MaasTenantConfigSpec struct {
	// APITranslation authorizes the API translation capabilities supported by
	// the selected Praxis dataplane. Omission is equivalent to disabled for
	// new tenants; the pointer preserves an explicit operator choice during
	// IPP migration.
	// +optional
	APITranslation *TenantAPITranslationConfig `json:"apiTranslation,omitempty"`

	// APIKeys contains configuration for API key management.
	// +kubebuilder:validation:Optional
	APIKeys *TenantAPIKeysConfig `json:"apiKeys,omitempty"`

	// Telemetry contains configuration for telemetry and metrics collection.
	// +kubebuilder:validation:Optional
	Telemetry *TenantTelemetryConfig `json:"telemetry,omitempty"`

	// MaasAPI defines scaling and resource configuration for maas-api pods.
	// +kubebuilder:validation:Optional
	MaasAPI *TenantMaasAPIConfig `json:"maasApi,omitempty"`

	// PayloadProcessing defines scaling configuration for payload-processing (IPP) pods.
	// +kubebuilder:validation:Optional
	PayloadProcessing *TenantPayloadProcessingConfig `json:"payloadProcessing,omitempty"`

	// PayloadPreProcessing defines scaling configuration for payload-pre-processing (IPP) pods.
	// +kubebuilder:validation:Optional
	PayloadPreProcessing *TenantPayloadProcessingConfig `json:"payloadPreProcessing,omitempty"`

	// Guardrails attaches reusable AIGuardrail policies at the MaaS tenant-config
	// scope. References resolve in this object's namespace (the tenant target
	// namespace); a namespace must not be specified on the reference. Selections
	// are additive with the AITenant baseline and lower scopes and cannot remove
	// checks contributed elsewhere.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Guardrails []GuardrailAttachment `json:"guardrails,omitempty"`

	// Batch contains settings for the Batch API paths, /v1/batches and /v1/files,
	// that batch-gateway serves through the tenant Gateway.
	// +optional
	Batch *TenantBatchConfig `json:"batch,omitempty"`

	// Responses selects the Responses tools available to this tenant. It has
	// no effect unless AITenant.spec.responses.enabled is true.
	// +optional
	Responses *TenantResponsesConfig `json:"responses,omitempty"`
}

// TenantResponsesConfig selects the Responses tools available to this tenant.
type TenantResponsesConfig struct {
	// WebSearch enables the hosted web_search tool. Omission rejects requests
	// that select it.
	// +optional
	WebSearch *TenantWebSearchConfig `json:"webSearch,omitempty"`
}

// TenantWebSearchConfig configures the web search provider for this tenant.
type TenantWebSearchConfig struct {
	// Provider is the search backend.
	// +kubebuilder:validation:Enum=Brave;Tavily;You
	Provider string `json:"provider"`

	// CredentialSecretRef names the Secret in this namespace that holds the
	// provider API key.
	CredentialSecretRef SecretKeyReference `json:"credentialSecretRef"`
}

// SecretKeyReference selects a key of a Secret in the referencing object's namespace.
type SecretKeyReference struct {
	// Name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`

	// Key in the Secret's data.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key"`
}

// TenantBatchConfig defines settings for the Batch API paths on the tenant Gateway.
type TenantBatchConfig struct {
	// CreationRateLimit is how many batch jobs and files one user may create within
	// a time window. POST /v1/batches and POST /v1/files count against the same
	// limit; listing, polling, downloads and cancellation are not counted. A request
	// over the limit gets 429. Defaults to 20 per minute when omitted.
	// +optional
	CreationRateLimit *BatchCreationRateLimit `json:"creationRateLimit,omitempty"`
}

// BatchCreationRateLimit defines a per-user request rate limit on batch job and
// file creation.
type BatchCreationRateLimit struct {
	// Limit is the number of creation requests one user may send within the window.
	// Must be between 1 and 1,000,000.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000000
	Limit int32 `json:"limit"`

	// Window is the time window of the limit (e.g., "1m", "1h", "24h").
	// Allowed units: s (seconds), m (minutes), h (hours). Days (d) are not
	// supported; use hours instead (e.g., "24h" for one day).
	// The numeric part must be between 1 and 9999.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=5
	// +kubebuilder:validation:Pattern=`^[1-9]\d{0,3}(s|m|h)$`
	Window string `json:"window"`
}

// TenantAPITranslationConfig controls whether supported API translation is
// permitted for this tenant. Enabled is a pointer so migration can distinguish
// an omitted setting from an explicit false or true value.
type TenantAPITranslationConfig struct {
	// Enabled permits only translation directions supported by the installed
	// Praxis controller and ExtProc image. Omitted and false both disable
	// translation for new tenants.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// MaasTenantConfigStatus defines the observed state of MaasTenantConfig.
type MaasTenantConfigStatus struct {
	// Phase is a high-level lifecycle phase for the platform reconcile.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Enum=Pending;Active;Degraded;Failed
	Phase string `json:"phase,omitempty"`

	// InfraNamespace is the infrastructure namespace where maas-api and the
	// maas-db-config secret are deployed for this tenant.
	// When credential rotation is needed, update the maas-db-config secret
	// in this namespace.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	InfraNamespace string `json:"infraNamespace,omitempty"`

	// Conditions represent the latest available observations.
	// Types mirror ODH modelsasservice / maas-controller status for DSC aggregation: Ready,
	// DependenciesAvailable, MaaSPrerequisitesAvailable, DeploymentsAvailable, Degraded.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true

// MaasTenantConfigList contains a list of MaasTenantConfig.
type MaasTenantConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MaasTenantConfig `json:"items"`
}

func init() {
	register(&MaasTenantConfig{}, &MaasTenantConfigList{})
}
