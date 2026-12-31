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
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/oteljson"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// Annotations mirrored from ODH (avoid importing opendatahub-operator).
const (
	managementStateAnnotation = "component.opendatahub.io/management-state"
	managementStateManaged    = "Managed"
	managementStateRemoved    = "Removed"
	managementStateUnmanaged  = "Unmanaged"

	tenantFinalizer       = "maas.opendatahub.io/tenant-cleanup"
	legacyTenantFinalizer = "maas.opendatahub.io/tenant-finalizer"
)

// tenantUsesCleanupFinalizer reports whether this tenant config should carry tenant-cleanup.
// The default platform tenant (no AITenant labels) relies on Config/default GC for teardown (TODO: fix in GA release);
// only AITenant-managed tenants need explicit per-tenant resource cleanup on delete.
func tenantUsesCleanupFinalizer(tenant *maasv1alpha1.MaasTenantConfig) (bool, error) {
	tenantID, err := tenantreconcile.TenantIdentifierFor(tenant)
	if err != nil {
		return false, err
	}
	return tenantreconcile.TenantUsesAITenantPlatformContext(tenant) || tenantID != "", nil
}

func managementState(ann map[string]string) string {
	if ann == nil {
		return ""
	}
	return ann[managementStateAnnotation]
}

func (r *TenantReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := oteljson.FromContext(ctx)

	var tenant maasv1alpha1.MaasTenantConfig
	if err := r.Get(ctx, req.NamespacedName, &tenant); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !r.shouldReconcileTenant(&tenant, log) {
		return ctrl.Result{}, nil
	}

	// Handle deletion before tenant identifier validation and the teardown guard:
	// finalizer cleanup must proceed even when TenantIdentifierFor would fail or while
	// LifecycleReconciler is tearing down MaaS (AITenant deletion waits on MaasTenantConfig).
	if !tenant.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, log, &tenant)
	}

	// Skip reconciliation during MaaS teardown to avoid blocking on gateway dependencies.
	// When teardown is requested, LifecycleReconciler orchestrates cleanup independently.
	// Try both controller namespace and app namespace (for deployments in operator infra namespace).
	for _, depNS := range []string{r.ControllerNamespace, r.AppNamespace} {
		if depNS == "" {
			continue
		}
		var dep appsv1.Deployment
		depKey := client.ObjectKey{Name: "maas-controller", Namespace: depNS}
		if err := r.Get(ctx, depKey, &dep); err == nil && TeardownRequestedOnDeployment(&dep) {
			log.Info("skipping MaasTenantConfig reconciliation during MaaS teardown", "deploymentNamespace", depNS)
			return ctrl.Result{}, nil
		}
	}

	usesCleanupFinalizer, err := tenantUsesCleanupFinalizer(&tenant)
	if err != nil {
		return ctrl.Result{}, err
	}

	if usesCleanupFinalizer {
		if !controllerutil.ContainsFinalizer(&tenant, tenantFinalizer) {
			controllerutil.AddFinalizer(&tenant, tenantFinalizer)
			if err := r.Update(ctx, &tenant); err != nil {
				return ctrl.Result{}, err
			}
		}
	} else if controllerutil.ContainsFinalizer(&tenant, tenantFinalizer) {
		// Converge upgraded clusters: default-tenant teardown is owned by Config GC.
		controllerutil.RemoveFinalizer(&tenant, tenantFinalizer)
		if err := r.Update(ctx, &tenant); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Surface the infrastructure namespace so operators know where maas-db-config lives.
	tenant.Status.InfraNamespace = r.appNamespaceForTenant()

	storedUsageLogs := storedUsageLogsCondition(&tenant)
	if err := r.deleteUsageLogsEnvoyFilterIfTelemetryDisabled(ctx, log, &tenant); err != nil {
		failureLog := log.WithValues("namespace", tenant.Namespace, "name", tenant.Name)
		failureLog.Error(err, "failed to delete usage-logs EnvoyFilter after telemetry disabled")
		if statusErr := r.setUsageLogsCleanupFailureStatus(ctx, &tenant, storedUsageLogs, err); statusErr != nil {
			failureLog.Error(statusErr, "failed to record usage-logs cleanup failure")
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if !tenantreconcile.IsTelemetryEnabled(tenant.Spec.Telemetry) {
		setUsageLogsCondition(&tenant, metav1.ConditionFalse, "TelemetryDisabled",
			"usage-logs EnvoyFilter is not deployed because tenant telemetry is disabled")
	} else {
		setUsageLogsCondition(&tenant, metav1.ConditionUnknown, "UsageLogsReconciling",
			"usage-logs EnvoyFilter reconciliation is pending")
	}

	// Handle management states
	result, err := r.handleManagementState(ctx, log, &tenant)
	if result != nil {
		if err == nil {
			r.recordUsageLogsTransition(&tenant, storedUsageLogs)
		}
		return *result, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// Validate config and gateway
	mcfg, platformContext, result, err := r.validateConfigAndGateway(ctx, log, &tenant)
	if result != nil {
		if err == nil {
			r.recordUsageLogsTransition(&tenant, storedUsageLogs)
		}
		return *result, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// Check dependencies and prerequisites
	prereqReport, result, err := r.checkDependenciesAndPrerequisites(ctx, &tenant, mcfg)
	if result != nil {
		if err == nil {
			r.recordUsageLogsTransition(&tenant, storedUsageLogs)
		}
		return *result, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// Run platform reconciliation
	storedIPP := storedIPPResponseModesCondition(&tenant)
	runRes, result, usageLogsStatusPersisted, err := r.reconcilePlatform(
		ctx, log, &tenant, platformContext, mcfg, storedIPP)
	if result != nil {
		if err == nil && usageLogsStatusPersisted {
			r.recordUsageLogsTransition(&tenant, storedUsageLogs)
		}
		return *result, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	usageLogsWarning, err := r.ensureUsageLogsAndSetFailureStatus(
		ctx, log, &tenant, storedUsageLogs, platformContext, mcfg)
	if err != nil {
		return ctrl.Result{}, err
	}
	preserveUsageLogsSteadyState(&tenant, storedUsageLogs)

	// Aggregate all warnings and set Degraded condition once
	r.aggregateWarningsAndSetDegraded(&tenant, prereqReport, runRes, usageLogsWarning)

	// Cleanup legacy resources
	r.attemptLegacyCleanup(ctx, log)

	// Set final status
	final, err := r.setFinalStatus(ctx, &tenant, storedIPP)
	if err != nil {
		// The error brings the retry: controller-runtime ignores a requeue delay returned with it.
		return ctrl.Result{}, err
	}
	r.recordUsageLogsTransition(&tenant, storedUsageLogs)
	return requeueNoLaterThan(final, runRes.RetryAfter), nil
}

func (r *TenantReconciler) shouldReconcileTenant(
	tenant *maasv1alpha1.MaasTenantConfig,
	log logr.Logger,
) bool {
	// When tenant namespace discovery is disabled, only reconcile the default tenant config
	// in the configured TenantNamespace. When enabled, reconcile all MaasTenantConfig CRs cluster-wide.
	if !r.TenantNamespaceDiscoveryEnabled {
		if r.TenantNamespace != "" && tenant.Namespace != r.TenantNamespace {
			log.V(1).Info("ignoring MaasTenantConfig outside configured platform tenant namespace",
				"tenantNamespace", tenant.Namespace,
				"configuredTenantNamespace", r.TenantNamespace)
			return false
		}

		if tenant.Name != maasv1alpha1.MaasTenantConfigInstanceName {
			return false
		}
	}

	// Guard against unlabeled tenant configs in foreign namespaces when discovery is enabled.
	// Without LabelManagedByAITenant, TenantIdentifierFor returns "" (default tenant),
	// which would cause the rendered maas-api Deployment to use the base name "maas-api"
	// and SSA-overwrite the actual default tenant's Deployment with wrong env vars
	// (e.g., MAAS_SUBSCRIPTION_NAMESPACE pointing at the foreign namespace).
	if r.TenantNamespaceDiscoveryEnabled && r.TenantNamespace != "" && tenant.Namespace != r.TenantNamespace {
		labels := tenant.GetLabels()
		if labels == nil || labels[tenantreconcile.LabelManagedByAITenant] != "true" {
			log.V(1).Info("ignoring unlabeled MaasTenantConfig in foreign namespace to prevent default-tenant resource collision",
				"tenantNamespace", tenant.Namespace,
				"defaultTenantNamespace", r.TenantNamespace,
				"hint", "set maas.opendatahub.io/managed-by-aitenant=true and maas.opendatahub.io/tenant-name labels")
			return false
		}
	}
	return true
}

// requeueNoLaterThan shortens the requeue to retryAfter when the platform run asked to come
// back sooner; zero asks for nothing.
func requeueNoLaterThan(result ctrl.Result, retryAfter time.Duration) ctrl.Result {
	if retryAfter > 0 && (result.RequeueAfter == 0 || retryAfter < result.RequeueAfter) {
		result.RequeueAfter = retryAfter
	}
	return result
}

func (r *TenantReconciler) handleDeletion(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) (ctrl.Result, error) {
	if controllerutil.ContainsFinalizer(tenant, tenantFinalizer) {
		subscriptionsDeleted, err := r.cleanupMaaSSubscriptions(ctx, log, tenant)
		if err != nil {
			log.Error(err, "failed to cleanup MaaSSubscriptions")
			return ctrl.Result{}, err
		}

		authPoliciesDeleted, err := r.cleanupMaaSAuthPolicies(ctx, log, tenant)
		if err != nil {
			log.Error(err, "failed to cleanup MaaSAuthPolicies")
			return ctrl.Result{}, err
		}
		if !subscriptionsDeleted || !authPoliciesDeleted {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		// When an AITenant owns this config, its deletion sequence runs API-key
		// revocation against maas-api before triggering MaasTenantConfig deletion.
		// If something external (e.g. a CI pipeline) deletes the tenant namespace
		// directly, MaasTenantConfig starts deleting independently. In that case
		// cleanupTenantResources would tear down maas-api while the AITenant
		// controller still needs it for revocation — deadlocking both controllers.
		// Defer maas-api cleanup until the owning AITenant has finished revocation.
		if waiting, res := r.waitForAITenantRevocation(ctx, log, tenant); waiting {
			return res, nil
		}

		if err := r.cleanupTenantResources(ctx, log, tenant); err != nil {
			log.Error(err, "failed to cleanup tenant resources")
			return ctrl.Result{}, err
		}

		controllerutil.RemoveFinalizer(tenant, tenantFinalizer)
		if err := r.Update(ctx, tenant); err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("MaasTenantConfig or its namespace is already gone; finalizer removal is moot")
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// waitForAITenantRevocation checks whether the owning AITenant still needs
// maas-api alive for API-key revocation. Returns (true, requeue) if
// MaasTenantConfig should defer its maas-api cleanup; (false, _) to proceed.
func (r *TenantReconciler) waitForAITenantRevocation(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) (bool, ctrl.Result) {
	ann := tenant.GetAnnotations()
	if ann == nil {
		return false, ctrl.Result{}
	}
	name := ann[tenantreconcile.AnnotationAITenantName]
	ns := ann[tenantreconcile.AnnotationAITenantNamespace]
	if name == "" || ns == "" {
		return false, ctrl.Result{}
	}

	var aitenant maasv1alpha1.AITenant
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, &aitenant); err != nil {
		if apierrors.IsNotFound(err) {
			return false, ctrl.Result{}
		}
		log.Error(err, "failed to look up owning AITenant, deferring cleanup")
		return true, ctrl.Result{RequeueAfter: 10 * time.Second}
	}

	if aitenant.DeletionTimestamp.IsZero() {
		return false, ctrl.Result{}
	}
	if !controllerutil.ContainsFinalizer(&aitenant, aitenantFinalizer) {
		return false, ctrl.Result{}
	}
	if tenantAPIKeysRevoked(&aitenant) {
		return false, ctrl.Result{}
	}

	log.Info("Deferring maas-api cleanup: owning AITenant has not completed API-key revocation",
		"aitenant", ns+"/"+name)
	return true, ctrl.Result{RequeueAfter: 10 * time.Second}
}

func (r *TenantReconciler) handleManagementState(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) (*ctrl.Result, error) {
	ms := managementState(tenant.Annotations)
	if ms == managementStateUnmanaged {
		res, err := r.handleIdleManagementState(ctx, tenant, ms)
		return &res, err
	}

	if ms != "" && ms != managementStateManaged && ms != managementStateRemoved {
		if err := r.patchStatus(ctx, tenant, "Failed", metav1.ConditionFalse, "UnexpectedManagementState",
			fmt.Sprintf("unsupported %s=%q", managementStateAnnotation, ms)); err != nil {
			return nil, err
		}
		res := ctrl.Result{RequeueAfter: 30 * time.Second}
		return &res, nil
	}

	return nil, nil
}

func (r *TenantReconciler) validateConfigAndGateway(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) (*maasv1alpha1.Config, tenantreconcile.PlatformContext, *ctrl.Result, error) {
	mcfg, wait, err := r.readyConfigOrWait(ctx, log, tenant)
	if err != nil {
		return nil, tenantreconcile.PlatformContext{}, nil, err
	}
	if wait != nil {
		return nil, tenantreconcile.PlatformContext{}, wait, nil
	}

	if managementState(tenant.Annotations) == managementStateRemoved {
		log.V(1).Info("MaasTenantConfig in Removed management state with live Config; waiting for anchor teardown")
		if err := r.patchStatus(ctx, tenant, "Pending", metav1.ConditionFalse, "WaitingForRemovedTeardown",
			"management state is Removed; platform reconcile is suspended until the Config anchor is deleted by component GC"); err != nil {
			return nil, tenantreconcile.PlatformContext{}, nil, err
		}
		res := ctrl.Result{RequeueAfter: 10 * time.Second}
		return nil, tenantreconcile.PlatformContext{}, &res, nil
	}

	fallbackGatewayRef := fallbackTenantGatewayRef(r.GatewayName, r.GatewayNamespace)
	platformContext, err := tenantreconcile.ResolvePlatformContext(ctx, r.Client, tenant, fallbackGatewayRef)
	platformContext.SubscriptionIdentityMode = r.SubscriptionIdentityMode
	platformContext.ClusterID = r.ClusterID
	if err != nil {
		if err2 := r.patchStatus(ctx, tenant, "Failed", metav1.ConditionFalse, "InvalidGateway", err.Error()); err2 != nil {
			return nil, tenantreconcile.PlatformContext{}, nil, err2
		}
		res := ctrl.Result{RequeueAfter: 30 * time.Second}
		return nil, tenantreconcile.PlatformContext{}, &res, nil
	}

	if err := tenantreconcile.ValidateSubscriptionIdentityMode(r.SubscriptionIdentityMode); err != nil {
		log.Info("subscription identity configuration validation failed", "error", err)
		if err2 := r.patchStatus(ctx, tenant, "Failed", metav1.ConditionFalse, "InvalidSubscriptionIdentityConfig", err.Error()); err2 != nil {
			return nil, tenantreconcile.PlatformContext{}, nil, err2
		}
		res := ctrl.Result{RequeueAfter: 30 * time.Second}
		return nil, tenantreconcile.PlatformContext{}, &res, nil
	}

	if err := validateGatewayExists(ctx, r.Client, platformContext.GatewayRef.Namespace, platformContext.GatewayRef.Name); err != nil {
		log.Info("gateway validation failed", "error", err)
		if err2 := r.patchStatus(ctx, tenant, "Pending", metav1.ConditionFalse, "GatewayNotReady", err.Error()); err2 != nil {
			return nil, tenantreconcile.PlatformContext{}, nil, err2
		}
		res := ctrl.Result{RequeueAfter: 30 * time.Second}
		return nil, tenantreconcile.PlatformContext{}, &res, nil
	}

	if r.ManifestPath == "" {
		if err := r.patchStatus(ctx, tenant, "Failed", metav1.ConditionFalse, "ManifestPathUnset",
			"MAAS_PLATFORM_MANIFESTS is not set and no default kustomize path resolved; cannot apply platform manifests"); err != nil {
			return nil, tenantreconcile.PlatformContext{}, nil, err
		}
		res := ctrl.Result{RequeueAfter: 2 * time.Minute}
		return nil, tenantreconcile.PlatformContext{}, &res, nil
	}

	return mcfg, platformContext, nil, nil
}

func (r *TenantReconciler) checkDependenciesAndPrerequisites(ctx context.Context, tenant *maasv1alpha1.MaasTenantConfig, mcfg *maasv1alpha1.Config) (tenantreconcile.PrerequisiteReport, *ctrl.Result, error) {
	if err := tenantreconcile.CheckDependencies(ctx, r.Client); err != nil {
		setDependenciesCondition(tenant, false, err.Error())
		setDeploymentsAvailableCondition(tenant, false, "DependenciesNotMet", err.Error())
		prerequisitesUnevaluatedCondition(tenant, "Prerequisites were not evaluated because required dependencies are not met")
		if err2 := r.patchStatus(ctx, tenant, "Pending", metav1.ConditionFalse, "DependenciesNotAvailable", err.Error()); err2 != nil {
			return tenantreconcile.PrerequisiteReport{}, nil, err2
		}
		res := ctrl.Result{RequeueAfter: 45 * time.Second}
		return tenantreconcile.PrerequisiteReport{}, &res, nil
	}
	setDependenciesCondition(tenant, true, "")

	appNs := r.appNamespaceForTenant()
	usageMetricsDashboard := false
	usageLogging := false
	if mcfg != nil {
		usageMetricsDashboard = ptr.Deref(mcfg.Spec.UsageMetricsDashboard, false)
		usageLogging = ptr.Deref(mcfg.Spec.UsageLogging, false)
	}
	rep := tenantreconcile.CollectPrerequisiteReport(ctx, r.Client, appNs, usageMetricsDashboard, usageLogging, tenantreconcile.IsTelemetryEnabled(tenant.Spec.Telemetry))
	setPrerequisiteConditionsFromReport(tenant, rep)
	if len(rep.Blocking) > 0 {
		tenant.Status.Phase = "Failed"
		agg := fmt.Sprintf("%s; %s", strings.Join(rep.Blocking, "; "), strings.Join(rep.Warnings, "; "))
		setDeploymentsAvailableCondition(tenant, false, "PrerequisitesMissing", agg)
		apimeta.SetStatusCondition(&tenant.Status.Conditions, metav1.Condition{
			Type:               tenantreconcile.ReadyConditionType,
			Status:             metav1.ConditionFalse,
			Reason:             "PrerequisitesNotMet",
			Message:            agg,
			ObservedGeneration: tenant.Generation,
			LastTransitionTime: metav1.Now(),
		})
		if err := r.Status().Update(ctx, tenant); err != nil {
			return tenantreconcile.PrerequisiteReport{}, nil, err
		}
		res := ctrl.Result{RequeueAfter: 45 * time.Second}
		return tenantreconcile.PrerequisiteReport{}, &res, nil
	}

	return rep, nil, nil
}

func (r *TenantReconciler) reconcilePlatform(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
	platformContext tenantreconcile.PlatformContext,
	mcfg *maasv1alpha1.Config,
	storedIPP *metav1.Condition,
) (*tenantreconcile.RunResult, *ctrl.Result, bool, error) {
	appNs := r.appNamespaceForTenant()
	runRes, err := tenantreconcile.RunPlatformWithReader(
		ctx, log, r.Client, r.APIReader, r.Scheme, tenant, platformContext,
		r.ManifestPath, appNs, r.ControllerNamespace, r.ClusterAudience,
		r.MonitoringNamespace, mcfg,
	)
	if err != nil {
		log.Error(err, "Tenant platform reconcile failed")
		setDeploymentsAvailableCondition(tenant, false, "PlatformReconcileFailed", err.Error())
		if err2 := r.patchStatus(ctx, tenant, "Failed", metav1.ConditionFalse, "PlatformReconcileFailed", err.Error()); err2 != nil {
			return nil, nil, false, err2
		}
		res := ctrl.Result{RequeueAfter: 45 * time.Second}
		return nil, &res, true, nil
	}
	// The apply has happened. The status write in the DeploymentPending branch or in
	// setFinalStatus stores the condition and records its transition event; the early returns
	// in between store neither, and the next reconcile sets both again.
	setIPPResponseModesCondition(tenant, runRes.IPPEnvoyFilter)

	if err := r.ensureGatewayManagementAuth(ctx, log, tenant); err != nil {
		log.Error(err, "failed to ensure gateway management auth, will retry")
		res := requeueNoLaterThan(ctrl.Result{RequeueAfter: 45 * time.Second}, runRes.RetryAfter)
		var reason string
		switch {
		case errors.Is(err, errGatewayClaimedByOther):
			reason = reasonClaimedByAnotherTenant
		case errors.Is(err, errGatewayContested):
			reason = gatewayClaimPendingReason
		default:
			return nil, &res, false, nil
		}
		// A refused write also invalidates a previous Ready=True.
		if err := r.patchStatus(ctx, tenant, "Pending", metav1.ConditionFalse, reason, err.Error()); err != nil {
			return nil, nil, false, err
		}
		r.recordIPPResponseModesTransition(tenant, storedIPP)
		return nil, &res, true, nil
	}

	if runRes.DeploymentPending {
		tenant.Status.Phase = "Pending"
		setDeploymentsAvailableCondition(tenant, false, "DeploymentsNotReady", runRes.Detail)
		apimeta.SetStatusCondition(&tenant.Status.Conditions, metav1.Condition{
			Type:               tenantreconcile.ReadyConditionType,
			Status:             metav1.ConditionFalse,
			Reason:             "DeploymentsNotReady",
			Message:            runRes.Detail,
			ObservedGeneration: tenant.Generation,
			LastTransitionTime: metav1.Now(),
		})
		if err := r.Status().Update(ctx, tenant); err != nil {
			return nil, nil, false, err
		}
		r.recordIPPResponseModesTransition(tenant, storedIPP)
		res := requeueNoLaterThan(ctrl.Result{RequeueAfter: 20 * time.Second}, runRes.RetryAfter)
		return nil, &res, true, nil
	}

	return runRes, nil, true, nil
}

func (r *TenantReconciler) aggregateWarningsAndSetDegraded(
	tenant *maasv1alpha1.MaasTenantConfig,
	prereqReport tenantreconcile.PrerequisiteReport,
	runRes *tenantreconcile.RunResult,
	usageLogsWarning string,
) {
	var allWarnings []string
	hasPrereqWarnings := len(prereqReport.Warnings) > 0
	hasPlatformWarnings := runRes != nil && len(runRes.Warnings) > 0
	hasKuadrantWarning := runRes != nil && runRes.KuadrantDetectionWarning != ""
	hasUsageLogsWarning := usageLogsWarning != ""

	if hasPrereqWarnings {
		allWarnings = append(allWarnings, prereqReport.Warnings...)
	}
	if hasPlatformWarnings {
		allWarnings = append(allWarnings, runRes.Warnings...)
	}
	if hasKuadrantWarning {
		allWarnings = append(allWarnings, runRes.KuadrantDetectionWarning)
	}
	if hasUsageLogsWarning {
		allWarnings = append(allWarnings, usageLogsWarning)
	}

	if len(allWarnings) > 0 {
		warningKinds := 0
		if hasPrereqWarnings {
			warningKinds++
		}
		if hasPlatformWarnings {
			warningKinds++
		}
		if hasKuadrantWarning {
			warningKinds++
		}
		if hasUsageLogsWarning {
			warningKinds++
		}

		var reason string
		switch {
		case warningKinds > 1:
			reason = "MultipleWarnings"
		case hasPrereqWarnings:
			reason = "PrerequisitesWarning"
		case hasPlatformWarnings:
			reason = "InvalidReplicaAnnotation"
		case hasKuadrantWarning:
			reason = "KuadrantDetectionUnverified"
		default:
			reason = "UsageLoggingNotProvided"
		}
		setTenantCondition(tenant, tenantreconcile.ConditionTypeDegraded, metav1.ConditionTrue,
			reason, strings.Join(allWarnings, "; "))
	} else {
		setTenantCondition(tenant, tenantreconcile.ConditionTypeDegraded, metav1.ConditionFalse, "NoWarnings", "")
	}
}

// ensureUsageLogsAndSetFailureStatus keeps MaasTenantConfig status truthful when the
// usage-log EnvoyFilter itself fails. Without this write, a previously Ready tenant
// would keep advertising Active while gateway usage records were no longer reconciled.
func (r *TenantReconciler) ensureUsageLogsAndSetFailureStatus(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
	storedUsageLogs *metav1.Condition,
	platformContext tenantreconcile.PlatformContext,
	mcfg *maasv1alpha1.Config,
) (string, error) {
	warning, err := r.ensureUsageLogsEnvoyFilter(ctx, log, tenant, platformContext, mcfg)
	if err == nil {
		return warning, nil
	}
	failureLog := log.WithValues("namespace", tenant.Namespace, "name", tenant.Name)
	failureLog.Error(err, "failed to reconcile usage-logs EnvoyFilter")
	if statusErr := r.setUsageLogsFailureStatus(ctx, tenant, storedUsageLogs, err); statusErr != nil {
		failureLog.Error(statusErr, "failed to mark MaasTenantConfig degraded after usage-logs failure")
		return "", statusErr
	}
	return "", err
}

func (r *TenantReconciler) setUsageLogsFailureStatus(
	ctx context.Context,
	tenant *maasv1alpha1.MaasTenantConfig,
	stored *metav1.Condition,
	cause error,
) error {
	const reason = "UsageLogsReconcileFailed"
	tenant.Status.Phase = "Degraded"
	setDeploymentsAvailableCondition(
		tenant, true, "DeploymentsReady",
		"maas-api deployment and payload-processing EnvoyFilter are available",
	)
	setUsageLogsCondition(tenant, metav1.ConditionFalse, reason, cause.Error())
	setTenantCondition(tenant, tenantreconcile.ReadyConditionType, metav1.ConditionFalse,
		reason, cause.Error())
	setTenantCondition(tenant, tenantreconcile.ConditionTypeDegraded, metav1.ConditionTrue,
		reason, cause.Error())
	if err := r.Status().Update(ctx, tenant); err != nil {
		return err
	}
	r.recordUsageLogsTransition(tenant, stored)
	return nil
}

func (r *TenantReconciler) setUsageLogsCleanupFailureStatus(
	ctx context.Context,
	tenant *maasv1alpha1.MaasTenantConfig,
	stored *metav1.Condition,
	cause error,
) error {
	const reason = "UsageLogsCleanupFailed"
	tenant.Status.Phase = "Degraded"
	setUsageLogsCondition(tenant, metav1.ConditionFalse, reason, cause.Error())
	setTenantCondition(tenant, tenantreconcile.ReadyConditionType, metav1.ConditionFalse,
		reason, cause.Error())
	setTenantCondition(tenant, tenantreconcile.ConditionTypeDegraded, metav1.ConditionTrue,
		reason, cause.Error())
	if err := r.Status().Update(ctx, tenant); err != nil {
		return err
	}
	r.recordUsageLogsTransition(tenant, stored)
	return nil
}

func setUsageLogsCondition(
	tenant *maasv1alpha1.MaasTenantConfig,
	status metav1.ConditionStatus,
	reason,
	message string,
) {
	setTenantCondition(tenant, tenantreconcile.ConditionUsageLogsAvailable, status, reason, message)
}

func storedUsageLogsCondition(tenant *maasv1alpha1.MaasTenantConfig) *metav1.Condition {
	cond := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionUsageLogsAvailable)
	if cond == nil {
		return nil
	}
	stored := *cond
	return &stored
}

func preserveUsageLogsSteadyState(tenant *maasv1alpha1.MaasTenantConfig, stored *metav1.Condition) {
	if stored == nil {
		return
	}
	cond := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionUsageLogsAvailable)
	if cond == nil || cond.Status != stored.Status || cond.Reason != stored.Reason {
		return
	}
	cond.LastTransitionTime = stored.LastTransitionTime
}

func (r *TenantReconciler) recordUsageLogsTransition(
	tenant *maasv1alpha1.MaasTenantConfig,
	stored *metav1.Condition,
) {
	cond := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionUsageLogsAvailable)
	if r.Recorder == nil || cond == nil || (stored != nil && stored.Status == cond.Status && stored.Reason == cond.Reason) {
		return
	}
	eventType := corev1.EventTypeWarning
	if cond.Status == metav1.ConditionTrue ||
		cond.Reason == "UsageLogsReconciling" ||
		cond.Reason == "TelemetryDisabled" {
		eventType = corev1.EventTypeNormal
	}
	r.Recorder.Eventf(tenant, nil, eventType, cond.Reason, "ReconcileUsageLogsEnvoyFilter",
		"%s", truncateMessage(cond.Message, eventNoteMaxLen))
}

func (r *TenantReconciler) attemptLegacyCleanup(ctx context.Context, log logr.Logger) {
	r.cleanupMu.Lock()
	if !r.cleanupCompleted {
		r.cleanupMu.Unlock()
		r.cleanupOnce.Do(func() {
			if err := r.cleanupLegacyMaaSAPIDeployment(ctx, log); err != nil {
				log.V(1).Info("failed to clean up legacy maas-api deployment (will retry)", "error", err)
				return
			}
			r.cleanupMu.Lock()
			r.cleanupCompleted = true
			r.cleanupMu.Unlock()
		})
	} else {
		r.cleanupMu.Unlock()
	}
}

func (r *TenantReconciler) setFinalStatus(ctx context.Context, tenant *maasv1alpha1.MaasTenantConfig, storedIPP *metav1.Condition) (ctrl.Result, error) {
	tenant.Status.Phase = "Active"
	if apimeta.IsStatusConditionTrue(tenant.Status.Conditions, tenantreconcile.ConditionTypeDegraded) {
		tenant.Status.Phase = "Degraded"
	}
	setDeploymentsAvailableCondition(tenant, true, "DeploymentsReady", "maas-api deployment and payload-processing EnvoyFilter are available")
	apimeta.SetStatusCondition(&tenant.Status.Conditions, metav1.Condition{
		Type:               tenantreconcile.ReadyConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             "Reconciled",
		Message:            "MaaS platform manifests applied and maas-api deployment is available",
		ObservedGeneration: tenant.Generation,
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Status().Update(ctx, tenant); err != nil {
		return ctrl.Result{}, err
	}
	r.recordIPPResponseModesTransition(tenant, storedIPP)

	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// readyConfigOrWait returns the singleton Config when it exists, is not deleting,
// and has a UID. Otherwise it updates MaasTenantConfig status and returns a Result the caller should return
// immediately without running gateway, dependency, prerequisite, or platform work.
func (r *TenantReconciler) readyConfigOrWait(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) (*maasv1alpha1.Config, *ctrl.Result, error) {
	var ct maasv1alpha1.Config
	if err := r.Get(ctx, client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}, &ct); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Config not found; skipping reconcile until it exists", "name", maasv1alpha1.ConfigInstanceName)
			if err2 := r.patchStatus(ctx, tenant, "Pending", metav1.ConditionFalse, "ConfigMissing",
				fmt.Sprintf("Config %q is required before platform apply", maasv1alpha1.ConfigInstanceName)); err2 != nil {
				return nil, nil, err2
			}
			res := ctrl.Result{RequeueAfter: 10 * time.Second}
			return nil, &res, nil
		}
		return nil, nil, err
	}
	if !ct.DeletionTimestamp.IsZero() {
		log.Info("Config is terminating; skipping platform reconcile", "name", ct.Name)
		if err := r.patchStatus(ctx, tenant, "Pending", metav1.ConditionFalse, "ConfigTerminating",
			fmt.Sprintf("Config %q is deleting; platform reconcile is suspended until the anchor is gone or recreated", ct.Name)); err != nil {
			return nil, nil, err
		}
		res := ctrl.Result{RequeueAfter: 10 * time.Second}
		return nil, &res, nil
	}
	if ct.UID == "" {
		if err := r.patchStatus(ctx, tenant, "Pending", metav1.ConditionFalse, "WaitingForConfigUID",
			fmt.Sprintf("Config %q has no UID yet; waiting before platform apply", maasv1alpha1.ConfigInstanceName)); err != nil {
			return nil, nil, err
		}
		res := ctrl.Result{RequeueAfter: 5 * time.Second}
		return nil, &res, nil
	}
	return &ct, nil, nil
}

// handleIdleManagementState handles Unmanaged: platform workloads are not driven by this
// reconciler; record idle status.
func (r *TenantReconciler) handleIdleManagementState(ctx context.Context, tenant *maasv1alpha1.MaasTenantConfig, ms string) (ctrl.Result, error) {
	if err := r.patchStatus(ctx, tenant, "", metav1.ConditionFalse, "ManagementStateIdle",
		fmt.Sprintf("management state is %q; platform workloads are not driven by this reconciler in this state", ms)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *TenantReconciler) operatorNamespace() string {
	if r.OperatorNamespace != "" {
		return r.OperatorNamespace
	}
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	return os.Getenv("WATCH_NAMESPACE")
}

func (r *TenantReconciler) appNamespaceForTenant() string {
	return r.AppNamespace
}

func validateGatewayExists(ctx context.Context, c client.Client, namespace, name string) error {
	gw := &gwapiv1.Gateway{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := c.Get(ctx, key, gw); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("gateway %s/%s not found: the specified Gateway must exist before enabling MaaS platform reconcile", namespace, name)
		}
		return fmt.Errorf("failed to look up gateway %s/%s: %w", namespace, name, err)
	}
	return nil
}

func (r *TenantReconciler) patchStatus(ctx context.Context, tenant *maasv1alpha1.MaasTenantConfig, phase string, status metav1.ConditionStatus, reason, message string) error {
	tenant.Status.Phase = phase
	apimeta.SetStatusCondition(&tenant.Status.Conditions, metav1.Condition{
		Type:               tenantreconcile.ReadyConditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: tenant.Generation,
		LastTransitionTime: metav1.Now(),
	})
	return r.Status().Update(ctx, tenant)
}

func (r *TenantReconciler) cleanupLegacyMaaSAPIDeployment(ctx context.Context, log logr.Logger) error {
	// Clean up maas-api resources from legacy namespaces during namespace separation migration.
	// When infrastructure namespace differs from controller namespace (separation is enabled),
	// automatically clean up old maas-api deployment from the controller namespace.
	legacyNamespaces := []string{}

	if r.ControllerNamespace != "" && r.AppNamespace != r.ControllerNamespace {
		// Separation is enabled - clean up old deployment from controller namespace
		legacyNamespaces = []string{r.ControllerNamespace}
		log.Info("Infrastructure namespace separation detected, will clean up legacy maas-api",
			"infraNamespace", r.AppNamespace,
			"controllerNamespace", r.ControllerNamespace,
			"legacyNamespaces", legacyNamespaces)
	}

	for _, ns := range legacyNamespaces {
		// Check if legacy Deployment exists
		var dep appsv1.Deployment
		err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: "maas-api"}, &dep)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("check for legacy maas-api deployment in %s: %w", ns, err)
		}

		if err == nil {
			// Found legacy deployment - verify it's ours before deleting
			labels := dep.GetLabels()
			if labels == nil || labels["app.kubernetes.io/part-of"] != "models-as-a-service" {
				log.Info("Skipping deletion of maas-api deployment - not owned by MaaS", "namespace", ns)
				continue
			}

			// Found legacy deployment - clean up all related resources
			log.Info("Cleaning up legacy maas-api resources", "namespace", ns)

			// Delete Deployment
			if err := r.Delete(ctx, &dep); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete legacy maas-api deployment from %s: %w", ns, err)
			}

			// Delete Service
			if err := r.Delete(ctx, &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "maas-api", Namespace: ns},
			}); err != nil && !apierrors.IsNotFound(err) {
				log.V(1).Info("failed to delete legacy Service (non-fatal)", "namespace", ns, "error", err)
			}

			// Delete HTTPRoute
			if err := r.Delete(ctx, &gwapiv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Name: "maas-api-route", Namespace: ns},
			}); err != nil && !apierrors.IsNotFound(err) {
				log.V(1).Info("failed to delete legacy HTTPRoute (non-fatal)", "namespace", ns, "error", err)
			}

			// Delete ConfigMap (if any)
			if err := r.Delete(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "maas-api-config", Namespace: ns},
			}); err != nil && !apierrors.IsNotFound(err) {
				log.V(1).Info("failed to delete legacy ConfigMap (non-fatal)", "namespace", ns, "error", err)
			}

			log.Info("Successfully cleaned up legacy maas-api resources", "namespace", ns)
		}
	}

	return nil
}

