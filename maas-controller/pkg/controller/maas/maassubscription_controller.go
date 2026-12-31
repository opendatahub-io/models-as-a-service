/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package maas

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	kservev1alpha2 "github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	llmdv1alpha2 "github.com/llm-d/llm-d-router/apix/v1alpha2"
	batcv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/oteljson"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// MaaSSubscriptionReconciler reconciles a MaaSSubscription object
type MaaSSubscriptionReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader bypasses the cache for cleanup Job reads. The controller does
	// not watch Jobs and therefore must not require list/watch permission.
	// Finalizer cleanup also lists InferenceObjectives with it, so an objective
	// the cache has not seen yet is not missed.
	APIReader client.Reader
	// AppNamespace is where per-tenant maas-api Services and cleanup Jobs run.
	AppNamespace string
	// IsXKS indicates that no OpenShift SCC assigns a UID to revocation Jobs.
	IsXKS bool
	// Recorder emits Kubernetes events for API-key cleanup and InferenceObjective failures.
	Recorder events.EventRecorder

	// DefaultTenantNamespace is the legacy single-tenant namespace (default
	// "models-as-a-service"). Used together with the AITenant label to decide
	// whether a namespace is a valid tenant namespace.
	DefaultTenantNamespace string
	// TenantNamespaceDiscoveryEnabled enables AITenant-labeled tenant namespaces.
	TenantNamespaceDiscoveryEnabled bool
	// GatewayName and GatewayNamespace are used as the legacy fallback when a
	// Tenant does not yet carry spec.gatewayRef.
	GatewayName      string
	GatewayNamespace string
	// SubscriptionIdentityCleanupEnabled gates the finalizer's migration from
	// legacy name-based revocation to identity-aware absence recording.
	SubscriptionIdentityCleanupEnabled bool
	// SubscriptionIdentityMode is the controller-wide identity lifecycle phase.
	// Tenant API-keys configuration cannot override it.
	SubscriptionIdentityMode string
	// MaxConcurrentReconciles is the maximum number of concurrent Reconciles which can be run.
	// Defaults to 1 if not set.
	MaxConcurrentReconciles int
	// inferenceObjectivesUnavailable is set while the InferenceObjective CRD is not
	// installed, so reconciles skip the InferenceObjective pass.
	inferenceObjectivesUnavailable atomic.Bool
}

//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maassubscriptions,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maassubscriptions/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maassubscriptions/finalizers,verbs=update
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasmodelrefs,verbs=get;list;watch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=aitenants,verbs=get;list;watch
//+kubebuilder:rbac:groups=kuadrant.io,resources=tokenratelimitpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/finalizers,verbs=update
//+kubebuilder:rbac:groups=llm-d.ai,resources=inferenceobjectives,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=serving.kserve.io,resources=llminferenceservices,verbs=get;list;watch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maastenantconfigs;tenants,verbs=get;list;watch

const (
	maasSubscriptionFinalizer = "maas.opendatahub.io/subscription-cleanup"
	// retainAPIKeysOnDeleteAnnotation lets an external owner retain API keys
	// when a projected copy is removed from one cluster. It must be present
	// before deletion starts; it is not a cancellation token for a revocation
	// Job that has already been created.
	retainAPIKeysOnDeleteAnnotation = "maas.opendatahub.io/retain-api-keys-on-delete" //nolint:gosec // Annotation name, not a credential.
	// modelRefIndexKey is the field index key for looking up MaaSSubscriptions by model reference.
	// The index value format is "namespace/name" of the model.
	modelRefIndexKey = "spec.modelRef"

	// maxTokenRateLimit caps the token limit to prevent Kuadrant validation failures.
	// Values above this are unreasonable for any practical rate-limiting scenario.
	maxTokenRateLimit int64 = 1_000_000_000 // 1 billion tokens

	// maxWindowSeconds caps the window duration to 366 days (one leap year) to prevent
	// unreasonably large windows from reaching Kuadrant. 8784h fits the CRD pattern
	// ^[1-9]\d{0,3}(s|m|h)$.
	maxWindowSeconds int64 = 366 * 24 * 3600 // 366 days (leap year) in seconds

	trlpLabelModel            = "maas.opendatahub.io/model"
	trlpLabelModelNamespace   = "maas.opendatahub.io/model-namespace"
	trlpLabelGatewayName      = "maas.opendatahub.io/gateway-name"
	trlpLabelGatewayNamespace = "maas.opendatahub.io/gateway-namespace"
)

var windowPattern = regexp.MustCompile(`^[1-9]\d{0,3}(s|m|h)$`)

// validateTokenRateLimit checks if a token rate limit has reasonable values that
// Kuadrant will accept. Returns an error describing the issue if invalid.
func validateTokenRateLimit(limit int64, window string) error {
	if limit <= 0 {
		return fmt.Errorf("token limit %d must be positive", limit)
	}
	if limit > maxTokenRateLimit {
		return fmt.Errorf("token limit %d exceeds maximum allowed value %d", limit, maxTokenRateLimit)
	}

	matches := windowPattern.FindStringSubmatch(window)
	if len(matches) != 2 {
		return fmt.Errorf("invalid window format %q: expected a positive number followed by s, m, or h (e.g. \"1h\", \"30m\")", window)
	}

	// Extract numeric part (everything except the last character).
	unit := matches[1]
	numStr := window[:len(window)-len(unit)]
	value, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid window numeric value %q: %w", numStr, err)
	}

	var seconds int64
	switch unit {
	case "s":
		seconds = value
	case "m":
		seconds = value * 60
	case "h":
		seconds = value * 3600
	}

	if seconds > maxWindowSeconds {
		return fmt.Errorf("window %q (%d seconds) exceeds maximum allowed duration (%d seconds)", window, seconds, maxWindowSeconds)
	}

	return nil
}

// errNoTokenBudget reports a model reference with neither tokenRateLimits nor
// unlimited set. The CRD rejects such a reference, so it only reaches the
// controller when that validation was bypassed.
var errNoTokenBudget = errors.New("model reference sets neither tokenRateLimits nor unlimited")

// modelRefTokenRates returns the TRLP rates for a model reference, or
// unlimited=true when it has no token budget.
//
// The CRD makes unlimited and tokenRateLimits mutually exclusive. Should a
// reference bypass that validation, the declared limits win as the
// restrictive choice.
func modelRefTokenRates(mRef maasv1alpha1.ModelSubscriptionRef) (rates []any, unlimited bool, err error) {
	if len(mRef.TokenRateLimits) == 0 {
		if mRef.Unlimited {
			return nil, true, nil
		}
		return nil, false, errNoTokenBudget
	}
	for _, trl := range mRef.TokenRateLimits {
		if err := validateTokenRateLimit(trl.Limit, trl.Window); err != nil {
			return nil, false, err
		}
		rates = append(rates, map[string]any{"limit": trl.Limit, "window": trl.Window})
	}
	return rates, false, nil
}

// unlimitedLimitName is the TRLP limit key shared by the unlimited
// subscriptions of a model. Rate-group keys are "tokens-<limit>-per-<window>"
// with a positive numeric limit, so it cannot collide with one.
const unlimitedLimitName = "tokens-unlimited"

// unlimitedTokenLimit returns the TRLP limit matching the given
// subscriptions' rate-limit identities (short selected_subscription_id for
// new CRs, selected_subscription_key for legacy ones).
//
// Without rates, Limitador enforces nothing and keeps no counters, but the
// wasm-shim still sends check and report calls for matching requests, and
// those produce the authorized_hits usage metric. Kuadrant copies every limit
// into every ActionSet of the gateway's WasmPlugin, so one shared limit costs a
// predicate clause per unlimited subscription instead of a whole limit
// (RHOAIENG-95277). It also keeps the TRLP non-empty when every subscription
// on the model is unlimited: Kuadrant rejects a TRLP without limits, and a
// route without one falls back to gateway-default-deny.
//
// Mixed legacy/short members share this limit: there are no counters to
// preserve, so splitting would only grow the wasm config.
//
// rates and counters stay unset: a nil slice is written as null, which the API
// server drops, so the no-op update check would never match.
func unlimitedTokenLimit(members []subInfo) map[string]any {
	matches := make([]string, 0, len(members))
	for _, si := range members {
		matches = append(matches, subscriptionSelectClause(si))
	}
	sort.Strings(matches)
	return map[string]any{
		"when": []any{
			map[string]any{
				"predicate": "(" + strings.Join(matches, " || ") + ") && " + modelDiscoveryExemption,
			},
		},
	}
}

// ConditionSpecPriorityDuplicate is set True when another MaaSSubscription in the same namespace shares the same spec.priority
// (API key mint and selector use deterministic tie-break; admins should set distinct priorities).
const ConditionSpecPriorityDuplicate = "SpecPriorityDuplicate"

