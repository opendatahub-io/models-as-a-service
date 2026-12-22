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
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// A tenant that moves away and back can meet its own claim while the old
// release still waits for the cleanup finalizer.
func TestGatewayClaimBeingReleased(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	claim.Finalizers = []string{legacyDeleteProtection}
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	g.Expect(policy.Delete(ctx, claim)).To(Succeed())
	before, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())

	owner := &maasv1alpha1.AITenant{}
	g.Expect(policy.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: "own"}, owner)).To(Succeed())
	tenants := &AITenantReconciler{Client: policy.Client, APIReader: policy.Client, Scheme: policy.Scheme, AITenantNamespace: claim.Namespace}
	holder, err := tenants.acquireGatewayClaim(ctx, owner, ownGateway)
	g.Expect(err).To(MatchError(ContainSubstring("is being released")))
	g.Expect(holder).To(BeEmpty())

	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).To(MatchError(ContainSubstring("is being released")))
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
	after, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(after.GetResourceVersion()).To(Equal(before.GetResourceVersion()))
}

// Removing the policy engine also removes the recorded policy, so the claim
// has nothing left to protect.
func TestGatewayClaimCleanupWithoutAuthPolicyCRD(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	claim.Finalizers = []string{legacyDeleteProtection}
	record, err := json.Marshal(legacyDeleteTarget{
		Namespace: "models", Name: "maas-auth-llm", UID: "model", Version: "1", Started: time.Now().Add(-time.Minute),
	})
	g.Expect(err).NotTo(HaveOccurred())
	claim.Annotations[legacyDeleteProtection] = string(record)
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	policy.apiReader = policy.Client
	policy.readErr = &apimeta.NoKindMatchError{GroupKind: authPolicyGVK.GroupKind(), SearchedVersions: []string{authPolicyGVK.Version}}

	_, err = policy.finishGatewayClaim(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(claim)})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
	g.Expect(claim.Finalizers).NotTo(ContainElement(legacyDeleteProtection))
}

// The API server has answered, so no request is left in flight.
func TestGatewayClaimReleasedAfterRejectedDelete(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	legacy.SetUID("model")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	stale := legacy.DeepCopy()
	legacy.SetAnnotations(map[string]string{"changed": "true"})
	g.Expect(policy.Update(ctx, legacy)).To(Succeed())

	g.Expect(apierrors.IsConflict(policy.deleteLegacyPolicy(ctx, stale, claim))).To(BeTrue())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
	g.Expect(claim.Finalizers).NotTo(ContainElement(legacyDeleteProtection))
}

// Another pass of the tenant is deleting a legacy policy. That is a wait, not a failure.
func TestGatewayClaimBusyDuringParentDeletion(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	claim.Finalizers = []string{legacyDeleteProtection}
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	legacy.SetUID("model")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	parent := &maasv1alpha1.MaaSAuthPolicy{}
	g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
	g.Expect(policy.Delete(ctx, parent)).To(Succeed())

	result, err := policy.Reconcile(ctx, policy.req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(pendingPollInterval))
	g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
}

// Recording a legacy delete updates the claim under a pass of the same tenant.
func TestGatewayClaimUpdatedBySibling(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	claim.UID = "claim"
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	live, ok := policy.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	updates := 0
	policy.apiReader = interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key == client.ObjectKeyFromObject(claim) {
				updates++
				g.Expect(c.Update(ctx, claim)).To(Succeed())
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	_, err := policy.Reconcile(ctx, policy.req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(updates).To(BeNumerically(">=", 2))
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhaseActive))
}

// A refused delete waits for finishGatewayClaim. More claim updates would wake the policies at once.
func TestGatewayClaimKeptAfterForbiddenDelete(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own")
	g.Expect(policy.Create(ctx, claim)).To(Succeed())
	g.Expect(policy.Create(ctx, newMaaSAPIEndpointSlice(policy.InfraNamespace, tenantreconcile.MaaSAPIServiceName("own"), true))).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	legacy.SetUID("model")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	live, ok := policy.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	claimWrites := 0
	policy.Client = interceptor.NewClient(live, interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Group: authPolicyGVK.Group, Resource: "authpolicies"}, obj.GetName(), errors.New("denied"))
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if obj.GetName() == claim.Name {
				claimWrites++
			}
			return c.Update(ctx, obj, opts...)
		},
	})

	_, err := policy.Reconcile(ctx, policy.req)
	g.Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
	result, err := policy.Reconcile(ctx, policy.req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(pendingPollInterval))
	g.Expect(claimWrites).To(Equal(1))
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
	g.Expect(claim.Finalizers).To(ContainElement(legacyDeleteProtection))
}

