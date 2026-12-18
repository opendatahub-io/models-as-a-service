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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
//+kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".status.endpoint"
//+kubebuilder:printcolumn:name="HTTPRoute",type="string",JSONPath=".status.httpRouteName"
//+kubebuilder:printcolumn:name="Gateway",type="string",JSONPath=".status.httpRouteGatewayName"
//+kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// MaaSModelRef is the Schema for the maasmodelrefs API
type MaaSModelRef struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MaaSModelSpec   `json:"spec"`
	Status MaaSModelStatus `json:"status,omitempty"`
}

// MaaSModelSpec defines the desired state of MaaSModelRef
type MaaSModelSpec struct {
	// ModelRef references the actual model endpoint
	ModelRef ModelReference `json:"modelRef"`
	// EndpointOverride, when set, overrides the endpoint URL that the controller
	// would otherwise discover from the backend (e.g. LLMInferenceService status
	// or Gateway/HTTPRoute).
	// +optional
	EndpointOverride string `json:"endpointOverride,omitempty"`
	// TenantRef is the name of the AITenant this model belongs to.
	// When omitted, the controller auto-resolves the tenant from the
	// HTTPRoute's gateway parentRef via reverse lookup against AITenants.
	// It can also be set as an explicit override — for example to pin a
	// model to a specific tenant regardless of gateway attachment.
	// Auto-resolution requires the model to be attached to exactly one
	// gateway: an ExternalModel attached to several gateways (e.g. one per
	// tenant) cannot be disambiguated and reconciliation fails until
	// TenantRef is set to select the tenant. Single-gateway models can
	// leave it unset and let the controller resolve the tenant.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	TenantRef string `json:"tenantRef,omitempty"`

	// Guardrails attaches reusable AIGuardrail policies at the model scope.
	// References resolve in the model's own namespace or the resolved tenant
	// target namespace; a namespace must not be specified on the reference.
	// Selections are additive with the tenant, tenant-config, and subscription
	// scopes and cannot remove checks contributed elsewhere.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Guardrails []GuardrailAttachment `json:"guardrails,omitempty"`

	// Capabilities declares the API protocols this model supports.
	// +optional
	Capabilities *ModelCapabilities `json:"capabilities,omitempty"`
}

// ModelCapabilities declares the API protocols a model supports.
type ModelCapabilities struct {
	// Responses selects how Responses requests reach this model.
	// Omission is equivalent to mode ChatCompletions.
	// +optional
	Responses *ResponsesCapability `json:"responses,omitempty"`
}

// ResponsesCapability selects the Responses backend adapter for a model.
type ResponsesCapability struct {
	// Mode selects the backend adapter. It does not enable Responses on a
	// tenant that has Responses disabled.
	// ChatCompletions: translate Responses requests to Chat Completions.
	// Native: forward native Responses requests to the backend.
	// Unsupported: reject Responses requests for this model.
	// +optional
	// +kubebuilder:default=ChatCompletions
	// +kubebuilder:validation:Enum=ChatCompletions;Native;Unsupported
	Mode string `json:"mode,omitempty"`
}