// validateModelRefs checks each model reference and returns per-model status.
func (r *MaaSSubscriptionReconciler) validateModelRefs(ctx context.Context, subscription *maasv1alpha1.MaaSSubscription) []maasv1alpha1.ModelRefStatus {
	statuses := make([]maasv1alpha1.ModelRefStatus, 0, len(subscription.Spec.ModelRefs))
	seen := make(map[string]struct{})

	for _, ref := range subscription.Spec.ModelRefs {
		key := ref.Namespace + "/" + ref.Name
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}

		status := maasv1alpha1.ModelRefStatus{
			ResourceRefStatus: maasv1alpha1.ResourceRefStatus{
				Name:      ref.Name,
				Namespace: ref.Namespace,
			},
		}

		model := &maasv1alpha1.MaaSModelRef{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, model); err != nil {
			if apierrors.IsNotFound(err) {
				status.Ready = false
				status.Reason = maasv1alpha1.ReasonNotFound
				status.Message = fmt.Sprintf("MaaSModelRef %s/%s not found", ref.Namespace, ref.Name)
			} else {
				status.Ready = false
				status.Reason = maasv1alpha1.ReasonGetFailed
				status.Message = fmt.Sprintf("failed to get MaaSModelRef: %v", err)
			}
		} else {
			status.Ready = true
			status.Reason = maasv1alpha1.ReasonValid
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// checkTokenRateLimitHealth checks the health of generated TokenRateLimitPolicies.
func (r *MaaSSubscriptionReconciler) checkTokenRateLimitHealth(ctx context.Context, subscription *maasv1alpha1.MaaSSubscription) []maasv1alpha1.TokenRateLimitStatus {
	statuses := make([]maasv1alpha1.TokenRateLimitStatus, 0, len(subscription.Spec.ModelRefs))
	seen := make(map[string]struct{})
	gatewayRef, gatewayErr := tenantGatewayRefForNamespace(
		ctx,
		r.Client,
		subscription.Namespace,
		r.DefaultTenantNamespace,
		r.GatewayName,
		r.GatewayNamespace,
		r.TenantNamespaceDiscoveryEnabled,
	)

	for _, ref := range subscription.Spec.ModelRefs {
		key := ref.Namespace + "/" + ref.Name
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}

		policyName := fmt.Sprintf("maas-trlp-%s", ref.Name)
		status := maasv1alpha1.TokenRateLimitStatus{
			ResourceRefStatus: maasv1alpha1.ResourceRefStatus{
				Name:      policyName,
				Namespace: ref.Namespace,
			},
			Model: ref.Name,
		}

		// Find the TRLP for this model (TRLP lives in HTTPRoute namespace)
		httpRouteName, httpRouteNS, err := findHTTPRouteForModel(ctx, r.Client, ref.Namespace, ref.Name)
		if err != nil {
			// Record status even when HTTPRoute not found - makes diagnosing issues easier
			status.Ready = false
			if errors.Is(err, ErrHTTPRouteNotFound) || errors.Is(err, ErrModelNotFound) {
				status.Reason = maasv1alpha1.ReasonBackendNotReady
				status.Message = fmt.Sprintf("HTTPRoute not found yet; TokenRateLimitPolicy cannot be created: %v", err)
			} else {
				status.Reason = maasv1alpha1.ReasonGetFailed
				status.Message = fmt.Sprintf("failed to find HTTPRoute for model: %v", err)
			}
			statuses = append(statuses, status)
			continue
		}
		status.Namespace = httpRouteNS

		if gatewayErr != nil {
			status.Ready = false
			status.Reason = maasv1alpha1.ReasonGetFailed
			status.Message = fmt.Sprintf("failed to resolve tenant gateway for subscription namespace %s: %v", subscription.Namespace, gatewayErr)
			statuses = append(statuses, status)
			continue
		}
		if err := validateHTTPRouteReferencesGateway(ctx, r.Client, httpRouteName, httpRouteNS, gatewayRef); err != nil {
			status.Ready = false
			if errors.Is(err, ErrHTTPRouteNotOnTenantGateway) {
				status.Reason = maasv1alpha1.ReasonBackendNotReady
				status.Message = fmt.Sprintf("HTTPRoute is not attached to the subscription tenant gateway: %v", err)
			} else {
				status.Reason = maasv1alpha1.ReasonGetFailed
				status.Message = fmt.Sprintf("failed to validate HTTPRoute against tenant gateway: %v", err)
			}
			statuses = append(statuses, status)
			continue
		}

		gatewaySuffix := ""
		if gateway, ok, err := selectedGatewayForModel(ctx, r.Client, ref.Namespace, ref.Name); err == nil && ok {
			gatewaySuffix = fmt.Sprintf(" on gateway %s/%s", gateway.Namespace, gateway.Name)
		} else {
			route := &gatewayapiv1.HTTPRoute{}
			if err := r.Get(ctx, types.NamespacedName{Name: httpRouteName, Namespace: httpRouteNS}, route); err == nil {
				if gateway, ok := routeGatewayForTRLP(route); ok {
					gatewaySuffix = fmt.Sprintf(" on gateway %s/%s", gateway.Namespace, gateway.Name)
				}
			}
		}

		trlp := &unstructured.Unstructured{}
		trlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})

		if err := r.Get(ctx, types.NamespacedName{Name: policyName, Namespace: httpRouteNS}, trlp); err != nil {
			if apierrors.IsNotFound(err) {
				status.Ready = false
				status.Reason = maasv1alpha1.ReasonNotFound
				status.Message = "TokenRateLimitPolicy not created yet" + gatewaySuffix
			} else {
				status.Ready = false
				status.Reason = maasv1alpha1.ReasonGetFailed
				status.Message = fmt.Sprintf("failed to get TokenRateLimitPolicy: %v", err)
			}
		} else {
			// Check Accepted condition from TRLP status
			accepted, message := getTRLPAcceptedCondition(trlp)
			status.Ready = accepted
			if accepted {
				status.Reason = maasv1alpha1.ReasonAccepted
			} else {
				status.Reason = maasv1alpha1.ReasonNotAccepted
				status.Message = message + gatewaySuffix
			}
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// getTRLPAcceptedCondition extracts the Accepted condition from a TokenRateLimitPolicy.
func getTRLPAcceptedCondition(trlp *unstructured.Unstructured) (accepted bool, message string) {
	status, found, err := unstructured.NestedMap(trlp.Object, "status")
	if err != nil || !found {
		return false, "status not available"
	}

	conditions, found, err := unstructured.NestedSlice(status, "conditions")
	if err != nil || !found {
		return false, "conditions not found"
	}

	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if cond["type"] == "Accepted" {
			if cond["status"] == "True" {
				return true, ""
			}
			if msg, ok := cond["message"].(string); ok {
				return false, msg
			}
			return false, "Accepted condition is False"
		}
	}
	return false, "Accepted condition not found"
}

// deriveFinalPhase determines the subscription phase based on model and TRLP statuses.
func deriveFinalPhase(modelStatuses []maasv1alpha1.ModelRefStatus, trlpStatuses []maasv1alpha1.TokenRateLimitStatus) (phase maasv1alpha1.Phase, message string) {
	if len(modelStatuses) == 0 {
		return maasv1alpha1.PhaseFailed, "no model references specified"
	}

	// Build a set of models that validateModelRefs reported as valid
	validModelSet := make(map[string]struct{})
	var validModels, invalidModels int
	for _, s := range modelStatuses {
		if s.Ready {
			validModels++
			validModelSet[s.Name] = struct{}{}
		} else {
			invalidModels++
		}
	}

	// Check TRLP health
	// Also detect race condition: model reported as valid by validateModelRefs but
	// deleted before checkTokenRateLimitHealth ran (TRLP reports BackendNotReady)
	var healthyTRLPs, unhealthyTRLPs, modelsWithBackendIssues int
	for _, s := range trlpStatuses {
		if s.Ready {
			healthyTRLPs++
		} else {
			unhealthyTRLPs++
			// Only count as backend issue if the model was reported as valid
			// (avoids double-counting models already marked as invalid)
			if s.Reason == maasv1alpha1.ReasonBackendNotReady {
				if _, wasValid := validModelSet[s.Model]; wasValid {
					modelsWithBackendIssues++
				}
			}
		}
	}

	// Adjust counts for race condition: models thought to be valid but actually unavailable
	effectiveValidModels := validModels - modelsWithBackendIssues
	effectiveInvalidModels := invalidModels + modelsWithBackendIssues

	// All models invalid -> Failed
	if effectiveValidModels <= 0 {
		return maasv1alpha1.PhaseFailed, fmt.Sprintf("all %d model references are invalid or unavailable", len(modelStatuses))
	}

	// Partial model failure -> Degraded
	if effectiveInvalidModels > 0 {
		return maasv1alpha1.PhaseDegraded, fmt.Sprintf("%d of %d model references are invalid or unavailable", effectiveInvalidModels, len(modelStatuses))
	}

	// All models valid but some TRLPs unhealthy (not due to backend issues) -> Degraded
	trlpOnlyIssues := unhealthyTRLPs - modelsWithBackendIssues
	if trlpOnlyIssues > 0 {
		return maasv1alpha1.PhaseDegraded, fmt.Sprintf("%d of %d TokenRateLimitPolicies not accepted", trlpOnlyIssues, len(trlpStatuses))
	}

	return maasv1alpha1.PhaseActive, "successfully reconciled"
}

// Reconcile is part of the main kubernetes reconciliation loop
func (r *MaaSSubscriptionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = oteljson.IntoContext(ctx)
	log := oteljson.FromContext(ctx).WithValues("MaaSSubscription", req.NamespacedName)

	subscription := &maasv1alpha1.MaaSSubscription{}
	if err := r.Get(ctx, req.NamespacedName, subscription); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		log.Error(err, "unable to fetch MaaSSubscription")
		return ctrl.Result{}, err
	}

	// Handle deletion before tenant namespace gating. A namespace may lose its
	// discovery label while a CR is terminating; finalizer cleanup must still run.
	if !subscription.GetDeletionTimestamp().IsZero() {
		return r.handleDeletion(ctx, log, subscription)
	}

	isTenantNS, err := tenantNamespaceAllowed(ctx, r.Client, req.Namespace, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	if err != nil {
		log.Error(err, "failed to check tenant namespace")
		return ctrl.Result{}, err
	}
	if !isTenantNS {
		log.V(1).Info("ignoring MaaSSubscription in non-tenant namespace", "namespace", req.Namespace)
		return ctrl.Result{}, nil
	}

	// Handle no spec (e.g. legacy resources created before spec was required).
	// No finalizer needed — there are no TRLPs to clean up.
	if reflect.DeepEqual(subscription.Spec, maasv1alpha1.MaaSSubscriptionSpec{}) {
		statusSnapshot := subscription.Status.DeepCopy()
		return ctrl.Result{}, r.updateStatus(ctx, subscription, maasv1alpha1.PhaseInvalid, "spec is required", statusSnapshot)
	}

	// Classify sticky rate-limit identity before AddFinalizer so a brand-new
	// CR is not mistaken for an upgrade survivor. Persist the result on
	// status (GitOps-safe) before TRLP work so maas-api and peer reconciles
	// see the same scheme.
	wantIdentity := classifiedRateLimitIdentity(subscription)
	if !controllerutil.ContainsFinalizer(subscription, maasSubscriptionFinalizer) {
		controllerutil.AddFinalizer(subscription, maasSubscriptionFinalizer)
		if err := r.Update(ctx, subscription); err != nil {
			return ctrl.Result{}, err
		}
	}
	if subscription.Status.RateLimitIdentity != wantIdentity {
		patchBase := subscription.DeepCopy()
		subscription.Status.RateLimitIdentity = wantIdentity
		if err := r.Status().Patch(ctx, subscription, client.MergeFrom(patchBase)); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to persist rateLimitIdentity: %w", err)
		}
	}

	statusSnapshot := subscription.Status.DeepCopy()

	// Validate model references and populate per-model status
	modelStatuses := r.validateModelRefs(ctx, subscription)
	subscription.Status.ModelRefStatuses = modelStatuses

	// Reconcile InferenceObjectives before TokenRateLimitPolicies, so a TokenRateLimitPolicy
	// failure does not block them, and set their status for every status write below.
	io, ioErr := r.reconcileInferenceObjectives(ctx, log, subscription)
	if ioErr != nil {
		log.Error(ioErr, "failed to reconcile InferenceObjectives, will retry")
	}
	subscription.Status.FlowControlStatuses = io.Statuses
	ioCondition, ioDegraded, ioRequested := inferenceObjectivesCondition(subscription, io.Statuses)
	if ioRequested {
		apimeta.SetStatusCondition(&subscription.Status.Conditions, ioCondition)
	} else {
		apimeta.RemoveStatusCondition(&subscription.Status.Conditions, maasv1alpha1.ConditionInferenceObjectivesReady)
	}

	// Check if we have any valid models to proceed with TRLP reconciliation
	hasValidModels := false
	for _, s := range modelStatuses {
		if s.Ready {
			hasValidModels = true
			break
		}
	}

	// Only reconcile TRLPs if we have valid models
	if hasValidModels {
		// Reconcile TokenRateLimitPolicy for each model
		// IMPORTANT: TokenRateLimitPolicy targets the HTTPRoute for each model
		if err := r.reconcileTokenRateLimitPolicies(ctx, log, subscription); err != nil {
			log.Error(err, "failed to reconcile TokenRateLimitPolicies")
			subscription.Status.Phase = maasv1alpha1.PhaseFailed
			if statusErr := r.updateStatus(ctx, subscription, maasv1alpha1.PhaseFailed, fmt.Sprintf("failed to reconcile TokenRateLimitPolicies: %v", err), statusSnapshot); statusErr != nil {
				log.Error(statusErr, "failed to persist reconcile failure")
			}
			return ctrl.Result{}, errors.Join(err, ioErr)
		}
	} else {
		// No valid models - clean up any stale TRLPs from previous reconciliations
		if err := r.cleanupStaleTRLPs(ctx, log, subscription); err != nil {
			log.Error(err, "failed to clean up stale TokenRateLimitPolicies")
			if statusErr := r.updateStatus(ctx, subscription, maasv1alpha1.PhaseFailed, fmt.Sprintf("failed to clean up stale TokenRateLimitPolicies: %v", err), statusSnapshot); statusErr != nil {
				log.Error(statusErr, "failed to persist reconcile failure")
			}
			return ctrl.Result{}, errors.Join(err, ioErr)
		}
	}

	// Check TRLP health and populate status
	trlpStatuses := r.checkTokenRateLimitHealth(ctx, subscription)
	subscription.Status.TokenRateLimitStatuses = trlpStatuses

	// Correct stale modelRefStatuses: validateModelRefs may have reported a model
	// as valid (informer cache still had it) while the model is actually being
	// deleted (finalizer present). checkTokenRateLimitHealth detects this via
	// findHTTPRouteForModel's deletionTimestamp check and reports BackendNotReady.
	// Propagate that information back into modelRefStatuses so the status is
	// consistent with the derived phase.
	backendNotReady := make(map[string]string, len(trlpStatuses))
	for _, ts := range trlpStatuses {
		if ts.Reason == maasv1alpha1.ReasonBackendNotReady {
			backendNotReady[ts.Namespace+"/"+ts.Model] = ts.Message
		}
	}
	for i := range modelStatuses {
		if modelStatuses[i].Ready {
			if msg, found := backendNotReady[modelStatuses[i].Namespace+"/"+modelStatuses[i].Name]; found {
				modelStatuses[i].Ready = false
				modelStatuses[i].Reason = maasv1alpha1.ReasonNotFound
				modelStatuses[i].Message = msg
			}
		}
	}
	subscription.Status.ModelRefStatuses = modelStatuses

	// Derive final phase based on model and TRLP health
	phase, message := deriveFinalPhase(modelStatuses, trlpStatuses)
	// Request priority can degrade an Active subscription but never fail it.
	if phase == maasv1alpha1.PhaseActive && ioDegraded {
		phase, message = maasv1alpha1.PhaseDegraded, ioCondition.Message
	}
	if err := errors.Join(r.updateStatus(ctx, subscription, phase, message, statusSnapshot), ioErr); err != nil {
		// controller-runtime ignores the result when an error is returned.
		return ctrl.Result{}, err
	}
	if io.Conflict {
		// A foreign object holds an InferenceObjective name; the watch does not see it.
		return ctrl.Result{RequeueAfter: inferenceObjectiveConflictRequeue}, nil
	}
	return ctrl.Result{}, nil
}

