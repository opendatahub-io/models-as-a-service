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
	"maps"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	kservev1alpha2 "github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	routv1 "github.com/openshift/api/route/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"knative.dev/pkg/apis"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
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
)

// MaaSModelRefReconciler reconciles a MaaSModelRef object
type MaaSModelRefReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader bypasses the manager cache for direct reads.
	APIReader client.Reader

	// gatewayResourceCache is a label-scoped cache for Gateway Routes and Services.
	// It is separate from the manager cache so its Service selector cannot hide
	// unrelated Services from other reconcilers.
	gatewayResourceCache client.Reader

	// GatewayName and GatewayNamespace identify the Gateway used for model HTTPRoutes (configurable via flags).
	GatewayName      string
	GatewayNamespace string

	// DefaultTenantNamespace is the legacy single-tenant namespace.
	DefaultTenantNamespace string
	// TenantNamespaceDiscoveryEnabled enables AITenant-labeled tenant namespaces.
	TenantNamespaceDiscoveryEnabled bool

	// AITenantNamespace is the infrastructure namespace where AITenant CRs live.
	AITenantNamespace string

	// Recorder emits Kubernetes events for model identity conflict warnings.
	Recorder events.EventRecorder
}

func (r *MaaSModelRefReconciler) gatewayName() string {
	return r.GatewayName
}

func (r *MaaSModelRefReconciler) gatewayNamespace() string {
	return r.GatewayNamespace
}

//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasmodelrefs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasmodelrefs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasmodelrefs/finalizers,verbs=update
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maassubscriptions,verbs=get;list;watch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasauthpolicies,verbs=get;list;watch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=aitenants,verbs=get;list;watch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
//+kubebuilder:rbac:groups=kuadrant.io,resources=authpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=serving.kserve.io,resources=llminferenceservices,verbs=get;list;watch

const maasModelFinalizer = "maas.opendatahub.io/model-cleanup"

// Field index for efficiently finding MaaSModelRefs by their modelRef.name
const modelRefNameIndex = "spec.modelRef.name"

// modelRefNameIndexer returns the modelRef.name for indexing
func modelRefNameIndexer(obj client.Object) []string {
	model, ok := obj.(*maasv1alpha1.MaaSModelRef)
	if !ok || model.Spec.ModelRef.Name == "" {
		return nil
	}
	return []string{model.Spec.ModelRef.Name}
}

const tenantAssociationIndex = ".tenantAssociation"
const tenantAssociationUnresolved = "_unresolved_"

// tenantAssociationIndexer indexes MaaSModelRefs by their effective tenant:
//   - spec.tenantRef if set (explicit reference)
//   - status.resolvedTenantRef if spec.tenantRef is empty (auto-resolved)
//   - sentinel "_unresolved_" if both are empty (not yet resolved)
func tenantAssociationIndexer(obj client.Object) []string {
	model, ok := obj.(*maasv1alpha1.MaaSModelRef)
	if !ok {
		return nil
	}
	if model.Spec.TenantRef != "" {
		return []string{model.Spec.TenantRef}
	}
	if model.Status.ResolvedTenantRef != "" {
		return []string{model.Status.ResolvedTenantRef}
	}
	return []string{tenantAssociationUnresolved}
}

// backendNotReadyRequeueInterval is how often a model whose backend is not yet
// ready is re-checked without an event.
//
// The LLMInferenceService watch normally delivers the Ready transition, but the
// dynamic (late-CRD) path registers the watch asynchronously and may miss the
// event if the backend becomes ready in the narrow window before the watch is
// established. This backstop closes that gap. It is deliberately narrow: it
// fires only while the backend itself is not ready, not for models that are
// intentionally not Ready because governance is missing or the HTTPRoute has
// not appeared yet — those have their own watches and do not need polling.
const backendNotReadyRequeueInterval = 10 * time.Second

// requeueWhileBackendNotReady returns a timed re-check when the backend is not
// yet ready, so a dropped LLMInferenceService Ready event cannot strand the
// phase. Returns an empty Result (event-only) once the backend is ready.
func requeueWhileBackendNotReady(runtimeReady bool) ctrl.Result {
	if runtimeReady {
		return ctrl.Result{}
	}
	return ctrl.Result{RequeueAfter: backendNotReadyRequeueInterval}
}

func (r *MaaSModelRefReconciler) preserveStatusOnOpenShiftRouteLookupFailure(
	ctx context.Context,
	model *maasv1alpha1.MaaSModelRef,
	statusSnapshot *maasv1alpha1.MaaSModelStatus,
	lookupErr error,
	previousStatus metav1.ConditionStatus,
	previousStatusExisted bool,
) error {
	model.Status = *statusSnapshot.DeepCopy()
	setOpenShiftRouteLookupCondition(
		model,
		metav1.ConditionFalse,
		maasv1alpha1.ReasonGetFailed,
		lookupErr.Error(),
	)
	r.emitOpenShiftRouteLookupEvent(model, previousStatus, previousStatusExisted)
	if equality.Semantic.DeepEqual(*statusSnapshot, model.Status) {
		return nil
	}
	return r.Status().Update(ctx, model)
}

func setOpenShiftRouteLookupCondition(
	model *maasv1alpha1.MaaSModelRef,
	status metav1.ConditionStatus,
	reason maasv1alpha1.ConditionReason,
	message string,
) (previousStatus metav1.ConditionStatus, existed bool) {
	previous := apimeta.FindStatusCondition(model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if previous != nil {
		previousStatus = previous.Status
		existed = true
	}
	apimeta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type:               maasv1alpha1.ConditionOpenShiftRouteLookupReady,
		Status:             status,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: model.GetGeneration(),
	})
	return previousStatus, existed
}

func openShiftRouteLookupStatus(
	model *maasv1alpha1.MaaSModelRef,
) (metav1.ConditionStatus, bool) {
	condition := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if condition == nil {
		return metav1.ConditionUnknown, false
	}
	return condition.Status, true
}

func (r *MaaSModelRefReconciler) emitOpenShiftRouteLookupEvent(
	model *maasv1alpha1.MaaSModelRef,
	previousStatus metav1.ConditionStatus,
	previousStatusExisted bool,
) {
	current := apimeta.FindStatusCondition(
		model.Status.Conditions, maasv1alpha1.ConditionOpenShiftRouteLookupReady)
	if r.Recorder == nil || current == nil ||
		previousStatusExisted && current.Status == previousStatus {
		return
	}
	if current.Status == metav1.ConditionFalse {
		r.Recorder.Eventf(model, nil, corev1.EventTypeWarning, "OpenShiftRouteLookupFailed",
			"Reconcile", "%s", current.Message)
		return
	}
	if current.Status == metav1.ConditionTrue &&
		previousStatusExisted && previousStatus == metav1.ConditionFalse {
		r.Recorder.Eventf(model, nil, corev1.EventTypeNormal, "OpenShiftRouteLookupRecovered",
			"Reconcile", "OpenShift Route lookup recovered")
	}
}

