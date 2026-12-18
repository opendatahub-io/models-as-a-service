package tenantreconcile

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

func TestApplyRenderedRemovesInstallerOwnedTelemetryLabels(t *testing.T) {
	ctx := context.Background()
	scheme := praxisTestScheme(t)
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "models-as-a-service",
		},
	}
	config := &maasv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{
			Name: maasv1alpha1.ConfigInstanceName,
			UID:  "config-uid",
		},
	}
	policy := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": GVKTelemetryPolicy.GroupVersion().String(),
			"kind":       GVKTelemetryPolicy.Kind,
			"metadata": map[string]any{
				"name":      "maas-telemetry",
				"namespace": "openshift-ingress",
			},
			"spec": map[string]any{
				"metrics": map[string]any{
					"default": map[string]any{
						"labels": map[string]any{
							"model":           `responseBodyJSON("/model")`,
							"user":            `request.auth.principal`,
							"subscription":    `request.auth.claims["subscription"]`,
							"organization_id": `request.auth.claims["organization_id"]`,
							"cost_center":     `request.auth.claims["cost_center"]`,
						},
					},
				},
			},
		},
	}
	policy.SetGroupVersionKind(GVKTelemetryPolicy)

	cl := newSSAFakeClientBuilder(scheme).Build()
	// Simulate the observability installer owning the legacy fields.
	require.NoError(t, cl.Apply(
		ctx,
		client.ApplyConfigurationFromUnstructured(policy),
		client.FieldOwner("observability-installer"),
	))

	rendered := policy.DeepCopy()
	labels, found, err := unstructured.NestedMap(rendered.Object, "spec", "metrics", "default", "labels")
	require.NoError(t, err)
	require.True(t, found)
	delete(labels, "user")
	delete(labels, "subscription")
	delete(labels, "organization_id")
	delete(labels, "cost_center")
	require.NoError(t, unstructured.SetNestedMap(rendered.Object, labels, "spec", "metrics", "default", "labels"))

	require.NoError(t, ApplyRendered(
		ctx,
		cl,
		scheme,
		tenant,
		"maas-infra",
		config,
		[]unstructured.Unstructured{*rendered},
	))

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(GVKTelemetryPolicy)
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(policy), live))
	labels, found, err = unstructured.NestedMap(live.Object, "spec", "metrics", "default", "labels")
	require.NoError(t, err)
	require.True(t, found)
	for _, label := range []string{"user", "subscription", "organization_id", "cost_center"} {
		require.NotContains(t, labels, label)
	}
}
