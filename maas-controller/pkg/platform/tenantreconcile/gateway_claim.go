package tenantreconcile

import (
	"crypto/sha256"
	"encoding/hex"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// GatewayClaimName is the ConfigMap key shared by admission and reconciliation.
// Keep the first 128 bits of SHA-256 for compatibility with existing claims.
func GatewayClaimName(ref maasv1alpha1.TenantGatewayRef) string {
	sum := sha256.Sum256([]byte(ref.Namespace + "/" + ref.Name))
	return "gateway-claim-" + hex.EncodeToString(sum[:16])
}

// GatewayClaimOwnedBy checks the controller reference before trusting legacy
// annotations. Annotations must never override a conflicting owner or UID.
func GatewayClaimOwnedBy(claim *corev1.ConfigMap, tenant *maasv1alpha1.AITenant) bool {
	if owner := metav1.GetControllerOf(claim); owner != nil {
		if owner.Kind != "AITenant" || owner.Name != tenant.Name {
			return false
		}
		if tenant.UID != "" && owner.UID != "" {
			return owner.UID == tenant.UID
		}
	}
	return claim.Annotations[AnnotationAITenantName] == tenant.Name &&
		claim.Annotations[AnnotationAITenantNamespace] == tenant.Namespace
}