// Reconcile is part of the main kubernetes reconciliation loop
func (r *MaaSModelRefReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = oteljson.IntoContext(ctx)
	log := oteljson.FromContext(ctx).WithValues("MaaSModelRef", req.NamespacedName)

	model := &maasv1alpha1.MaaSModelRef{}
	if err := r.Get(ctx, req.NamespacedName, model); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		log.Error(err, "unable to fetch MaaSModelRef")
		return ctrl.Result{}, err
	}

	// Handle deletion
	if !model.GetDeletionTimestamp().IsZero() {
		return r.handleDeletion(ctx, log, model)
	}

	// Handle no spec (e.g. legacy resources created before spec was required).
	// No finalizer needed — there are no generated resources to clean up.
	if reflect.DeepEqual(model.Spec, maasv1alpha1.MaaSModelSpec{}) {
		statusSnapshot := model.Status.DeepCopy()
		return ctrl.Result{}, r.updateStatus(ctx, model, "Invalid", "spec is required", statusSnapshot)
	}

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(model, maasModelFinalizer) {
		controllerutil.AddFinalizer(model, maasModelFinalizer)
		if err := r.Update(ctx, model); err != nil {
			return ctrl.Result{}, err
		}
	}

	statusSnapshot := model.Status.DeepCopy()

	kind := model.Spec.ModelRef.Kind
	handler := GetBackendHandler(kind, r)
	if handler == nil {
		log.Error(nil, "unknown modelRef kind", "kind", kind)
		return ctrl.Result{}, r.updateStatus(ctx, model, "Failed", fmt.Sprintf("unknown kind: %s", kind), statusSnapshot)
	}

	if err := handler.ReconcileRoute(ctx, log, model); err != nil {
		if errors.Is(err, ErrKindNotImplemented) {
			return ctrl.Result{}, r.updateStatusWithReason(ctx, model, "Failed", fmt.Sprintf("kind not implemented: %s", kind), "Unsupported", statusSnapshot)
		}
		if errors.Is(err, ErrHTTPRouteNotFound) {
			// HTTPRoute doesn't exist yet — normal during startup. The HTTPRoute
			// watch re-enqueues this model when the route is created.
			model.Status.Endpoint = ""
			return ctrl.Result{}, r.updateStatus(ctx, model, "Pending", "Waiting for HTTPRoute to be created", statusSnapshot)
		}
		if errors.Is(err, ErrTenantResolutionPending) {
			model.Status.Endpoint = ""
			return ctrl.Result{}, r.updateStatus(ctx, model, "Pending", "Waiting for tenant resolution: "+err.Error(), statusSnapshot)
		}
		log.Error(err, "failed to reconcile HTTPRoute")
		if statusErr := r.updateStatus(ctx, model, "Failed", fmt.Sprintf("Failed to reconcile HTTPRoute: %v", err), statusSnapshot); statusErr != nil {
			log.Error(statusErr, "failed to persist reconcile failure")
		}
		return ctrl.Result{}, err
	}

	routeLookupPreviousStatus, routeLookupStatusExisted := openShiftRouteLookupStatus(model)
	setOpenShiftRouteLookupCondition(
		model,
		metav1.ConditionUnknown,
		maasv1alpha1.ReasonUnknown,
		"OpenShift Route lookup has not been evaluated",
	)
	endpoint, runtimeReady, err := handler.Status(ctx, log, model)
	if err != nil {
		if errors.Is(err, ErrKindNotImplemented) {
			model.Status.Endpoint = ""
			model.Status.Phase = "Failed"
			return ctrl.Result{}, r.updateStatusWithReason(ctx, model, "Failed", fmt.Sprintf("kind not implemented: %s", kind), "Unsupported", statusSnapshot)
		}
		if errors.Is(err, errOpenShiftRouteLookup) {
			log.Error(err, "OpenShift Route lookup failed; keeping last model status")
			if statusErr := r.preserveStatusOnOpenShiftRouteLookupFailure(
				ctx, model, statusSnapshot, err,
				routeLookupPreviousStatus, routeLookupStatusExisted,
			); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{}, err
		}
		log.Error(err, "failed to update model status")
		model.Status.Endpoint = ""
		model.Status.Phase = "Failed"
		if statusErr := r.updateStatus(ctx, model, "Failed", fmt.Sprintf("Failed to update model status: %v", err), statusSnapshot); statusErr != nil {
			log.Error(statusErr, "failed to persist reconcile failure")
		}
		return ctrl.Result{}, err
	}
	r.emitOpenShiftRouteLookupEvent(model, routeLookupPreviousStatus, routeLookupStatusExisted)
	if model.Spec.EndpointOverride != "" {
		model.Status.Endpoint = model.Spec.EndpointOverride
	} else {
		model.Status.Endpoint = endpoint
	}

	// Only update ResolvedModelAlias when a non-empty alias is returned.
	// An empty result with no error means the backing resource is not yet ready
	// (addresses not yet populated). An error indicates a transient API failure.
	// In both cases, preserve the existing alias so reverse lookups remain valid.
	if alias, err := handler.ResolveModelAlias(ctx, log, model); err != nil {
		log.Error(err, "failed to resolve model alias, keeping existing value")
	} else if alias != "" {
		model.Status.ResolvedModelAlias = alias
	}

	governed := r.checkGovernanceAttached(ctx, model)
	r.setGovernanceCondition(model, governed)
	if runtimeReady {
		markRuntimeReady(model)
	} else {
		reason, message := handler.NotReadyReason()
		markRuntimeNotReady(model, reason, message)
	}
	r.checkModelIdentityConflict(ctx, log, model)

	phase, message := deriveModelPhase(governed, runtimeReady)
	if phase != "Ready" {
		model.Status.Endpoint = ""
	}
	if err := r.updateStatus(ctx, model, phase, message, statusSnapshot); err != nil {
		return ctrl.Result{}, err
	}
	return requeueWhileBackendNotReady(runtimeReady), nil
}

// checkGovernanceAttached returns true if there is at least one active
// MaaSSubscription AND at least one active MaaSAuthPolicy referencing this model.
// No admin CR names, namespaces, or UIDs are propagated to status.
func (r *MaaSModelRefReconciler) checkGovernanceAttached(ctx context.Context, model *maasv1alpha1.MaaSModelRef) bool {
	sub := r.findAnySubscriptionForModel(ctx, model.Namespace, model.Name)
	if sub == nil {
		return false
	}
	ap := r.findAnyAuthPolicyForModel(ctx, model.Namespace, model.Name)
	return ap != nil
}

func (r *MaaSModelRefReconciler) findAnySubscriptionForModel(ctx context.Context, modelNamespace, modelName string) *maasv1alpha1.MaaSSubscription {
	subs, err := findAllSubscriptionsForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		return nil
	}
	subs = filterSubscriptionsByTenantNamespace(ctx, r.Client, subs, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	if len(subs) == 0 {
		return nil
	}
	return &subs[0]
}

func (r *MaaSModelRefReconciler) findAnyAuthPolicyForModel(ctx context.Context, modelNamespace, modelName string) *maasv1alpha1.MaaSAuthPolicy {
	policies, err := findAllAuthPoliciesForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		return nil
	}
	policies = filterAuthPoliciesByTenantNamespace(ctx, r.Client, policies, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	if len(policies) == 0 {
		return nil
	}
	return &policies[0]
}

