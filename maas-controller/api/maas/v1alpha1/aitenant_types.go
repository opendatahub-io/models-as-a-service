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

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// AITenantKind is the API kind for tenant bootstrap.
	AITenantKind = "AITenant"

	// AITenantConditionReady indicates whether the tenant bootstrap resources are reconciled.1
	AITenantConditionReady = "Ready"

	// AITenantConditionGatewayClaimed reports whether this tenant holds the
	// exclusive claim on the Gateway in status.gatewayRef. It is False only when
	// another tenant holds the claim, and Unknown when the last pass did not
	// settle it. Treat a missing or stale observation as Unknown. Ready and
	// phase do not depend on it. Reason identifiers (Claimed,
	// ClaimedByAnotherTenant, ClaimPending, GetFailed, Unknown) are stable.
	AITenantConditionGatewayClaimed = "GatewayClaimed"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=ait
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.dataPlane) || oldSelf.status.dataPlane.mode != 'Praxis' || (has(self.status) && has(self.status.dataPlane) && self.status.dataPlane.mode == 'Praxis')",message="Praxis is final",fieldPath=".status.dataPlane.mode",reason="FieldValueForbidden"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 41",message="AITenant name must be at most 41 characters (required for per-tenant resource naming with 63-character Kubernetes limit)"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="AITenant name must be a valid DNS-1123 label (lowercase alphanumeric and hyphens, starting and ending with alphanumeric)"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`,description="Ready"
// +kubebuilder:printcolumn:name="Tenant Namespace",type=string,JSONPath=`.status.tenantNamespace`,description="Tenant namespace"
// +kubebuilder:printcolumn:name="Gateway",type=string,JSONPath=`.status.gatewayRef.name`,description="Gateway name"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AITenant bootstraps one tenant slice: a tenant namespace, an existing
// network-admin-provisioned Gateway reference, the MaaS tenant config object,
// and tenant-admin Roles.
//
// Payload processing defaults to praxis (ai-gateway-controller). Opt into
// maas-controller legacy IPP via MaasTenantConfig annotation
// maas.opendatahub.io/payload-processing-type=ipp.
//
// The AITenant name is used as a suffix for per-tenant maas-api resources
// (e.g., "maas-api-{tenant-name}"). To fit within the Kubernetes 63-character
// resource name limit while using the longest base name ("maas-api-auth-policy" = 21 chars),
// AITenant names are restricted to 41 characters maximum (21 + 1 separator + 41 = 63).
type AITenant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AITenantSpec   `json:"spec,omitempty"`
	Status AITenantStatus `json:"status,omitempty"`
}

// AITenantSpec defines the tenant bootstrap contract.
type AITenantSpec struct {
	// Gateway references the network-admin-provisioned Gateway API Gateway for this tenant.
	// +kubebuilder:validation:Optional
	Gateway *AITenantGatewayRef `json:"gateway,omitempty"`

	// OIDC contains non-MaaS-specific OIDC settings for this AI Gateway tenant.
	// AITenant is the source of truth for this derived platform context; the
	// bridge Tenant config object owns MaaS-specific user config only.
	// +kubebuilder:validation:Optional
	OIDC *TenantExternalOIDCConfig `json:"oidc,omitempty"`

	// RBAC is retained only for compatibility with existing AITenant manifests.
	// The controller ignores this field and does not create RoleBindings from it.
	//
	// Deprecated: create standard Kubernetes RoleBindings that reference the
	// controller-created tenant-admin Roles instead.
	// +kubebuilder:validation:Optional
	RBAC *AITenantRBACConfig `json:"rbac,omitempty"`

	// Guardrails attaches reusable AIGuardrail policies as the platform-admin
	// baseline for this tenant. The referenced policies resolve in the accepted
	// tenant target namespace (status.tenantNamespace) and apply to every
	// authorized request; lower scopes add to this baseline and cannot remove it.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Guardrails []GuardrailAttachment `json:"guardrails,omitempty"`

	// ConsumerPortal controls the consumer portal auth proxy for this tenant.
	// ai-gateway-controller reads spec.consumerPortal.enabled to decide whether
	// to deploy the consumer portal auth proxy, routes and AuthPolicies. When
	// this field is unset the portal is enabled.
	// +kubebuilder:validation:Optional
	ConsumerPortal *AITenantConsumerPortalConfig `json:"consumerPortal,omitempty"`
}

// AITenantConsumerPortalConfig toggles the consumer portal for this tenant.
type AITenantConsumerPortalConfig struct {
	// Enabled controls whether ai-gateway-controller deploys the consumer
	// portal auth proxy, routes and AuthPolicies for this tenant. Unset
	// defaults to enabled, matching the ai-gateway-controller reconciler.
	// +kubebuilder:validation:Optional
	Enabled *bool `json:"enabled,omitempty"`
}

// AITenantGatewayRef references the existing Gateway API Gateway for this tenant.
type AITenantGatewayRef struct {
	// Name is the Gateway name. If omitted, the AITenant name is used. The
	// namespace comes from controller configuration and is reported in status.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?)?$`
	Name string `json:"name,omitempty"`
}

