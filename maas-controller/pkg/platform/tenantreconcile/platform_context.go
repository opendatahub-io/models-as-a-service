package tenantreconcile

import (
	"context"
	"errors"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

const (
	// AnnotationAITenantName identifies the AITenant that owns an AITenant-managed
	// namespace-local MaasTenantConfig/default-tenant object.
	AnnotationAITenantName = "maas.opendatahub.io/aitenant-name"

	// AnnotationAITenantNamespace identifies the namespace of the owning AITenant.
	AnnotationAITenantNamespace = "maas.opendatahub.io/aitenant-namespace"

	// AnnotationPayloadProcessingType selects the tenant payload-processing dataplane on
	// MaasTenantConfig. Default (absent or "praxis") skips legacy IPP reconciliation so
	// ai-gateway-controller owns payload processing. Set to "ipp" to opt back into
	// maas-controller legacy IPP.
	AnnotationPayloadProcessingType = "maas.opendatahub.io/payload-processing-type"

	// PayloadProcessingTypePraxis is the annotation value for the ai-gateway-controller
	// praxis dataplane (also the product default when the annotation is absent).
	PayloadProcessingTypePraxis = "praxis"

	// PayloadProcessingTypeIPP opts a tenant into maas-controller legacy IPP.
	PayloadProcessingTypeIPP = "ipp"

	tenantNamespacePrefix = "ai-tenant-"
)

// PlatformContext contains platform-derived tenant values used when rendering
// and reconciling tenant infrastructure. AITenant-managed tenants receive these
// values from AITenant; legacy tenants receive them from Tenant spec/defaults.
type PlatformContext struct {
	GatewayRef   maasv1alpha1.TenantGatewayRef
	ExternalOIDC *maasv1alpha1.TenantExternalOIDCConfig
	SkipIPP      bool
	Source       string
	// SubscriptionIdentityMode is the controller-wide default. An explicit
	// tenant API-keys configuration takes precedence over this value.
	SubscriptionIdentityMode string
}

// ErrAITenantGatewayNotReady reports that a tenant's gateway reference cannot
// be resolved from the tenant's own current state: the owning AITenant's
// status.gatewayRef is not populated yet, or the AITenant-managed tenant
// config is missing the labels/annotations that identify its owner. This is a
// tenant lifecycle state (onboarding or teardown), not an API failure.
var ErrAITenantGatewayNotReady = errors.New("tenant gateway reference is not ready")

// ResolvePlatformContext resolves gateway and OIDC values for a tenant config object.
//
// AITenant-managed configs use their owning AITenant as the source of platform
// context. Legacy/unmanaged Tenant objects preserve the previous behavior and
// use Tenant.spec values for migration compatibility.
func ResolvePlatformContext(ctx context.Context, c client.Reader, tenant client.Object, fallbackGatewayRef maasv1alpha1.TenantGatewayRef) (PlatformContext, error) {
	if tenant == nil {
		return PlatformContext{
			GatewayRef: fallbackGatewayRef,
			Source:     "default",
		}, nil
	}

	if isAITenantManagedTenantConfig(tenant) {
		return resolveAITenantPlatformContext(ctx, c, tenant)
	}

	if legacy, ok := tenant.(*maasv1alpha1.Tenant); ok {
		ref := legacy.Spec.GatewayRef
		switch {
		case ref.Name == "" && ref.Namespace == "":
			ref = fallbackGatewayRef
		case ref.Name == "" || ref.Namespace == "":
			return PlatformContext{}, fmt.Errorf("tenant %s/%s spec.gatewayRef must set both name and namespace", legacy.Namespace, legacy.Name)
		}

		return PlatformContext{
			GatewayRef:   ref,
			ExternalOIDC: legacy.Spec.ExternalOIDC.DeepCopy(),
			Source:       "legacy-tenant-spec",
		}, nil
	}

	return PlatformContext{
		GatewayRef: fallbackGatewayRef,
		Source:     "tenant-config",
	}, nil
}

func resolveAITenantPlatformContext(ctx context.Context, c client.Reader, tenant client.Object) (PlatformContext, error) {
	tenantName := tenant.GetLabels()[LabelTenantName]
	if tenantName == "" {
		return PlatformContext{}, fmt.Errorf("AITenant-managed tenant config %s/%s is missing %s: %w", tenant.GetNamespace(), tenant.GetName(), LabelTenantName, ErrAITenantGatewayNotReady)
	}

	aitenantName := annotationValue(tenant, AnnotationAITenantName)
	if aitenantName == "" {
		return PlatformContext{}, fmt.Errorf("AITenant-managed tenant config %s/%s is missing %s: %w", tenant.GetNamespace(), tenant.GetName(), AnnotationAITenantName, ErrAITenantGatewayNotReady)
	}
	aitenantNamespace := annotationValue(tenant, AnnotationAITenantNamespace)
	if aitenantNamespace == "" {
		return PlatformContext{}, fmt.Errorf("AITenant-managed tenant config %s/%s is missing %s: %w", tenant.GetNamespace(), tenant.GetName(), AnnotationAITenantNamespace, ErrAITenantGatewayNotReady)
	}

	var aitenant maasv1alpha1.AITenant
	key := client.ObjectKey{Name: aitenantName, Namespace: aitenantNamespace}
	if err := c.Get(ctx, key, &aitenant); err != nil {
		return PlatformContext{}, fmt.Errorf("get owning AITenant %s/%s for tenant config %s/%s: %w", key.Namespace, key.Name, tenant.GetNamespace(), tenant.GetName(), err)
	}

	ref := aitenant.Status.GatewayRef
	if ref.Name == "" || ref.Namespace == "" {
		return PlatformContext{}, fmt.Errorf("AITenant %s/%s status.gatewayRef is not ready: %w", aitenant.Namespace, aitenant.Name, ErrAITenantGatewayNotReady)
	}

	return PlatformContext{
		GatewayRef:   ref,
		ExternalOIDC: aitenant.Spec.OIDC.DeepCopy(),
		SkipIPP:      resolveSkipIPP(tenant),
		Source:       "aitenant",
	}, nil
}

func resolveSkipIPP(tenant client.Object) bool {
	switch annotationValue(tenant, AnnotationPayloadProcessingType) {
	case PayloadProcessingTypeIPP:
		return false
	default:
		// Absent, "praxis", or any unrecognized value defaults to praxis.
		return true
	}
}

func isAITenantManagedTenantConfig(tenant client.Object) bool {
	labels := tenant.GetLabels()
	return labels != nil && labels[LabelManagedByAITenant] == "true"
}

// TenantUsesAITenantPlatformContext reports whether gateway/OIDC platform
// context should be read from the owning AITenant rather than legacy Tenant.spec.
func TenantUsesAITenantPlatformContext(tenant client.Object) bool {
	return isAITenantManagedTenantConfig(tenant)
}

// TenantNamespaceForAITenant returns the tenant admin namespace derived from an
// AITenant name and the configured default tenant namespace.
func TenantNamespaceForAITenant(name, defaultTenantNamespace string) string {
	if name == DefaultAITenantName || (defaultTenantNamespace != "" && name == defaultTenantNamespace) {
		if defaultTenantNamespace != "" {
			return defaultTenantNamespace
		}
		return DefaultAITenantName
	}
	return tenantNamespacePrefix + name
}

func annotationValue(obj client.Object, key string) string {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		return ""
	}
	return annotations[key]
}