// Kuadrant can be uninstalled before the last policy of a tenant is deleted.
func TestPolicyDeletionWithoutAuthPolicyCRD(t *testing.T) {
	noMatch := &apimeta.NoKindMatchError{GroupKind: authPolicyGVK.GroupKind(), SearchedVersions: []string{authPolicyGVK.Version}}
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: authPolicyGVK.Group, Resource: "authpolicies"}, "")
	noNamespace := apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, ownGateway.Namespace)
	for name, apiErr := range map[string]error{"kind is unknown": noMatch, "resource is gone": notFound, "Gateway namespace is gone": noNamespace} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			policy := newActiveAccessPolicy(t, ownTenantNS)
			g.Expect(policy.Create(ctx, gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own"))).To(Succeed())
			sibling := &maasv1alpha1.MaaSAuthPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: ownTenantNS, Name: "two"}}
			g.Expect(policy.Delete(ctx, sibling)).To(Succeed())
			parent := &maasv1alpha1.MaaSAuthPolicy{}
			g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
			g.Expect(policy.Delete(ctx, parent)).To(Succeed())
			policy.readErr, policy.writeErr = apiErr, apiErr

			_, err := policy.Reconcile(ctx, policy.req)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(apierrors.IsNotFound(policy.Get(ctx, policy.req.NamespacedName, parent))).To(BeTrue())
		})
	}
}

// Nothing else starts another pass soon after the check failed.
func TestFailedConflictCheckIsRetried(t *testing.T) {
	for name, tc := range map[string]struct {
		reported  reportedStatus
		phase     maasv1alpha1.Phase
		recovered time.Duration
	}{
		"Active":  {reported: reportedEnforced, phase: maasv1alpha1.PhaseActive},
		"Pending": {reported: reportedStatus{accepted: "True", enforced: "False", reason: "Overridden"}, phase: maasv1alpha1.PhasePending, recovered: settledPollInterval},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			policy := newActiveAccessPolicy(t, ownTenantNS)
			policy.report(tc.reported, nil)
			live, ok := policy.Client.(client.WithWatch)
			g.Expect(ok).To(BeTrue())
			policy.Client = interceptor.NewClient(live, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
					selector := (&client.ListOptions{}).ApplyOptions(opts).LabelSelector
					if objs.GetObjectKind().GroupVersionKind().Kind == "AuthPolicyList" && selector == nil {
						return errors.New("list failed")
					}
					return c.List(ctx, objs, opts...)
				},
			})

			result, err := policy.Reconcile(ctx, policy.req)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(policy.status().Phase).To(Equal(tc.phase))
			assertCondition(t, policy.status().Conditions, ConditionConflictingAuthPolicy, metav1.ConditionUnknown, "ConflictCheckFailed")
			g.Expect(result.RequeueAfter).To(Equal(pendingPollInterval))

			policy.Client = live
			result, err = policy.Reconcile(ctx, policy.req)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(tc.recovered))
		})
	}
}

// holdPolicyList keeps the cached list of MaaSAuthPolicies as it is now, while live reads move on.
func holdPolicyList(t *testing.T, policy *accessPolicy) {
	t.Helper()
	g := NewWithT(t)
	live, ok := policy.Client.(client.WithWatch)
	g.Expect(ok).To(BeTrue())
	held := &maasv1alpha1.MaaSAuthPolicyList{}
	g.Expect(live.List(t.Context(), held, client.InNamespace(policy.req.Namespace))).To(Succeed())
	policy.apiReader = live
	policy.Client = interceptor.NewClient(live, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
			policies, ok := objs.(*maasv1alpha1.MaaSAuthPolicyList)
			if !ok {
				return c.List(ctx, objs, opts...)
			}
			held.DeepCopyInto(policies)
			return nil
		},
	})
}