func (r *MaaSSubscriptionReconciler) reconcileTokenRateLimitPolicies(ctx context.Context, log logr.Logger, subscription *maasv1alpha1.MaaSSubscription) error {
	// Model-centric approach: for each model referenced by this subscription,
	// find ALL subscriptions for that model and build a single aggregated TokenRateLimitPolicy.
	// Kuadrant only allows one TokenRateLimitPolicy per HTTPRoute target.

	// Deduplicate model references to prevent reconciling the same model multiple times
	seen := make(map[string]struct{}, len(subscription.Spec.ModelRefs))
	for _, modelRef := range subscription.Spec.ModelRefs {
		k := modelRef.Namespace + "/" + modelRef.Name
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		if err := r.reconcileTRLPForModel(ctx, log, modelRef.Namespace, modelRef.Name, false); err != nil {
			return err
		}
		// The enforced policy on a shared route may belong to a sibling
		// modelref (oldest wins); rebuild the siblings so they pick up this
		// subscription's changes too.
		if err := r.reconcileSiblingTRLPsForModel(ctx, log, modelRef.Namespace, modelRef.Name); err != nil {
			return err
		}
	}
	if err := r.cleanupStaleTRLPs(ctx, log, subscription); err != nil {
		return err
	}
	return nil
}

// reconcileSiblingTRLPsForModel rebuilds the TokenRateLimitPolicies of every
// other modelref resolving to the same HTTPRoute as modelNamespace/modelName.
//
// Kuadrant enforces only one TokenRateLimitPolicy per route target (GEP-713
// "None" merge: oldest wins), so the enforced policy may be a sibling's. When
// a subscription is created, deleted or changes limits, reconciling only its
// own modelref's TRLP would leave that sibling policy stale — the enforced
// policy would keep missing the subscription's limits, and its requests would
// fall to the gateway default-deny limit until an unrelated event rebuilt the
// sibling (RHAI-135613). Every TRLP on a shared route is built from the union
// of all modelrefs on the route, so each rebuild converges to identical
// content and the no-op update check in updateExistingTRLP keeps repeated
// rebuilds from fighting.
//
// The siblings are rebuilt with the tolerant tenant-state validation, so a
// sibling's policy is rewritten from the ready contributors on the route even
// while one of its tenants is mid-onboarding or mid-teardown — it never
// depends on this modelref's policy being present.
func (r *MaaSSubscriptionReconciler) reconcileSiblingTRLPsForModel(ctx context.Context, log logr.Logger, modelNamespace, modelName string) error {
	httpRouteName, httpRouteNS, err := findHTTPRouteForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		// A missing model or route was already handled by this model's own
		// TRLP reconcile (deleted or skipped); there is nothing to refresh.
		if errors.Is(err, ErrModelNotFound) || errors.Is(err, ErrHTTPRouteNotFound) {
			return nil
		}
		return fmt.Errorf("failed to resolve HTTPRoute for model %s/%s: %w", modelNamespace, modelName, err)
	}
	siblingRefs, err := findSiblingModelRefsForRoute(ctx, r.Client, modelNamespace, modelName, httpRouteName, httpRouteNS)
	if err != nil {
		return fmt.Errorf("failed to list sibling modelrefs for route %s/%s: %w", httpRouteNS, httpRouteName, err)
	}
	for i := range siblingRefs {
		sibling := siblingRefs[i]
		log.Info("Rebuilding sibling TokenRateLimitPolicy on shared route",
			"model", modelNamespace+"/"+sibling.Name, "trigger", modelNamespace+"/"+modelName)
		// The sibling is rebuilt with the tolerant validator: tenant
		// namespaces whose gateway cannot be resolved from their own state
		// (onboarding, teardown) contribute nothing for now instead of
		// failing the rebuild. The sibling's policy therefore never depends
		// on this modelref's policy being present — even when this reconcile
		// deleted its own policy (for example the modelref's last
		// subscription was removed), the sibling's policy is rewritten from
		// the ready contributors on the route. Real API errors still fail
		// the reconcile so it retries with the existing policies intact.
		if err := r.reconcileTRLPForModel(ctx, log, modelNamespace, sibling.Name, true); err != nil {
			return fmt.Errorf("failed to reconcile sibling TokenRateLimitPolicy for model %s/%s: %w", modelNamespace, sibling.Name, err)
		}
	}
	return nil
}

// reconcileTRLPForModel builds or updates the aggregated TokenRateLimitPolicy for a specific model.
// It finds all active subscriptions for the model and creates a single TRLP covering all of them.
//
// tolerateTenantState skips subscriptions whose tenant gateway cannot be
// resolved from its own state (onboarding, teardown) instead of failing the
// build; it is set when rebuilding a sibling's policy on a shared route, so
// one tenant's lifecycle state never blocks another tenant's policy.
func (r *MaaSSubscriptionReconciler) reconcileTRLPForModel(ctx context.Context, log logr.Logger, modelNamespace, modelName string, tolerateTenantState bool) error {
	// Find ALL subscriptions for this model (not just the current one)
	allSubs, err := findAllSubscriptionsForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		return fmt.Errorf("failed to list subscriptions for model %s/%s: %w", modelNamespace, modelName, err)
	}
	allSubs = filterSubscriptionsByTenantNamespace(ctx, r.Client, allSubs, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)

	// Resolve HTTPRoute early to check if model/route exist
	httpRouteName, httpRouteNS, err := findHTTPRouteForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		// During cleanup (model not found or no subscriptions), treat missing HTTPRoute as non-fatal.
		// The TRLP can still be deleted using model labels without needing the HTTPRoute.
		if errors.Is(err, ErrModelNotFound) || len(allSubs) == 0 {
			log.Info("model/route not found during cleanup, deleting TokenRateLimitPolicy via labels", "model", modelNamespace+"/"+modelName, "error", err.Error())
			if delErr := r.deleteModelTRLP(ctx, log, modelNamespace, modelName); delErr != nil {
				return fmt.Errorf("failed to clean up TokenRateLimitPolicy for missing model %s/%s: %w", modelNamespace, modelName, delErr)
			}
			return nil
		}
		if errors.Is(err, ErrHTTPRouteNotFound) {
			// HTTPRoute doesn't exist yet - skip for now. HTTPRoute watch will trigger reconciliation when route is created.
			log.Info("HTTPRoute not found for model, skipping TokenRateLimitPolicy creation", "model", modelNamespace+"/"+modelName)
			return nil
		}
		return fmt.Errorf("failed to resolve HTTPRoute for model %s/%s: %w", modelNamespace, modelName, err)
	}
	allSubs, skipped, err := r.validateSubscriptionTenantGatewaysForRoute(ctx, allSubs, httpRouteName, httpRouteNS, modelNamespace, modelName, tolerateTenantState)
	if err != nil {
		return err
	}
	if len(skipped) > 0 {
		log.Info("Skipping subscriptions not attached to the model route tenant gateway",
			"model", modelNamespace+"/"+modelName,
			"skippedSubscriptions", skipped)
	}

	// Check if existing TRLP is opted-out before doing any expensive work
	policyName := fmt.Sprintf("maas-trlp-%s", modelName)
	existingCheck := &unstructured.Unstructured{}
	existingCheck.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	existingCheck.SetName(policyName)
	existingCheck.SetNamespace(httpRouteNS)
	if err := r.Get(ctx, client.ObjectKeyFromObject(existingCheck), existingCheck); err == nil {
		if !isManaged(existingCheck) {
			log.Info("TokenRateLimitPolicy opted out, skipping reconciliation", "name", policyName, "namespace", httpRouteNS, "model", modelNamespace+"/"+modelName)
			return nil
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check existing TokenRateLimitPolicy: %w", err)
	}

	// If no subscriptions remain, delete the TRLP
	if len(allSubs) == 0 {
		log.Info("no active subscriptions for model, deleting TokenRateLimitPolicy", "model", modelNamespace+"/"+modelName)
		if delErr := r.deleteModelTRLP(ctx, log, modelNamespace, modelName); delErr != nil {
			return fmt.Errorf("failed to delete TokenRateLimitPolicy for model %s/%s: %w", modelNamespace, modelName, delErr)
		}
		return nil
	}

	// Fetch the HTTPRoute to set as owner for garbage collection
	route := &gatewayapiv1.HTTPRoute{}
	if err := r.Get(ctx, types.NamespacedName{Name: httpRouteName, Namespace: httpRouteNS}, route); err != nil {
		return fmt.Errorf("failed to fetch HTTPRoute %s/%s: %w", httpRouteNS, httpRouteName, err)
	}

	trlpGatewayName := ""
	trlpGatewayNamespace := ""
	if gateway, ok, err := gatewayIdentityForTRLP(ctx, r.Client, modelNamespace, modelName, route); err != nil {
		return fmt.Errorf("failed to resolve selected gateway for model %s/%s: %w", modelNamespace, modelName, err)
	} else if ok {
		trlpGatewayName = gateway.Name
		trlpGatewayNamespace = gateway.Namespace
	}

	subs := subInfosForModelRef(log, allSubs, modelNamespace, modelName)
	// Direct contributors only, captured before the shared-route sibling merge
	// below: the TRLP's subscriptions annotation must keep meaning
	// "subscriptions whose spec.modelRefs include this modelref", because
	// cleanupStaleTRLPs deletes a TRLP when a subscription listed there drops
	// the modelref. Listing sibling contributors there would make every
	// subscription on a shared route delete its siblings' TRLPs, and the
	// recreating reconciles would fight forever.
	directNames := sortedUniqueSubNames(subs)

	// If all subscriptions were skipped due to invalid limits, treat as no effective
	// subscriptions — delete the TRLP instead of writing one with empty limits.
	if len(subs) == 0 && len(allSubs) > 0 {
		log.Info("All subscriptions for model have invalid rate limits — deleting TRLP",
			"model", modelNamespace+"/"+modelName, "invalidCount", len(allSubs))
		return r.deleteModelTRLP(ctx, log, modelNamespace, modelName)
	}

	// Kuadrant enforces only one TokenRateLimitPolicy per target (GEP-713
	// "None" merge: oldest wins, ties by name), so modelrefs sharing one
	// HTTPRoute would leave every subscription outside the enforced policy's
	// modelref without limits — those requests fall to the gateway
	// default-deny limit (RHAI-135613). Give every TRLP on a shared route the
	// limit groups of all modelrefs resolving to that route so the enforced
	// policy covers every subscription regardless of which TRLP Kuadrant
	// selects. Each sibling is gathered with the same tenant-namespace and
	// gateway validation as its own TRLP build, so the copies converge to
	// identical content. A sibling that cannot be resolved at all (missing
	// model, deleting, no route yet) contributes no limits to its own TRLP
	// either and is skipped by findSiblingModelRefsForRoute; unexpected
	// subscription-list and gateway-lookup failures are propagated so this
	// policy is not written without a sibling's limits — the enforced policy
	// on a shared route must never be replaced with incomplete content (a
	// retry re-enters with fresh data). Sibling tenants whose gateway cannot
	// be resolved from their own state are skipped per namespace by the
	// tolerant sibling validator, and the tenant-namespace filter can also
	// drop a sibling's subscriptions on a transient namespace read error,
	// matching the own-build path.
	siblingRefs, err := findSiblingModelRefsForRoute(ctx, r.Client, modelNamespace, modelName, httpRouteName, httpRouteNS)
	if err != nil {
		return fmt.Errorf("failed to list sibling modelrefs for route %s/%s: %w", httpRouteNS, httpRouteName, err)
	}
	for i := range siblingRefs {
		sibling := siblingRefs[i]
		sibSubs, sibErr := findAllSubscriptionsForModel(ctx, r.Client, modelNamespace, sibling.Name)
		if sibErr != nil {
			return fmt.Errorf("failed to list subscriptions for sibling modelref %s/%s on shared route %s/%s: %w",
				modelNamespace, sibling.Name, httpRouteNS, httpRouteName, sibErr)
		}
		sibSubs = filterSubscriptionsByTenantNamespace(ctx, r.Client, sibSubs, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)
		sibSubs, _, sibErr = r.validateSubscriptionTenantGatewaysForRoute(ctx, sibSubs, httpRouteName, httpRouteNS, modelNamespace, sibling.Name, true)
		if sibErr != nil {
			// Only real API errors reach here: tenant namespaces whose gateway
			// cannot be resolved from their own state (onboarding, teardown)
			// are skipped per namespace by the tolerant validator, so ready
			// tenants on this sibling keep contributing their limits.
			return fmt.Errorf("gateway validation failed for sibling modelref %s/%s on shared route %s/%s: %w",
				modelNamespace, sibling.Name, httpRouteNS, httpRouteName, sibErr)
		}
		subs = append(subs, subInfosForModelRef(log, sibSubs, modelNamespace, sibling.Name)...)
	}

	// New subscriptions match auth.identity.selected_subscription_id (16-hex
	// SHA-256 of {subNS}/{subName}@{modelNS}/{modelName}). Subscriptions that
	// already existed at upgrade keep selected_subscription_key matching and
	// counters so Limitador quotas are not reset. The long key stays on the
	// identity for telemetry either way.
	//
	// Subscriptions sharing identical rates share one limit instead of one each, so the TRLP
	// (and the EnvoyFilter/WasmPlugin Kuadrant renders from it, which repeats every limit per
	// route match) grows with the number of distinct rate sets, not with the number of
	// subscriptions behind them (RHOAIENG-95277) — except a mixed legacy/short group of the
	// same rate splits into two limits because the counter expressions differ. See
	// buildGroupedLimits.
	limitsMap, subNames := buildGroupedLimits(subs)

	// Build the aggregated TokenRateLimitPolicy (one per model, covering all subscriptions)
	// policyName already declared during early opt-out check
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
	policy.SetName(policyName)
	policy.SetNamespace(httpRouteNS)
	labels := map[string]string{
		trlpLabelModel:                 modelName,
		trlpLabelModelNamespace:        modelNamespace,
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-subscription",
		"app.kubernetes.io/component":  "token-rate-limit-policy",
	}
	if trlpGatewayName != "" && trlpGatewayNamespace != "" {
		labels[trlpLabelGatewayName] = trlpGatewayName
		labels[trlpLabelGatewayNamespace] = trlpGatewayNamespace
	}
	policy.SetLabels(labels)
	trlpAnnotations := map[string]string{
		// Direct contributors only (see directNames above): membership is the
		// staleness signal for cleanupStaleTRLPs.
		"maas.opendatahub.io/subscriptions": strings.Join(directNames, ","),
	}
	// Only routes with more than one modelref get the union annotation, so
	// single-modelref TRLPs stay byte-identical to pre-shared-route output
	// and existing policies are not rewritten on upgrade.
	if len(siblingRefs) > 0 {
		// Full contributor list including shared-route siblings, for
		// observability; not read by any cleanup path.
		trlpAnnotations["maas.opendatahub.io/shared-route-subscriptions"] = strings.Join(subNames, ",")
	}
	policy.SetAnnotations(trlpAnnotations)

	// Set HTTPRoute as owner for garbage collection (TRLP deleted when route is deleted)
	if err := setHTTPRouteControllerOwner(route, policy, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner reference on TokenRateLimitPolicy %s/%s: %w", policy.GetNamespace(), policy.GetName(), err)
	}

	spec := map[string]any{
		"targetRef": map[string]any{
			"group": "gateway.networking.k8s.io",
			"kind":  "HTTPRoute",
			"name":  httpRouteName,
		},
		"limits": limitsMap,
	}
	if err := unstructured.SetNestedMap(policy.Object, spec, "spec"); err != nil {
		return fmt.Errorf("failed to set spec: %w", err)
	}

	// Create or update TokenRateLimitPolicy
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(policy.GroupVersionKind())
	err = r.Get(ctx, client.ObjectKeyFromObject(policy), existing)
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, policy); err != nil {
			return fmt.Errorf("failed to create TokenRateLimitPolicy for model %s: %w", modelName, err)
		}
		log.Info("TokenRateLimitPolicy created", "name", policyName, "model", modelName, "subscriptionCount", len(subNames), "subscriptions", subNames)
	} else if err != nil {
		return fmt.Errorf("failed to get existing TokenRateLimitPolicy: %w", err)
	} else {
		// Double-check managed status as a safety check for races (TRLP could have been
		// opted-out between the early check and now).
		if err := r.updateExistingTRLP(ctx, log, route, policy, spec, policyName, modelNamespace, modelName, subNames); err != nil {
			return err
		}
	}
	return nil
}