// ModelReference references a model endpoint in the same namespace.
// For kind=ExternalModel, the Name field references an ExternalModel CR in the same namespace.
type ModelReference struct {
	// Kind determines which backend handles this model reference.
	// LLMInferenceService: references a KServe LLMInferenceService.
	// ExternalModel: references an ExternalModel CR containing provider config.
	// +kubebuilder:validation:Enum=LLMInferenceService;ExternalModel
	Kind string `json:"kind"`

	// Name is the name of the model resource.
	// For LLMInferenceService, this is the InferenceService name.
	// For ExternalModel, this is the ExternalModel CR name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// MaaSModelStatus defines the observed state of MaaSModelRef.
//
// Phase semantics with governance:
//   - Pending: the model is not yet ready — either the backend is initializing
//     or no MaaSSubscription + MaaSAuthPolicy pairing has been found.
//   - Ready: the model backend is healthy AND at least one governance pairing
//     (MaaSSubscription + MaaSAuthPolicy) exists, whatever the parents' phase.
//   - Unhealthy: the model is governed but has no usable endpoint. Either the
//     backend (routes, gateways, or inference service) has a runtime/health
//     failure and RuntimeReady is False, or the backend is healthy, RuntimeReady
//     stays True, and the Gateway's OpenShift Route lookup failed
//     (OpenShiftRouteLookupReady is False). GovernanceAttached remains True.
//   - Failed: a non-recoverable reconciliation error occurred.
//   - Invalid: the resource spec is missing or structurally invalid.
//
// Condition types:
//   - Ready: overall readiness (True only when both governance and runtime are healthy).
//   - GovernanceAttached: whether the model is covered by at least one
//     MaaSSubscription + MaaSAuthPolicy pairing in its tenant, whatever the
//     parents' phase. A parent being deleted doesn't pair, and the model's
//     AITenant must exist and not be in deletion. No admin CR names, namespaces,
//     or UIDs appear in any status field.
//   - RuntimeReady: whether the model backend is healthy and serving, independent
//     of governance state.
//   - OpenShiftRouteLookupReady: whether the controller can currently resolve the
//     Gateway's OpenShift Route endpoint.
//   - ModelIdentityUnique: whether this model's ResolvedModelAlias collides with
//     another MaaSModelRef in the same namespace resolving to the same tenant.
//     False on a collision — body-based routing cannot disambiguate two
//     MaaSModelRefs with the same resolved alias, so requests may be routed to
//     the wrong backend/subscription. ModelRefs resolving to different tenants
//     are the per-tenant modelRefs serving one shared model and are not
//     conflicts. Informational only; does not affect Phase.
type MaaSModelStatus struct {
	// Phase represents the current phase of the model.
	// Pending = awaiting governance pairing or backend readiness.
	// Ready = governed and runtime-healthy.
	// Unhealthy = governed but the backend failed or the OpenShift Route lookup failed.
	// Failed = reconciliation error.
	// Invalid = bad spec.
	// +kubebuilder:validation:Enum=Pending;Ready;Unhealthy;Failed;Invalid
	Phase string `json:"phase,omitempty"`

	// Endpoint is the endpoint URL for the model
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// HTTPRouteName is the name of the HTTPRoute associated with this model
	// +optional
	HTTPRouteName string `json:"httpRouteName,omitempty"`

	// HTTPRouteNamespace is the namespace of the HTTPRoute associated with this model
	// +optional
	HTTPRouteNamespace string `json:"httpRouteNamespace,omitempty"`

	// HTTPRouteGatewayName is the name of the Gateway that the HTTPRoute references
	// +optional
	HTTPRouteGatewayName string `json:"httpRouteGatewayName,omitempty"`

	// HTTPRouteGatewayNamespace is the namespace of the Gateway that the HTTPRoute references
	// +optional
	HTTPRouteGatewayNamespace string `json:"httpRouteGatewayNamespace,omitempty"`

	// HTTPRouteHostnames are the hostnames configured on the HTTPRoute
	// +optional
	HTTPRouteHostnames []string `json:"httpRouteHostnames,omitempty"`

	// ResolvedTenantRef is the name of the AITenant this model was resolved to.
	// Set from spec.tenantRef when provided explicitly, or auto-resolved from
	// the HTTPRoute's gateway parentRef via reverse lookup against AITenants.
	// +optional
	ResolvedTenantRef string `json:"resolvedTenantRef,omitempty"`

	// ResolvedModelAlias is the model identity used in body-based routing headers.
	// For LLMInferenceService: publishers/{namespace}/models/{spec.model.name}.
	// For ExternalModel: the client-facing model name — the ExternalModel's
	// spec.modelName when set, otherwise the ExternalModel CR name — which is
	// also the name segment of the gateway path /{namespace}/{name}. The
	// maas-api uses this for reverse-lookup when matching subscription model refs.
	// +optional
	ResolvedModelAlias string `json:"resolvedModelAlias,omitempty"`

	// Conditions represent the latest available observations of the model's state.
	// Condition types include:
	//   - Ready: overall readiness (governance + runtime).
	//   - GovernanceAttached: a MaaSSubscription + MaaSAuthPolicy pairing in the
	//     model's tenant exists, whatever the parents' phase.
	//   - RuntimeReady: backend is healthy and serving.
	//   - OpenShiftRouteLookupReady: whether the controller can currently resolve
	//     the Gateway's OpenShift Route endpoint.
	//   - ModelIdentityUnique: no other MaaSModelRef in this namespace resolves to the
	//     same model alias and the same tenant (see MaaSModelStatus doc for details).
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true

// MaaSModelRefList contains a list of MaaSModelRef
type MaaSModelRefList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MaaSModelRef `json:"items"`
}

func init() {
	register(&MaaSModelRef{}, &MaaSModelRefList{})
}