// cleanupTenantResources deletes per-tenant maas-api resources when the Tenant is being deleted.
// These resources are owned by Config/default (for lifecycle management), not by the Tenant,
// so they won't be garbage collected automatically and must be explicitly deleted.
func (r *TenantReconciler) cleanupTenantResources(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) error {
	tenantID, err := tenantreconcile.TenantIdentifierFor(tenant)
	if err != nil {
		return err
	}

	tenantName, err := tenantreconcile.TenantNameFor(tenant)
	if err != nil {
		log.Error(err, "failed to resolve tenant name for cleanup logging, continuing with fallback")
		tenantName = tenantID
		if tenantName == "" {
			tenantName = tenant.Namespace
		}
	}

	appNs := r.appNamespaceForTenant()
	gatewayNs := r.GatewayNamespace
	log.Info("Cleaning up per-tenant maas-api resources", "tenant", tenantName, "tenantID", tenantID, "appNamespace", appNs, "gatewayNamespace", gatewayNs)

	appResourcesToDelete := []struct {
		gvk       schema.GroupVersionKind
		name      string
		namespace string
	}{
		{
			gvk:       tenantreconcile.GVKDeployment,
			name:      tenantreconcile.MaaSAPIDeploymentName(tenantID),
			namespace: appNs,
		},
		{
			gvk:       tenantreconcile.GVKService,
			name:      tenantreconcile.MaaSAPIServiceName(tenantID),
			namespace: appNs,
		},
		{
			gvk:       tenantreconcile.GVKHTTPRoute,
			name:      tenantreconcile.MaaSAPIRouteName(tenantID),
			namespace: appNs,
		},
		{
			gvk:       tenantreconcile.GVKCronJob,
			name:      tenantreconcile.MaaSAPIKeyCleanupCronJobName(tenantID),
			namespace: appNs,
		},
		{
			gvk:       tenantreconcile.GVKNetworkPolicy,
			name:      tenantreconcile.MaaSAPIGatewayNetworkPolicyName(tenantID),
			namespace: appNs,
		},
		{
			gvk:       tenantreconcile.GVKCertificate,
			name:      tenantreconcile.MaaSAPIServingCertName(tenantID),
			namespace: appNs,
		},
	}

	gatewayResourcesToDelete := []struct {
		gvk       schema.GroupVersionKind
		name      string
		namespace string
	}{
		{
			gvk:       tenantreconcile.GVKTokenRateLimitPolicy,
			name:      tenantreconcile.GatewayTokenRateLimitDefaultDenyPolicyName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKDestinationRule,
			name:      tenantreconcile.GatewayDestinationRuleName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKTelemetryPolicy,
			name:      tenantreconcile.TelemetryPolicyName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKIstioTelemetry,
			name:      tenantreconcile.IstioTelemetryName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKDeployment,
			name:      tenantreconcile.PayloadProcessingDeploymentName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKDeployment,
			name:      tenantreconcile.PayloadPreProcessingDeploymentName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKService,
			name:      tenantreconcile.PayloadProcessingServiceName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKService,
			name:      tenantreconcile.PayloadPreProcessingServiceName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKDestinationRule,
			name:      tenantreconcile.PayloadProcessingDeploymentName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKDestinationRule,
			name:      tenantreconcile.PayloadPreProcessingDeploymentName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKEnvoyFilter,
			name:      tenantreconcile.PayloadProcessingEnvoyFilterName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKEnvoyFilter,
			name:      tenantreconcile.GatewayContentEncodingEnvoyFilterName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKEnvoyFilter,
			name:      tenantreconcile.GatewayBodyBufferLimitEnvoyFilterName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKHPA,
			name:      tenantreconcile.PayloadProcessingHPAName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKHPA,
			name:      tenantreconcile.PayloadPreProcessingHPAName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKNetworkPolicy,
			name:      tenantreconcile.PayloadProcessingNetworkPolicyName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKServiceAccount,
			name:      tenantreconcile.PayloadProcessingServiceAccountName(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKConfigMap,
			name:      tenantreconcile.PayloadProcessingPluginsConfigMapForTenant(tenantID),
			namespace: gatewayNs,
		},
		{
			gvk:       tenantreconcile.GVKClusterRoleBinding,
			name:      tenantreconcile.PayloadProcessingReaderClusterRoleBindingNameForTenant(tenantID),
			namespace: "",
		},
	}

	for _, res := range append(appResourcesToDelete, gatewayResourcesToDelete...) {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(res.gvk)
		obj.SetName(res.name)
		obj.SetNamespace(res.namespace)

		// A kind that isn't installed, such as the cert-manager Certificate on OpenShift,
		// has no object to delete.
		if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err) {
			log.Error(err, "failed to delete tenant resource",
				"gvk", res.gvk.String(),
				"name", res.name,
				"namespace", res.namespace)
			return err
		}
		log.Info("Deleted tenant resource", "gvk", res.gvk.Kind, "name", res.name, "namespace", res.namespace)
	}

	if err := r.deleteUsageLogsEnvoyFilterIfExists(ctx, log,
		tenantreconcile.UsageLogsEnvoyFilterName(tenantID)); err != nil {
		return err
	}

	return nil
}