func (r *MaaSModelRefReconciler) setGovernanceCondition(model *maasv1alpha1.MaaSModelRef, governed bool) {
	cond := metav1.Condition{
		Type:               maasv1alpha1.ConditionGovernanceAttached,
		ObservedGeneration: model.GetGeneration(),
	}
	if governed {
		cond.Status = metav1.ConditionTrue
		cond.Reason = string(maasv1alpha1.ReasonGovernancePaired)
		cond.Message = "Active governance pairing found"
	} else {
		prev := apimeta.FindStatusCondition(model.Status.Conditions, maasv1alpha1.ConditionGovernanceAttached)
		cond.Status = metav1.ConditionFalse
		if prev != nil && prev.Status == metav1.ConditionTrue {
			cond.Reason = string(maasv1alpha1.ReasonGovernanceGap)
			cond.Message = "Governance pairing lost"
		} else {
			cond.Reason = string(maasv1alpha1.ReasonNoPairingFound)
			cond.Message = "No active subscription and auth policy pairing found"
		}
	}
	apimeta.SetStatusCondition(&model.Status.Conditions, cond)
}

// markRuntimeReady records a healthy backend on RuntimeReady.
func markRuntimeReady(model *maasv1alpha1.MaaSModelRef) {
	setRuntimeReadyCondition(model, metav1.ConditionTrue, maasv1alpha1.ReasonRuntimeHealthy, "Backend is healthy")
}

// markRuntimeNotReady records why the backend is not ready on RuntimeReady; an empty
// reason keeps the generic one.
func markRuntimeNotReady(model *maasv1alpha1.MaaSModelRef, reason maasv1alpha1.ConditionReason, message string) {
	if reason == "" {
		reason, message = maasv1alpha1.ReasonRuntimeHealthFailure, "Backend is not ready"
	}
	setRuntimeReadyCondition(model, metav1.ConditionFalse, reason, message)
}

func setRuntimeReadyCondition(model *maasv1alpha1.MaaSModelRef, status metav1.ConditionStatus, reason maasv1alpha1.ConditionReason, message string) {
	apimeta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type:               maasv1alpha1.ConditionRuntimeReady,
		Status:             status,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: model.GetGeneration(),
	})
}

func deriveModelPhase(governed, runtimeReady bool) (phase, message string) {
	switch {
	case governed && runtimeReady:
		return "Ready", "Governed and runtime-healthy"
	case governed && !runtimeReady:
		return "Unhealthy", "Governed but backend is not ready"
	case !governed && runtimeReady:
		return "Pending", "Awaiting governance pairing"
	default:
		return "Pending", "Awaiting governance pairing and backend readiness"
	}
}

func (r *MaaSModelRefReconciler) handleDeletion(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef) (ctrl.Result, error) {
	if controllerutil.ContainsFinalizer(model, maasModelFinalizer) {
		// Clean up generated AuthPolicies for this model
		if err := r.deleteGeneratedPoliciesByLabel(ctx, log, model.Namespace, model.Name, "AuthPolicy", "kuadrant.io", "v1"); err != nil {
			return ctrl.Result{}, err
		}

		// Clean up generated TokenRateLimitPolicies for this model
		if err := r.deleteGeneratedPoliciesByLabel(ctx, log, model.Namespace, model.Name, "TokenRateLimitPolicy", "kuadrant.io", "v1alpha1"); err != nil {
			return ctrl.Result{}, err
		}

		// Kind-specific cleanup (e.g. delete HTTPRoute for ExternalModel; no-op for llmisvc)
		if handler := GetBackendHandler(model.Spec.ModelRef.Kind, r); handler != nil {
			if err := handler.CleanupOnDelete(ctx, log, model); err != nil {
				log.Error(err, "failed to clean up backend resources")
				return ctrl.Result{}, err
			}
		}

		// Remove finalizer so the MaaSModelRef can be deleted
		controllerutil.RemoveFinalizer(model, maasModelFinalizer)
		if err := r.Update(ctx, model); err != nil {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

// deleteGeneratedPoliciesByLabel finds and deletes generated policies in the model's namespace
// (AuthPolicy or TokenRateLimitPolicy) labeled with the given model name.
func (r *MaaSModelRefReconciler) deleteGeneratedPoliciesByLabel(ctx context.Context, log logr.Logger, modelNamespace, modelName, kind, group, version string) error {
	policyList := &unstructured.UnstructuredList{}
	policyList.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: version, Kind: kind + "List"})

	labelSelector := client.MatchingLabels{
		"maas.opendatahub.io/model":    modelName,
		"app.kubernetes.io/managed-by": "maas-controller",
	}

	if err := r.List(ctx, policyList, client.InNamespace(modelNamespace), labelSelector); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("failed to list %s resources for model %s: %w", kind, modelName, err)
	}

	for i := range policyList.Items {
		p := &policyList.Items[i]
		if !isManaged(p) {
			// Respect the opendatahub.io/managed=false annotation even though it can lead to orphaned/stale Kuadrant resources
			log.Info(fmt.Sprintf("Generated %s opted out, skipping deletion", kind),
				"name", p.GetName(), "namespace", p.GetNamespace(), "model", modelName)
			continue
		}
		log.Info(fmt.Sprintf("Deleting generated %s on MaaSModelRef deletion", kind),
			"name", p.GetName(), "namespace", p.GetNamespace(), "model", modelName)
		if err := r.Delete(ctx, p); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete %s %s/%s: %w", kind, p.GetNamespace(), p.GetName(), err)
		}
	}

	return nil
}

func (r *MaaSModelRefReconciler) updateStatus(ctx context.Context, model *maasv1alpha1.MaaSModelRef, phase, message string, statusSnapshot *maasv1alpha1.MaaSModelStatus) error {
	return r.updateStatusWithReason(ctx, model, phase, message, "", statusSnapshot)
}

// updateStatusWithReason sets Phase and Ready condition; when phase is "Failed", reason overrides the default "ReconcileFailed" (e.g. "Unsupported" for unimplemented kinds).
func (r *MaaSModelRefReconciler) updateStatusWithReason(ctx context.Context, model *maasv1alpha1.MaaSModelRef, phase, message, reason string, statusSnapshot *maasv1alpha1.MaaSModelStatus) error {
	model.Status.Phase = phase

	status := metav1.ConditionTrue
	condReason := "Reconciled"
	if phase != "Ready" {
		status = metav1.ConditionFalse
		if reason != "" {
			condReason = reason
		} else if phase == "Failed" {
			condReason = "ReconcileFailed"
		} else if phase == "Invalid" {
			condReason = "InvalidSpec"
		} else {
			condReason = "BackendNotReady"
		}
	}

	apimeta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		Reason:             condReason,
		Message:            message,
		ObservedGeneration: model.GetGeneration(),
	})

	if equality.Semantic.DeepEqual(*statusSnapshot, model.Status) {
		return nil
	}

	if err := r.Status().Update(ctx, model); err != nil {
		log := oteljson.FromContext(ctx)
		log.Error(err, "failed to update MaaSModelRef status", "name", model.Name)
		return err
	}
	return nil
}

// llmisvcReadyChangedPredicate passes Create/Delete events and Update events
// where the LLMInferenceService's Ready condition status changed.
type llmisvcReadyChangedPredicate struct {
	predicate.Funcs
}

func (llmisvcReadyChangedPredicate) Update(e event.UpdateEvent) bool {
	oldObj, ok := e.ObjectOld.(*kservev1alpha2.LLMInferenceService)
	if !ok {
		return true
	}
	newObj, ok := e.ObjectNew.(*kservev1alpha2.LLMInferenceService)
	if !ok {
		return true
	}
	return llmisvcReadyStatus(oldObj) != llmisvcReadyStatus(newObj)
}