func TestLegacyPolicyKeptWhenCachedListMissesNewModel(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	g.Expect(policy.Create(ctx, gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own"))).To(Succeed())
	g.Expect(policy.Create(ctx, newMaaSModelRef("added", "models", "ExternalModel", "added"))).To(Succeed())
	g.Expect(policy.Create(ctx, newHTTPRoute("maas-added", "models"))).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-added", "models", "added", nil)
	legacy.SetUID("added")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	holdPolicyList(t, policy)
	parent := &maasv1alpha1.MaaSAuthPolicy{}
	g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
	parent.Spec.ModelRefs = append(parent.Spec.ModelRefs, maasv1alpha1.ModelRef{Name: "added", Namespace: "models"})
	g.Expect(policy.Update(ctx, parent)).To(Succeed())

	// The replacement maas-api has no ready endpoint.
	_, err := policy.Reconcile(ctx, policy.req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
}

// Both ways to skip the reset leave the guardrail rules of deleted policies on the Gateway.
func TestLastPolicyDeletionResetsGatewayPolicy(t *testing.T) {
	setup := func(t *testing.T) (*accessPolicy, func() map[string]any) {
		t.Helper()
		g := NewWithT(t)
		policy := newActiveAccessPolicy(t, ownTenantNS)
		g.Expect(policy.Create(t.Context(), gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own"))).To(Succeed())
		_, err := policy.reconcileGatewayAuthPolicyWithHeaders(t.Context(), ctrl.Log, nil, false, ownTenantNS, "own",
			ownGateway.Namespace, ownGateway.Name, []guardrailHeader{{ID: "check-a", Name: "x-aigateway-guardrail-check-a"}})
		g.Expect(err).NotTo(HaveOccurred())
		rules := func() map[string]any {
			current, err := getGatewayPolicy(t.Context(), policy.Client, ownGatewayPolicy)
			g.Expect(err).NotTo(HaveOccurred())
			return nestedMapRequired(t, current, "spec", "defaults", "rules", "authorization")
		}
		g.Expect(rules()).To(HaveKey("guardrail-checks-known"))
		return policy, rules
	}
	sibling := client.ObjectKey{Namespace: ownTenantNS, Name: "two"}

	t.Run("cached list still has both policies", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		policy, rules := setup(t)
		_, err := policy.Reconcile(ctx, ctrl.Request{NamespacedName: sibling})
		g.Expect(err).NotTo(HaveOccurred())
		holdPolicyList(t, policy)
		keys := []client.ObjectKey{policy.req.NamespacedName, sibling}
		for _, key := range keys {
			parent := &maasv1alpha1.MaaSAuthPolicy{}
			g.Expect(policy.Get(ctx, key, parent)).To(Succeed())
			g.Expect(parent.Finalizers).To(ContainElement(maasAuthPolicyFinalizer))
			g.Expect(policy.Delete(ctx, parent)).To(Succeed())
		}

		for _, key := range keys {
			_, err := policy.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(apierrors.IsNotFound(policy.Get(ctx, key, &maasv1alpha1.MaaSAuthPolicy{}))).To(BeTrue())
		}

		g.Expect(rules()).NotTo(HaveKey("guardrail-checks-known"))
	})

	t.Run("another kind is missing", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		policy, rules := setup(t)
		for _, key := range []client.ObjectKey{sibling, policy.req.NamespacedName} {
			g.Expect(policy.Delete(ctx, &maasv1alpha1.MaaSAuthPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}})).To(Succeed())
		}
		live, ok := policy.Client.(client.WithWatch)
		g.Expect(ok).To(BeTrue())
		policy.Client = interceptor.NewClient(live, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, objs client.ObjectList, opts ...client.ListOption) error {
				if _, ok := objs.(*maasv1alpha1.MaaSSubscriptionList); ok {
					return &apimeta.NoKindMatchError{GroupKind: maasv1alpha1.GroupVersion.WithKind("MaaSSubscription").GroupKind()}
				}
				return c.List(ctx, objs, opts...)
			},
		})

		_, err := policy.Reconcile(ctx, policy.req)
		g.Expect(apimeta.IsNoMatchError(err)).To(BeTrue(), "got %v", err)
		g.Expect(rules()).To(HaveKey("guardrail-checks-known"))

		policy.Client = live
		_, err = policy.Reconcile(ctx, policy.req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(rules()).NotTo(HaveKey("guardrail-checks-known"))
		g.Expect(apierrors.IsNotFound(policy.Get(ctx, policy.req.NamespacedName, &maasv1alpha1.MaaSAuthPolicy{}))).To(BeTrue())
	})
}

