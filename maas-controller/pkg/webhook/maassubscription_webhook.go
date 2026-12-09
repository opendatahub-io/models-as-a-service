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

package webhook

import (
	"context"
	"errors"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// Rate-limit identity values. Keep in sync with
// maas-controller/pkg/controller/maas.RateLimitIdentity*.
const (
	rateLimitIdentityShort  = "short"
	rateLimitIdentityLegacy = "legacy"
)

// MaaSSubscriptionValidator validates MaaSSubscription resources.
// +kubebuilder:webhook:path=/validate-maas-opendatahub-io-v1alpha1-maassubscription,mutating=false,failurePolicy=fail,sideEffects=None,groups=maas.opendatahub.io,resources=maassubscriptions,verbs=create;update,versions=v1alpha1,name=vmaassubscription.kb.io,admissionReviewVersions=v1

type MaaSSubscriptionValidator struct {
	Client    client.Reader
	Validator *TenantNamespaceValidator
}

// SetupWebhookWithManager registers the webhook with the manager.
func (v *MaaSSubscriptionValidator) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &maasv1alpha1.MaaSSubscription{}).
		WithValidator(v).
		Complete()
}

// ValidateCreate validates MaaSSubscription on creation.
func (v *MaaSSubscriptionValidator) ValidateCreate(ctx context.Context, sub *maasv1alpha1.MaaSSubscription) (admission.Warnings, error) {
	if v.Validator == nil {
		return nil, errors.New("webhook validator not configured")
	}

	allowed, message := v.Validator.ValidateNamespace(ctx, sub.Namespace)
	if !allowed {
		return nil, fmt.Errorf("%s", message)
	}

	if err := validateRateLimitIdentitySpec(sub); err != nil {
		return nil, err
	}
	if err := validateInferencePriorityClassSpec(sub); err != nil {
		return nil, err
	}

	if err := v.validateRequestRateLimits(ctx, sub); err != nil {
		return nil, err
	}

	return nil, nil
}

// ValidateUpdate validates MaaSSubscription on update.
// Namespace cannot be changed on update (Kubernetes enforces this).
// Rejects unknown spec.rateLimitIdentity values. Explicit short↔legacy remains
// allowed (documented quota-reset opt-in). Also rejects changes to a
// previously set organization.id association.
func (v *MaaSSubscriptionValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *maasv1alpha1.MaaSSubscription) (admission.Warnings, error) {
	if err := validateRateLimitIdentitySpec(newObj); err != nil {
		return nil, err
	}
	if err := validateInferencePriorityClassSpec(newObj); err != nil {
		return nil, err
	}

	oldOrganizationID := oldObj.Spec.OrganizationID()
	newOrganizationID := newObj.Spec.OrganizationID()
	if oldOrganizationID != "" && oldOrganizationID != newOrganizationID {
		return nil, errors.New("organization.id is immutable")
	}

	if err := v.validateRequestRateLimits(ctx, newObj); err != nil {
		return nil, err
	}

	return nil, nil
}

func validateRateLimitIdentitySpec(sub *maasv1alpha1.MaaSSubscription) error {
	if sub == nil {
		return nil
	}
	switch sub.Spec.RateLimitIdentity {
	case "", rateLimitIdentityShort, rateLimitIdentityLegacy:
		return nil
	default:
		return fmt.Errorf(
			"spec.rateLimitIdentity must be %q or %q (got %q)",
			rateLimitIdentityShort, rateLimitIdentityLegacy, sub.Spec.RateLimitIdentity,
		)
	}
}

func validateInferencePriorityClassSpec(sub *maasv1alpha1.MaaSSubscription) error {
	if sub == nil {
		return nil
	}
	switch sub.Spec.InferencePriorityClass {
	case "", maasv1alpha1.InferencePriorityClassCritical, maasv1alpha1.InferencePriorityClassSheddable:
		return nil
	default:
		return fmt.Errorf(
			"spec.inferencePriorityClass must be %q or %q (got %q)",
			maasv1alpha1.InferencePriorityClassCritical,
			maasv1alpha1.InferencePriorityClassSheddable,
			sub.Spec.InferencePriorityClass,
		)
	}
}

// ValidateDelete validates MaaSSubscription on deletion.
// No validation needed for deletion.
func (v *MaaSSubscriptionValidator) ValidateDelete(ctx context.Context, obj *maasv1alpha1.MaaSSubscription) (admission.Warnings, error) {
	// No validation needed for deletion
	return nil, nil
}

// validateRequestRateLimits validates request-count rate limit configurations.
// - Rejects unsupported rate limit types with clear error messages
// - Allows coexistence of token and request limits
// - Defers validation when model capabilities are unknown
// - Validates bounds (maxRequests > 0, windowSeconds > 0)
func (v *MaaSSubscriptionValidator) validateRequestRateLimits(ctx context.Context, sub *maasv1alpha1.MaaSSubscription) error {
	if sub == nil || sub.Spec.ModelRefs == nil {
		return nil
	}

	for i, ref := range sub.Spec.ModelRefs {
		if ref.RequestRateLimits == nil {
			continue // No request limits on this model ref
		}

		// Validate bounds
		for j, limit := range ref.RequestRateLimits {
			if limit.MaxRequests <= 0 {
				return fmt.Errorf(
					"spec.modelRefs[%d].requestRateLimits[%d]: maxRequests must be > 0, got: %d",
					i, j, limit.MaxRequests,
				)
			}
			if limit.WindowSeconds <= 0 {
				return fmt.Errorf(
					"spec.modelRefs[%d].requestRateLimits[%d]: windowSeconds must be > 0, got: %d",
					i, j, limit.WindowSeconds,
				)
			}
		}

		// Get model capabilities (defers validation if model not found or capability unknown)
		supportedTypes := v.getSupportedRateLimitTypes(ctx, ref.Name)
		if len(supportedTypes) == 0 {
			// Capability unknown - defer validation to controller
			// Controller will set RequestRateLimitEnforcementNotWired status condition if enforcement fails
			continue
		}

		// Validate that model supports request-count rate limiting
		if !contains(supportedTypes, "request") {
			return fmt.Errorf(
				"spec.modelRefs[%d] (%s): model does not support request-count rate limiting. Supported types: %v",
				i, ref.Name, supportedTypes,
			)
		}
	}

	return nil
}

// getSupportedRateLimitTypes returns the rate limit types supported by a model.
// Returns empty slice if capabilities unknown (deferred validation pattern).
// TODO: Implement capability discovery from model annotations or status.
// This will be completed after RHAI-138458 (capability discovery API).
func (v *MaaSSubscriptionValidator) getSupportedRateLimitTypes(ctx context.Context, modelName string) []string {
	// For now, return empty slice to defer validation to controller
	// When RHAI-138458 is implemented, this will query the model's capabilities
	return []string{}
}

// contains checks if a slice contains a value
func contains(slice []string, value string) bool {
	for _, item := range slice {
		if item == value {
			return true
		}
	}
	return false
}
