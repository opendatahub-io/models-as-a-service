//nolint:testpackage
package maas

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	. "github.com/onsi/gomega"
)

var authPolicyGVK = schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"}

// reportedStatus is what the policy engine reports on a policy.
type reportedStatus struct {
	behind   int64 // generations the status lags
	accepted string
	enforced string // empty when the engine doesn't mention enforcement
	reason   string // of the Enforced condition
	since    time.Duration
}

var reportedEnforced = reportedStatus{accepted: "True", enforced: "True", reason: "Enforced"}

func (s reportedStatus) applyTo(policy *unstructured.Unstructured, now time.Time) {
	condition := func(conditionType, status, reason string) any {
		return map[string]any{
			"type": conditionType, "status": status, "reason": reason, "message": "from the engine",
			"lastTransitionTime": now.Add(-s.since).UTC().Format(time.RFC3339),
		}
	}
	conditions := []any{condition("Accepted", s.accepted, "Accepted")}
	if s.enforced != "" {
		conditions = append(conditions, condition("Enforced", s.enforced, s.reason))
	}
	policy.Object["status"] = map[string]any{
		"observedGeneration": policy.GetGeneration() - s.behind,
		"conditions":         conditions,
	}
}

var testTarget = gatewayapiv1.LocalPolicyTargetReference{Group: gatewayapiv1.GroupName, Kind: "Gateway", Name: "gateway"}

func targetRef(target gatewayapiv1.LocalPolicyTargetReference) map[string]any {
	return map[string]any{"group": string(target.Group), "kind": string(target.Kind), "name": string(target.Name)}
}

func policyWithStatus(status reportedStatus, now time.Time) *unstructured.Unstructured {
	policy := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"targetRef": targetRef(testTarget)}}}
	policy.SetGroupVersionKind(authPolicyGVK)
	policy.SetNamespace("gateway-ns")
	policy.SetName("policy")
	policy.SetGeneration(3)
	status.applyTo(policy, now)
	return policy
}

func TestPolicyEnforcement(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	notYet := func(since time.Duration) reportedStatus {
		return reportedStatus{accepted: "True", enforced: "False", reason: "Unknown", since: since}
	}

	for _, tc := range []struct {
		name       string
		status     reportedStatus
		wantStatus metav1.ConditionStatus
		wantReason string
		wantRetry  time.Duration
	}{
		{name: "enforced", status: reportedEnforced, wantStatus: "True", wantReason: "Enforced"},
		{name: "enforced for an older generation", status: reportedStatus{behind: 1, accepted: "True", enforced: "True"}, wantStatus: "Unknown", wantReason: "EnforcementUnconfirmed"},
		{name: "enforcement not mentioned", status: reportedStatus{accepted: "True"}, wantStatus: "Unknown", wantReason: "EnforcementUnconfirmed"},
		{name: "not yet", status: notYet(0), wantStatus: "Unknown", wantReason: "EnforcementUnconfirmed", wantRetry: 2 * time.Minute},
		{name: "not yet, one second left", status: notYet(119 * time.Second), wantStatus: "Unknown", wantReason: "EnforcementUnconfirmed", wantRetry: time.Second},
		{name: "not yet, time is over", status: notYet(2 * time.Minute), wantStatus: "False", wantReason: "NotEnforced"},
		{name: "another reason", status: reportedStatus{accepted: "True", enforced: "False", reason: "Overridden"}, wantStatus: "False", wantReason: "NotEnforced"},
		{name: "rejected", status: reportedStatus{accepted: "False"}, wantStatus: "False", wantReason: "NotAccepted"},
		{name: "rejected in an older generation", status: reportedStatus{behind: 1, accepted: "False"}, wantStatus: "Unknown", wantReason: "EnforcementUnconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			got := policyEnforcement(policyWithStatus(tc.status, now), testTarget, now)

			g.Expect(got.Status).To(Equal(tc.wantStatus))
			g.Expect(got.Reason).To(Equal(tc.wantReason))
			g.Expect(got.RetryAfter).To(Equal(tc.wantRetry))
			g.Expect(got.Message).To(HavePrefix("AuthPolicy gateway-ns/policy "))
			g.Expect(got.Message).NotTo(ContainSubstring("from the engine"))
		})
	}
}