// cleanupMaaSSubscriptions deletes all MaaSSubscription CRs in the tenant namespace.
// MaaSSubscription finalizers clean up generated TokenRateLimitPolicies.
func (r *TenantReconciler) cleanupMaaSSubscriptions(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) (bool, error) {
	log.Info("Cleaning up MaaSSubscription CRs", "namespace", tenant.Namespace)

	subscriptionList := &maasv1alpha1.MaaSSubscriptionList{}
	if err := r.List(ctx, subscriptionList, client.InNamespace(tenant.Namespace)); err != nil {
		return false, fmt.Errorf("failed to list MaaSSubscriptions: %w", err)
	}

	for i := range subscriptionList.Items {
		subscription := &subscriptionList.Items[i]
		log.Info("Deleting MaaSSubscription", "name", subscription.Name, "namespace", subscription.Namespace)
		if err := r.Delete(ctx, subscription); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed to delete MaaSSubscription %s/%s: %w", subscription.Namespace, subscription.Name, err)
		}
	}

	if len(subscriptionList.Items) > 0 {
		log.Info("Waiting for MaaSSubscription finalizer cleanup", "count", len(subscriptionList.Items))
		return false, nil
	}
	return true, nil
}

// cleanupMaaSAuthPolicies deletes all MaaSAuthPolicy CRs in the tenant namespace.
// MaaSAuthPolicyReconciler's handleDeletion will clean up the gateway AuthPolicy
// when the last MaaSAuthPolicy is deleted.
func (r *TenantReconciler) cleanupMaaSAuthPolicies(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) (bool, error) {
	log.Info("Cleaning up MaaSAuthPolicy CRs", "namespace", tenant.Namespace)

	// List all MaaSAuthPolicy CRs in this namespace
	policyList := &maasv1alpha1.MaaSAuthPolicyList{}
	if err := r.List(ctx, policyList, client.InNamespace(tenant.Namespace)); err != nil {
		return false, fmt.Errorf("failed to list MaaSAuthPolicies: %w", err)
	}

	// Delete each MaaSAuthPolicy
	for i := range policyList.Items {
		policy := &policyList.Items[i]
		log.Info("Deleting MaaSAuthPolicy", "name", policy.Name, "namespace", policy.Namespace)
		if err := r.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed to delete MaaSAuthPolicy %s/%s: %w", policy.Namespace, policy.Name, err)
		}
	}

	if len(policyList.Items) > 0 {
		log.Info("Waiting for MaaSAuthPolicy finalizer cleanup", "count", len(policyList.Items))
		return false, nil
	}
	return true, nil
}

