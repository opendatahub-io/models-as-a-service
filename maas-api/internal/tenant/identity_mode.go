package tenant

import (
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
)

const (
	annotationUseOIDCSub     = "maas.opendatahub.io/use-oidc-sub"
	conditionOIDCIdentitySet = "OIDCIdentityModeDefaulted"
)

// UsesOIDCSubject reports whether the AITenant identifies external OIDC users by
// the subject claim. An AITenant that does not exist means a legacy Tenant, which
// uses the login name.
//
// maas-controller has the same rule for the gateway policy (usesOIDCSub in
// pkg/platform/tenantreconcile/platform_context.go) in its own Go module.
// TestUsesOIDCSubjectInSync checks this copy with the cases of the controller.
func UsesOIDCSubject(aitenants subscription.ResourceGetter, namespace, name string) (bool, error) {
	aitenant, err := aitenants.Get(namespace, name)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get AITenant %s/%s: %w", namespace, name, err)
	}

	conditions, _, err := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	if err != nil {
		return false, fmt.Errorf("read conditions of AITenant %s/%s: %w", namespace, name, err)
	}
	for _, condition := range conditions {
		if condition, ok := condition.(map[string]any); ok && condition["type"] == conditionOIDCIdentitySet {
			return aitenant.GetAnnotations()[annotationUseOIDCSub] != "false", nil
		}
	}
	return false, nil
}