// TestPolicyEnforcement_Target shows that an enforced policy only counts when it applies to the
// whole target.
func TestPolicyEnforcement_Target(t *testing.T) {
	for name, ref := range map[string]map[string]any{
		"none":            nil,
		"another group":   {"group": "example.com", "kind": "Gateway", "name": "gateway"},
		"another kind":    {"group": gatewayapiv1.GroupName, "kind": "HTTPRoute", "name": "gateway"},
		"another Gateway": {"group": gatewayapiv1.GroupName, "kind": "Gateway", "name": "other"},
		"one listener":    {"group": gatewayapiv1.GroupName, "kind": "Gateway", "name": "gateway", "sectionName": "https"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			policy := policyWithStatus(reportedEnforced, time.Now())
			policy.Object["spec"] = map[string]any{"targetRef": ref}

			got := policyEnforcement(policy, testTarget, time.Now())

			g.Expect(got.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(got.Reason).To(Equal("NotFound"))
			g.Expect(got.Message).To(Equal("AuthPolicy gateway-ns/policy does not apply to the whole Gateway gateway"))
		})
	}
}

func TestFetchPolicyEnforcement(t *testing.T) {
	errRead := errors.New("no answer")

	for name, tc := range map[string]struct {
		readErr    error
		wantErr    error
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		"exists":             {wantStatus: "True", wantReason: "Enforced"},
		"does not exist":     {readErr: apierrors.NewNotFound(schema.GroupResource{Resource: "authpolicies"}, "policy"), wantStatus: "False", wantReason: "NotFound"},
		"engine not present": {readErr: &apimeta.NoKindMatchError{GroupKind: authPolicyGVK.GroupKind()}, wantStatus: "False", wantReason: "NotFound"},
		"cannot be read":     {readErr: errRead, wantErr: errRead, wantStatus: "Unknown", wantReason: "GetFailed"},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			policy := policyWithStatus(reportedEnforced, time.Now())
			c := fake.NewClientBuilder().WithObjects(policy).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.readErr != nil {
						return tc.readErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()

			got, err := fetchPolicyEnforcement(t.Context(), c, authPolicyGVK, client.ObjectKeyFromObject(policy), testTarget, time.Now())

			if tc.wantErr != nil {
				g.Expect(err).To(MatchError(tc.wantErr))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(got.Status).To(Equal(tc.wantStatus))
			g.Expect(got.Reason).To(Equal(tc.wantReason))
		})
	}
}

// A relist can collapse a delete and create, or a brief recovery, into one update.
func TestPolicyEnforcementChangedPredicate_Relist(t *testing.T) {
	g := NewWithT(t)
	now := time.Now()
	before := policyWithStatus(reportedEnforced, now)
	before.SetUID("old")
	after := before.DeepCopy()
	after.SetUID("replacement")
	g.Expect(unstructured.SetNestedField(after.Object, "listener", "spec", "targetRef", "sectionName")).To(Succeed())
	g.Expect(policyEnforcementChangedPredicate{}.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeTrue())

	waiting := reportedStatus{accepted: "True", enforced: "False", reason: "Unknown"}
	before = policyWithStatus(waiting, now.Add(-3*time.Minute))
	after = policyWithStatus(waiting, now)
	g.Expect(policyEnforcementChangedPredicate{}.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeTrue())
}

func TestPolicyEnforcementChangedPredicate_IgnoresMessages(t *testing.T) {
	g := NewWithT(t)
	before := policyWithStatus(reportedStatus{accepted: "True", enforced: "False", reason: "Unknown"}, time.Now())
	after := before.DeepCopy()
	conditions, _, err := unstructured.NestedSlice(after.Object, "status", "conditions")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(unstructured.SetNestedField(conditions[1].(map[string]any), "the same components in another order", "message")).To(Succeed()) //nolint:forcetypeassert,errcheck
	g.Expect(unstructured.SetNestedSlice(after.Object, conditions, "status", "conditions")).To(Succeed())

	g.Expect(policyEnforcementChangedPredicate{}.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeFalse())
}
