package tenantreconcile

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Tenant-neutral operands carry no tracking labels, so a second tenant's apply is a
// no-op only if every tenant renders them identically.
func TestTenantNeutralOperandsRenderIdenticallyForEveryTenant(t *testing.T) {
	neutral := func(resources []unstructured.Unstructured) map[string]unstructured.Unstructured {
		out := map[string]unstructured.Unstructured{}
		for _, r := range resources {
			if isTenantNeutralOperand(&r) {
				out[r.GetKind()+"/"+r.GetNamespace()+"/"+r.GetName()] = r
			}
		}
		return out
	}
	sharedPolicies := []string{
		"NetworkPolicy/maas-infra/maas-api-allow-cleanup",
		"NetworkPolicy/maas-infra/maas-api-allow-deployment-ns",
		"NetworkPolicy/maas-infra/maas-api-cleanup-restrict",
		"NetworkPolicy/maas-infra/maas-api-egress-restrict",
		"NetworkPolicy/maas-infra/maas-authorino-allow",
	}

	for overlay, want := range map[string][]string{
		"odh": append([]string{
			"NetworkPolicy/maas-infra/maas-api-allow-monitoring",
			"Service/maas-infra/maas-api-metrics",
			"ServiceMonitor/maas-infra/maas-api-metrics",
		}, sharedPolicies...),
		"xks": sharedPolicies,
	} {
		t.Run(overlay, func(t *testing.T) {
			defaultTenant := neutral(postRenderTenant(t, overlay, ""))
			require.ElementsMatch(t, want, slices.Collect(maps.Keys(defaultTenant)))
			assert.Equal(t, defaultTenant, neutral(postRenderTenant(t, overlay, "redteam")))
		})
	}
}

// TenantReconciler watches NetworkPolicies. One that every tenant renders under the same
// name but that still gets tracking labels is relabeled by each apply, and the tenants
// then reconcile each other without pause.
func TestNetworkPoliciesSharedByTenantsAreTenantNeutral(t *testing.T) {
	networkPolicies := func(resources []unstructured.Unstructured) map[string]unstructured.Unstructured {
		out := map[string]unstructured.Unstructured{}
		for _, r := range resources {
			if r.GroupVersionKind() == GVKNetworkPolicy {
				out[r.GetNamespace()+"/"+r.GetName()] = r
			}
		}
		return out
	}

	for _, overlay := range []string{"odh", "xks"} {
		t.Run(overlay, func(t *testing.T) {
			defaultTenant := networkPolicies(postRenderTenant(t, overlay, ""))
			redteam := networkPolicies(postRenderTenant(t, overlay, "redteam"))
			require.NotEmpty(t, defaultTenant)

			for key, np := range defaultTenant {
				_, shared := redteam[key]
				assert.Equal(t, shared, isTenantNeutralOperand(&np), "%s, rendered by both tenants: %t", key, shared)
				// The watch predicate has only this label left to match a shared policy.
				assert.Equal(t, "true", np.GetLabels()[LabelODHAppPrefix+"/"+ComponentName], key)
			}
			for key, np := range redteam {
				_, shared := defaultTenant[key]
				assert.Equal(t, shared, isTenantNeutralOperand(&np), "%s, rendered by both tenants: %t", key, shared)
			}
		})
	}
}