// Each write wakes the policies of both tenants, so without a claim neither may write.
func TestGatewayWithoutClaimRequestedByTwoTenants(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	other := &maasv1alpha1.AITenant{}
	g.Expect(policy.Get(ctx, client.ObjectKey{Namespace: tenantreconcile.DefaultAITenantNamespace, Name: "shared"}, other)).To(Succeed())
	other.Status.GatewayRef = ownGateway
	g.Expect(policy.Update(ctx, other)).To(Succeed())
	before, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())

	for _, namespace := range []string{sharedTenantNS, ownTenantNS} {
		req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: "one"}}
		result, err := policy.Reconcile(ctx, req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result.RequeueAfter).To(Equal(pendingPollInterval))
		waiting := &maasv1alpha1.MaaSAuthPolicy{}
		g.Expect(policy.Get(ctx, req.NamespacedName, waiting)).To(Succeed())
		g.Expect(waiting.Status.Phase).To(Equal(maasv1alpha1.PhasePending))
		assertCondition(t, waiting.Status.Conditions, "AccessEnforced", metav1.ConditionUnknown, "EnforcementUnconfirmed")
		// The pass of the tenant itself writes the same policy.
		err = policy.ensureGatewayAuthPolicy(ctx, ctrl.Log, nil, false, namespace, namespace, ownGateway.Namespace, ownGateway.Name)
		g.Expect(err).To(MatchError(errGatewayContested))
	}
	after, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(after.GetResourceVersion()).To(Equal(before.GetResourceVersion()))

	g.Expect(policy.Create(ctx, gatewayClaim(other.Namespace, ownGateway, "own"))).To(Succeed())
	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhaseActive))
}

// The Gateway policy must cover every listener before it replaces a legacy rule.
func TestLegacyPolicyKeptBehindListenerRestriction(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	g.Expect(policy.Create(ctx, gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own"))).To(Succeed())
	g.Expect(policy.Create(ctx, newMaaSAPIEndpointSlice(policy.InfraNamespace, tenantreconcile.MaaSAPIServiceName("own"), true))).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	legacy.SetUID("model")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	restrict := func(mutate func(map[string]any)) {
		current, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
		g.Expect(err).NotTo(HaveOccurred())
		target, _, err := unstructured.NestedMap(current.Object, "spec", "targetRef")
		g.Expect(err).NotTo(HaveOccurred())
		mutate(target)
		g.Expect(unstructured.SetNestedMap(current.Object, target, "spec", "targetRef")).To(Succeed())
		g.Expect(policy.Update(ctx, current)).To(Succeed())
	}

	restrict(func(target map[string]any) { target["sectionName"] = "https" })
	_, err := policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
	assertCondition(t, policy.status().Conditions, "AccessEnforced", metav1.ConditionFalse, "NotFound")
	ready := apimeta.FindStatusCondition(policy.status().Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Message).To(ContainSubstring("to be accepted and enforced"))

	restrict(func(target map[string]any) { delete(target, "sectionName") })
	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))).To(BeTrue())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhaseActive))

	// The policy no longer references this model, so its rule does not hold back the phase.
	stale := newPreexistingAuthPolicy("maas-auth-old", "models", "old", map[string]string{"maas.opendatahub.io/auth-policies": "one"})
	stale.SetUID("old-model")
	g.Expect(policy.Create(ctx, stale)).To(Succeed())
	parent := &maasv1alpha1.MaaSAuthPolicy{}
	g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
	parent.Status.AuthPolicies = []maasv1alpha1.AuthPolicyRefStatus{{Model: "old", ModelNamespace: "models"}}
	g.Expect(policy.Status().Update(ctx, parent)).To(Succeed())
	restrict(func(target map[string]any) { target["sectionName"] = "https" })
	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(stale), stale)).To(Succeed())
	g.Expect(policy.status().AuthPolicies).To(BeEmpty())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhaseActive))

	restrict(func(target map[string]any) { delete(target, "sectionName") })
	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(policy.Get(ctx, client.ObjectKeyFromObject(stale), stale))).To(BeTrue())
}