func llmisvcReadyStatus(obj *kservev1alpha2.LLMInferenceService) string {
	for _, c := range obj.Status.Conditions {
		if c.Type == apis.ConditionReady {
			return string(c.Status)
		}
	}
	return ""
}

// crdExists checks whether a CRD is installed by a targeted Get using the CRD name
// (format: <plural-lowercase-kind>.<group>, e.g. "authpolicies.kuadrant.io").
// Uses the API reader directly — not the REST mapper (scheme-registered types cause
// false positives) and not the cached client (cache not started at SetupWithManager time).
func crdExists(ctx context.Context, reader client.Reader, crdName string) bool {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := reader.Get(ctx, types.NamespacedName{Name: crdName}, crd)
	if err == nil {
		return true
	}
	if !apierrors.IsNotFound(err) {
		ctrl.Log.Error(err, "failed to check for CRD", "crdName", crdName)
	}
	return false
}

// crdPartialMetadata returns a PartialObjectMetadata stub for the CRD GVK.
// Using metadata-only informers avoids caching full CRD objects (50–200KB each
// due to OpenAPI schemas), which is the single biggest memory contributor on
// large clusters with 600+ CRDs.
func crdPartialMetadata() *metav1.PartialObjectMetadata {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"))
	return m
}

// registerWatchWhenCRDAppears dynamically registers a resource watch the first time
// the target CRD becomes available. It watches CRD metadata (to avoid caching full
// objects) and calls makeSource() exactly once via sync.Once when the named CRD is
// detected — so multiple CRD update events never produce duplicate watchers.
func registerWatchWhenCRDAppears(
	c controller.Controller,
	mgr ctrl.Manager,
	crdName string,
	makeSource func() source.Source,
) error {
	log := ctrl.Log.WithName("crd-watcher").WithValues("crdName", crdName)
	log.Info("CRD not yet registered at startup; will register watch dynamically when it appears")
	var once sync.Once
	return c.Watch(source.Kind(
		mgr.GetCache(),
		crdPartialMetadata(),
		handler.TypedEnqueueRequestsFromMapFunc[*metav1.PartialObjectMetadata](
			func(ctx context.Context, crd *metav1.PartialObjectMetadata) []reconcile.Request {
				if crd.Name != crdName {
					return nil
				}
				once.Do(func() {
					if err := c.Watch(makeSource()); err != nil {
						log.Error(err, "failed to register watch after CRD appeared")
					} else {
						log.Info("CRD appeared; watch registered dynamically")
					}
				})
				return nil
			},
		),
	))
}

// registerWatchWhenCRDEstablished is registerWatchWhenCRDAppears for a watch with a
// follow-up hook. Once the named CRD reports Established=True, it registers the watch and
// then runs onEstablished, enqueuing the requests it returns on c. Unlike
// registerWatchWhenCRDAppears, both steps are retried with backoff until they succeed.
//
// The CRD informer uses metadata-only objects to avoid caching full CRD specs.
// The Established condition is checked via a live API read when the CRD name matches.
func registerWatchWhenCRDEstablished(
	c controller.Controller,
	mgr ctrl.Manager,
	crdName string,
	makeSource func() source.Source,
	onEstablished func(context.Context) ([]reconcile.Request, error),
) error {
	reader := mgr.GetAPIReader()
	b := newCRDBootstrap(crdName, func() error { return c.Watch(makeSource()) }, onEstablished)
	b.log.Info("CRD not yet registered at startup; will register watch when it is established")
	return c.Watch(source.Kind(
		mgr.GetCache(),
		crdPartialMetadata(),
		handler.TypedFuncs[*metav1.PartialObjectMetadata, reconcile.Request]{
			CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[*metav1.PartialObjectMetadata], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				b.handleMetadata(ctx, e.Object.Name, reader, q)
			},
			UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[*metav1.PartialObjectMetadata], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				b.handleMetadata(ctx, e.ObjectNew.Name, reader, q)
			},
		},
	))
}

// crdBootstrap runs the one-time setup for registerWatchWhenCRDEstablished.
type crdBootstrap struct {
	log           logr.Logger
	crdName       string
	register      func() error
	onEstablished func(context.Context) ([]reconcile.Request, error)
	initialDelay  time.Duration
	maxDelay      time.Duration

	started atomic.Bool
	// done is closed when the watch is registered and the hook's requests are enqueued.
	done chan struct{}
}

func newCRDBootstrap(crdName string, register func() error, onEstablished func(context.Context) ([]reconcile.Request, error)) *crdBootstrap {
	return &crdBootstrap{
		log:           ctrl.Log.WithName("crd-watcher").WithValues("crdName", crdName),
		crdName:       crdName,
		register:      register,
		onEstablished: onEstablished,
		initialDelay:  time.Second,
		maxDelay:      time.Minute,
		done:          make(chan struct{}),
	}
}

// handleMetadata starts the bootstrap when a metadata-only CRD event matches.
// It claims ownership via CompareAndSwap on the first matching event and polls
// for the Established condition with exponential backoff on a background context
// that outlives the event handler. The goroutine terminates when the process exits.
func (b *crdBootstrap) handleMetadata(ctx context.Context, name string, reader client.Reader, q workqueue.TypedInterface[reconcile.Request]) {
	if name != b.crdName || !b.started.CompareAndSwap(false, true) {
		return
	}
	go b.waitForEstablishedAndRun(context.WithoutCancel(ctx), reader, q)
}

func (b *crdBootstrap) waitForEstablishedAndRun(ctx context.Context, reader client.Reader, q workqueue.TypedInterface[reconcile.Request]) {
	defer close(b.done)
	b.pollEstablished(ctx, reader)
	if !b.retry(ctx, "register watch", b.register) {
		return
	}
	b.log.Info("CRD established; watch registered dynamically")
	b.retry(ctx, "run CRD established hook", func() error {
		requests, err := b.onEstablished(ctx)
		if err != nil {
			return err
		}
		for _, req := range requests {
			q.Add(req)
		}
		return nil
	})
}

