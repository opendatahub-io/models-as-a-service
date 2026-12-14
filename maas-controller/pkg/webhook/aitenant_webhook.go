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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// AITenantValidator validates AITenant resources.
// +kubebuilder:webhook:path=/validate-maas-opendatahub-io-v1alpha1-aitenant,mutating=false,failurePolicy=fail,sideEffects=None,groups=maas.opendatahub.io,resources=aitenants,verbs=create;update,versions=v1alpha1,name=vaitenant.kb.io,admissionReviewVersions=v1
type AITenantValidator struct {
	Client            client.Reader
	AITenantNamespace string
	GatewayNamespace  string
}

// SetupWebhookWithManager registers the webhook with the manager.
func (v *AITenantValidator) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &maasv1alpha1.AITenant{}).
		WithValidator(v).
		Complete()
}

// ValidateCreate validates AITenant on creation.
func (v *AITenantValidator) ValidateCreate(ctx context.Context, aitenant *maasv1alpha1.AITenant) (admission.Warnings, error) {
	if v == nil {
		return nil, errors.New("webhook validator not configured")
	}
	if v.Client == nil {
		return nil, errors.New("webhook client not configured")
	}
	if v.AITenantNamespace == "" {
		return nil, errors.New("AITenant infrastructure namespace is not configured")
	}
	if v.GatewayNamespace == "" {
		return nil, errors.New("gateway namespace is not configured")
	}
	if aitenant.Namespace != v.AITenantNamespace {
		return nil, fmt.Errorf(
			"AITenant %s/%s must be created in the configured AITenant infrastructure namespace %q",
			aitenant.Namespace, aitenant.Name, v.AITenantNamespace,
		)
	}

	// Check for Gateway conflicts with existing AITenants
	if err := v.validateGatewayUniqueness(ctx, aitenant, nil); err != nil {
		return nil, err
	}

	return nil, nil
}

// ValidateUpdate validates AITenant on update.
func (v *AITenantValidator) ValidateUpdate(ctx context.Context, oldAITenant, newAITenant *maasv1alpha1.AITenant) (admission.Warnings, error) {
	if v == nil {
		return nil, errors.New("webhook validator not configured")
	}
	if v.Client == nil {
		return nil, errors.New("webhook client not configured")
	}
	if v.AITenantNamespace == "" {
		return nil, errors.New("AITenant infrastructure namespace is not configured")
	}
	if v.GatewayNamespace == "" {
		return nil, errors.New("gateway namespace is not configured")
	}

	// Always validate gateway uniqueness on UPDATE to catch legacy duplicates
	// (e.g., two AITenants sharing a gateway from pre-webhook data).
	// Even if the gateway reference hasn't changed, we want to reject updates
	// to AITenants that have duplicate gateway assignments.
	if err := v.validateGatewayUniqueness(ctx, newAITenant, oldAITenant); err != nil {
		return nil, err
	}

	return nil, nil
}

// ValidateDelete validates AITenant on deletion.
// No validation needed for deletion.
func (v *AITenantValidator) ValidateDelete(ctx context.Context, obj *maasv1alpha1.AITenant) (admission.Warnings, error) {
	_ = ctx
	_ = obj
	return nil, nil
}

// gatewayRefFor resolves the full gateway reference for an AITenant.
// This mirrors the logic in aitenant_controller.go to ensure consistent validation.
func (v *AITenantValidator) gatewayRefFor(aitenant *maasv1alpha1.AITenant) maasv1alpha1.TenantGatewayRef {
	ref := maasv1alpha1.TenantGatewayRef{
		Namespace: v.GatewayNamespace,
		Name:      aitenant.Name,
	}
	if aitenant.Spec.Gateway != nil && aitenant.Spec.Gateway.Name != "" {
		ref.Name = aitenant.Spec.Gateway.Name
	}
	return ref
}

