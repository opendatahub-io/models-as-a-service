package subscription_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
)

const phaseInvalid = "Invalid"

// readyCondition is the Ready condition that maas-controller writes together with phase.
func readyCondition(phase string) map[string]any {
	ready := map[string][2]string{
		phaseActive:   {"True", "Reconciled"},
		phaseDegraded: {"False", "PartialFailure"},
		phaseFailed:   {"False", "ReconcileFailed"},
		phaseInvalid:  {"False", "InvalidSpec"},
		phasePending:  {"Unknown", "Unknown"},
	}[phase]
	return map[string]any{"type": "Ready", "status": ready[0], "reason": ready[1], "message": "test"}
}

// TestReadyReasonsInSync ties the fixtures exercised against the selector to
// the controller's wire values. The controller lives in a separate Go module.
func TestReadyReasonsInSync(t *testing.T) {
	controller := filepath.Join("..", "..", "..", "maas-controller")
	if _, err := os.Stat(controller); os.IsNotExist(err) {
		t.Skip("maas-controller is not checked out alongside maas-api")
	}
	src, err := os.ReadFile(filepath.Join(controller, "api", "maas", "v1alpha1", "common_types.go"))
	require.NoError(t, err)

	for phase, name := range map[string]string{
		phaseDegraded: "ReasonPartialFailure",
		phaseFailed:   "ReasonReconcileFailed",
		phaseInvalid:  "ReasonInvalidSpec",
	} {
		declaration := regexp.MustCompile(`(?m)^\s*` + name + `\s+ConditionReason\s*=\s*"([^"]+)"`)
		match := declaration.FindSubmatch(src)
		require.NotNil(t, match, "missing controller declaration for %s", name)
		assert.Equal(t, readyCondition(phase)["reason"], string(match[1]), "controller %s must match maas-api for %s", name, phase)
	}
}

// statusAnswers are the answers that depend on the status of a subscription.
type statusAnswers struct {
	inference map[string]any
	createKey *subscription.ModelUnhealthyError
	listed    bool
}

// answersFromPhase describes the expected responses for each derived phase.
func answersFromPhase(phase string, limitReady bool) statusAnswers {
	usable := phase == phaseActive || phase == phaseDegraded
	// Pin the gateway's JSON keys independently of SelectResponse. Even an
	// unreconciled subscription must return an empty phase and ready=false.
	inference := map[string]any{
		"accessAllowed": false,
		"phase":         phase,
		"ready":         phase == phaseActive,
	}
	switch {
	case !usable:
		inference["error"] = "model_unhealthy"
		inference["message"] = fmt.Sprintf("subscription is in %s phase (allowed: Active, Degraded)", cmp.Or(phase, "unreconciled"))
	case phase == phaseDegraded && !limitReady:
		inference["error"] = "model_unhealthy"
		inference["message"] = "subscription rate limiting policies are not ready"
	default:
		inference["name"] = "sub"
		inference["namespace"] = "test-ns"
		inference["accessAllowed"] = true
		inference["resolvedModel"] = "ns/model-a"
		inference["priorityClass"] = "critical"
		inference["identityResolutionOutcome"] = "subscription"
	}
	answers := statusAnswers{inference: inference, listed: usable}
	keyRefusals := map[string]string{
		"":          "subscription is unreconciled (no Ready condition)",
		phaseFailed: "subscription is in Failed phase (cannot create API keys)",
	}
	if message, refused := keyRefusals[phase]; refused {
		answers.createKey = &subscription.ModelUnhealthyError{
			Subscription: "sub", Phase: phase, Reason: "SubscriptionNotReady", Message: message,
		}
	}
	return answers
}

func checkMaaSAPI(t *testing.T, sub *unstructured.Unstructured, want statusAnswers) {
	t.Helper()
	lister := &fakeLister{subscriptions: []*unstructured.Unstructured{sub}}
	log := logger.New(false)
	checker := &fakeAccessChecker{authorized: map[authpolicy.ModelKey]bool{
		{Namespace: "ns", Name: "model-a"}: true,
	}}
	body, err := json.Marshal(want.inference)
	require.NoError(t, err)

	// The service path must resolve to the subscription's model ref before the
	// per-model rate limit check, including for objects written before the rename.
	for _, kind := range []string{"LLMInferenceService", "llmisvc"} {
		ref := createMaaSModelRef("model-a", "ns", kind)
		require.NoError(t, unstructured.SetNestedField(ref.Object, "backend", "spec", "modelRef", "name"))
		selector := subscription.NewSelector(log, lister, &fakeModelLister{items: []*unstructured.Unstructured{ref}}, checker)
		handler := subscription.NewHandler(log, selector, nil)
		for _, model := range []string{"ns/model-a", "ns/backend"} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			request := fmt.Sprintf(`{"groups":["g1"],"username":"alice","requestedSubscription":"sub","requestedModel":%q}`, model)
			c.Request = httptest.NewRequest(http.MethodPost, "/internal/v1/subscriptions/select", strings.NewReader(request))
			handler.SelectSubscription(c)
			require.Equal(t, http.StatusOK, w.Code, "%s %s", kind, model)
			assert.JSONEq(t, string(body), w.Body.String(), "%s %s", kind, model)
		}
	}

	selector := subscription.NewSelector(log, lister, nil, checker)
	//nolint:unqueryvet,nolintlint // False positive - not a SQL query
	_, err = selector.Select([]string{"g1"}, "alice", "sub", "")
	if want.createKey == nil {
		require.NoError(t, err)
	} else {
		var unhealthy *subscription.ModelUnhealthyError
		require.ErrorAs(t, err, &unhealthy)
		assert.Equal(t, want.createKey, unhealthy)
	}
	listed, err := selector.GetAllAccessible([]string{"g1"}, "alice")
	require.NoError(t, err)
	assert.Equal(t, want.listed, len(listed) == 1)
}