// pollEstablished polls indefinitely until the CRD reports Established=True.
// API errors are logged at Error; "not yet established" is logged at V(1)
// since it is the normal state during CRD install.
func (b *crdBootstrap) pollEstablished(ctx context.Context, reader client.Reader) {
	delay := b.initialDelay
	for {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := reader.Get(ctx, types.NamespacedName{Name: b.crdName}, &crd); err != nil {
			b.log.Error(err, "failed to read CRD for Established check; retrying", "after", delay)
		} else if crdEstablished(&crd) {
			return
		} else {
			b.log.V(1).Info("CRD not yet established; retrying", "after", delay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, b.maxDelay)
	}
}

// retry calls fn until it succeeds, doubling the delay between attempts up to maxDelay.
// It reports false if ctx ends first.
func (b *crdBootstrap) retry(ctx context.Context, what string, fn func() error) bool {
	delay := b.initialDelay
	for {
		err := fn()
		if err == nil {
			return true
		}
		b.log.Error(err, "failed to "+what+" after CRD was established; retrying", "after", delay)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
		delay = min(delay*2, b.maxDelay)
	}
}

// crdEstablished reports whether the CRD has the Established=True condition.
func crdEstablished(crd *apiextensionsv1.CustomResourceDefinition) bool {
	for _, cond := range crd.Status.Conditions {
		if cond.Type == apiextensionsv1.Established {
			return cond.Status == apiextensionsv1.ConditionTrue
		}
	}
	return false
}

func (r *MaaSModelRefReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()

	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("maas-modelref-controller")
	}
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}

	if err := mgr.GetFieldIndexer().IndexField(ctx, &maasv1alpha1.MaaSModelRef{}, modelRefNameIndex, modelRefNameIndexer); err != nil {
		return fmt.Errorf("failed to create field index %s: %w", modelRefNameIndex, err)
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &maasv1alpha1.MaaSModelRef{}, tenantAssociationIndex, tenantAssociationIndexer); err != nil {
		return fmt.Errorf("failed to create field index %s: %w", tenantAssociationIndex, err)
	}

	gatewayResourceCache, gatewayResourceCacheErr := r.setupGatewayResourceCache(mgr)
	if gatewayResourceCacheErr != nil {
		ctrl.Log.Info("Gateway resource cache unavailable; using API fallback",
			"error", gatewayResourceCacheErr)
		gatewayResourceCache = nil
	}
	r.gatewayResourceCache = gatewayResourceCache

	b := ctrl.NewControllerManagedBy(mgr).
		For(&maasv1alpha1.MaaSModelRef{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.Funcs{UpdateFunc: deletionTimestampSet},
		))).
		// Watch HTTPRoutes so we re-reconcile when KServe creates/updates a route
		// (fixes race condition where MaaSModelRef is created before HTTPRoute exists).
		Watches(&gatewayapiv1.HTTPRoute{}, handler.EnqueueRequestsFromMapFunc(
			r.mapHTTPRouteToMaaSModelRefs,
		), builder.WithPredicates(httpRouteChangedForModelRef())).
		// Watch sibling MaaSModelRefs so model-identity-conflict detection stays
		// current: a newly created/deleted sibling, or one whose resolved alias
		// or resolved tenant changed, can introduce or resolve a conflict for
		// every other model in the namespace even though those models' own
		// specs didn't change.
		//
		// Only siblings sharing the affected alias are enqueued (not the entire
		// namespace) to avoid O(N²) fan-out in namespaces with many models.
		Watches(&maasv1alpha1.MaaSModelRef{}, &handler.Funcs{
			CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if m, ok := e.Object.(*maasv1alpha1.MaaSModelRef); ok {
					r.enqueueSiblingsWithAlias(ctx, m, q, "")
				}
			},
			UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				oldM, ok1 := e.ObjectOld.(*maasv1alpha1.MaaSModelRef)
				newM, ok2 := e.ObjectNew.(*maasv1alpha1.MaaSModelRef)
				if ok1 && ok2 && siblingConflictFieldsChanged(oldM, newM) {
					r.enqueueSiblingsWithAlias(ctx, newM, q, oldM.Status.ResolvedModelAlias)
				}
			},
			DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if m, ok := e.Object.(*maasv1alpha1.MaaSModelRef); ok {
					r.enqueueSiblingsWithAlias(ctx, m, q, "")
				}
			},
		})

	if gatewayResourceCache != nil {
		// OpenShift Routes and Gateway Services are kept in a dedicated
		// label-scoped cache. The shared manager cache must remain unrestricted
		// for Services because other reconcilers read provider Services.
		b = b.WatchesRawSource(source.Kind(gatewayResourceCache, &routv1.Route{},
			gatewayResourceHandler[*routv1.Route](r), openShiftRouteChangedForModelRef())).
			WatchesRawSource(source.Kind(gatewayResourceCache, &corev1.Service{},
				gatewayResourceHandler[*corev1.Service](r), gatewayResourceChangedForModelRef()))
	}

	const llmisvcCRD = "llminferenceservices.serving.kserve.io"
	llmisvcExists := crdExists(ctx, mgr.GetAPIReader(), llmisvcCRD)

	// Watch LLMInferenceServices — KServe CRD must be present for this watch to succeed.
	// If not yet registered at startup, the watch is added dynamically when the CRD appears.
	if llmisvcExists {
		b = b.Watches(&kservev1alpha2.LLMInferenceService{},
			handler.EnqueueRequestsFromMapFunc(r.mapLLMISvcToMaaSModelRefs),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, llmisvcReadyChangedPredicate{})),
		)
	} else {
		ctrl.Log.Info("LLMInferenceService CRD not yet registered; watch will be added dynamically when KServe is ready")
	}

	// Watch inference ExternalModels: their reconciler can record status.httpRouteName
	// after the route it names already exists and is accepted, and the HTTPRoute watch
	// has nothing left to deliver by then.
	const ippExternalModelCRD = "externalmodels.inference.opendatahub.io"
	ippExternalModelExists := crdExists(ctx, mgr.GetAPIReader(), ippExternalModelCRD)
	if ippExternalModelExists {
		b = b.WatchesRawSource(r.ippExternalModelSource(mgr))
	}

	c, err := b.
		// Watch MaaSSubscriptions so we re-reconcile when governance state changes
		// (spec, status/phase, or deletion). No predicate filter — the reconciler's
		// equality.Semantic.DeepEqual check gates unnecessary status writes.
		Watches(&maasv1alpha1.MaaSSubscription{}, handler.EnqueueRequestsFromMapFunc(
			r.mapMaaSSubscriptionToMaaSModelRefs,
		)).
		// Watch MaaSAuthPolicies so we re-reconcile when governance state changes.
		Watches(&maasv1alpha1.MaaSAuthPolicy{}, handler.EnqueueRequestsFromMapFunc(
			r.mapMaaSAuthPolicyToMaaSModelRefs,
		)).
		// Watch AITenants so models without explicit spec.tenantRef are
		// re-reconciled when a tenant is created, updated, or deleted —
		// enabling auto-resolution of tenantRef from HTTPRoute gateway.
		Watches(&maasv1alpha1.AITenant{}, handler.EnqueueRequestsFromMapFunc(
			r.mapAITenantToMaaSModelRefs,
		)).
		Build(r)
	if err != nil {
		return err
	}

	if !llmisvcExists {
		if err := registerWatchWhenCRDAppears(c, mgr, llmisvcCRD, func() source.Source {
			// Use a typed watch, identical to the static path above. An unstructured
			// watch would look equivalent but creates a separate informer: controller-
			// runtime keys informers by object type, so an unstructured watch and the
			// typed r.Get in Status() run independent LIST/WATCH loops with independent
			// resource versions. A Ready transition event can then arrive while the
			// typed informer still returns the pre-transition object, leaving the model
			// stranded in a not-ready phase with no further requeue.
			//
			// source.Kind retries GetInformer until the REST mapper knows the GVK
			// (the dynamic REST mapper reloads on a NoKindMatchError), so a typed
			// late-CRD watch is safe — this pattern is already used for InferenceObjective
			// in the subscription controller.
			return source.Kind(mgr.GetCache(), client.Object(&kservev1alpha2.LLMInferenceService{}),
				handler.EnqueueRequestsFromMapFunc(r.mapLLMISvcToMaaSModelRefs),
				predicate.Or(predicate.GenerationChangedPredicate{}, llmisvcReadyChangedPredicate{}),
			)
		}); err != nil {
			return fmt.Errorf("failed to register CRD watcher for LLMInferenceService: %w", err)
		}
	}
	if !ippExternalModelExists {
		if err := registerWatchWhenCRDAppears(c, mgr, ippExternalModelCRD, func() source.Source {
			return r.ippExternalModelSource(mgr)
		}); err != nil {
			return fmt.Errorf("failed to register CRD watcher for inference ExternalModel: %w", err)
		}
	}
	return nil
}