// validateGatewayUniqueness checks that no other AITenant is using the same Gateway.
// The old object distinguishes a move from a create or an unchanged assignment.
func (v *AITenantValidator) validateGatewayUniqueness(ctx context.Context, aitenant *maasv1alpha1.AITenant, oldAITenant *maasv1alpha1.AITenant) error {
	targetGatewayRef := v.gatewayRefFor(aitenant)

	// List all AITenant CRs in the AITenant namespace (where AITenant CRs live, e.g., ai-tenants).
	var aitenantList maasv1alpha1.AITenantList
	if err := v.Client.List(ctx, &aitenantList, client.InNamespace(v.AITenantNamespace)); err != nil {
		return fmt.Errorf("failed to list AITenants: %w", err)
	}

	for _, existingTenant := range aitenantList.Items {
		// Skip self-comparison for updates
		if existingTenant.Name == aitenant.Name && existingTenant.Namespace == aitenant.Namespace {
			continue
		}

		existingGatewayRef := v.gatewayRefFor(&existingTenant)

		if existingGatewayRef.Namespace == targetGatewayRef.Namespace &&
			existingGatewayRef.Name == targetGatewayRef.Name {
			return fmt.Errorf(
				"gateway %s/%s is already in use by AITenant %s/%s; "+
					"each AITenant requires a dedicated Gateway for isolation; "+
					"please create a new Gateway for this tenant or specify a different gateway name in spec.gateway.name",
				targetGatewayRef.Namespace, targetGatewayRef.Name,
				existingTenant.Namespace, existingTenant.Name,
			)
		}
	}

	// Only a new assignment needs a claim check. A failed move must not block finalizer patches.
	if oldAITenant != nil && v.gatewayRefFor(oldAITenant) == targetGatewayRef {
		return nil
	}
	return v.validateGatewayClaim(ctx, targetGatewayRef, aitenant, oldAITenant)
}

// A tenant can still hold its previous Gateway while waiting for the new one.
// The controller's atomic claim remains authoritative for concurrent requests.
func (v *AITenantValidator) validateGatewayClaim(ctx context.Context, ref maasv1alpha1.TenantGatewayRef, tenant, old *maasv1alpha1.AITenant) error {
	key := client.ObjectKey{Namespace: v.AITenantNamespace, Name: tenantreconcile.GatewayClaimName(ref)}
	var claim corev1.ConfigMap
	if err := v.Client.Get(ctx, key, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get gateway claim %s: %w", key, err)
	}

	if claim.Data["gatewayNamespace"] != ref.Namespace || claim.Data["gatewayName"] != ref.Name {
		return fmt.Errorf("claim %s does not match gateway %s/%s", key, ref.Namespace, ref.Name)
	}

	// A new tenant may adopt a matching legacy claim, but it has no previous
	// identity with which to reclaim a controller-owned ConfigMap.
	name := claim.Annotations[tenantreconcile.AnnotationAITenantName]
	if owner := metav1.GetControllerOf(&claim); owner != nil {
		gv, err := schema.ParseGroupVersion(owner.APIVersion)
		if err != nil || gv.Group != maasv1alpha1.GroupVersion.Group || owner.Kind != "AITenant" {
			return fmt.Errorf("gateway %s/%s has an invalid claim owner on %s", ref.Namespace, ref.Name, key)
		}
		if old != nil && tenantreconcile.GatewayClaimOwnedBy(&claim, old) {
			return nil
		}
		name = owner.Name
	} else {
		if name == "" || claim.Annotations[tenantreconcile.AnnotationAITenantNamespace] != claim.Namespace {
			return fmt.Errorf("gateway %s/%s has an invalid legacy claim %s", ref.Namespace, ref.Name, key)
		}
		if tenantreconcile.GatewayClaimOwnedBy(&claim, tenant) {
			return nil
		}
	}
	return fmt.Errorf("gateway %s/%s is already claimed by AITenant %s/%s. Retry after it releases the Gateway",
		ref.Namespace, ref.Name, claim.Namespace, name)
}