// AITenantRBACConfig is the deprecated compatibility schema for tenant-admin subjects.
//
// Deprecated: this field is ignored; create Kubernetes RoleBindings directly.
type AITenantRBACConfig struct {
	// Admins are ignored by the controller and retained only for schema compatibility.
	//
	// Deprecated: create Kubernetes RoleBindings directly.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=128
	Admins []AITenantRBACSubject `json:"admins,omitempty"`
}

// AITenantRBACSubject mirrors RBAC Subject for the deprecated spec.rbac schema.
//
// Deprecated: this field is ignored; create Kubernetes RoleBindings directly.
type AITenantRBACSubject struct {
	// Kind is the RBAC subject kind.
	// +kubebuilder:validation:Enum=User;Group;ServiceAccount
	Kind string `json:"kind"`

	// Name is the subject name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Namespace is required only for ServiceAccount subjects.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`
}

// AITenantConditionOIDCReady reports whether the AITenant's external OIDC
// issuer is usable: client config complete, discovery reachable and trusted,
// issuer match, and JWKS keys available. It is independent of the Ready
// condition and the phase: API-key access keeps working during an OIDC
// outage. Reason identifiers (Available, ClientConfigIncomplete,
// IssuerUnreachable, TLSUntrusted, DiscoveryFailed, IssuerMismatch,
// JWKSUnavailable) are a stable API contract; they live in
// pkg/oidcprobe. This condition is owned by maas-controller until AITenant
// moves to AIGC (ai-gateway-controller).
const AITenantConditionOIDCReady = "OIDCReady"

// AITenantStatus defines the observed tenant bootstrap state.
type AITenantStatus struct {
	// Phase is a high-level lifecycle phase for the tenant bootstrap.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Enum=Pending;Active;Failed;Terminating
	Phase string `json:"phase,omitempty"`

	// TenantNamespace is the reconciled tenant namespace.
	// +kubebuilder:validation:Optional
	TenantNamespace string `json:"tenantNamespace,omitempty"`

	// GatewayRef is the Gateway this tenant asks for. It may not exist, or
	// another tenant may hold it. Check the GatewayClaimed condition.
	// +kubebuilder:validation:Optional
	GatewayRef TenantGatewayRef `json:"gatewayRef,omitempty"`

	// Conditions represent the latest available observations.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ConsumerPortal reports where this tenant's consumer portal is served and
	// how users sign in to it, so the dashboard and other components can link
	// to it without guessing the Gateway host. ai-gateway-controller writes it
	// once the portal routes are ready and clears it when the portal is torn
	// down; maas-controller never sets it and preserves it on status updates.
	// +optional
	ConsumerPortal *AITenantConsumerPortalStatus `json:"consumerPortal,omitempty"`

	// DataPlane records which data plane routes the tenant's inference requests.
	// It is reserved for ai-gateway-controller; maas-controller never sets it and
	// preserves it on status updates. An absent object is unknown, not a mode:
	// none was reported yet, or the status was lost. It is no reason to detach a
	// route or to restore a detached one.
	// +optional
	DataPlane *AITenantDataPlaneStatus `json:"dataPlane,omitempty"`
}