// sortedUniqueSubNames returns the sorted, deduplicated qualified names of the
// subscriptions in infos. Mirrors the name list buildGroupedLimits returns, so
// the direct-contributor annotation stays consistent with the limit groups.
func sortedUniqueSubNames(infos []subInfo) []string {
	seen := make(map[string]struct{}, len(infos))
	names := make([]string, 0, len(infos))
	for _, si := range infos {
		name := qualifiedName(si.subNamespace, si.subName)
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// subInfosForModelRef turns the subscriptions referencing one modelref into
// the (subscription, modelref) pairs the TRLP builder groups by rate set.
// Subscriptions with an invalid token budget are skipped so they cannot
// poison the aggregated TRLP.
func subInfosForModelRef(log logr.Logger, subs []maasv1alpha1.MaaSSubscription, modelNamespace, modelName string) []subInfo {
	var infos []subInfo
	for _, sub := range subs {
		for _, mRef := range sub.Spec.ModelRefs {
			if mRef.Namespace != modelNamespace || mRef.Name != modelName {
				continue
			}
			rates, unlimited, err := modelRefTokenRates(mRef)
			if err != nil {
				log.Error(err, "Skipping subscription with invalid token budget - fix the spec to include it in TRLP",
					"subscription", sub.Name, "model", modelNamespace+"/"+modelName)
				continue
			}
			infos = append(infos, subInfo{
				subNamespace: sub.Namespace,
				subName:      sub.Name,
				rates:        rates,
				unlimited:    unlimited,
				modelScoped:  fmt.Sprintf("%s/%s@%s/%s", sub.Namespace, sub.Name, mRef.Namespace, mRef.Name),
				groupKey:     rateGroupKey(rates),
				legacy:       classifiedRateLimitIdentity(&sub) == RateLimitIdentityLegacy,
			})
			break
		}
	}
	return infos
}

// isSiblingTenantGatewayStateError reports whether err reflects another
// tenant's own lifecycle state — onboarding before the owning AITenant has a
// gateway in status, teardown after it is gone, or a discovered tenant whose
// config has not been created yet — rather than an API failure. Shared-route
// sibling gathering skips tenants in these states instead of failing the
// reconciling tenant's TRLP build; the skipped tenants' own reconciles
// converge once their state settles.
func isSiblingTenantGatewayStateError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrDiscoveredTenantConfigNotFound) {
		return true
	}
	if errors.Is(err, tenantreconcile.ErrAITenantGatewayNotReady) {
		return true
	}
	// A missing owning AITenant (mid-teardown) surfaces as a wrapped NotFound.
	return apierrors.IsNotFound(err)
}

// findSiblingModelRefsForRoute returns the MaaSModelRefs in modelNamespace,
// other than modelName, that resolve to the same HTTPRoute. Modelrefs that
// cannot be resolved (missing, deleting, unknown kind, or no route yet) are
// skipped: they contribute no limits to their own TRLP either.
//
// Modelrefs referencing a different underlying service are skipped before any
// route lookup: the llmisvc resolver selects routes labeled
// app.kubernetes.io/name=<spec.modelRef.name> and the external resolver reads
// the route from the ExternalModel status (with maas-<spec.modelRef.name> as
// the legacy fallback), so only refs with the same service name can share a
// route. The kind string is not compared because it varies for the same
// object ("llmisvc" vs "LLMInferenceService").
func findSiblingModelRefsForRoute(ctx context.Context, c client.Reader, modelNamespace, modelName, httpRouteName, httpRouteNS string) ([]maasv1alpha1.MaaSModelRef, error) {
	own := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: modelNamespace, Name: modelName}, own); err != nil {
		return nil, fmt.Errorf("failed to get MaaSModelRef %s/%s: %w", modelNamespace, modelName, err)
	}
	var refs maasv1alpha1.MaaSModelRefList
	if err := c.List(ctx, &refs, client.InNamespace(modelNamespace)); err != nil {
		return nil, fmt.Errorf("failed to list MaaSModelRefs in %s: %w", modelNamespace, err)
	}
	var siblings []maasv1alpha1.MaaSModelRef
	for i := range refs.Items {
		ref := refs.Items[i]
		if ref.Name == modelName || !ref.GetDeletionTimestamp().IsZero() {
			continue
		}
		if ref.Spec.ModelRef.Name != own.Spec.ModelRef.Name {
			continue
		}
		routeName, routeNS, err := findHTTPRouteForModel(ctx, c, modelNamespace, ref.Name)
		if err != nil {
			continue
		}
		if routeName == httpRouteName && routeNS == httpRouteNS {
			siblings = append(siblings, ref)
		}
	}
	return siblings, nil
}

// updateExistingTRLP merges the desired spec and metadata into the existing managed
// TokenRateLimitPolicy.
//
// The Kuadrant operator writes the TRLP's status (Enforced conditions) on this same
// object while we write spec/metadata, so a plain Update can lose the resourceVersion
// race and 409. Failing the whole reconcile here requeues with backoff and delays the
// rebuild; instead re-read and retry the merge so subscription churn converges promptly.
func (r *MaaSSubscriptionReconciler) updateExistingTRLP(
	ctx context.Context,
	log logr.Logger,
	route *gatewayapiv1.HTTPRoute,
	policy *unstructured.Unstructured,
	spec map[string]any,
	policyName, modelNamespace, modelName string,
	subNames []string,
) error {
	updateErr := retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(policy.GroupVersionKind())
		// Read through the APIReader: after a conflict the informer cache can
		// still serve the stale resourceVersion that just lost the race, which
		// would make every retry conflict again.
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(policy), existing); err != nil {
			return err
		}
		if !isManaged(existing) {
			log.Info("TokenRateLimitPolicy opted out during reconciliation, skipping update", "name", policyName)
			return nil
		}
		// Snapshot before any mutation (including owner updates), so owner-only
		// transitions are persisted.
		snapshot := existing.DeepCopy()
		// Ensure owner reference is set on managed existing policy.
		if err := setHTTPRouteControllerOwner(route, existing, r.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference on existing TokenRateLimitPolicy %s/%s: %w", existing.GetNamespace(), existing.GetName(), err)
		}

		mergedAnnotations := existing.GetAnnotations()
		if mergedAnnotations == nil {
			mergedAnnotations = make(map[string]string)
		}
		for k, v := range policy.GetAnnotations() {
			mergedAnnotations[k] = v
		}
		// Drop the union annotation when it is no longer desired (the last
		// sibling modelref left the route): the merge above only adds or
		// updates keys, so without this the stale list would persist.
		if _, desired := policy.GetAnnotations()["maas.opendatahub.io/shared-route-subscriptions"]; !desired {
			delete(mergedAnnotations, "maas.opendatahub.io/shared-route-subscriptions")
		}
		existing.SetAnnotations(mergedAnnotations)

		mergedLabels := existing.GetLabels()
		if mergedLabels == nil {
			mergedLabels = make(map[string]string)
		}
		for k, v := range policy.GetLabels() {
			mergedLabels[k] = v
		}
		existing.SetLabels(mergedLabels)
		if err := unstructured.SetNestedMap(existing.Object, spec, "spec"); err != nil {
			return fmt.Errorf("failed to update spec: %w", err)
		}

		if equality.Semantic.DeepEqual(snapshot.Object, existing.Object) {
			log.Info("TokenRateLimitPolicy unchanged, skipping update", "name", policyName, "model", modelNamespace+"/"+modelName, "subscriptionCount", len(subNames))
			return nil
		}
		if err := r.Update(ctx, existing); err != nil {
			return err
		}
		log.Info("TokenRateLimitPolicy updated", "name", policyName, "model", modelNamespace+"/"+modelName, "subscriptionCount", len(subNames), "subscriptions", subNames)
		return nil
	})
	if updateErr != nil {
		return fmt.Errorf("failed to update TokenRateLimitPolicy for model %s/%s: %w", modelNamespace, modelName, updateErr)
	}
	return nil
}