// httpRouteChangedForModelRef drops HTTPRoute status writes that MaaSModelRef reconcile
// does not read: Kuadrant policy-affected conditions, and gateway rewrites of ResolvedRefs,
// observedGeneration or lastTransitionTime. The reconcile reads the route name, labels
// (llmisvc route lookup), spec.parentRefs and spec.hostnames, and for ExternalModel
// the set of parents reporting Accepted=True and the reason and message of gateways
// rejecting the route.
func httpRouteChangedForModelRef() predicate.Predicate { //nolint:ireturn // builder.WithPredicates takes predicate.Predicate.
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.LabelChangedPredicate{},
		predicate.Funcs{UpdateFunc: uidChanged},
		predicate.Funcs{UpdateFunc: routeAcceptedParentsChanged},
		predicate.Funcs{UpdateFunc: routeRejectionsChanged},
	)
}

func routeAcceptedParentsChanged(e event.UpdateEvent) bool {
	oldRoute, okOld := e.ObjectOld.(*gatewayapiv1.HTTPRoute)
	newRoute, okNew := e.ObjectNew.(*gatewayapiv1.HTTPRoute)
	if !okOld || !okNew {
		return true
	}
	return !acceptedRouteParents(oldRoute).Equal(acceptedRouteParents(newRoute))
}

func routeRejectionsChanged(e event.UpdateEvent) bool {
	oldRoute, okOld := e.ObjectOld.(*gatewayapiv1.HTTPRoute)
	newRoute, okNew := e.ObjectNew.(*gatewayapiv1.HTTPRoute)
	if !okOld || !okNew {
		return true
	}
	return !maps.Equal(routeRejections(oldRoute), routeRejections(newRoute))
}

// ippExternalModelChangedForModelRef drops inference ExternalModel status writes other
// than status.httpRouteName and the ready per-gateway routes, the only ExternalModel status
// MaaSModelRef reconcile reads.
func ippExternalModelChangedForModelRef() predicate.Predicate { //nolint:ireturn // source.Kind takes predicate.Predicate.
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{UpdateFunc: ippExternalModelRoutesChanged},
	)
}

func ippExternalModelRoutesChanged(e event.UpdateEvent) bool {
	oldEM, okOld := e.ObjectOld.(*unstructured.Unstructured)
	newEM, okNew := e.ObjectNew.(*unstructured.Unstructured)
	if !okOld || !okNew {
		return true
	}
	return ippExternalModelRouteName(oldEM) != ippExternalModelRouteName(newEM) ||
		!maps.Equal(externalModelGatewayRoutes(oldEM), externalModelGatewayRoutes(newEM))
}

// ippExternalModelSource watches inference ExternalModels as unstructured: the type is
// not in the scheme, and the CRD may be installed after startup.
func (r *MaaSModelRefReconciler) ippExternalModelSource(mgr ctrl.Manager) source.Source { //nolint:ireturn // registerWatchWhenCRDAppears takes source.Source.
	em := &unstructured.Unstructured{}
	em.SetGroupVersionKind(inferenceExternalModelGVK)
	return source.Kind[client.Object](mgr.GetCache(), em,
		handler.EnqueueRequestsFromMapFunc(r.mapIPPExternalModelToMaaSModelRefs),
		ippExternalModelChangedForModelRef(),
	)
}

func (r *MaaSModelRefReconciler) setupGatewayResourceCache(mgr ctrl.Manager) (cache.Cache, error) { //nolint:ireturn // controller-runtime cache is intentionally returned as its configured interface.
	routeGVK := routv1.GroupVersion.WithKind("Route")
	_, err := mgr.GetRESTMapper().RESTMapping(routeGVK.GroupKind(), routeGVK.Version)
	if err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("map OpenShift Route API: %w", err)
	}

	gatewayResourceCache, err := cache.New(mgr.GetConfig(), cache.Options{
		Scheme: mgr.GetScheme(),
		Mapper: mgr.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			&routv1.Route{}: {
				Label:     GatewayNameLabelSelector(),
				Transform: stripOpenShiftRouteSecrets,
			},
			&corev1.Service{}: {Label: GatewayNameLabelSelector()},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create Gateway resource cache: %w", err)
	}
	if err := mgr.Add(gatewayResourceCache); err != nil {
		return nil, fmt.Errorf("start Gateway resource cache: %w", err)
	}
	r.gatewayResourceCache = gatewayResourceCache
	return gatewayResourceCache, nil
}

func stripOpenShiftRouteSecrets(object any) (any, error) {
	route, ok := object.(*routv1.Route)
	if !ok {
		return object, nil
	}
	route.Annotations = nil
	if route.Spec.TLS != nil {
		route.Spec.TLS.Certificate = ""
		route.Spec.TLS.Key = ""
		route.Spec.TLS.CACertificate = ""
		route.Spec.TLS.DestinationCACertificate = ""
	}
	return route, nil
}

func openShiftRouteChangedForModelRef() predicate.TypedPredicate[*routv1.Route] {
	return predicate.Or(
		predicate.TypedLabelChangedPredicate[*routv1.Route]{},
		predicate.TypedFuncs[*routv1.Route]{UpdateFunc: openShiftRouteSpecOrAdmissionChanged},
	)
}

func openShiftRouteSpecOrAdmissionChanged(e event.TypedUpdateEvent[*routv1.Route]) bool {
	oldRoute, newRoute := e.ObjectOld, e.ObjectNew
	return !equality.Semantic.DeepEqual(oldRoute.Spec, newRoute.Spec) ||
		!equality.Semantic.DeepEqual(oldRoute.Status.Ingress, newRoute.Status.Ingress)
}

func gatewayResourceChangedForModelRef() predicate.TypedPredicate[*corev1.Service] {
	return predicate.Or(
		predicate.TypedGenerationChangedPredicate[*corev1.Service]{},
		predicate.TypedLabelChangedPredicate[*corev1.Service]{},
		predicate.TypedFuncs[*corev1.Service]{UpdateFunc: gatewayServiceSelectorChanged},
	)
}

func gatewayServiceSelectorChanged(e event.TypedUpdateEvent[*corev1.Service]) bool {
	return !equality.Semantic.DeepEqual(e.ObjectOld.Spec.Selector, e.ObjectNew.Spec.Selector)
}

func gatewayResourceHandler[T client.Object](r *MaaSModelRefReconciler) handler.TypedFuncs[T, reconcile.Request] {
	return handler.TypedFuncs[T, reconcile.Request]{
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[T], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueGatewayResourceRequests(ctx, r, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[T], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			for _, request := range r.mapGatewayResourceUpdateToMaaSModelRefs(ctx, e.ObjectOld, e.ObjectNew) {
				q.Add(request)
			}
		},
		DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[T], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueGatewayResourceRequests(ctx, r, e.Object, q)
		},
	}
}

func enqueueGatewayResourceRequests(
	ctx context.Context,
	r *MaaSModelRefReconciler,
	obj client.Object,
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	for _, request := range r.mapGatewayResourceToMaaSModelRefs(ctx, obj) {
		q.Add(request)
	}
}

