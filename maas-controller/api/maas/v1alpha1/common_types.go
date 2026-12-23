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

// Phase represents the lifecycle phase of a MaaS resource.
// +kubebuilder:validation:Enum=Pending;Active;Degraded;Failed;Invalid
type Phase string

// Phase constants for MaaS resources (MaaSSubscription, MaaSAuthPolicy, MaaSModelRef)
const (
	PhasePending  Phase = "Pending"
	PhaseActive   Phase = "Active"
	PhaseDegraded Phase = "Degraded"
	PhaseFailed   Phase = "Failed"
	PhaseInvalid  Phase = "Invalid"
)

// Condition types for MaaSModelRef status.conditions.
const (
	// ConditionGovernanceAttached indicates whether the model is covered by
	// at least one MaaSSubscription + MaaSAuthPolicy pairing in its tenant,
	// whatever the parents' phase. A parent being deleted doesn't pair, and the
	// model's AITenant must exist and not be in deletion.
	ConditionGovernanceAttached = "GovernanceAttached"

	// ConditionRuntimeReady indicates whether the model's backend
	// (routes, gateways, inference service) is healthy and serving.
	ConditionRuntimeReady = "RuntimeReady"

	// ConditionOpenShiftRouteLookupReady indicates whether the controller can
	// currently resolve the Gateway's OpenShift Route endpoint. True means a
	// secure, admitted Route was resolved; False means the lookup failed or no
	// compatible Route exists; Unknown means the lookup was not applicable or
	// has not been evaluated.
	ConditionOpenShiftRouteLookupReady = "OpenShiftRouteLookupReady"
)

// ReasonEnforcementUnconfirmed is the reason of an enforcement condition with status Unknown.
// The policy engine has not reported on the current generation of the policy, which has no time
// limit, or it has reported "not enforced yet" for less than two minutes. The controller also
// sets it while the claim on the Gateway changes hands, while several tenants request a Gateway
// that none of them has claimed, and while a deletion waits for the claim. It is not a
// ConditionReason: the per-item statuses do not accept it.
const ReasonEnforcementUnconfirmed = "EnforcementUnconfirmed"

// ConditionReason represents a machine-readable reason for a status condition.
// +kubebuilder:validation:Enum=Reconciled;ReconcileFailed;PartialFailure;Valid;NotFound;GetFailed;Accepted;AcceptedEnforced;NotAccepted;Enforced;NotEnforced;BackendNotReady;ConditionsNotFound;InvalidSpec;Unknown;NotApplicable;NoPairingFound;GovernancePaired;GovernanceGap;GovernanceParentMissing;GovernanceParentTerminating;GovernanceTenantMismatch;RuntimeHealthy;RuntimeHealthFailure
type ConditionReason string