// validateSubscriptionTenantGatewaysForRoute validates that every effective
// subscription for this model comes from a tenant whose Gateway matches the
// model HTTPRoute. Subscriptions from mismatched tenant gateways are skipped
// rather than failing all contributors for the model.
//
// With tolerateTenantState, a tenant namespace whose gateway cannot be
// resolved from its own state (onboarding, teardown) is also skipped like an
// established non-contributor, so ready tenants on the same modelref keep
// their limits; real API errors are still returned. This is used when
// gathering shared-route contributors and when rebuilding a sibling's policy.
func (r *MaaSSubscriptionReconciler) validateSubscriptionTenantGatewaysForRoute(
	ctx context.Context,
	subscriptions []maasv1alpha1.MaaSSubscription,
	httpRouteName string,
	httpRouteNS string,
	modelNamespace string,
	modelName string,
	tolerateTenantState bool,
) ([]maasv1alpha1.MaaSSubscription, map[string]string, error) {
	return r.validateSubscriptionTenantGateways(ctx, subscriptions, httpRouteName, httpRouteNS, modelNamespace, modelName, tolerateTenantState)
}

func (r *MaaSSubscriptionReconciler) validateSubscriptionTenantGateways(
	ctx context.Context,
	subscriptions []maasv1alpha1.MaaSSubscription,
	httpRouteName string,
	httpRouteNS string,
	modelNamespace string,
	modelName string,
	tolerateTenantState bool,
) ([]maasv1alpha1.MaaSSubscription, map[string]string, error) {
	// Every effective subscription for this model must come from a tenant whose
	// Gateway matches the model HTTPRoute. This preserves the existing one
	// TRLP-per-route behavior while preventing a tenant namespace from attaching
	// policy to another tenant's Gateway. Subscriptions from mismatched tenant
	// gateways are skipped rather than failing all contributors for the model.
	validatedTenantNamespaces := make(map[string]struct{})
	validatedGateways := make(map[string]error)
	skippedNamespaces := make(map[string]string)
	for _, sub := range subscriptions {
		if _, ok := validatedTenantNamespaces[sub.Namespace]; ok {
			continue
		}
		validatedTenantNamespaces[sub.Namespace] = struct{}{}

		gatewayRef, err := tenantGatewayRefForNamespace(
			ctx,
			r.Client,
			sub.Namespace,
			r.DefaultTenantNamespace,
			r.GatewayName,
			r.GatewayNamespace,
			r.TenantNamespaceDiscoveryEnabled,
		)
		if err != nil {
			if errors.Is(err, ErrDiscoveredTenantConfigNotFound) ||
				(tolerateTenantState && isSiblingTenantGatewayStateError(err)) {
				skippedNamespaces[sub.Namespace] = fmt.Sprintf("model %s/%s is skipping subscription %s: %v",
					modelNamespace, modelName, qualifiedName(sub.Namespace, sub.Name), err)
				continue
			}
			return nil, nil, err
		}
		gatewayKey := qualifiedName(gatewayRef.Namespace, gatewayRef.Name)
		if gatewayErr, ok := validatedGateways[gatewayKey]; ok {
			if gatewayErr != nil {
				skippedNamespaces[sub.Namespace] = fmt.Sprintf("model %s/%s is not attached to tenant gateway for subscription %s: %v",
					modelNamespace, modelName, qualifiedName(sub.Namespace, sub.Name), gatewayErr)
			}
			continue
		}

		if err := validateHTTPRouteReferencesGateway(ctx, r.Client, httpRouteName, httpRouteNS, gatewayRef); err != nil {
			if errors.Is(err, ErrHTTPRouteNotOnTenantGateway) {
				validatedGateways[gatewayKey] = err
				skippedNamespaces[sub.Namespace] = fmt.Sprintf("model %s/%s is not attached to tenant gateway for subscription %s: %v",
					modelNamespace, modelName, qualifiedName(sub.Namespace, sub.Name), err)
				continue
			}
			return nil, nil, fmt.Errorf("model %s/%s is not attached to tenant gateway for subscription %s: %w",
				modelNamespace, modelName, qualifiedName(sub.Namespace, sub.Name), err)
		}
		validatedGateways[gatewayKey] = nil
	}

	valid := make([]maasv1alpha1.MaaSSubscription, 0, len(subscriptions))
	for _, sub := range subscriptions {
		if _, skipped := skippedNamespaces[sub.Namespace]; skipped {
			continue
		}
		valid = append(valid, sub)
	}

	return valid, skippedNamespaces, nil
}

// cleanupStaleTRLPs deletes aggregated TokenRateLimitPolicies for models that this
// subscription previously contributed to but no longer references in spec.modelRefs.
// Generated TRLPs track contributing subscriptions in the
// "maas.opendatahub.io/subscriptions" annotation.
func (r *MaaSSubscriptionReconciler) cleanupStaleTRLPs(ctx context.Context, log logr.Logger, subscription *maasv1alpha1.MaaSSubscription) error {
	currentModels := make(map[string]bool, len(subscription.Spec.ModelRefs))
	for _, ref := range subscription.Spec.ModelRefs {
		currentModels[ref.Namespace+"/"+ref.Name] = true
	}

	allManaged := &unstructured.UnstructuredList{}
	allManaged.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicyList"})
	if err := r.List(ctx, allManaged, client.MatchingLabels{
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-subscription",
	}); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("failed to list managed TokenRateLimitPolicies for stale cleanup: %w", err)
	}

	for i := range allManaged.Items {
		trlp := &allManaged.Items[i]
		modelName := trlp.GetLabels()["maas.opendatahub.io/model"]
		if modelName == "" {
			continue
		}
		modelNamespace := trlp.GetLabels()["maas.opendatahub.io/model-namespace"]
		if modelNamespace == "" {
			modelNamespace = trlp.GetNamespace()
		}
		modelKey := modelNamespace + "/" + modelName
		if currentModels[modelKey] {
			continue
		}
		owners := trlp.GetAnnotations()["maas.opendatahub.io/subscriptions"]
		if !annotationListContains(owners, qualifiedName(subscription.Namespace, subscription.Name)) &&
			!annotationListContains(owners, subscription.Name) {
			continue
		}
		log.Info("Cleaning up stale TokenRateLimitPolicy for removed modelRef", "model", modelKey, "trlp", trlp.GetName())
		if err := r.deleteModelTRLP(ctx, log, modelNamespace, modelName); err != nil {
			return fmt.Errorf("failed to clean up stale TokenRateLimitPolicy for removed model %s: %w", modelKey, err)
		}
	}
	return nil
}

// deleteModelTRLP deletes the aggregated TokenRateLimitPolicy for a model in the given namespace.
func (r *MaaSSubscriptionReconciler) deleteModelTRLP(ctx context.Context, log logr.Logger, modelNamespace, modelName string) error {
	// Always delete the aggregated TokenRateLimitPolicy so remaining MaaSSubscriptions rebuild it
	// without the rate limits from the deleted subscription. If we skip deletion, the aggregated
	// TokenRateLimitPolicy will contain stale configuration from the deleted MaaSSubscription.
	//
	// Search across all namespaces using model labels since TRLP is created in HTTPRoute namespace
	// (not model namespace). This allows cleanup even when HTTPRoute is already deleted.
	policyList := &unstructured.UnstructuredList{}
	policyList.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicyList"})
	labelSelector := client.MatchingLabels{
		trlpLabelModel:                 modelName,
		trlpLabelModelNamespace:        modelNamespace,
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-subscription",
	}
	if err := r.List(ctx, policyList, labelSelector); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("failed to list TokenRateLimitPolicy for cleanup: %w", err)
	}
	for i := range policyList.Items {
		p := &policyList.Items[i]
		if !isManaged(p) {
			log.Info("TokenRateLimitPolicy opted out, skipping deletion", "name", p.GetName(), "namespace", p.GetNamespace(), "model", modelNamespace+"/"+modelName)
			continue
		}
		log.Info("Deleting TokenRateLimitPolicy (no remaining parent subscriptions)", "name", p.GetName(), "namespace", p.GetNamespace(), "model", modelNamespace+"/"+modelName)
		if err := r.Delete(ctx, p); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete TokenRateLimitPolicy %s/%s: %w", p.GetNamespace(), p.GetName(), err)
		}
	}
	return nil
}

// routeGatewayForTRLP returns the first HTTPRoute parentRef that targets a Gateway,
// with an omitted namespace defaulting to the route namespace.
func routeGatewayForTRLP(route *gatewayapiv1.HTTPRoute) (types.NamespacedName, bool) {
	for _, parentRef := range route.Spec.ParentRefs {
		if !parentRefTargetsGateway(parentRef) {
			continue
		}
		return routeParentGateway(route, parentRef), true
	}
	return types.NamespacedName{}, false
}

// selectedGatewayForModel returns the model's currently selected gateway from status,
// if available.
func selectedGatewayForModel(ctx context.Context, c client.Reader, modelNamespace, modelName string) (types.NamespacedName, bool, error) {
	model := &maasv1alpha1.MaaSModelRef{}
	if err := c.Get(ctx, types.NamespacedName{Name: modelName, Namespace: modelNamespace}, model); err != nil {
		if apierrors.IsNotFound(err) {
			return types.NamespacedName{}, false, nil
		}
		return types.NamespacedName{}, false, fmt.Errorf("get MaaSModelRef %s/%s: %w", modelNamespace, modelName, err)
	}
	if model.Status.HTTPRouteGatewayName == "" || model.Status.HTTPRouteGatewayNamespace == "" {
		return types.NamespacedName{}, false, nil
	}
	return types.NamespacedName{
		Name:      model.Status.HTTPRouteGatewayName,
		Namespace: model.Status.HTTPRouteGatewayNamespace,
	}, true, nil
}

// gatewayIdentityForTRLP returns the gateway identity to label/report on for the
// model's TRLP, preferring the model's selected gateway and falling back to the
// route's first gateway parentRef.
func gatewayIdentityForTRLP(ctx context.Context, c client.Reader, modelNamespace, modelName string, route *gatewayapiv1.HTTPRoute) (types.NamespacedName, bool, error) {
	if gateway, ok, err := selectedGatewayForModel(ctx, c, modelNamespace, modelName); err != nil {
		return types.NamespacedName{}, false, err
	} else if ok {
		return gateway, true, nil
	}
	gateway, ok := routeGatewayForTRLP(route)
	return gateway, ok, nil
}

// setHTTPRouteControllerOwner records the HTTPRoute as controller owner. Managed TRLPs can
// move between routes when attachments transition, so an existing HTTPRoute controller owner
// is replaced with the new one.
func setHTTPRouteControllerOwner(route *gatewayapiv1.HTTPRoute, obj client.Object, scheme *runtime.Scheme) error {
	ownerRefs := obj.GetOwnerReferences()
	updated := make([]metav1.OwnerReference, 0, len(ownerRefs))
	for _, ownerRef := range ownerRefs {
		if ownerRef.Controller != nil && *ownerRef.Controller &&
			ownerRef.APIVersion == gatewayapiv1.GroupVersion.String() && ownerRef.Kind == "HTTPRoute" {
			continue
		}
		updated = append(updated, ownerRef)
	}
	obj.SetOwnerReferences(updated)
	return controllerutil.SetControllerReference(route, obj, scheme)
}