func (r *MaaSModelRefReconciler) mapGatewayResourceUpdateToMaaSModelRefs(
	ctx context.Context,
	oldObj client.Object,
	newObj client.Object,
) []reconcile.Request {
	requests := make(map[reconcile.Request]struct{}, 0)
	for _, request := range r.mapGatewayResourceToMaaSModelRefs(ctx, newObj) {
		requests[request] = struct{}{}
	}
	for _, request := range r.mapGatewayResourceToMaaSModelRefs(ctx, oldObj) {
		requests[request] = struct{}{}
	}
	result := make([]reconcile.Request, 0, len(requests))
	for request := range requests {
		result = append(result, request)
	}
	return result
}

func (r *MaaSModelRefReconciler) mapGatewayResourceToMaaSModelRefs(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	gatewayName := obj.GetLabels()[gatewayNameLabel]
	if gatewayName == "" {
		return nil
	}

	var models maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &models); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list MaaSModelRefs for Gateway resource",
			"gatewayName", gatewayName, "gatewayNamespace", obj.GetNamespace())
		return nil
	}

	requests := make([]reconcile.Request, 0)
	for i := range models.Items {
		model := &models.Items[i]
		modelGatewayName := model.Status.HTTPRouteGatewayName
		modelGatewayNamespace := model.Status.HTTPRouteGatewayNamespace
		if modelGatewayName == "" {
			modelGatewayName = r.gatewayName()
			modelGatewayNamespace = r.gatewayNamespace()
		}
		if modelGatewayName == gatewayName && modelGatewayNamespace == obj.GetNamespace() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: model.Name, Namespace: model.Namespace},
			})
		}
	}
	return requests
}

// mapHTTPRouteToMaaSModelRefs returns reconcile requests for all MaaSModelRefs in the HTTPRoute's namespace.
func (r *MaaSModelRefReconciler) mapHTTPRouteToMaaSModelRefs(ctx context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayapiv1.HTTPRoute)
	if !ok {
		return nil
	}
	var models maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &models, client.InNamespace(route.Namespace)); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, m := range models.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: m.Name, Namespace: m.Namespace},
		})
	}
	return requests
}

// siblingConflictFieldsChanged reports whether an update to a MaaSModelRef can
// change its model-identity-conflict verdict against its siblings. The verdict
// depends on both the resolved alias and the resolved tenant: a tenant change
// alone can flip a sibling's ModelIdentityUnique condition while the alias
// stays the same, so siblings sharing the alias must be requeued either way.
func siblingConflictFieldsChanged(oldM, newM *maasv1alpha1.MaaSModelRef) bool {
	return oldM.Status.ResolvedModelAlias != newM.Status.ResolvedModelAlias ||
		oldM.Status.ResolvedTenantRef != newM.Status.ResolvedTenantRef
}

// enqueueSiblingsWithAlias enqueues only the sibling MaaSModelRefs whose
// ResolvedModelAlias matches the current alias of the changed object or, on an
// update, the previous alias (so siblings that previously conflicted can clear
// their condition). Empty aliases are skipped — they cannot produce collisions.
func (r *MaaSModelRefReconciler) enqueueSiblingsWithAlias(ctx context.Context, changed *maasv1alpha1.MaaSModelRef, q workqueue.TypedRateLimitingInterface[reconcile.Request], oldAlias string) {
	if changed == nil {
		return
	}
	newAlias := changed.Status.ResolvedModelAlias
	if newAlias == "" && oldAlias == "" {
		return
	}
	var siblings maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &siblings, client.InNamespace(changed.Namespace)); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list sibling MaaSModelRefs", "namespace", changed.Namespace)
		return
	}
	for _, m := range siblings.Items {
		if m.Name == changed.Name {
			continue
		}
		if (newAlias != "" && m.Status.ResolvedModelAlias == newAlias) ||
			(oldAlias != "" && m.Status.ResolvedModelAlias == oldAlias) {
			q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Name: m.Name, Namespace: m.Namespace}})
		}
	}
}

// mapMaaSSubscriptionToMaaSModelRefs returns reconcile requests for all MaaSModelRefs
// referenced by the given MaaSSubscription.
func (r *MaaSModelRefReconciler) mapMaaSSubscriptionToMaaSModelRefs(ctx context.Context, obj client.Object) []reconcile.Request {
	sub, ok := obj.(*maasv1alpha1.MaaSSubscription)
	if !ok {
		return nil
	}
	if !isTenantNamespace(ctx, r.Client, sub.Namespace, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled) {
		return nil
	}
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	for _, ref := range sub.Spec.ModelRefs {
		key := types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	return requests
}

// mapMaaSAuthPolicyToMaaSModelRefs returns reconcile requests for all MaaSModelRefs
// referenced by the given MaaSAuthPolicy.
func (r *MaaSModelRefReconciler) mapMaaSAuthPolicyToMaaSModelRefs(ctx context.Context, obj client.Object) []reconcile.Request {
	policy, ok := obj.(*maasv1alpha1.MaaSAuthPolicy)
	if !ok {
		return nil
	}
	if !isTenantNamespace(ctx, r.Client, policy.Namespace, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled) {
		return nil
	}
	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	for _, ref := range policy.Spec.ModelRefs {
		key := types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	return requests
}

// mapAITenantToMaaSModelRefs returns reconcile requests for MaaSModelRefs that
// may need re-reconciliation when an AITenant changes. This enables auto-resolution
// of tenantRef from HTTPRoute gateway parentRefs.
//
// Uses the tenantAssociation field index to avoid listing every MaaSModelRef
// in the cluster: queries for models associated with this tenant (cases 1+2)
// and for unresolved models (case 3).
func (r *MaaSModelRefReconciler) mapAITenantToMaaSModelRefs(ctx context.Context, obj client.Object) []reconcile.Request {
	tenant, ok := obj.(*maasv1alpha1.AITenant)
	if !ok {
		return nil
	}
	log := oteljson.FromContext(ctx)

	seen := make(map[types.NamespacedName]struct{})
	var requests []reconcile.Request
	appendModels := func(models *maasv1alpha1.MaaSModelRefList) {
		for _, m := range models.Items {
			key := types.NamespacedName{Name: m.Name, Namespace: m.Namespace}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}

	// Cases 1+2: models explicitly referencing or auto-resolved to this tenant
	var associated maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &associated, client.MatchingFields{tenantAssociationIndex: tenant.Name}); err != nil {
		log.Error(err, "failed to list MaaSModelRefs by tenant association", "tenant", tenant.Name)
		return nil
	}
	appendModels(&associated)

	// Case 3: models not yet resolved — this new/updated tenant might be the match
	var unresolved maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &unresolved, client.MatchingFields{tenantAssociationIndex: tenantAssociationUnresolved}); err != nil {
		log.Error(err, "failed to list unresolved MaaSModelRefs for AITenant watch")
		return nil
	}
	appendModels(&unresolved)

	return requests
}

// mapLLMISvcToMaaSModelRefs returns reconcile requests for all MaaSModels that
// reference the given LLMInferenceService by name in the same namespace.
func (r *MaaSModelRefReconciler) mapLLMISvcToMaaSModelRefs(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.modelRefsReferencing(ctx, "LLMInferenceService", obj)
}

// mapIPPExternalModelToMaaSModelRefs returns reconcile requests for all MaaSModelRefs
// that reference the given inference ExternalModel by name in the same namespace.
func (r *MaaSModelRefReconciler) mapIPPExternalModelToMaaSModelRefs(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.modelRefsReferencing(ctx, "ExternalModel", obj)
}

// modelRefsReferencing returns reconcile requests for the MaaSModelRefs in obj's
// namespace whose spec.modelRef names obj with the given kind.
func (r *MaaSModelRefReconciler) modelRefsReferencing(ctx context.Context, kind string, obj client.Object) []reconcile.Request {
	var models maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &models, client.MatchingFields{modelRefNameIndex: obj.GetName()}); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list MaaSModels by modelRef.name index", "kind", kind, "name", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for _, m := range models.Items {
		if m.Spec.ModelRef.Kind != kind {
			continue
		}
		// MaaSModelRef references models in the same namespace
		if m.Namespace == obj.GetNamespace() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: m.Name, Namespace: m.Namespace},
			})
		}
	}
	return requests
}

