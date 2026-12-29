package maas

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	netwv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

func TestIsManagedTenantNetworkPolicyLabels(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{
			name: "odh component label",
			labels: map[string]string{
				tenantreconcile.LabelODHAppPrefix + "/" + tenantreconcile.ComponentName: "true",
			},
			want: true,
		},
		{
			name: "maas part-of label",
			labels: map[string]string{
				"app.kubernetes.io/part-of": "maas",
			},
			want: true,
		},
		{
			name: "tenant tracking labels",
			labels: map[string]string{
				tenantreconcile.LabelTenantNamespace: "tenant-a",
			},
			want: true,
		},
		{
			name:   "unrelated",
			labels: map[string]string{"app": "other"},
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isManagedTenantNetworkPolicyLabels(tt.labels); got != tt.want {
				t.Fatalf("isManagedTenantNetworkPolicyLabels() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMapNetworkPolicyToMaasTenantConfigs(t *testing.T) {
	const (
		infraNS   = "redhat-ai-gateway-infra"
		gatewayNS = "openshift-ingress"
		tenantNS  = "models-as-a-service"
	)

	r := &TenantReconciler{
		AppNamespace:                    infraNS,
		GatewayNamespace:                gatewayNS,
		TenantNamespace:                 tenantNS,
		TenantNamespaceDiscoveryEnabled: true,
	}

	np := &netwv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "maas-api-allow-gateway",
			Namespace: infraNS,
			Labels: map[string]string{
				tenantreconcile.LabelODHAppPrefix + "/" + tenantreconcile.ComponentName: "true",
				tenantreconcile.LabelTenantNamespace:                                    tenantNS,
			},
		},
	}

	reqs := r.mapNetworkPolicyToMaasTenantConfigs(context.Background(), np)
	if len(reqs) != 1 {
		t.Fatalf("expected 1 reconcile request, got %d", len(reqs))
	}
	want := types.NamespacedName{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNS}
	if reqs[0].NamespacedName != want {
		t.Fatalf("unexpected request: got %v want %v", reqs[0].NamespacedName, want)
	}

	foreign := np.DeepCopy()
	foreign.Namespace = "other"
	if len(r.mapNetworkPolicyToMaasTenantConfigs(context.Background(), foreign)) != 0 {
		t.Fatal("expected foreign namespace NetworkPolicy to be ignored")
	}
}

// Every tenant applies a shared policy, so any tenant can restore it. The default one may
// have been deleted by an admin or be Unmanaged, and its reconcile then applies nothing.
func TestMapSharedNetworkPolicyToMaasTenantConfigs(t *testing.T) {
	const (
		infraNS   = "redhat-ai-gateway-infra"
		gatewayNS = "openshift-ingress"
		defaultNS = "models-as-a-service"
		teamNS    = "ai-tenant-team-a"
	)
	componentLabel := map[string]string{tenantreconcile.LabelODHAppPrefix + "/" + tenantreconcile.ComponentName: "true"}
	tenantLabels := func(namespace string) map[string]string {
		return map[string]string{tenantreconcile.LabelTenantNamespace: namespace}
	}

	tests := []struct {
		name      string
		discovery bool
		tenants   []string
		namespace string
		policy    string
		labels    map[string]string
		want      []string
	}{
		{
			name:      "shared policy",
			discovery: true,
			tenants:   []string{defaultNS, teamNS},
			namespace: infraNS,
			policy:    "maas-api-allow-cleanup",
			labels:    componentLabel,
			want:      []string{defaultNS, teamNS},
		},
		{
			name:      "shared policy without a default tenant",
			discovery: true,
			tenants:   []string{teamNS},
			namespace: infraNS,
			policy:    "maas-api-allow-cleanup",
			labels:    componentLabel,
			want:      []string{teamNS},
		},
		{
			name:      "shared policy an earlier release labeled for a tenant that is gone",
			discovery: true,
			tenants:   []string{defaultNS, teamNS},
			namespace: infraNS,
			policy:    "maas-api-allow-cleanup",
			labels:    tenantLabels("ai-tenant-gone"),
			want:      []string{defaultNS, teamNS},
		},
		{
			name:      "shared policy without discovery",
			tenants:   []string{defaultNS, teamNS},
			namespace: infraNS,
			policy:    "maas-api-allow-cleanup",
			labels:    componentLabel,
			want:      []string{defaultNS},
		},
		{
			name:      "per-tenant gateway policy",
			discovery: true,
			tenants:   []string{defaultNS, teamNS},
			namespace: infraNS,
			policy:    tenantreconcile.MaaSAPIGatewayNetworkPolicyName("team-a"),
			labels:    tenantLabels(teamNS),
			want:      []string{teamNS},
		},
		{
			// ai-gateway-controller writes it for praxis tenants, without tenant labels.
			name:      "unlabeled per-tenant payload-processing policy",
			discovery: true,
			tenants:   []string{defaultNS, teamNS},
			namespace: gatewayNS,
			policy:    tenantreconcile.PayloadProcessingNetworkPolicyName("team-a"),
			labels:    componentLabel,
			want:      []string{defaultNS},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(aitenantTestScheme(t))
			for _, namespace := range tt.tenants {
				builder.WithObjects(&maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
					Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: namespace,
				}})
			}
			r := &TenantReconciler{
				Client:                          builder.Build(),
				AppNamespace:                    infraNS,
				GatewayNamespace:                gatewayNS,
				TenantNamespace:                 defaultNS,
				TenantNamespaceDiscoveryEnabled: tt.discovery,
			}
			np := &netwv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: tt.policy, Namespace: tt.namespace, Labels: tt.labels}}

			var got []string
			for _, req := range r.mapNetworkPolicyToMaasTenantConfigs(t.Context(), np) {
				assert.Equal(t, maasv1alpha1.MaasTenantConfigInstanceName, req.Name)
				got = append(got, req.Namespace)
			}
			assert.ElementsMatch(t, tt.want, got)
		})
	}
}