// Reason constants for status conditions and per-item statuses.
// These follow Kubernetes conventions: CamelCase, past tense for completed actions.
const (
	// ReasonReconciled indicates successful reconciliation.
	ReasonReconciled ConditionReason = "Reconciled"

	// ReasonReconcileFailed indicates reconciliation failed.
	ReasonReconcileFailed ConditionReason = "ReconcileFailed"

	// ReasonPartialFailure indicates some items succeeded, others failed.
	ReasonPartialFailure ConditionReason = "PartialFailure"

	// ReasonValid indicates a referenced resource exists and is valid.
	ReasonValid ConditionReason = "Valid"

	// ReasonNotFound indicates a referenced resource was not found.
	ReasonNotFound ConditionReason = "NotFound"

	// ReasonGetFailed indicates a failure when fetching a resource.
	ReasonGetFailed ConditionReason = "GetFailed"

	// ReasonAccepted indicates the resource was accepted by the target system (e.g., Kuadrant).
	ReasonAccepted ConditionReason = "Accepted"

	// ReasonAcceptedEnforced indicates the policy is both accepted and enforced.
	ReasonAcceptedEnforced ConditionReason = "AcceptedEnforced"

	// ReasonNotAccepted indicates the resource was not accepted by the target system.
	ReasonNotAccepted ConditionReason = "NotAccepted"

	// ReasonEnforced indicates the policy is actively enforced.
	ReasonEnforced ConditionReason = "Enforced"

	// ReasonNotEnforced indicates the policy engine reports that the policy is not enforced.
	ReasonNotEnforced ConditionReason = "NotEnforced"

	// ReasonBackendNotReady indicates the backend service is not ready.
	ReasonBackendNotReady ConditionReason = "BackendNotReady"

	// ReasonConditionsNotFound indicates status conditions are not available.
	ReasonConditionsNotFound ConditionReason = "ConditionsNotFound"

	// ReasonInvalidSpec indicates the resource spec is missing or structurally invalid.
	ReasonInvalidSpec ConditionReason = "InvalidSpec"

	// ReasonUnknown indicates an unknown or unhandled state.
	ReasonUnknown ConditionReason = "Unknown"

	// ReasonNotApplicable indicates that a status evaluation does not apply
	// to the current mode or resource shape.
	ReasonNotApplicable ConditionReason = "NotApplicable"

	// ReasonNoPairingFound is no longer set on MaaSModelRef; the
	// GovernanceParent* and GovernanceTenantMismatch reasons replaced it. Kept so
	// the reason enum stays compatible.
	ReasonNoPairingFound ConditionReason = "NoPairingFound"

	// ReasonGovernancePaired indicates the model is covered by at least one
	// subscription + auth policy pairing.
	ReasonGovernancePaired ConditionReason = "GovernancePaired"

	// ReasonGovernanceGap is no longer set on MaaSModelRef; the
	// GovernanceParent* and GovernanceTenantMismatch reasons replaced it. Kept so
	// the reason enum stays compatible.
	ReasonGovernanceGap ConditionReason = "GovernanceGap"

	// ReasonGovernanceParentMissing indicates that no MaaSSubscription or no
	// MaaSAuthPolicy references the model, or that the model's AITenant doesn't
	// exist.
	ReasonGovernanceParentMissing ConditionReason = "GovernanceParentMissing"

	// ReasonGovernanceParentTerminating indicates that a governance parent is
	// terminating.
	ReasonGovernanceParentTerminating ConditionReason = "GovernanceParentTerminating"

	// ReasonGovernanceTenantMismatch indicates that governance parents exist but
	// do not match the model's tenant.
	ReasonGovernanceTenantMismatch ConditionReason = "GovernanceTenantMismatch"

	// ReasonRuntimeHealthy indicates the model backend is healthy and serving.
	ReasonRuntimeHealthy ConditionReason = "RuntimeHealthy"

	// ReasonRuntimeHealthFailure indicates the model backend has a health or
	// routing failure, distinct from a governance gap.
	ReasonRuntimeHealthFailure ConditionReason = "RuntimeHealthFailure"
)

// ResourceRefStatus is the common status for any referenced Kubernetes resource.
// Embedded by specific status types for type safety (follows metav1.Condition pattern).
type ResourceRefStatus struct {
	// Name of the referenced resource
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Namespace of the referenced resource
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// Ready indicates whether the resource is valid and healthy
	Ready bool `json:"ready"`
	// Reason is a machine-readable reason code
	// +optional
	Reason ConditionReason `json:"reason,omitempty"`
	// Message is a human-readable description of the status
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
}

// GuardrailRef references a reusable AIGuardrail policy by name.
//
// The policy always resolves in the accepted AITenant target namespace, so a
// namespace is intentionally not part of this reference (see the guardrails
// proposal, "scoped policy references"). AIGuardrail is owned by AI Gateway
// (aigateway.opendatahub.io); MaaS only records the attachment.
type GuardrailRef struct {
	// Name is the name of the AIGuardrail policy to attach.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// GuardrailAttachment attaches an AIGuardrail policy to a MaaS resource and
// selects which of the policy's checks apply.
//
// Attachments are additive across scopes (tenant, subscription): the effective
// set of checks is the union of every scope's selection, and one scope cannot
// remove checks contributed by another. Multiple entries referencing the same
// policy contribute a union of their selected checks.
type GuardrailAttachment struct {
	// Ref identifies the AIGuardrail policy to attach.
	Ref GuardrailRef `json:"ref"`

	// Checks selects check names from the referenced AIGuardrail's spec.checks.
	// An omitted or empty list selects every check in the policy, including
	// checks added to the policy later. A non-empty list selects only the named
	// checks. Names must be unique and must exist in the referenced policy.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Checks []string `json:"checks,omitempty"`
}