// resolveGatewayRef resolves the gateway reference for a MaaSModelRef.
// When spec.tenantRef is set, it looks up the named AITenant in the AITenant
// infrastructure namespace and uses its Status.GatewayRef directly.
// When spec.tenantRef is empty, it auto-resolves the tenant by performing a
// reverse lookup: finding the AITenant whose Status.GatewayRef matches a
// gateway parentRef on the HTTPRoute. This relies on the enforced 1:1
// Gateway-to-Tenant mapping.
func (r *MaaSModelRefReconciler) resolveGatewayRef(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef, route *gatewayapiv1.HTTPRoute) (maasv1alpha1.TenantGatewayRef, error) {
	if model.Spec.TenantRef != "" {
		aitenant := &maasv1alpha1.AITenant{}
		key := client.ObjectKey{
			Name:      model.Spec.TenantRef,
			Namespace: r.AITenantNamespace,
		}
		if err := r.Get(ctx, key, aitenant); err != nil {
			if apierrors.IsNotFound(err) {
				model.Status.ResolvedTenantRef = ""
				return maasv1alpha1.TenantGatewayRef{}, fmt.Errorf("AITenant %q not found in namespace %s", model.Spec.TenantRef, r.AITenantNamespace)
			}
			return maasv1alpha1.TenantGatewayRef{}, fmt.Errorf("failed to get AITenant %q: %w", model.Spec.TenantRef, err)
		}
		ref := aitenant.Status.GatewayRef
		if ref.Name == "" || ref.Namespace == "" {
			model.Status.ResolvedTenantRef = ""
			return maasv1alpha1.TenantGatewayRef{}, fmt.Errorf("AITenant %q has no gateway reference in status", model.Spec.TenantRef)
		}
		model.Status.ResolvedTenantRef = model.Spec.TenantRef
		log.V(4).Info("Resolved gateway from AITenant", "aiTenant", model.Spec.TenantRef, "gateway", fmt.Sprintf("%s/%s", ref.Namespace, ref.Name))
		return ref, nil
	}

	return r.resolveGatewayRefFromHTTPRoute(ctx, log, model, route)
}

// resolveGatewayRefFromHTTPRoute auto-resolves the tenant by finding the
// AITenant whose Status.GatewayRef matches a gateway parentRef on the
// HTTPRoute. Returns an error if multiple gateways match different tenants.
func (r *MaaSModelRefReconciler) resolveGatewayRefFromHTTPRoute(ctx context.Context, log logr.Logger, model *maasv1alpha1.MaaSModelRef, route *gatewayapiv1.HTTPRoute) (maasv1alpha1.TenantGatewayRef, error) {
	if len(route.Spec.ParentRefs) == 0 {
		model.Status.ResolvedTenantRef = ""
		return maasv1alpha1.TenantGatewayRef{}, fmt.Errorf("%w: HTTPRoute %s/%s has no gateway parentRefs", ErrTenantResolutionPending, route.Namespace, route.Name)
	}

	tenantList := &maasv1alpha1.AITenantList{}
	if err := r.List(ctx, tenantList, client.InNamespace(r.AITenantNamespace)); err != nil {
		return maasv1alpha1.TenantGatewayRef{}, fmt.Errorf("failed to list AITenants for auto-resolution: %w", err)
	}

	type gatewayKey struct{ name, namespace string }
	tenantsByGateway := make(map[gatewayKey][]string, len(tenantList.Items))
	for _, tenant := range tenantList.Items {
		ref := tenant.Status.GatewayRef
		if ref.Name != "" && ref.Namespace != "" {
			k := gatewayKey{ref.Name, ref.Namespace}
			tenantsByGateway[k] = append(tenantsByGateway[k], tenant.Name)
		}
	}

	type match struct {
		tenant string
		ref    maasv1alpha1.TenantGatewayRef
	}
	var matches []match
	seenTenants := make(map[string]struct{})

	for _, parentRef := range route.Spec.ParentRefs {
		if !parentRefTargetsGateway(parentRef) {
			continue
		}

		gwName := string(parentRef.Name)
		gwNamespace := route.Namespace
		if parentRef.Namespace != nil {
			gwNamespace = string(*parentRef.Namespace)
		}

		for _, tenantName := range tenantsByGateway[gatewayKey{gwName, gwNamespace}] {
			if _, dup := seenTenants[tenantName]; dup {
				continue
			}
			seenTenants[tenantName] = struct{}{}
			matches = append(matches, match{
				tenant: tenantName,
				ref:    maasv1alpha1.TenantGatewayRef{Name: gwName, Namespace: gwNamespace},
			})
		}
	}

	if len(matches) == 1 {
		m := matches[0]
		model.Status.ResolvedTenantRef = m.tenant
		log.Info("Auto-resolved tenant from HTTPRoute gateway",
			"tenant", m.tenant, "gateway", fmt.Sprintf("%s/%s", m.ref.Namespace, m.ref.Name),
			"model", fmt.Sprintf("%s/%s", model.Namespace, model.Name))
		return m.ref, nil
	}

	if len(matches) > 1 {
		model.Status.ResolvedTenantRef = ""
		descs := make([]string, 0, len(matches))
		for _, m := range matches {
			descs = append(descs, fmt.Sprintf("%s/%s (tenant %s)", m.ref.Namespace, m.ref.Name, m.tenant))
		}
		return maasv1alpha1.TenantGatewayRef{}, fmt.Errorf("multiple gateways on HTTPRoute %s/%s match different AITenants: %v; "+
			"set spec.tenantRef explicitly to select the desired tenant",
			route.Namespace, route.Name, descs)
	}

	model.Status.ResolvedTenantRef = ""
	gwDescs := make([]string, 0, len(route.Spec.ParentRefs))
	for _, pr := range route.Spec.ParentRefs {
		if !parentRefTargetsGateway(pr) {
			continue
		}

		ns := route.Namespace
		if pr.Namespace != nil {
			ns = string(*pr.Namespace)
		}
		gwDescs = append(gwDescs, fmt.Sprintf("%s/%s", ns, pr.Name))
	}
	return maasv1alpha1.TenantGatewayRef{}, fmt.Errorf("no AITenant found for any gateway referenced by HTTPRoute %s/%s (gateways: %v); "+
		"ensure an AITenant exists with a matching gateway, or set spec.tenantRef explicitly",
		route.Namespace, route.Name, gwDescs)
}
