//nolint:testpackage
package maas

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"

	. "github.com/onsi/gomega"
)

// Hold a request after it leaves the old worker. The manager must recover
// from the persisted claim alone, even if the original worker never returns.
func TestGatewayClaimProtectsDelayedLegacyDelete(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	c, _ := startAccessManager(t, true, clocktesting.NewFakeClock(time.Now()))
	infra := tenantreconcile.DefaultAITenantNamespace
	tenants := &AITenantReconciler{Client: c, APIReader: c, Scheme: c.Scheme(), AITenantNamespace: infra}
	for _, action := range []string{"retarget", "forced", "replacement"} {
		t.Run(action, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			owner, successor := &maasv1alpha1.AITenant{}, &maasv1alpha1.AITenant{}
			g.Expect(c.Get(ctx, client.ObjectKey{Namespace: infra, Name: "own"}, owner)).To(Succeed())
			g.Expect(c.Get(ctx, client.ObjectKey{Namespace: infra, Name: "shared"}, successor)).To(Succeed())
			ref := maasv1alpha1.TenantGatewayRef{Namespace: accessGatewayNS, Name: "handoff-" + action}
			_, err := tenants.acquireGatewayClaim(ctx, owner, ref)
			g.Expect(err).NotTo(HaveOccurred())
			claim := &corev1.ConfigMap{}
			key := client.ObjectKey{Namespace: infra, Name: gatewayClaimName(ref)}
			g.Expect(c.Get(ctx, key, claim)).To(Succeed())
			target := newPreexistingAuthPolicy("maas-auth-"+action, "models", action, nil)
			g.Expect(c.Create(ctx, target)).To(Succeed())
			oldVersion := target.GetResourceVersion()
			var deliver func() error
			worker := accessReconciler(interceptor.NewClient(c, interceptor.Funcs{
				Delete: func(_ context.Context, live client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					g.Expect(pre).NotTo(BeNil())
					g.Expect(pre.UID).To(HaveValue(Equal(target.GetUID())))
					g.Expect(pre.ResourceVersion).To(HaveValue(Equal(oldVersion)))
					deliver = func() error { return live.Delete(ctx, obj, opts...) }
					return context.DeadlineExceeded
				},
			}), c.Scheme())
			err = worker.deleteLegacyPolicy(ctx, target, claim)
			g.Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
			g.Expect(c.Get(ctx, key, claim)).To(Succeed())
			g.Expect(claim.Finalizers).To(ContainElement(legacyDeleteProtection))

			if action == "replacement" {
				g.Expect(c.Delete(ctx, target)).To(Succeed())
				target = newPreexistingAuthPolicy(target.GetName(), target.GetNamespace(), action, nil)
				g.Expect(c.Create(ctx, target)).To(Succeed())
			}
			if action == "retarget" {
				g.Expect(tenants.cleanupStaleClaims(ctx, owner, ownGateway)).To(Succeed())
			} else {
				g.Expect(tenants.deleteGatewayClaim(ctx, owner)).To(Succeed())
			}
			g.Eventually(func() bool {
				return apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{}))
			}).WithTimeout(15 * time.Second).Should(BeTrue())
			holder, err := tenants.acquireGatewayClaim(ctx, successor, ref)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(holder).To(Equal(successor.Name))
			g.Expect(apierrors.IsConflict(deliver())).To(BeTrue())
			current, err := getGatewayPolicy(ctx, c, client.ObjectKeyFromObject(target))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(current.GetUID()).To(Equal(target.GetUID()))
			g.Expect(current.GetResourceVersion()).NotTo(Equal(oldVersion))
			g.Expect(current.Object["spec"]).To(Equal(target.Object["spec"]))
			if action == "replacement" {
				g.Expect(current.GetResourceVersion()).To(Equal(target.GetResourceVersion()))
			}
		})
	}
}

func TestGatewayClaimChangesAfterReadiness(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	claim.UID = "old"
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	legacy.SetUID("model")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	g.Expect(policy.Create(ctx, newMaaSAPIEndpointSlice(policy.InfraNamespace, tenantreconcile.MaaSAPIServiceName("own"), true))).To(Succeed())
	stale := claim.DeepCopy()
	claim.Annotations[aitenantNameAnnotation] = "shared"
	g.Expect(policy.Update(ctx, claim)).To(Succeed())
	g.Expect(apierrors.IsConflict(policy.deleteLegacyPolicy(ctx, legacy, stale))).To(BeTrue())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())

	// A pass that starts after the release must not treat a managed tenant
	// as an unclaimed legacy tenant.
	g.Expect(policy.Delete(ctx, claim)).To(Succeed())
	_, err := policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
}