// The Ready condition gives the same answers as the phase that maas-controller writes in the
// same update, also when the last reported status is for an older generation.
func TestReadyConditionGivesTheAnswersOfPhase(t *testing.T) {
	tests := []struct {
		name  string
		phase string
		ready map[string]any
	}{
		{name: "Active", phase: phaseActive, ready: readyCondition(phaseActive)},
		{name: "Degraded", phase: phaseDegraded, ready: readyCondition(phaseDegraded)},
		{name: "Failed", phase: phaseFailed, ready: readyCondition(phaseFailed)},
		{name: "Invalid", phase: phaseInvalid, ready: readyCondition(phaseInvalid)},
		{name: "Pending", phase: phasePending, ready: readyCondition(phasePending)},
		{name: "reason unknown to maas-api", phase: phasePending, ready: map[string]any{"type": "Ready", "status": "False", "reason": "Pending"}},
		{name: "Unknown with the reason of Degraded", phase: phasePending, ready: map[string]any{"type": "Ready", "status": "Unknown", "reason": "PartialFailure"}},
		{name: "Unknown with the reason of Failed", phase: phasePending, ready: map[string]any{"type": "Ready", "status": "Unknown", "reason": "ReconcileFailed"}},
		{name: "Unknown with the reason of Invalid", phase: phasePending, ready: map[string]any{"type": "Ready", "status": "Unknown", "reason": "InvalidSpec"}},
		{name: "True with the reason of Degraded", phase: phaseActive, ready: map[string]any{"type": "Ready", "status": "True", "reason": "PartialFailure"}},
		{name: "not reconciled"},
	}

	t.Run("empty status", func(t *testing.T) {
		sub := createSubscriptionWithTRLPStatus("sub", []string{"g1"}, "",
			[]map[string]any{{"name": "model-a", "namespace": "ns"}}, nil)
		unstructured.RemoveNestedField(sub.Object, "status")
		checkMaaSAPI(t, sub, answersFromPhase("", false))
	})

	for _, tt := range tests {
		for _, limit := range []string{"ready", "unready", "missing"} {
			for _, observedGeneration := range []int64{2, 1} {
				for _, withPhase := range []bool{true, false} {
					name := fmt.Sprintf("%s/limit=%s/observedGeneration=%d/withPhase=%t", tt.name, limit, observedGeneration, withPhase)
					t.Run(name, func(t *testing.T) {
						sub := createSubscriptionWithTRLPStatus("sub", []string{"g1"}, tt.phase,
							[]map[string]any{{"name": "model-a", "namespace": "ns", "ready": true}},
							[]map[string]any{{"model": "model-a", "name": "maas-trlp-model-a", "namespace": "ns", "ready": limit == "ready"}})
						if limit == "missing" {
							unstructured.RemoveNestedField(sub.Object, "status", "tokenRateLimitStatuses")
						}
						sub.SetGeneration(2)
						// The scan for duplicate priorities can write its condition before the first Ready.
						conditions := []any{map[string]any{"type": "SpecPriorityDuplicate", "status": "True", "reason": "SharedPriority"}}
						if tt.ready != nil {
							tt.ready["observedGeneration"] = observedGeneration
							conditions = append(conditions, tt.ready)
						}
						require.NoError(t, unstructured.SetNestedSlice(sub.Object, conditions, "status", "conditions"))
						if !withPhase {
							unstructured.RemoveNestedField(sub.Object, "status", "phase")
						}

						checkMaaSAPI(t, sub, answersFromPhase(tt.phase, limit == "ready"))
					})
				}
			}
		}
	}
}

// maas-controller never writes a phase that contradicts Ready, so the answers show which one maas-api reads.
func TestReadyConditionDecidesAgainstPhase(t *testing.T) {
	t.Run("Active without a Ready condition", func(t *testing.T) {
		sub := createSubscriptionWithTRLPStatus("sub", []string{"g1"}, phaseActive,
			[]map[string]any{{"name": "model-a", "namespace": "ns"}}, nil)
		unstructured.RemoveNestedField(sub.Object, "status", "conditions")
		checkMaaSAPI(t, sub, answersFromPhase("", false))
	})

	for _, tt := range []struct{ phase, ready string }{
		{phase: phaseActive, ready: phaseFailed},
		{phase: phaseFailed, ready: phaseActive},
	} {
		t.Run(fmt.Sprintf("phase %s with the condition of %s", tt.phase, tt.ready), func(t *testing.T) {
			sub := createSubscriptionWithTRLPStatus("sub", []string{"g1"}, tt.phase,
				[]map[string]any{{"name": "model-a", "namespace": "ns", "ready": true}},
				[]map[string]any{{"model": "model-a", "name": "maas-trlp-model-a", "namespace": "ns", "ready": true}})
			require.NoError(t, unstructured.SetNestedSlice(sub.Object, []any{readyCondition(tt.ready)}, "status", "conditions"))

			checkMaaSAPI(t, sub, answersFromPhase(tt.ready, true))
		})
	}
}
