package webhook

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

func tenantWebhookScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, maasv1alpha1.AddToScheme(scheme))
	return scheme
}

func TestAITenantValidator_RetainedGatewayClaim(t *testing.T) {
	ctx := t.Context()
	holder := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: "holder", UID: "original"},
		Spec:       maasv1alpha1.AITenantSpec{Gateway: &maasv1alpha1.AITenantGatewayRef{Name: "missing"}},
	}
	// The move has not completed. The old ConfigMap still reserves openshift-ingress/team-a.
	claim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "infra", Name: "gateway-claim-df7118989e173dec3ae208fab85db86e",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(holder, maasv1alpha1.GroupVersion.WithKind("AITenant"))},
			Annotations: map[string]string{
				tenantreconcile.AnnotationAITenantName:      holder.Name,
				tenantreconcile.AnnotationAITenantNamespace: holder.Namespace,
			},
		},
		Data: map[string]string{"gatewayNamespace": "openshift-ingress", "gatewayName": "team-a"},
	}
	cl := fake.NewClientBuilder().WithScheme(tenantWebhookScheme(t)).WithObjects(holder, claim).Build()
	v := &AITenantValidator{Client: cl, AITenantNamespace: "infra", GatewayNamespace: "openshift-ingress"}
	next := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: "team-a"}}
	t.Run("implicit gateway on create", func(t *testing.T) {
		_, err := v.ValidateCreate(ctx, next)
		require.ErrorContains(t, err, "gateway openshift-ingress/team-a is already claimed by AITenant infra/holder")
	})
	t.Run("cannot swap through a missing gateway", func(t *testing.T) {
		other := next.DeepCopy()
		other.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: "team-b"}
		_, err := v.ValidateUpdate(ctx, other, next)
		require.ErrorContains(t, err, "infra/holder")
	})
	t.Run("a terminating tenant cannot block the holder's rollback", func(t *testing.T) {
		deleting := next.DeepCopy()
		now := metav1.Now()
		deleting.DeletionTimestamp = &now
		deleting.Finalizers = []string{"maas.opendatahub.io/aitenant-cleanup"}
		deleting.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: "team-b"}
		move := deleting.DeepCopy()
		move.Spec.Gateway = nil // Defaults to team-a, still held by infra/holder.
		_, err := v.ValidateUpdate(ctx, deleting, move)
		require.ErrorContains(t, err, "infra/holder")

		// A pre-existing conflict must still allow finalizer removal.
		cleanup := move.DeepCopy()
		cleanup.Finalizers = nil
		_, err = v.ValidateUpdate(ctx, move, cleanup)
		require.NoError(t, err)
	})
	back := holder.DeepCopy()
	back.Spec.Gateway.Name = "team-a"
	_, err := v.ValidateUpdate(ctx, holder, back)
	require.NoError(t, err, "the holder can undo the move")

	recreated := back.DeepCopy()
	recreated.UID = ""
	_, err = v.ValidateCreate(ctx, recreated)
	require.Error(t, err, "a new tenant with the same name cannot inherit a controller-owned claim")
	replacement := holder.DeepCopy()
	replacement.UID = "replacement"
	recreated.UID = holder.UID
	_, err = v.ValidateUpdate(ctx, replacement, recreated)
	require.Error(t, err, "the persisted UID must match even if the submitted UID and annotations match")

	claim.OwnerReferences[0].APIVersion = "other.example.com/v1"
	require.NoError(t, cl.Update(ctx, claim))
	_, err = v.ValidateUpdate(ctx, holder, back)
	require.ErrorContains(t, err, "invalid claim owner")

	claim.OwnerReferences = nil
	require.NoError(t, cl.Update(ctx, claim))
	recreated.UID = ""
	_, err = v.ValidateCreate(ctx, recreated)
	require.NoError(t, err, "bootstrap can still adopt a matching legacy claim")
	_, err = v.ValidateCreate(ctx, next)
	require.ErrorContains(t, err, "infra/holder")

	claim.Annotations[tenantreconcile.AnnotationAITenantNamespace] = "other"
	require.NoError(t, cl.Update(ctx, claim))
	_, err = v.ValidateCreate(ctx, next)
	require.ErrorContains(t, err, "invalid legacy claim")

	claim.Annotations[tenantreconcile.AnnotationAITenantNamespace] = holder.Namespace
	delete(claim.Data, "gatewayNamespace")
	require.NoError(t, cl.Update(ctx, claim))
	_, err = v.ValidateUpdate(ctx, holder, back)
	require.Error(t, err, "a claim with incomplete Gateway data cannot be reused")

	require.NoError(t, cl.Delete(ctx, claim))
	_, err = v.ValidateCreate(ctx, next)
	require.NoError(t, err, "the next tenant can retry once the holder releases its claim")
}

func TestAITenantValidator_GatewayClaimReadFailure(t *testing.T) {
	ctx := t.Context()
	readErr := errors.New("claim unavailable")
	cl := fake.NewClientBuilder().WithScheme(tenantWebhookScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	}).Build()
	v := &AITenantValidator{Client: cl, AITenantNamespace: "infra", GatewayNamespace: "ingress"}
	tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "infra"}}
	_, err := v.ValidateCreate(ctx, tenant)
	require.ErrorIs(t, err, readErr)
	updated := tenant.DeepCopy()
	updated.Finalizers = []string{"maas.opendatahub.io/aitenant-cleanup"}
	updated.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{Name: tenant.Name}
	_, err = v.ValidateUpdate(ctx, tenant, updated)
	require.NoError(t, err, "finalizer updates with the same effective Gateway do not depend on claim reads")
}