func (r *MaaSSubscriptionReconciler) handleDeletion(ctx context.Context, log logr.Logger, subscription *maasv1alpha1.MaaSSubscription) (ctrl.Result, error) {
	if controllerutil.ContainsFinalizer(subscription, maasSubscriptionFinalizer) {
		keysRevoked, err := r.ensureSubscriptionAPIKeysRevoked(ctx, log, subscription)
		if err != nil {
			log.Error(err, "failed to revoke subscription API keys; will retry", "subscription", subscription.Name)
			if r.Recorder != nil {
				r.Recorder.Eventf(subscription, nil, corev1.EventTypeWarning, "APIKeyCleanupFailed", "InvalidateAPIKeys",
					"failed to invalidate API keys for subscription %s: %v", subscription.Name, err)
			}
			return ctrl.Result{}, err
		}
		if !keysRevoked {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}

		// For each model referenced by this subscription, rebuild the aggregated TokenRateLimitPolicy
		// without the deleted subscription's limits. If no other subscriptions reference the model,
		// the TRLP will be deleted. This ensures zero-downtime rate limiting during subscription removal.
		seen := make(map[string]struct{}, len(subscription.Spec.ModelRefs))
		for _, modelRef := range subscription.Spec.ModelRefs {
			k := modelRef.Namespace + "/" + modelRef.Name
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			log.Info("Rebuilding TokenRateLimitPolicy without deleted subscription", "model", modelRef.Namespace+"/"+modelRef.Name, "subscription", subscription.Name)
			if err := r.reconcileTRLPForModel(ctx, log, modelRef.Namespace, modelRef.Name, false); err != nil {
				log.Error(err, "failed to reconcile TokenRateLimitPolicy during deletion, will retry", "model", modelRef.Namespace+"/"+modelRef.Name)
				return ctrl.Result{}, err
			}
			// The deleted subscription also contributed limits to the sibling
			// modelrefs' TRLPs on the same route; rebuild those without it.
			// The rebuild tolerates sibling tenant state, so the siblings'
			// policies are rewritten from the ready contributors even while
			// one of their tenants is unresolved.
			if err := r.reconcileSiblingTRLPsForModel(ctx, log, modelRef.Namespace, modelRef.Name); err != nil {
				log.Error(err, "failed to reconcile sibling TokenRateLimitPolicy during deletion, will retry", "model", modelRef.Namespace+"/"+modelRef.Name)
				return ctrl.Result{}, err
			}
		}
		// Also clean up stale TRLPs from modelRefs that were removed
		// before the CR was deleted (edge case: edit + delete before reconcile).
		if err := r.cleanupStaleTRLPs(ctx, log, subscription); err != nil {
			return ctrl.Result{}, err
		}
		// Delete every InferenceObjective this subscription owns. Label-based only, so a
		// broken tenant or gateway config cannot block deletion.
		if !r.inferenceObjectivesUnavailable.Load() {
			if err := r.deleteOwnedInferenceObjectives(ctx, log, subscription); err != nil {
				log.Error(err, "failed to delete InferenceObjectives during deletion, will retry")
				return ctrl.Result{}, err
			}
		}
		controllerutil.RemoveFinalizer(subscription, maasSubscriptionFinalizer)
		if err := r.Update(ctx, subscription); err != nil {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MaaSSubscriptionReconciler) ensureSubscriptionAPIKeysRevoked(ctx context.Context, log logr.Logger, subscription *maasv1alpha1.MaaSSubscription) (bool, error) {
	cleanupRequested := r.SubscriptionIdentityCleanupEnabled
	retainAPIKeys := subscription.Annotations[retainAPIKeysOnDeleteAnnotation] == "true"
	if strings.TrimSpace(r.AppNamespace) == "" {
		return false, errors.New("application namespace is required for MaaSSubscription API-key cleanup")
	}

	tenant, err := fetchTenantForNamespace(ctx, r.Client, subscription.Namespace)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if r.SubscriptionIdentityMode == subscriptionIdentityModeStrict && !cleanupRequested {
				log.Info("Skipping subscription API-key cleanup because identity-aware cleanup is disabled in strict mode",
					"subscription", subscription.Namespace+"/"+subscription.Name)
				if r.Recorder != nil {
					r.Recorder.Eventf(subscription, nil, corev1.EventTypeWarning, "APIKeyCleanupSkipped", "InvalidateAPIKeys",
						"Skipping API-key cleanup for MaaSSubscription %s/%s because identity-aware cleanup is disabled in strict mode",
						subscription.Namespace, subscription.Name)
				}
				return true, nil
			}
			identityAwareCleanup := cleanupRequested && r.SubscriptionIdentityMode == subscriptionIdentityModeStrict
			if identityAwareCleanup {
				return false, fmt.Errorf("tenant configuration is required to record absence for MaaSSubscription %s/%s", subscription.Namespace, subscription.Name)
			}
			log.Info("Skipping subscription API-key cleanup because the tenant configuration no longer exists",
				"subscription", subscription.Namespace+"/"+subscription.Name)
			if r.Recorder != nil {
				r.Recorder.Eventf(subscription, nil, corev1.EventTypeWarning, "APIKeyCleanupSkipped", "InvalidateAPIKeys",
					"Skipping API-key cleanup for MaaSSubscription %s/%s because its tenant configuration no longer exists",
					subscription.Namespace, subscription.Name)
			}
			return true, nil
		}
		return false, fmt.Errorf("resolve tenant for MaaSSubscription %s/%s: %w", subscription.Namespace, subscription.Name, err)
	}
	effectiveIdentityMode := subscriptionIdentityMode(r.SubscriptionIdentityMode)
	if effectiveIdentityMode == subscriptionIdentityModeStrict && !cleanupRequested {
		log.Info("Skipping subscription API-key cleanup because identity-aware cleanup is disabled in strict mode",
			"subscription", subscription.Namespace+"/"+subscription.Name)
		if r.Recorder != nil {
			r.Recorder.Eventf(subscription, nil, corev1.EventTypeWarning, "APIKeyCleanupSkipped", "InvalidateAPIKeys",
				"Skipping API-key cleanup for MaaSSubscription %s/%s because identity-aware cleanup is disabled in strict mode",
				subscription.Namespace, subscription.Name)
		}
		return true, nil
	}
	identityAwareCleanup := cleanupRequested && effectiveIdentityMode == subscriptionIdentityModeStrict
	if retainAPIKeys && !identityAwareCleanup {
		log.Info("Skipping subscription API-key cleanup because API keys are retained on delete",
			"subscription", subscription.Namespace+"/"+subscription.Name)
		if r.Recorder != nil {
			r.Recorder.Eventf(subscription, nil, corev1.EventTypeNormal, "APIKeyCleanupSkipped", "InvalidateAPIKeys",
				"Skipping API-key cleanup for MaaSSubscription %s/%s because API keys are retained on delete",
				subscription.Namespace, subscription.Name)
		}
		return true, nil
	}
	retain, err := r.owningAITenantRequestsRetention(ctx, tenant.config)
	if err != nil {
		return false, fmt.Errorf("resolve owning AITenant for MaaSSubscription %s/%s: %w", subscription.Namespace, subscription.Name, err)
	}
	if retain {
		retainAPIKeys = true
		if identityAwareCleanup {
			log.Info("Recording subscription identity absence even though the owning AITenant retains API keys on delete",
				"subscription", subscription.Namespace+"/"+subscription.Name)
		} else {
			log.Info("Skipping subscription API-key cleanup because the owning AITenant retains API keys on delete",
				"subscription", subscription.Namespace+"/"+subscription.Name)
			if r.Recorder != nil {
				r.Recorder.Eventf(subscription, nil, corev1.EventTypeNormal, "APIKeyCleanupSkipped", "InvalidateAPIKeys",
					"Skipping API-key cleanup for MaaSSubscription %s/%s because its owning AITenant retains API keys on delete",
					subscription.Namespace, subscription.Name)
			}
			return true, nil
		}
	}
	tenantID, err := tenant.identifier()
	if err != nil {
		return false, fmt.Errorf("resolve tenant identifier for MaaSSubscription %s/%s: %w", subscription.Namespace, subscription.Name, err)
	}
	tenantName := tenantID
	if tenantName == "" {
		tenantName = tenantreconcile.DefaultAITenantName
	}

	if effectiveIdentityMode == subscriptionIdentityModeMigrate {
		callbackStatus, err := maasAPISubscriptionIdentityCallbackStatus(ctx, r.Client, r.AppNamespace, tenantID)
		if err != nil {
			return false, err
		}
		if !callbackStatus.Ready() {
			log.Info("Waiting for maas-api subscription identity cleanup rollout",
				"subscription", subscription.Namespace+"/"+subscription.Name,
				"tenantID", tenantID,
				"maasAPINamespace", r.AppNamespace)
			return false, nil
		}
	}

	var job *batcv1.Job
	if identityAwareCleanup {
		job = subscriptionIdentityAbsenceJob(subscription, tenantName, tenantID, r.AppNamespace, retainAPIKeys)
	} else {
		job = subscriptionAPIKeyRevocationJob(subscription, tenantName, tenantID, r.AppNamespace)
	}
	var existing batcv1.Job
	jobReader := r.APIReader
	if jobReader == nil {
		jobReader = r.Client
	}
	if err := jobReader.Get(ctx, client.ObjectKeyFromObject(job), &existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("get subscription API-key cleanup Job %s/%s: %w", job.Namespace, job.Name, err)
		}
		if err := createAPIKeyRevocationJob(ctx, r.Client, job, r.IsXKS); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("create subscription API-key cleanup Job %s/%s: %w", job.Namespace, job.Name, err)
		}
		return false, nil
	}

	if !apiKeyRevocationJobMatchesUID(&existing, string(subscription.UID)) {
		if err := r.Delete(ctx, &existing, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("delete stale subscription API-key cleanup Job %s/%s: %w", existing.Namespace, existing.Name, err)
		}
		return false, nil
	}
	if jobComplete(&existing) {
		return true, nil
	}
	if jobFailed(&existing) {
		if err := r.Delete(ctx, &existing, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("delete failed subscription API-key cleanup Job %s/%s: %w", existing.Namespace, existing.Name, err)
		}
		return false, fmt.Errorf("subscription API-key cleanup Job %s/%s failed", existing.Namespace, existing.Name)
	}
	log.Info("Waiting for subscription API-key cleanup Job", "job", existing.Namespace+"/"+existing.Name)
	return false, nil
}

func (r *MaaSSubscriptionReconciler) owningAITenantRequestsRetention(ctx context.Context, config *maasv1alpha1.MaasTenantConfig) (bool, error) {
	if config == nil {
		return false, nil
	}

	annotations := config.Annotations
	aitenantName := annotations[aitenantNameAnnotation]
	aitenantNamespace := annotations[aitenantNamespaceAnnotation]
	if aitenantName == "" || aitenantNamespace == "" {
		return false, nil
	}

	aitenant := &maasv1alpha1.AITenant{}
	key := types.NamespacedName{Name: aitenantName, Namespace: aitenantNamespace}
	if err := r.Get(ctx, key, aitenant); err != nil {
		if apierrors.IsNotFound(err) {
			return tenantConfigRecordsAPIKeysRetention(config), nil
		}
		return false, fmt.Errorf("get AITenant %s: %w", key.String(), err)
	}
	if !ownedByAITenant(config, aitenant) {
		return false, nil
	}
	if aitenant.DeletionTimestamp.IsZero() {
		return false, nil
	}

	return aitenant.Annotations[retainAPIKeysOnDeleteAnnotation] == "true", nil
}

func subscriptionAPIKeyRevocationJob(subscription *maasv1alpha1.MaaSSubscription, tenantName, tenantID, namespace string) *batcv1.Job {
	return apiKeyRevocationJob(subscriptionAPIKeyRevocationJobName(subscription), subscription.Name, subscription.Namespace, string(subscription.UID),
		tenantName, subscription.Name, tenantID, namespace, nil)
}

func subscriptionIdentityAbsenceJob(subscription *maasv1alpha1.MaaSSubscription, tenantName, tenantID, namespace string, retainAPIKeys bool) *batcv1.Job {
	return apiKeyRevocationJob(subscriptionIdentityAbsenceJobName(subscription), subscription.Name, subscription.Namespace, string(subscription.UID),
		tenantName, subscription.Name, tenantID, namespace, &subscriptionAbsenceRequest{
			Namespace:              subscription.Namespace,
			Name:                   subscription.Name,
			ObjectUID:              string(subscription.UID),
			SubscriptionIdentityID: subscription.Status.SubscriptionIdentityID,
			RetainAPIKeys:          retainAPIKeys,
		})
}

func subscriptionAPIKeyRevocationJobName(subscription *maasv1alpha1.MaaSSubscription) string {
	const maxJobNameForGeneratedPods = 57
	return tenantreconcile.BoundedName("maas-api-revoke-sub-", subscription.Namespace+"-"+subscription.Name, string(subscription.UID), maxJobNameForGeneratedPods)
}

func subscriptionIdentityAbsenceJobName(subscription *maasv1alpha1.MaaSSubscription) string {
	const maxJobNameForGeneratedPods = 57
	return tenantreconcile.BoundedName("maas-api-sub-absence-", subscription.Namespace+"-"+subscription.Name, string(subscription.UID), maxJobNameForGeneratedPods)
}