// AITenantConsumerPortalStatus is the observed consumer portal endpoint. It is
// data only: the portal's readiness is reported by the ConsumerPortalProxyReady
// condition, which ai-gateway-controller also owns. Both fields are required
// when the object is present; an absent object means the portal is not served.
type AITenantConsumerPortalStatus struct {
	// URL is the public consumer portal URL, for example
	// https://maas.apps.example.com/maas-portal/.
	// +required
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://\S+$`
	URL string `json:"url"`

	// AuthMode is how portal users sign in: OIDC (the tenant's spec.oidc
	// provider) or OpenShift (the cluster OAuth server, used when the tenant
	// has no spec.oidc).
	// +required
	// +kubebuilder:validation:Enum=OIDC;OpenShift
	AuthMode string `json:"authMode"`
}

// AITenantDataPlaneMode names the data plane that routes a tenant's inference
// requests.
// +kubebuilder:validation:Enum=EnvoyExtProc;Praxis
type AITenantDataPlaneMode string

const (
	// AITenantDataPlaneModeEnvoyExtProc is the mode of a tenant that is not
	// delegated to standalone Praxis. The Gateway's Envoy routes each request
	// through the HTTPRoute of its model and calls external processors for the
	// payload, either praxis-extproc or the legacy payload processor. Route
	// owners manage their inference routes on the Gateway.
	//
	// It is informational. It does not confirm that an upgrade to standalone
	// Praxis has not started, and is no reason to attach a route again that was
	// detached for AITenantDataPlaneModePraxis.
	//
	// It has to be written. A schema default would also report it for a
	// delegated tenant whose status was lost.
	AITenantDataPlaneModeEnvoyExtProc AITenantDataPlaneMode = "EnvoyExtProc"

	// AITenantDataPlaneModePraxis delegates routing to standalone Praxis. Route
	// owners detach their managed inference routes from the Gateway on this value.
	// Gateway replicas can still be serving those routes while it is set. It is
	// final: the API server rejects a status that changes or removes it.
	AITenantDataPlaneModePraxis AITenantDataPlaneMode = "Praxis"
)

// AITenantDataPlaneStatus is a routing decision and what it was made for. The
// decision holds only while observedGeneration and observedGateway match the
// live tenant and Gateway, and GatewayClaimed is True for that generation.
type AITenantDataPlaneStatus struct {
	// Mode is the data plane that routes inference requests.
	// +required
	Mode AITenantDataPlaneMode `json:"mode"`

	// ObservedGeneration is the AITenant generation the mode was decided for. It
	// does not cover the rest of the status, which maas-controller writes
	// independently.
	// +required
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration"`

	// ObservedGateway is the tenant Gateway the mode was decided for, not the
	// address of the data plane. The generation does not show every change: the
	// Gateway namespace is controller configuration, and replacing a Gateway does
	// not change the AITenant.
	// +required
	ObservedGateway AITenantObservedGateway `json:"observedGateway"`
}

// AITenantObservedGateway identifies one Gateway object.
type AITenantObservedGateway struct {
	// Namespace of the Gateway.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`

	// Name of the Gateway.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// UID of the Gateway. A Gateway recreated under the same name can have other
	// listeners, and the mode was not decided for it. Only the UID shows that:
	// GatewayClaimed goes by namespace and name, and Praxis cannot be withdrawn.
	// Editing a Gateway does not change its UID.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	UID string `json:"uid"`
}

// +kubebuilder:object:root=true

// AITenantList contains a list of AITenant.
type AITenantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AITenant `json:"items"`
}

func init() {
	register(&AITenant{}, &AITenantList{})
}