// A leader can stop after recording a delete, even without a transfer.
// Siblings must wait until recovery has invalidated the old request.
func TestGatewayClaimInterruptedCleanup(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	legacy.SetUID("model")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	g.Expect(policy.Create(ctx, newMaaSAPIEndpointSlice(policy.InfraNamespace, tenantreconcile.MaaSAPIServiceName("own"), true))).To(Succeed())
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	claim.UID = "original"
	claim.Finalizers = []string{legacyDeleteProtection}
	record, err := json.Marshal(legacyDeleteTarget{
		Namespace: legacy.GetNamespace(), Name: legacy.GetName(), UID: legacy.GetUID(),
		Version: legacy.GetResourceVersion(), Started: time.Now().Add(-time.Minute),
	})
	g.Expect(err).NotTo(HaveOccurred())
	claim.Annotations[legacyDeleteProtection] = string(record)
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())

	key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(claim)}
	policy.apiReader = policy.Client
	// A successful patch that did not advance the resource version
	// cannot release the claim.
	watchClient, ok := policy.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	worker := accessReconciler(interceptor.NewClient(watchClient, interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return nil
		},
	}), policy.Scheme)
	worker.apiReader = policy.Client
	_, err = worker.finishGatewayClaim(ctx, key)
	g.Expect(err).To(MatchError(ContainSubstring("failed to invalidate")))
	g.Expect(policy.Get(ctx, key.NamespacedName, claim)).To(Succeed())
	g.Expect(claim.Finalizers).To(ContainElement(legacyDeleteProtection))

	_, err = policy.finishGatewayClaim(ctx, key)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(ctx, key.NamespacedName, claim)).To(Succeed())
	g.Expect(claim.Finalizers).NotTo(ContainElement(legacyDeleteProtection))
	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhaseActive))
	g.Expect(apierrors.IsNotFound(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))).To(BeTrue())
}

func TestGatewayClaimRejectsUnrelatedCleanup(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	unrelated := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: tenantreconcile.DefaultAITenantNamespace, Name: "other", Finalizers: []string{legacyDeleteProtection},
	}}
	g.Expect(policy.protectedGatewayClaim(unrelated)).To(BeFalse())
	target, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	target.SetUID("gateway")
	g.Expect(policy.Update(ctx, target)).To(Succeed())
	err = policy.invalidateLegacyDelete(ctx, legacyDeleteTarget{Namespace: target.GetNamespace(), Name: target.GetName(), UID: target.GetUID(), Version: target.GetResourceVersion()})
	g.Expect(err).To(MatchError(ContainSubstring("outside legacy cleanup")))
}

func TestGatewayClaimOnParentDeletion(t *testing.T) {
	for _, holder := range []string{"own", "shared", "moving", "terminating", "tenant-gone", "config-gone"} {
		t.Run(holder, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			policy := newActiveAccessPolicy(t, ownTenantNS)
			claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, holder)
			claim.UID = "claim"
			switch holder {
			case "own", "shared":
				g.Expect(policy.Create(ctx, claim)).To(Succeed())
			case "moving", "terminating":
				tenant := &maasv1alpha1.AITenant{}
				g.Expect(policy.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: "own"}, tenant)).To(Succeed())
				tenant.Finalizers = []string{aitenantFinalizer}
				setGatewayClaimed(tenant, metav1.ConditionUnknown, gatewayClaimPendingReason, "waiting for claim")
				g.Expect(policy.Update(ctx, tenant)).To(Succeed())
				if holder == "terminating" {
					g.Expect(policy.Delete(ctx, tenant)).To(Succeed())
				}
				g.Expect(policy.Delete(ctx, &maasv1alpha1.MaaSAuthPolicy{ObjectMeta: metav1.ObjectMeta{
					Namespace: ownTenantNS, Name: "two",
				}})).To(Succeed())
			case "tenant-gone":
				g.Expect(policy.Delete(ctx, &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{
					Namespace: tenantreconcile.DefaultAITenantNamespace, Name: "own",
				}})).To(Succeed())
			case "config-gone":
				g.Expect(policy.Delete(ctx, &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
					Namespace: ownTenantNS, Name: maasv1alpha1.MaasTenantConfigInstanceName,
				}})).To(Succeed())
			}
			legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
			legacy.SetUID("model")
			g.Expect(policy.Create(ctx, legacy)).To(Succeed())
			parent := &maasv1alpha1.MaaSAuthPolicy{}
			g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
			g.Expect(policy.Delete(ctx, parent)).To(Succeed())
			result, err := policy.Reconcile(ctx, policy.req)
			g.Expect(err).NotTo(HaveOccurred())
			if holder == "moving" {
				g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))
				g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
				g.Expect(parent.Finalizers).To(ContainElement(maasAuthPolicyFinalizer))
				g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
				claim.Annotations[aitenantNameAnnotation] = "own"
				g.Expect(policy.Create(ctx, claim)).To(Succeed())
				_, err = policy.Reconcile(ctx, policy.req)
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(apierrors.IsNotFound(policy.Get(ctx, policy.req.NamespacedName, parent))).To(BeTrue())
			err = policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)
			if holder == "own" || holder == "moving" {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
				g.Expect(claim.Finalizers).NotTo(ContainElement(legacyDeleteProtection))
				g.Expect(claim.Annotations).NotTo(HaveKey(legacyDeleteProtection))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
		})
	}
}