// updateStatus returns the status write error so Reconcile can hand it to controller-runtime.
// The For() watch drops status-only events, so a failed write (typically a conflict with
// scanForDuplicatePriority) is only retried through that error-driven requeue.
// The controller upgrades before maas-api. Add support for new Ready reasons
// in maas-api's phaseFromReady one release before emitting them here.
func (r *MaaSSubscriptionReconciler) updateStatus(ctx context.Context, subscription *maasv1alpha1.MaaSSubscription, phase maasv1alpha1.Phase, message string, statusSnapshot *maasv1alpha1.MaaSSubscriptionStatus) error {
	if subscription.Spec.OrganizationID() == "" {
		apimeta.SetStatusCondition(&subscription.Status.Conditions, metav1.Condition{
			Type:               maasv1alpha1.ConditionBillingAttributionWarning,
			Status:             metav1.ConditionTrue,
			Reason:             "NoOrganization",
			Message:            "spec.organization is not set; usage lacks a stable organization association for billing",
			ObservedGeneration: subscription.GetGeneration(),
		})
	} else {
		apimeta.RemoveStatusCondition(&subscription.Status.Conditions, maasv1alpha1.ConditionBillingAttributionWarning)
	}

	updateErr := retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		latest := &maasv1alpha1.MaaSSubscription{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(subscription), latest); err != nil {
			return err
		}

		currentStatus := latest.Status
		targetStatus := currentStatus
		targetStatus.Phase = phase
		targetStatus.Conditions = append([]metav1.Condition(nil), currentStatus.Conditions...)
		for _, conditionType := range []string{maasv1alpha1.ConditionInferenceObjectivesReady, maasv1alpha1.ConditionBillingAttributionWarning} {
			if apimeta.FindStatusCondition(subscription.Status.Conditions, conditionType) == nil {
				apimeta.RemoveStatusCondition(&targetStatus.Conditions, conditionType)
			}
		}
		for _, condition := range subscription.Status.Conditions {
			if condition.Type == ConditionSpecPriorityDuplicate {
				continue
			}
			apimeta.SetStatusCondition(&targetStatus.Conditions, condition)
		}

		var status metav1.ConditionStatus
		var reason maasv1alpha1.ConditionReason
		switch phase {
		case maasv1alpha1.PhaseActive:
			status = metav1.ConditionTrue
			reason = maasv1alpha1.ReasonReconciled
		case maasv1alpha1.PhaseDegraded:
			status = metav1.ConditionFalse
			reason = maasv1alpha1.ReasonPartialFailure
		case maasv1alpha1.PhaseFailed:
			status = metav1.ConditionFalse
			reason = maasv1alpha1.ReasonReconcileFailed
		case maasv1alpha1.PhaseInvalid:
			status = metav1.ConditionFalse
			reason = maasv1alpha1.ReasonInvalidSpec
		default:
			status = metav1.ConditionUnknown
			reason = maasv1alpha1.ReasonUnknown
		}

		apimeta.SetStatusCondition(&targetStatus.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             status,
			Reason:             string(reason),
			Message:            message,
			ObservedGeneration: subscription.GetGeneration(),
		})

		targetStatus.RateLimitIdentity = subscription.Status.RateLimitIdentity
		targetStatus.ModelRefStatuses = subscription.Status.ModelRefStatuses
		targetStatus.TokenRateLimitStatuses = subscription.Status.TokenRateLimitStatuses
		targetStatus.FlowControlStatuses = subscription.Status.FlowControlStatuses
		if equality.Semantic.DeepEqual(currentStatus, targetStatus) {
			return nil
		}

		patchBase := latest.DeepCopy()
		patchBase.Status = currentStatus
		patchTarget := latest.DeepCopy()
		patchTarget.Status = targetStatus
		if err := r.Status().Patch(ctx, patchTarget, client.MergeFromWithOptions(patchBase, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		r.recordBillingAttributionTransition(patchTarget, apimeta.FindStatusCondition(
			currentStatus.Conditions, maasv1alpha1.ConditionBillingAttributionWarning))
		return nil
	})
	if updateErr != nil {
		return fmt.Errorf("failed to patch MaaSSubscription status: %w", updateErr)
	}
	return nil
}

func (r *MaaSSubscriptionReconciler) recordBillingAttributionTransition(
	subscription *maasv1alpha1.MaaSSubscription,
	prior *metav1.Condition,
) {
	if r.Recorder == nil {
		return
	}
	current := apimeta.FindStatusCondition(
		subscription.Status.Conditions, maasv1alpha1.ConditionBillingAttributionWarning)
	warning := current != nil && current.Status == metav1.ConditionTrue
	wasWarning := prior != nil && prior.Status == metav1.ConditionTrue
	if warning == wasWarning {
		return
	}

	if warning {
		r.Recorder.Eventf(subscription, nil, corev1.EventTypeWarning, current.Reason,
			"ReconcileSubscription", "%s", current.Message)
		return
	}
	r.Recorder.Eventf(subscription, nil, corev1.EventTypeNormal, "BillingAttributionRestored",
		"ReconcileSubscription", "spec.organization provides a stable billing association")
}

// scanForDuplicatePriority lists live MaaSSubscriptions and sets SpecPriorityDuplicate
// on each. Triggered on create, delete, or when spec.priority changes (see SetupWithManager).
func (r *MaaSSubscriptionReconciler) scanForDuplicatePriority(ctx context.Context) {
	log := oteljson.FromContext(ctx).WithName("MaaSSubscriptionDuplicatePriority")
	var list maasv1alpha1.MaaSSubscriptionList
	if err := r.List(ctx, &list); err != nil {
		log.Error(err, "failed to list MaaSSubscriptions for duplicate priority scan")
		return
	}
	list.Items = filterSubscriptionsByTenantNamespace(ctx, r.Client, list.Items, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)

	liveIdx := make([]int, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			liveIdx = append(liveIdx, i)
		}
	}

	type priorityScope struct {
		namespace string
		priority  int32
	}

	byPriority := make(map[priorityScope][]string)
	for _, i := range liveIdx {
		s := &list.Items[i]
		k := s.Namespace + "/" + s.Name
		scope := priorityScope{namespace: s.Namespace, priority: s.Spec.Priority}
		byPriority[scope] = append(byPriority[scope], k)
	}
	for scope := range byPriority {
		sort.Strings(byPriority[scope])
	}

	var duplicateDetails []string
	for scope, keys := range byPriority {
		if len(keys) > 1 {
			duplicateDetails = append(duplicateDetails, fmt.Sprintf("namespace=%s priority=%d:%v", scope.namespace, scope.priority, keys))
		}
	}
	sort.Strings(duplicateDetails)
	if len(duplicateDetails) > 0 {
		log.Info("duplicate MaaSSubscription spec.priority groups within a namespace — resolve ties for predictable API key mint / subscription selection",
			"groups", duplicateDetails)
	}

	for _, i := range liveIdx {
		s := &list.Items[i]
		selfKey := s.Namespace + "/" + s.Name
		p := s.Spec.Priority
		keys := byPriority[priorityScope{namespace: s.Namespace, priority: p}]
		var peers []string
		for _, k := range keys {
			if k != selfKey {
				peers = append(peers, k)
			}
		}

		latest := &maasv1alpha1.MaaSSubscription{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, latest); err != nil {
			log.Error(err, "failed to get MaaSSubscription for duplicate priority status patch", "subscription", selfKey)
			continue
		}
		if !latest.DeletionTimestamp.IsZero() {
			continue
		}

		gen := latest.GetGeneration()
		var desired metav1.Condition
		if len(peers) == 0 {
			desired = metav1.Condition{
				Type:               ConditionSpecPriorityDuplicate,
				Status:             metav1.ConditionFalse,
				Reason:             "NoDuplicatePeers",
				Message:            "",
				ObservedGeneration: gen,
			}
		} else {
			desired = metav1.Condition{
				Type:               ConditionSpecPriorityDuplicate,
				Status:             metav1.ConditionTrue,
				Reason:             "SharedPriority",
				Message:            fmt.Sprintf("spec.priority %d is shared with: %s", p, strings.Join(peers, ", ")),
				ObservedGeneration: gen,
			}
		}

		cur := apimeta.FindStatusCondition(latest.Status.Conditions, ConditionSpecPriorityDuplicate)
		if conditionsSemanticallyEqual(cur, &desired) {
			continue
		}
		patchErr := retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
			reader := r.APIReader
			if reader == nil {
				reader = r.Client
			}
			current := &maasv1alpha1.MaaSSubscription{}
			if err := reader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, current); err != nil {
				return err
			}
			currentCondition := apimeta.FindStatusCondition(current.Status.Conditions, ConditionSpecPriorityDuplicate)
			if conditionsSemanticallyEqual(currentCondition, &desired) {
				return nil
			}
			patchBase := current.DeepCopy()
			apimeta.SetStatusCondition(&current.Status.Conditions, desired)
			return r.Status().Patch(ctx, current, client.MergeFromWithOptions(patchBase, client.MergeFromWithOptimisticLock{}))
		})
		if patchErr != nil {
			log.Error(patchErr, "failed to update SpecPriorityDuplicate status", "subscription", selfKey)
		}
	}
}

func conditionsSemanticallyEqual(a, b *metav1.Condition) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Type == b.Type && a.Status == b.Status && a.Reason == b.Reason && a.Message == b.Message && a.ObservedGeneration == b.ObservedGeneration
}

