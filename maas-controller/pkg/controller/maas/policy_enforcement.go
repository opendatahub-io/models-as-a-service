package maas

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

const (
	// The policy engine can report Enforced=False with reason Unknown during
	// reconciliation or an outage. MaaS waits this long before reporting NotEnforced.
	enforcementConfirmTimeout = 2 * time.Minute
	enforcementReasonUnknown  = "Unknown"
)

// enforcement holds the condition fields MaaS reports for a policy.
type enforcement struct {
	Status  metav1.ConditionStatus
	Reason  string
	Message string
	// RetryAfter is set when Status changes with time alone. No event arrives then.
	RetryAfter time.Duration
}

// fetchPolicyEnforcement reads the policy for target. On a read error it
// returns an Unknown condition alongside the error.
func fetchPolicyEnforcement(
	ctx context.Context,
	c client.Reader,
	gvk schema.GroupVersionKind,
	key client.ObjectKey,
	target gatewayapiv1.LocalPolicyTargetReference,
	now time.Time,
) (enforcement, error) {
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(gvk)
	if err := c.Get(ctx, key, policy); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return enforcement{
				Status:  metav1.ConditionFalse,
				Reason:  string(maasv1alpha1.ReasonNotFound),
				Message: fmt.Sprintf("%s %s does not exist", gvk.Kind, key),
			}, nil
		}
		err = fmt.Errorf("get %s %s: %w", gvk.Kind, key, err)
		return enforcement{
			Status:  metav1.ConditionUnknown,
			Reason:  string(maasv1alpha1.ReasonGetFailed),
			Message: err.Error(),
		}, err
	}
	return policyEnforcement(policy, target, now), nil
}

// policyEnforcement checks whether the policy engine confirms enforcement at the
// policy's current generation. Kuadrant reports Enforced=True also when another
// policy overrides this one on some routes, so True does not cover every route.
// Use the condition reason to keep messages stable when the policy engine
// changes the order of details in its report.
func policyEnforcement(policy *unstructured.Unstructured, target gatewayapiv1.LocalPolicyTargetReference, now time.Time) enforcement {
	status := policyStatusOf(policy)
	accepted := apimeta.FindStatusCondition(status.Conditions, "Accepted")
	enforced := apimeta.FindStatusCondition(status.Conditions, "Enforced")
	name := fmt.Sprintf("%s %s", policy.GetKind(), client.ObjectKeyFromObject(policy))

	unconfirmed := func(message string, retryAfter time.Duration) enforcement {
		return enforcement{Status: metav1.ConditionUnknown, Reason: maasv1alpha1.ReasonEnforcementUnconfirmed, Message: message, RetryAfter: retryAfter}
	}
	switch {
	case !targetsAllOf(policy, target):
		return enforcement{
			Status:  metav1.ConditionFalse,
			Reason:  string(maasv1alpha1.ReasonNotFound),
			Message: fmt.Sprintf("%s does not apply to the whole %s %s", name, target.Kind, target.Name),
		}
	case status.ObservedGeneration != policy.GetGeneration():
		return unconfirmed(name+" has no status for its current generation", 0)
	case accepted != nil && accepted.Status == metav1.ConditionFalse:
		return enforcement{
			Status:  metav1.ConditionFalse,
			Reason:  string(maasv1alpha1.ReasonNotAccepted),
			Message: fmt.Sprintf("%s is not accepted (%s)", name, accepted.Reason),
		}
	case enforced == nil:
		return unconfirmed(name+" does not report enforcement yet", 0)
	case enforced.Status == metav1.ConditionTrue:
		return enforcement{
			Status:  metav1.ConditionTrue,
			Reason:  string(maasv1alpha1.ReasonEnforced),
			Message: name + " is enforced",
		}
	}

	// Measure from the Enforced transition so edits and reason changes
	// leave the original deadline in place.
	remaining := enforcementConfirmTimeout - now.Sub(enforced.LastTransitionTime.Time)
	if enforced.Reason == enforcementReasonUnknown && remaining > 0 {
		return unconfirmed(name+" is not enforced yet", remaining)
	}
	return enforcement{
		Status:  metav1.ConditionFalse,
		Reason:  string(maasv1alpha1.ReasonNotEnforced),
		Message: fmt.Sprintf("%s is not enforced (%s)", name, enforced.Reason),
	}
}

// targetsAllOf is false for another target and for a single section of target.
func targetsAllOf(policy *unstructured.Unstructured, target gatewayapiv1.LocalPolicyTargetReference) bool {
	ref, _, _ := unstructured.NestedStringMap(policy.Object, "spec", "targetRef")
	return maps.Equal(ref, map[string]string{
		"group": string(target.Group), "kind": string(target.Kind), "name": string(target.Name),
	})
}

// policyEnforcementChangedPredicate includes updates where the policy engine
// acknowledges a new generation without changing the conditions.
type policyEnforcementChangedPredicate struct {
	predicate.Funcs
}

func (policyEnforcementChangedPredicate) Update(e event.UpdateEvent) bool {
	before, after := policyStatusOf(e.ObjectOld), policyStatusOf(e.ObjectNew)
	// A relist can deliver a replacement at the same generation as one update.
	return uidChanged(e) || e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
		before.ObservedGeneration != after.ObservedGeneration ||
		!sameConditions(before.Conditions, after.Conditions)
}

// Ignore message churn. The transition time matters only when it sets the
// enforcement deadline, which can restart during a gap in the watch.
func sameConditions(a, b []metav1.Condition) bool {
	return slices.EqualFunc(a, b, func(a, b metav1.Condition) bool {
		if a.Type != b.Type || a.Status != b.Status || a.Reason != b.Reason {
			return false
		}
		if a.Type == "Enforced" && a.Status != metav1.ConditionTrue && a.Reason == enforcementReasonUnknown {
			return a.LastTransitionTime.Equal(&b.LastTransitionTime)
		}
		return true
	})
}

type policyStatus struct {
	ObservedGeneration int64              `json:"observedGeneration"`
	Conditions         []metav1.Condition `json:"conditions"`
}

// policyStatusOf returns the zero value for missing or unreadable status.
func policyStatusOf(obj client.Object) policyStatus {
	policy, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return policyStatus{}
	}
	fields, _, _ := unstructured.NestedMap(policy.Object, "status")
	var status policyStatus
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(fields, &status); err != nil {
		return policyStatus{}
	}
	return status
}