// ensureGatewayManagementAuth ensures the gateway-level AuthPolicy (maas-gateway-auth
// and per-tenant <gateway>-maas-auth) so /maas-api/* management endpoints receive
// Authorino identity headers (RHOAIENG-81214). The policy is created when missing and
// diff-and-updated when present so AITenant OIDC changes propagate without requiring
// a MaaSAuthPolicy CR to exist (RHAI-27142).
func (r *TenantReconciler) ensureGatewayManagementAuth(ctx context.Context, log logr.Logger, tenant *maasv1alpha1.MaasTenantConfig) error {
	tenantID, err := tenantreconcile.TenantIdentifierFor(tenant)
	if err != nil {
		return err
	}

	authR := &MaaSAuthPolicyReconciler{
		Client:                          r.Client,
		apiReader:                       r.APIReader,
		AITenantNamespace:               r.AITenantNamespace,
		Scheme:                          r.Scheme,
		InfraNamespace:                  r.appNamespaceForTenant(),
		TenantNamespace:                 r.TenantNamespace,
		GatewayName:                     r.GatewayName,
		GatewayNamespace:                r.GatewayNamespace,
		ClusterAudience:                 r.ClusterAudience,
		MetadataCacheTTL:                r.MetadataCacheTTL,
		SubscriptionIdentityMode:        r.SubscriptionIdentityMode,
		TenantNamespaceDiscoveryEnabled: r.TenantNamespaceDiscoveryEnabled,
	}

	gatewayNs, gatewayName, err := authR.fetchGatewayInfo(ctx, log, tenant.Namespace)
	if err != nil {
		return err
	}
	if tenantID != "" && gatewayNs == r.GatewayNamespace && gatewayName == r.GatewayName {
		return nil
	}

	return authR.ensureGatewayAuthPolicy(
		ctx, log,
		authR.fetchOIDCConfig(ctx, log, tenant.Namespace),
		authR.discoverXAPIKeyNeeded(ctx, log),
		tenant.Namespace, tenantID, gatewayNs, gatewayName,
	)
}