// SetupWithManager sets up the controller with the Manager.
func (r *MaaSSubscriptionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if strings.TrimSpace(r.AppNamespace) == "" {
		return errors.New("application namespace is required for MaaSSubscription cleanup")
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("maas-subscription-controller")
	}
	// Register field indexer for efficient lookup of MaaSSubscriptions by model reference.
	// This avoids cluster-wide scans when finding subscriptions for a specific model.
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&maasv1alpha1.MaaSSubscription{},
		modelRefIndexKey,
		func(obj client.Object) []string {
			sub, ok := obj.(*maasv1alpha1.MaaSSubscription)
			if !ok {
				return nil
			}
			var refs []string
			for _, modelRef := range sub.Spec.ModelRefs {
				// Index value format: "namespace/name"
				refs = append(refs, modelRef.Namespace+"/"+modelRef.Name)
			}
			return refs
		},
	); err != nil {
		return fmt.Errorf("failed to setup field indexer for MaaSSubscription: %w", err)
	}

	b := ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: max(1, r.MaxConcurrentReconciles)}).
		For(&maasv1alpha1.MaaSSubscription{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.Funcs{UpdateFunc: deletionTimestampSet},
		))).
		// Full scan of duplicate spec.priority on create, delete, or priority-only spec update.
		// Does not enqueue reconciles; only patches status conditions on all subscriptions.
		Watches(
			&maasv1alpha1.MaaSSubscription{},
			duplicatePriorityScanHandler(r),
			builder.WithPredicates(duplicatePriorityScanPredicate()),
		).
		// Watch HTTPRoutes so we re-reconcile when KServe creates/updates a route
		// (fixes race condition where MaaSSubscription is created before HTTPRoute exists).
		Watches(&gatewayapiv1.HTTPRoute{}, handler.EnqueueRequestsFromMapFunc(
			r.mapHTTPRouteToMaaSSubscriptions,
		), builder.WithPredicates(httpRouteChangedForSubscription())).
		// Watch MaaSModelRefs so we re-reconcile when a model is created or deleted.
		Watches(&maasv1alpha1.MaaSModelRef{}, handler.EnqueueRequestsFromMapFunc(
			r.mapMaaSModelRefToMaaSSubscriptions,
		)).
		// Watch AITenants so gateway/OIDC platform-context changes refresh subscription
		// gateway validation for the affected tenant namespace.
		Watches(&maasv1alpha1.AITenant{}, handler.EnqueueRequestsFromMapFunc(
			r.mapAITenantToMaaSSubscriptions,
		)).
		// Watch tenant configs: the tenant name is part of each InferenceObjective name, and
		// the tenant gateway decides which models get one.
		Watches(&maasv1alpha1.MaasTenantConfig{}, handler.EnqueueRequestsFromMapFunc(
			r.mapTenantConfigToMaaSSubscriptions,
		), builder.WithPredicates(predicate.Or(predicate.LabelChangedPredicate{}, predicate.GenerationChangedPredicate{}))).
		Watches(&maasv1alpha1.Tenant{}, handler.EnqueueRequestsFromMapFunc(
			r.mapTenantConfigToMaaSSubscriptions,
		), builder.WithPredicates(predicate.Or(predicate.LabelChangedPredicate{}, predicate.GenerationChangedPredicate{})))

	// Watch LLMInferenceServices so InferencePool changes refresh InferenceObjectives.
	// If the KServe CRD is not registered at startup, the watch is added when it appears.
	const llmisvcCRD = "llminferenceservices.serving.kserve.io"
	llmisvcExists := crdExists(context.Background(), mgr.GetAPIReader(), llmisvcCRD)
	if llmisvcExists {
		b = b.Watches(&kservev1alpha2.LLMInferenceService{},
			handler.EnqueueRequestsFromMapFunc(r.mapLLMISvcToMaaSSubscriptions),
			builder.WithPredicates(llmisvcRouterStatusChangedPredicate{}),
		)
	}

	// Watch generated InferenceObjectives so edits and deletions are reverted. Reconcile
	// reads them through the same cache. If the CRD is not registered at startup, the InferenceObjective pass is
	// skipped until it appears.
	ioExists := crdExists(context.Background(), mgr.GetAPIReader(), inferenceObjectiveCRD)
	r.inferenceObjectivesUnavailable.Store(!ioExists)
	if ioExists {
		b = b.Watches(&llmdv1alpha2.InferenceObjective{},
			handler.EnqueueRequestsFromMapFunc(mapInferenceObjectiveToSubscription),
			builder.WithPredicates(ownedInferenceObjectivePredicate()),
		)
	} else {
		ctrl.Log.Info("InferenceObjective CRD not yet registered; request priority is skipped until it appears")
	}

	// Watch generated TokenRateLimitPolicies — Kuadrant CRD must be present for this watch to succeed.
	// If not yet registered at startup, the watch is added dynamically when the CRD appears.
	const trlpCRD = "tokenratelimitpolicies.kuadrant.io"
	trlpExists := crdExists(context.Background(), mgr.GetAPIReader(), trlpCRD)
	if trlpExists {
		generatedTRLP := &unstructured.Unstructured{}
		generatedTRLP.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
		b = b.Watches(generatedTRLP, handler.EnqueueRequestsFromMapFunc(
			r.mapGeneratedTRLPToParent,
		), builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			unstructuredConditionsChangedPredicate{},
		)))
	} else {
		ctrl.Log.Info("TokenRateLimitPolicy CRD not yet registered; watch will be added dynamically when Kuadrant is ready")
	}

	if r.TenantNamespaceDiscoveryEnabled {
		// Watch Namespaces so that subscriptions in newly labeled tenant
		// namespaces are discovered without a controller restart.
		b = b.Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(
			r.mapNamespaceToMaaSSubscriptions,
		), builder.WithPredicates(predicate.LabelChangedPredicate{}))
	}

	c, err := b.Build(r)
	if err != nil {
		return err
	}

	if !trlpExists {
		if err := registerWatchWhenCRDAppears(c, mgr, trlpCRD, func() source.Source {
			trlp := &unstructured.Unstructured{}
			trlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "TokenRateLimitPolicy"})
			return source.Kind(mgr.GetCache(), trlp,
				handler.TypedFuncs[*unstructured.Unstructured, reconcile.Request]{
					CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[*unstructured.Unstructured], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
						for _, req := range r.mapGeneratedTRLPToParent(ctx, e.Object) {
							q.Add(req)
						}
					},
					UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[*unstructured.Unstructured], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
						if e.ObjectOld == nil || e.ObjectNew == nil {
							return
						}
						if e.ObjectOld.GetGeneration() == e.ObjectNew.GetGeneration() &&
							unstructuredConditionSignature(e.ObjectOld) == unstructuredConditionSignature(e.ObjectNew) {
							return
						}
						for _, req := range r.mapGeneratedTRLPToParent(ctx, e.ObjectNew) {
							q.Add(req)
						}
					},
					DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[*unstructured.Unstructured], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
						for _, req := range r.mapGeneratedTRLPToParent(ctx, e.Object) {
							q.Add(req)
						}
					},
				},
			)
		}); err != nil {
			return fmt.Errorf("failed to register CRD watcher for TokenRateLimitPolicy: %w", err)
		}
	}
	if !llmisvcExists {
		if err := registerWatchWhenCRDAppears(c, mgr, llmisvcCRD, func() source.Source {
			// Typed, matching the static path and the InferenceObjective watch below.
			// See the equivalent comment in maasmodelref_controller.go for the full
			// explanation: an unstructured watch and typed reads use separate informers,
			// so events and reads have independent lag.
			return source.Kind(mgr.GetCache(), client.Object(&kservev1alpha2.LLMInferenceService{}),
				handler.EnqueueRequestsFromMapFunc(r.mapLLMISvcToMaaSSubscriptions),
				llmisvcRouterStatusChangedPredicate{},
			)
		}); err != nil {
			return fmt.Errorf("failed to register CRD watcher for LLMInferenceService: %w", err)
		}
	}
	if !ioExists {
		if err := registerWatchWhenCRDEstablished(c, mgr, inferenceObjectiveCRD, func() source.Source {
			return source.Kind(mgr.GetCache(), client.Object(&llmdv1alpha2.InferenceObjective{}),
				handler.EnqueueRequestsFromMapFunc(mapInferenceObjectiveToSubscription),
				ownedInferenceObjectivePredicate(),
			)
		}, func(ctx context.Context) ([]reconcile.Request, error) {
			// Runs only after the watch is registered, so no objective edit goes unseen.
			r.inferenceObjectivesUnavailable.Store(false)
			return r.subscriptionsWithInferencePriority(ctx)
		}); err != nil {
			return fmt.Errorf("failed to register CRD watcher for InferenceObjective: %w", err)
		}
	}
	return nil
}

func (r *MaaSSubscriptionReconciler) mapAITenantToMaaSSubscriptions(ctx context.Context, obj client.Object) []reconcile.Request {
	aitenant, ok := obj.(*maasv1alpha1.AITenant)
	if !ok {
		return nil
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, r.DefaultTenantNamespace)
	subList := &maasv1alpha1.MaaSSubscriptionList{}
	if err := r.List(ctx, subList, client.InNamespace(tenantNamespace)); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list MaaSSubscription resources for AITenant change",
			"tenantNamespace", tenantNamespace,
			"aitenant", obj.GetNamespace()+"/"+obj.GetName())
		return nil
	}
	subList.Items = filterSubscriptionsByTenantNamespace(ctx, r.Client, subList.Items, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)

	requests := make([]reconcile.Request, len(subList.Items))
	for i, sub := range subList.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: sub.Name, Namespace: sub.Namespace}}
	}
	return requests
}

// duplicatePriorityScanHandler runs a full duplicate-priority scan without enqueuing reconciles.
func duplicatePriorityScanHandler(r *MaaSSubscriptionReconciler) handler.EventHandler {
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, _ event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.scanForDuplicatePriority(ctx)
		},
		UpdateFunc: func(ctx context.Context, _ event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.scanForDuplicatePriority(ctx)
		},
		DeleteFunc: func(ctx context.Context, _ event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.scanForDuplicatePriority(ctx)
		},
	}
}

// duplicatePriorityScanPredicate limits full scans to subscription lifecycle / priority changes.
func duplicatePriorityScanPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSub, ok1 := e.ObjectOld.(*maasv1alpha1.MaaSSubscription)
			newSub, ok2 := e.ObjectNew.(*maasv1alpha1.MaaSSubscription)
			if !ok1 || !ok2 {
				return false
			}
			return oldSub.Spec.Priority != newSub.Spec.Priority
		},
		DeleteFunc: func(event.DeleteEvent) bool { return true },
	}
}

// mapNamespaceToMaaSSubscriptions enqueues all MaaSSubscription resources in a
// namespace when that namespace's labels change (e.g. AITenant label added or removed).
func (r *MaaSSubscriptionReconciler) mapNamespaceToMaaSSubscriptions(ctx context.Context, obj client.Object) []reconcile.Request {
	ns := obj.GetName()
	if ns != r.DefaultTenantNamespace && !r.TenantNamespaceDiscoveryEnabled {
		return nil
	}
	subList := &maasv1alpha1.MaaSSubscriptionList{}
	if err := r.List(ctx, subList, client.InNamespace(ns)); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list MaaSSubscription for namespace label change", "namespace", ns)
		return nil
	}
	requests := make([]reconcile.Request, len(subList.Items))
	for i, s := range subList.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: s.Name, Namespace: s.Namespace}}
	}
	return requests
}

// mapGeneratedTRLPToParent maps a generated TokenRateLimitPolicy back to every
// MaaSSubscription that references the same model. The TokenRateLimitPolicy is per-model
// and aggregated, so all contributing subscriptions need a status refresh.
func (r *MaaSSubscriptionReconciler) mapGeneratedTRLPToParent(ctx context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels["app.kubernetes.io/managed-by"] != "maas-controller" {
		return nil
	}
	modelName := labels["maas.opendatahub.io/model"]
	if modelName == "" {
		return nil
	}
	modelNamespace := labels["maas.opendatahub.io/model-namespace"]
	if modelNamespace == "" {
		modelNamespace = obj.GetNamespace()
	}
	modelKey := modelNamespace + "/" + modelName
	var subscriptions maasv1alpha1.MaaSSubscriptionList
	if err := r.List(ctx, &subscriptions, client.MatchingFields{modelRefIndexKey: modelKey}); err != nil {
		return nil
	}
	subscriptions.Items = filterSubscriptionsByTenantNamespace(ctx, r.Client, subscriptions.Items, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)

	seen := make(map[types.NamespacedName]struct{}, len(subscriptions.Items))
	requests := make([]reconcile.Request, 0, len(subscriptions.Items))
	for _, sub := range subscriptions.Items {
		if !sub.GetDeletionTimestamp().IsZero() {
			continue
		}
		key := types.NamespacedName{Name: sub.Name, Namespace: sub.Namespace}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	return requests
}

// mapMaaSModelRefToMaaSSubscriptions returns reconcile requests for all MaaSSubscriptions
// that reference the given MaaSModelRef.
func (r *MaaSSubscriptionReconciler) mapMaaSModelRefToMaaSSubscriptions(ctx context.Context, obj client.Object) []reconcile.Request {
	model, ok := obj.(*maasv1alpha1.MaaSModelRef)
	if !ok {
		return nil
	}
	// Use field indexer to efficiently find subscriptions for this specific model
	modelKey := model.Namespace + "/" + model.Name
	var subscriptions maasv1alpha1.MaaSSubscriptionList
	if err := r.List(ctx, &subscriptions, client.MatchingFields{modelRefIndexKey: modelKey}); err != nil {
		return nil
	}
	subscriptions.Items = filterSubscriptionsByTenantNamespace(ctx, r.Client, subscriptions.Items, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	// Deduplicate requests (same subscription shouldn't be queued multiple times)
	seen := make(map[types.NamespacedName]struct{}, len(subscriptions.Items))
	var requests []reconcile.Request
	for _, s := range subscriptions.Items {
		key := types.NamespacedName{Name: s.Name, Namespace: s.Namespace}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	return requests
}

// httpRouteChangedForSubscription drops HTTPRoute status writes, which gateway and
// Kuadrant controllers make as policies attach. MaaSSubscription reconcile resolves a
// model's route by existence, name and labels, checks spec.parentRefs against the tenant
// Gateway and owns the TokenRateLimitPolicy by the route; it never reads route status.
// TokenRateLimitPolicy status reaches it through the TokenRateLimitPolicy watch.
func httpRouteChangedForSubscription() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.LabelChangedPredicate{},
		predicate.Funcs{UpdateFunc: uidChanged},
	)
}

// mapHTTPRouteToMaaSSubscriptions returns reconcile requests for all MaaSSubscriptions
// that reference models in the HTTPRoute's namespace.
func (r *MaaSSubscriptionReconciler) mapHTTPRouteToMaaSSubscriptions(ctx context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayapiv1.HTTPRoute)
	if !ok {
		return nil
	}
	// Find MaaSModelRefs in this namespace
	var models maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &models, client.InNamespace(route.Namespace)); err != nil {
		return nil
	}
	if len(models.Items) == 0 {
		return nil
	}
	// Use field indexer to find subscriptions for each model, deduplicating results
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	for _, m := range models.Items {
		modelKey := m.Namespace + "/" + m.Name
		var subscriptions maasv1alpha1.MaaSSubscriptionList
		if err := r.List(ctx, &subscriptions, client.MatchingFields{modelRefIndexKey: modelKey}); err != nil {
			continue // skip this model on error, don't fail entire mapping
		}
		subscriptions.Items = filterSubscriptionsByTenantNamespace(ctx, r.Client, subscriptions.Items, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)
		for _, s := range subscriptions.Items {
			key := types.NamespacedName{Name: s.Name, Namespace: s.Namespace}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}