// AccessEnforced can come from another source, which says nothing about the listeners of the
// gateway policy.
func TestLegacyCleanupIgnoresAccessEnforcedSource(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	policy := newActiveAccessPolicy(t, ownTenantNS)
	g.Expect(policy.Create(ctx, gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, "own"))).To(Succeed())
	g.Expect(policy.Create(ctx, newMaaSAPIEndpointSlice(policy.InfraNamespace, tenantreconcile.MaaSAPIServiceName("own"), true))).To(Succeed())
	legacy := newPreexistingAuthPolicy("maas-auth-llm", "models", "llm", nil)
	legacy.SetUID("model")
	g.Expect(policy.Create(ctx, legacy)).To(Succeed())
	current, err := getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(unstructured.SetNestedField(current.Object, "https", "spec", "targetRef", "sectionName")).To(Succeed())
	g.Expect(policy.Update(ctx, current)).To(Succeed())
	source := enforcement{Status: metav1.ConditionTrue, Reason: "FromSource"}
	policy.accessEnforced = func(context.Context, maasv1alpha1.TenantGatewayRef) (enforcement, error) { return source, nil }

	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
	assertCondition(t, policy.status().Conditions, "AccessEnforced", metav1.ConditionTrue, "FromSource")

	current, err = getGatewayPolicy(ctx, policy.Client, ownGatewayPolicy)
	g.Expect(err).NotTo(HaveOccurred())
	unstructured.RemoveNestedField(current.Object, "spec", "targetRef", "sectionName")
	g.Expect(policy.Update(ctx, current)).To(Succeed())
	source.Status = metav1.ConditionFalse

	_, err = policy.Reconcile(ctx, policy.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))).To(BeTrue())
	g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhaseActive))
	assertCondition(t, policy.status().Conditions, "AccessEnforced", metav1.ConditionFalse, "FromSource")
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
	for _, holder := range []string{"own", "shared", "moving", "unpublished", "terminating", "tenant-gone", "config-gone", "owner-unknown"} {
		t.Run(holder, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			policy := newActiveAccessPolicy(t, ownTenantNS)
			claim := gatewayClaim(tenantreconcile.DefaultAITenantNamespace, ownGateway, holder)
			claim.UID = "claim"
			switch holder {
			case "own", "shared":
				g.Expect(policy.Create(ctx, claim)).To(Succeed())
			case "moving", "unpublished", "terminating":
				tenant := &maasv1alpha1.AITenant{}
				g.Expect(policy.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: "own"}, tenant)).To(Succeed())
				tenant.Finalizers = []string{aitenantFinalizer}
				setGatewayClaimed(tenant, metav1.ConditionUnknown, gatewayClaimPendingReason, "waiting for claim")
				if holder == "unpublished" {
					tenant.Status.GatewayRef = maasv1alpha1.TenantGatewayRef{}
				}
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
			case "owner-unknown":
				config := &maasv1alpha1.MaasTenantConfig{}
				g.Expect(policy.Get(ctx, client.ObjectKey{Namespace: ownTenantNS, Name: maasv1alpha1.MaasTenantConfigInstanceName}, config)).To(Succeed())
				config.Annotations = nil
				g.Expect(policy.Update(ctx, config)).To(Succeed())
				live, ok := policy.Client.(client.WithWatch)
				g.Expect(ok).To(BeTrue())
				// The API server client rejects an empty name, the fake client does not find it.
				policy.apiReader = interceptor.NewClient(live, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if key.Name == "" {
							return errors.New("resource name may not be empty")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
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
			waits := holder == "moving" || holder == "unpublished"
			if waits {
				g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))
				g.Expect(policy.Get(ctx, policy.req.NamespacedName, parent)).To(Succeed())
				g.Expect(parent.Finalizers).To(ContainElement(maasAuthPolicyFinalizer))
				g.Expect(policy.status().Phase).To(Equal(maasv1alpha1.PhasePending))
				g.Expect(apimeta.FindStatusCondition(parent.Status.Conditions, "Ready").Message).To(MatchRegexp("Waiting for .* before removing legacy policies"))
				if holder == "unpublished" {
					tenant := &maasv1alpha1.AITenant{}
					g.Expect(policy.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: "own"}, tenant)).To(Succeed())
					tenant.Status.GatewayRef = ownGateway
					g.Expect(policy.Update(ctx, tenant)).To(Succeed())
				}
				g.Expect(policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
				claim.Annotations[aitenantNameAnnotation] = "own"
				g.Expect(policy.Create(ctx, claim)).To(Succeed())
				_, err = policy.Reconcile(ctx, policy.req)
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(apierrors.IsNotFound(policy.Get(ctx, policy.req.NamespacedName, parent))).To(BeTrue())
			err = policy.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)
			if holder == "own" || waits {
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
