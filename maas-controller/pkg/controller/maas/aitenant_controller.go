/*
Copyright 2026.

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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	batcv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/oteljson"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

const (
	aitenantFinalizer = "maas.opendatahub.io/aitenant-cleanup"

	aitenantManagedLabel = tenantreconcile.LabelManagedByAITenant
	aiGatewayTenantLabel = tenantreconcile.LabelAIGatewayTenant

	aitenantNameAnnotation       = tenantreconcile.AnnotationAITenantName
	aitenantNamespaceAnnotation  = tenantreconcile.AnnotationAITenantNamespace
	aitenantCreatedAnnotation    = "maas.opendatahub.io/created-by-aitenant"
	aitenantUIDAnnotation        = "maas.opendatahub.io/aitenant-uid"
	legacyDeprecatedByAnnotation = "maas.opendatahub.io/deprecated-by"
	legacyMigratedToAnnotation   = "maas.opendatahub.io/migrated-to"

	aitenantTenantAdminRoleSuffix = "tenant-admin"
	aitenantAccessRoleSuffix      = "object-admin"
	legacyDefaultGatewayName      = "maas-default-gateway"

	aitenantAPIKeysRevokedAnnotation = "maas.opendatahub.io/api-keys-revoked" //nolint:gosec // Annotation name, not a credential.
	aitenantAPIKeysRevokedCondition  = "APIKeysRevoked"

	gatewayLabelsAnnotation = "maas.opendatahub.io/gateway-selector-labels"

	aitenantAPIKeyCleanupServiceAccountName    = "maas-api-cleanup"
	aitenantAPIKeyCleanupOpenShiftCABundleName = "openshift-service-ca.crt"                   //nolint:gosec // ConfigMap name for a public CA bundle, not a credential.
	aitenantAPIKeyCleanupOpenShiftCAPath       = "/etc/pki/maas-api/openshift/service-ca.crt" //nolint:gosec // Public CA bundle mount path, not a credential.
	aitenantAPIKeyCleanupXKSCABundleName       = "opendatahub-ca"                             //nolint:gosec // Secret name for a public CA bundle, not a credential.
	aitenantAPIKeyCleanupXKSCAPath             = "/etc/pki/maas-api/xks/service-ca.crt"       //nolint:gosec // Public CA bundle mount path, not a credential.
	aitenantAPIKeyCleanupTTLSeconds            = int32(300)
)

var errTenantAPIKeyRevocationJobFailed = errors.New("API key revocation Job failed")

const gatewayClaimPendingReason = "ClaimPending"

// AITenantReconciler reconciles AITenant tenant bootstrap resources.
type AITenantReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader is used for reads that must bypass the Tenant namespace cache scope.
	APIReader client.Reader

	// AppNamespace is the protected ODH application namespace. AITenant objects
	// and tenant namespaces must not live there.
	AppNamespace string
	// IsXKS indicates that no OpenShift SCC assigns a UID to revocation Jobs.
	IsXKS bool
	// TenantNamespace is the default MaaS tenant namespace. AITenant objects
	// must stay in a separate infra namespace, but they may target this namespace.
	TenantNamespace string
	// AITenantNamespace is the infrastructure namespace where AITenant CRs are accepted.
	AITenantNamespace string
	// GatewayName is the legacy/default Gateway name used by single-tenant installs.
	GatewayName string
	// GatewayNamespace is where tenant Gateway resources are expected to exist.
	GatewayNamespace string
	// DeletionTimeout is the maximum duration to wait for AITenant cleanup
	// before force-removing the finalizer. Zero disables the timeout.
	DeletionTimeout time.Duration
	// Recorder emits Kubernetes events for deletion timeout warnings.
	Recorder events.EventRecorder

	// OIDCProbe overrides the OIDC issuer probe used for the OIDCReady
	// condition. Nil uses oidcprobe.Probe. Injected by tests.
	OIDCProbe oidcProbeFunc

	// oidcProbeMu guards oidcProbeLast and oidcConfigLast.
	oidcProbeMu sync.Mutex
	// oidcProbeLast caches the most recent OIDC probe per issuer so
	// watch-driven reconciles do not hammer the issuer.
	oidcProbeLast map[string]oidcProbeCacheEntry
	// oidcConfigLast caches the most recent client-config evaluation per
	// AITenant so watch-driven reconciles do not re-read the clientSecretRef
	// Secret (an uncached API read) when nothing changed.
	oidcConfigLast map[types.NamespacedName]oidcConfigCacheEntry
}

// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=aitenants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=aitenants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=aitenants/finalizers,verbs=update
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=maastenantconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=tenants,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;create;delete

// Reconcile drives AITenant bootstrap lifecycle.
func (r *AITenantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = oteljson.IntoContext(ctx)
	result, err := r.reconcileTenant(ctx, req)
	// This comes last and on its own. Admission can reject the annotation of an
	// existing tenant for good, which must be retried but not hold back the rest.
	if modeErr := r.recordExistingTenantIdentityMode(ctx, req.NamespacedName); modeErr != nil {
		return ctrl.Result{}, errors.Join(err, modeErr)
	}
	return result, err
}

func (r *AITenantReconciler) reconcileTenant(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var aitenant maasv1alpha1.AITenant
	if err := r.Get(ctx, req.NamespacedName, &aitenant); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !aitenant.DeletionTimestamp.IsZero() {
		return r.reconcileAITenantDelete(ctx, &aitenant)
	}

	if !controllerutil.ContainsFinalizer(&aitenant, aitenantFinalizer) {
		base := aitenant.DeepCopy()
		controllerutil.AddFinalizer(&aitenant, aitenantFinalizer)
		if err := r.Patch(ctx, &aitenant, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	statusSnapshot := aitenant.Status.DeepCopy()

	// Clear a stale OIDCReady before any early return: the failed/pending
	// paths below skip reconcileOIDCReady, so without this, removing
	// spec.oidc on a failed tenant would leave the old condition behind.
	// Every early path persists status, so the removal lands in their writes.
	if !oidcConfigured(&aitenant) {
		apimeta.RemoveStatusCondition(&aitenant.Status.Conditions, maasv1alpha1.AITenantConditionOIDCReady)
	}

	// A pass that ends before the claim is checked must not keep an earlier answer.
	claimChecked := false
	setPhase := func(phase, reason, message string) {
		if !claimChecked {
			setGatewayClaimUnchecked(&aitenant)
		}
		setAITenantPhase(&aitenant, phase, reason, message)
	}

	if err := r.validateAITenantPlacement(&aitenant); err != nil {
		setPhase("Failed", "InvalidPlacement", err.Error())
		return ctrl.Result{}, r.updateAITenantStatus(ctx, &aitenant, statusSnapshot)
	}

	tenantNamespace := r.tenantNamespaceName(&aitenant)
	if after, err := r.migrateLegacyTenantPlatformContext(ctx, &aitenant, tenantNamespace); err != nil {
		setPhase("Failed", "LegacyTenantMigrationFailed", err.Error())
		return r.requeueWithStatus(ctx, &aitenant, statusSnapshot, after)
	} else if after > 0 {
		// The legacy Tenant can be gone by the next pass. The namespace in the status
		// then still shows that the tenant existed before.
		return r.requeueWithStatus(ctx, &aitenant, statusSnapshot, after)
	}

	// With a namespace the tenant is an existing one: an earlier pass has set it, or this
	// one has just seen a legacy Tenant, which can be gone at the next read.
	if aitenant.Status.TenantNamespace == "" {
		if err := r.recordNewTenantIdentityMode(ctx, req.NamespacedName); err != nil {
			return ctrl.Result{}, err
		}
	}
	aitenant.Status.TenantNamespace = tenantNamespace
	gatewayRef := r.gatewayRefFor(&aitenant)
	setAITenantGatewayRef(&aitenant, gatewayRef)
	if err := r.updateAITenantStatus(ctx, &aitenant, statusSnapshot); err != nil {
		return ctrl.Result{}, err
	}
	statusSnapshot = aitenant.Status.DeepCopy()

	var tenantConfigReady bool
	ensureTenantResources := func() (ctrl.Result, bool, error) {
		retryAfter := func(after time.Duration, phase, reason, message string) (ctrl.Result, bool, error) {
			setPhase(phase, reason, message)
			if err := r.updateAITenantStatus(ctx, &aitenant, statusSnapshot); err != nil {
				return ctrl.Result{}, true, err
			}
			return ctrl.Result{RequeueAfter: after}, true, nil
		}

		namespaceCreated, err := r.ensureTenantNamespace(ctx, &aitenant)
		if err != nil {
			return retryAfter(30*time.Second, "Failed", "TenantNamespaceFailed", err.Error())
		}
		if namespaceCreated {
			return retryAfter(time.Second, "Pending", "TenantNamespacePending", "waiting for tenant namespace to become available")
		}

		var namespacePending bool
		tenantConfigReady, namespacePending, err = r.ensureTenantConfig(ctx, &aitenant)
		if err != nil {
			return retryAfter(30*time.Second, "Failed", "TenantConfigReconcileFailed", err.Error())
		}
		if namespacePending {
			return retryAfter(time.Second, "Pending", "TenantNamespacePending", "waiting for tenant namespace to accept tenant resources")
		}

		return ctrl.Result{}, false, nil
	}

	// The default namespace must be enabled before the Gateway becomes Ready so
	// the UI is not blocked by the tenant-namespace admission check during normal
	// bootstrap. Other AITenants keep the existing gateway-first provisioning
	// order.
	defaultTenantBootstrap := aitenant.Name == tenantreconcile.DefaultAITenantName
	if defaultTenantBootstrap {
		if res, done, err := ensureTenantResources(); err != nil || done {
			return res, err
		}
	}

	gw, err := r.validateTenantGateway(ctx, gatewayRef)
	if err != nil {
		setPhase("Failed", "GatewayCheckFailed", err.Error())
		if err2 := r.updateAITenantStatus(ctx, &aitenant, statusSnapshot); err2 != nil {
			return ctrl.Result{}, err2
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// Namespaces are not watched, so a failed label patch is retried by a requeue.
	// Degraded is cleared only once both label patches succeed, so a retry that
	// fails again keeps its LastTransitionTime.
	infraLabelsFailed := false
	if err := r.ensureInfraNamespaceGatewayLabels(ctx, gw); err != nil {
		oteljson.FromContext(ctx).Error(err, "infra namespace gateway label reconciliation failed, continuing")
		infraLabelsFailed = true
		apimeta.SetStatusCondition(&aitenant.Status.Conditions, metav1.Condition{
			Type:               tenantreconcile.ConditionTypeDegraded,
			Status:             metav1.ConditionTrue,
			Reason:             "InfraNamespaceLabelFailed",
			Message:            err.Error(),
			ObservedGeneration: aitenant.Generation,
			LastTransitionTime: metav1.Now(),
		})
	}

	claimChecked = true
	if err := r.ensureGatewayClaim(ctx, &aitenant, gatewayRef); err != nil {
		if apierrors.IsConflict(err) {
			// Legacy policy cleanup updates claims too. Read the claim again.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		setAITenantPhase(&aitenant, "Failed", "GatewayClaimFailed", err.Error())
		if err2 := r.updateAITenantStatus(ctx, &aitenant, statusSnapshot); err2 != nil {
			return ctrl.Result{}, err2
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	if !defaultTenantBootstrap {
		if res, done, err := ensureTenantResources(); err != nil || done {
			return res, err
		}
	}

	// The tenant namespace exists now. Without the Gateway's labels, HTTPRoutes
	// created in it (e.g. for tenant-local ExternalModels) are not admitted.
	namespaceLabelsFailed := infraLabelsFailed
	if err := r.ensureTenantNamespaceGatewayLabels(ctx, &aitenant, gw); err != nil {
		oteljson.FromContext(ctx).Error(err, "tenant namespace gateway label reconciliation failed, continuing")
		namespaceLabelsFailed = true
		// An infra namespace label failure set above takes precedence.
		if !infraLabelsFailed {
			apimeta.SetStatusCondition(&aitenant.Status.Conditions, metav1.Condition{
				Type:               tenantreconcile.ConditionTypeDegraded,
				Status:             metav1.ConditionTrue,
				Reason:             "TenantNamespaceLabelFailed",
				Message:            err.Error(),
				ObservedGeneration: aitenant.Generation,
				LastTransitionTime: metav1.Now(),
			})
		}
	}
	if !namespaceLabelsFailed {
		apimeta.RemoveStatusCondition(&aitenant.Status.Conditions, tenantreconcile.ConditionTypeDegraded)
	}

	if err := r.ensureTenantAdminRBAC(ctx, &aitenant); err != nil {
		setAITenantPhase(&aitenant, "Failed", "RBACReconcileFailed", err.Error())
		if err2 := r.updateAITenantStatus(ctx, &aitenant, statusSnapshot); err2 != nil {
			return ctrl.Result{}, err2
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	if !tenantConfigReady {
		// The infra namespace is known here, so the OIDC condition can be
		// reported even while the tenant config is still coming up.
		r.reconcileOIDCReady(ctx, &aitenant)
		setAITenantPhase(&aitenant, "Pending", "TenantConfigNotReady", "waiting for MaasTenantConfig to report Ready")
		if err := r.updateAITenantStatus(ctx, &aitenant, statusSnapshot); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// OIDC problems never fail the reconcile or change Ready/phase: API-key
	// access keeps working during an OIDC outage. The condition is set before
	// updateAITenantStatus so it lands in the same status write.
	r.reconcileOIDCReady(ctx, &aitenant)
	setAITenantPhase(&aitenant, "Active", "Reconciled", "AITenant bootstrap resources are reconciled")
	if err := r.updateAITenantStatus(ctx, &aitenant, statusSnapshot); err != nil {
		return ctrl.Result{}, err
	}
	if namespaceLabelsFailed {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	// Re-probe the issuer only while OIDCReady is not True. The requeue
	// re-runs the whole bootstrap reconcile, so a healthy tenant pays
	// nothing: a healthy issuer that breaks later is noticed on the next
	// AITenant or watch-driven reconcile, not on a timer. While False, the
	// requeue picks up issuer recovery and trusted-CA fixes without editing
	// the AITenant; while Unknown (a controller-side read failure), it
	// retries sooner.
	if after := oidcRequeueAfter(&aitenant); after > 0 {
		return ctrl.Result{RequeueAfter: after}, nil
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the AITenant controller.
func (r *AITenantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("maas-aitenant-controller")
	}
	return ctrl.NewControllerManagedBy(mgr).
		// canCleanUpGateway relies on no other tenant claiming the Gateway
		// between its check and the write that follows.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		For(&maasv1alpha1.AITenant{}, builder.WithPredicates(
			predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.Funcs{UpdateFunc: deletionTimestampSet},
			),
		)).
		Watches(
			&maasv1alpha1.MaasTenantConfig{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAITenantForTenantConfig),
		).
		Watches(
			&gatewayapiv1.Gateway{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAITenantForGateway),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(
			&gatewayapiv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAITenantForMaaSAPIRoute),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAITenantsForReleasedClaim),
			builder.WithPredicates(deletedOnly()),
		).
		Complete(r)
}

func deletedOnly() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// enqueueAITenantForTenantConfig maps MaasTenantConfig events back to the
// owning AITenant. This ensures the AITenant reconciler re-creates the
// MaasTenantConfig when a ghost from a previous install cycle finishes deleting.
func (r *AITenantReconciler) enqueueAITenantForTenantConfig(_ context.Context, obj client.Object) []reconcile.Request {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		return nil
	}
	name := annotations[aitenantNameAnnotation]
	ns := annotations[aitenantNamespaceAnnotation]
	if name == "" || ns == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Name:      name,
		Namespace: ns,
	}}}
}

func (r *AITenantReconciler) validateAITenantPlacement(aitenant *maasv1alpha1.AITenant) error {
	if aitenant.Namespace == "" {
		return fmt.Errorf("AITenant %q must be namespaced", aitenant.Name)
	}
	aitenantNamespace := r.aitenantNamespace()
	if r.AppNamespace != "" && aitenant.Namespace == r.AppNamespace {
		return fmt.Errorf("AITenant %s/%s must not be created in the protected application namespace %q", aitenant.Namespace, aitenant.Name, r.AppNamespace)
	}
	if r.TenantNamespace != "" && aitenant.Namespace == r.TenantNamespace {
		return fmt.Errorf("AITenant %s/%s must be created in a separate infra namespace, not the tenant namespace %q", aitenant.Namespace, aitenant.Name, r.TenantNamespace)
	}
	if aitenant.Namespace != aitenantNamespace {
		return fmt.Errorf("AITenant %s/%s must be created in the configured AITenant infrastructure namespace %q", aitenant.Namespace, aitenant.Name, aitenantNamespace)
	}
	tenantNamespace := r.tenantNamespaceName(aitenant)
	if tenantNamespace == aitenant.Namespace {
		return fmt.Errorf("derived tenant namespace must be different from the AITenant infra namespace %q", aitenant.Namespace)
	}
	if r.AppNamespace != "" && tenantNamespace == r.AppNamespace {
		return fmt.Errorf("derived tenant namespace must not be the protected application namespace %q", r.AppNamespace)
	}
	if errs := validation.IsDNS1123Label(tenantNamespace); len(errs) > 0 {
		return fmt.Errorf("derived tenant namespace %q is invalid: %s", tenantNamespace, strings.Join(errs, "; "))
	}
	return nil
}

func (r *AITenantReconciler) aitenantNamespace() string {
	if r.AITenantNamespace == "" {
		return tenantreconcile.DefaultAITenantNamespace
	}
	return r.AITenantNamespace
}

func (r *AITenantReconciler) tenantNamespaceName(aitenant *maasv1alpha1.AITenant) string {
	return tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, r.TenantNamespace)
}

func (r *AITenantReconciler) ensureTenantNamespace(ctx context.Context, aitenant *maasv1alpha1.AITenant) (bool, error) {
	name := r.tenantNamespaceName(aitenant)
	var ns corev1.Namespace
	err := r.get(ctx, client.ObjectKey{Name: name}, &ns)
	if isNotFoundError(err) {
		toCreate := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
		}
		applyAITenantMetadata(toCreate, aitenant, name)
		setMapValue(&toCreate.Labels, "opendatahub.io/generated-namespace", "true")
		setMapValue(&toCreate.Annotations, aitenantCreatedAnnotation, "true")
		if createErr := r.Create(ctx, toCreate); createErr != nil {
			if !isAlreadyExistsError(createErr) {
				return false, fmt.Errorf("create tenant namespace %q: %w", name, createErr)
			}
			if err := r.get(ctx, client.ObjectKey{Name: name}, &ns); err != nil {
				return false, fmt.Errorf("get tenant namespace %q after create conflict: %w", name, err)
			}
			err = nil
		} else {
			return true, nil
		}
	}
	if err != nil {
		return false, fmt.Errorf("get tenant namespace %q: %w", name, err)
	}
	if ns.Status.Phase == corev1.NamespaceTerminating {
		return false, fmt.Errorf("tenant namespace %q is terminating", name)
	}
	if hasAITenantOwnerAnnotations(&ns) && !ownedByAITenant(&ns, aitenant) {
		return false, fmt.Errorf("tenant namespace %q is managed by another AITenant", name)
	}
	base := ns.DeepCopy()
	applyAITenantMetadata(&ns, aitenant, name)
	if equality.Semantic.DeepEqual(base, &ns) {
		return false, nil
	}
	if err := r.Patch(ctx, &ns, client.MergeFrom(base)); err != nil {
		return false, fmt.Errorf("patch tenant namespace %q: %w", name, err)
	}
	return false, nil
}

func (r *AITenantReconciler) validateTenantGateway(ctx context.Context, ref maasv1alpha1.TenantGatewayRef) (*gatewayapiv1.Gateway, error) {
	if ref.Namespace == "" {
		return nil, errors.New("gateway namespace is required; set --gateway-namespace")
	}
	if ref.Name == "" {
		return nil, errors.New("spec.gateway.name is required when AITenant name is empty")
	}

	var gateway gatewayapiv1.Gateway
	key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
	if err := r.get(ctx, key, &gateway); err != nil {
		if isNotFoundError(err) {
			return nil, fmt.Errorf("gateway %s/%s not found: the Gateway must be created by a network or cluster administrator before AITenant can be provisioned", key.Namespace, key.Name)
		}
		return nil, fmt.Errorf("get Gateway %s/%s: %w", key.Namespace, key.Name, err)
	}
	return &gateway, nil
}

// parseOwnershipAnnotation parses the gateway-selector-labels annotation.
func parseOwnershipAnnotation(raw string) (map[string][]string, error) {
	if raw == "" {
		return map[string][]string{}, nil
	}
	var ownership map[string][]string
	if err := json.Unmarshal([]byte(raw), &ownership); err != nil {
		return nil, err
	}
	return ownership, nil
}

// gatewayDesiredLabels extracts the union of matchLabels from all listeners
// that use namespace-selector routing. Returns an error if two listeners on
// the same gateway disagree on a label value.
func gatewayDesiredLabels(gw *gatewayapiv1.Gateway) (map[string]string, error) {
	desired := map[string]string{}
	for _, listener := range gw.Spec.Listeners {
		if listener.AllowedRoutes == nil || listener.AllowedRoutes.Namespaces == nil {
			continue
		}
		ns := listener.AllowedRoutes.Namespaces
		if ns.From == nil || *ns.From != gatewayapiv1.NamespacesFromSelector || ns.Selector == nil {
			continue
		}
		for k, v := range ns.Selector.MatchLabels {
			if existing, ok := desired[k]; ok && existing != v {
				return nil, fmt.Errorf("gateway %s/%s has conflicting namespace selector values for label %q: listener %q wants %q but another listener wants %q",
					gw.Namespace, gw.Name, k, listener.Name, v, existing)
			}
			desired[k] = v
		}
	}
	return desired, nil
}

// ensureInfraNamespaceGatewayLabels applies the gateway's listener matchLabels
// to the shared infrastructure namespace so that hardened gateways accept
// per-tenant maas-api HTTPRoutes from it.
func (r *AITenantReconciler) ensureInfraNamespaceGatewayLabels(ctx context.Context, gw *gatewayapiv1.Gateway) error {
	desiredLabels, err := gatewayDesiredLabels(gw)
	if err != nil {
		return err
	}
	return r.ensureNamespaceGatewayLabels(ctx, r.AppNamespace, gw.Name, desiredLabels, false)
}

// ensureTenantNamespaceGatewayLabels applies the gateway's listener matchLabels
// to the tenant namespace so that the tenant Gateway accepts the HTTPRoutes
// created there, such as those of tenant-local ExternalModels.
func (r *AITenantReconciler) ensureTenantNamespaceGatewayLabels(ctx context.Context, aitenant *maasv1alpha1.AITenant, gw *gatewayapiv1.Gateway) error {
	desiredLabels, err := gatewayDesiredLabels(gw)
	if err != nil {
		return err
	}
	namespace := r.tenantNamespaceName(aitenant)
	if namespace == r.AppNamespace {
		// ensureInfraNamespaceGatewayLabels already applies them all here.
		return nil
	}
	// applyAITenantMetadata already sets this label on every tenant namespace.
	// Owning it here would let a later selector change remove it.
	if desiredLabels[tenantreconcile.LabelGatewayAccess] == "true" {
		delete(desiredLabels, tenantreconcile.LabelGatewayAccess)
	}
	// The tenant namespace belongs to this AITenant alone, so the labels of a
	// Gateway it was retargeted from are released.
	return r.ensureNamespaceGatewayLabels(ctx, namespace, gw.Name, desiredLabels, true)
}

// ensureNamespaceGatewayLabels applies desiredLabels, the matchLabels of
// gateway gatewayName, to the namespace. It tracks label ownership via an
// annotation to detect cross-gateway conflicts and remove stale labels when a
// gateway's selector changes. When exclusive, the namespace serves gatewayName
// alone and every other gateway in the annotation is released first.
func (r *AITenantReconciler) ensureNamespaceGatewayLabels(ctx context.Context, namespace, gatewayName string, desiredLabels map[string]string, exclusive bool) error {
	var ns corev1.Namespace
	if err := r.get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
		if isNotFoundError(err) && len(desiredLabels) == 0 {
			return nil
		}
		return fmt.Errorf("read namespace %s: %w", namespace, err)
	}

	// Use optimistic locking so concurrent reconciles for different tenants
	// get a 409 Conflict instead of silently overwriting each other's ownership.
	// The base is taken before other gateways are released below.
	patch := client.MergeFromWithOptions(ns.DeepCopy(), client.MergeFromWithOptimisticLock{})
	var releasedGateways []string
	if exclusive {
		var err error
		if releasedGateways, err = releaseGatewayLabelsExcept(&ns, gatewayName); err != nil {
			return err
		}
	}

	ownership, err := parseOwnershipAnnotation(ns.Annotations[gatewayLabelsAnnotation])
	if err != nil {
		return fmt.Errorf("unmarshal %s annotation on namespace %s: %w", gatewayLabelsAnnotation, namespace, err)
	}

	// Conflict detection: reject if the desired value differs from an existing
	// value that is either owned by another gateway or set out of band.
	for k, v := range desiredLabels {
		existing, present := ns.Labels[k]
		if !present || existing == v {
			continue
		}
		owners := ownership[k]
		if len(owners) == 0 {
			return fmt.Errorf("label %q on namespace %s already has value %q set outside the controller; gateway %q wants %q — resolve manually",
				k, namespace, existing, gatewayName, v)
		}
		otherOwners := len(owners) > 1 || owners[0] != gatewayName
		if otherOwners {
			otherName := owners[0]
			if otherName == gatewayName && len(owners) > 1 {
				otherName = owners[1]
			}
			return fmt.Errorf("conflicting gateway label %q on namespace %s: owned by gateway %q (value %q) but gateway %q wants %q",
				k, namespace, otherName, existing, gatewayName, v)
		}
	}

	// Compute stale labels: keys owned by THIS gateway that are no longer desired.
	var staleKeys []string
	for k, owners := range ownership {
		if !slices.Contains(owners, gatewayName) {
			continue
		}
		if _, stillDesired := desiredLabels[k]; !stillDesired {
			staleKeys = append(staleKeys, k)
		}
	}

	// Check whether a patch is needed.
	needsPatch := len(staleKeys) > 0 || len(releasedGateways) > 0
	if !needsPatch {
		for k, v := range desiredLabels {
			if ns.Labels[k] != v {
				needsPatch = true
				break
			}
		}
	}
	if !needsPatch {
		// Ensure the ownership annotation is up to date even when labels match.
		ownershipChanged := false
		for k := range desiredLabels {
			if !slices.Contains(ownership[k], gatewayName) {
				ownershipChanged = true
				break
			}
		}
		if !ownershipChanged {
			return nil
		}
	}

	// Build the patch: add desired labels, remove stale labels, update annotation.
	if ns.Labels == nil {
		ns.Labels = make(map[string]string)
	}
	for k, v := range desiredLabels {
		ns.Labels[k] = v
		if !slices.Contains(ownership[k], gatewayName) {
			ownership[k] = append(ownership[k], gatewayName)
		}
	}
	for _, k := range staleKeys {
		ownership[k] = slices.DeleteFunc(ownership[k], func(s string) bool { return s == gatewayName })
		if len(ownership[k]) == 0 {
			delete(ns.Labels, k)
			delete(ownership, k)
		}
	}

	// Serialize updated ownership annotation.
	if ns.Annotations == nil {
		ns.Annotations = make(map[string]string)
	}
	if len(ownership) == 0 {
		delete(ns.Annotations, gatewayLabelsAnnotation)
	} else {
		ownershipJSON, err := json.Marshal(ownership)
		if err != nil {
			return fmt.Errorf("marshal %s annotation: %w", gatewayLabelsAnnotation, err)
		}
		ns.Annotations[gatewayLabelsAnnotation] = string(ownershipJSON)
	}

	if err := r.Patch(ctx, &ns, patch); err != nil {
		return fmt.Errorf("patch labels on namespace %s: %w", namespace, err)
	}

	log := oteljson.FromContext(ctx)
	log.Info("applied gateway namespace-selector labels to namespace",
		"namespace", namespace, "gateway", gatewayName,
		"applied", desiredLabels, "removed", staleKeys, "releasedGateways", releasedGateways)
	return nil
}

func (r *AITenantReconciler) gatewayRefFor(aitenant *maasv1alpha1.AITenant) maasv1alpha1.TenantGatewayRef {
	ref := maasv1alpha1.TenantGatewayRef{
		Namespace: r.GatewayNamespace,
		Name:      aitenant.Name,
	}
	if aitenant.Spec.Gateway != nil {
		if aitenant.Spec.Gateway.Name != "" {
			ref.Name = aitenant.Spec.Gateway.Name
		}
	}
	return ref
}

func (r *AITenantReconciler) cleanupGatewayLabelsOnDelete(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	current := r.gatewayRefFor(aitenant)
	err := r.releaseClaimedGatewayLabels(ctx, aitenant, current)

	// The spec can change during deletion while status still names the original
	// Gateway. Label ownership records only names, so stay in the configured namespace.
	previous := aitenant.Status.GatewayRef
	if previous.Namespace == current.Namespace && previous.Name != "" && previous.Name != current.Name {
		err = errors.Join(err, r.releaseClaimedGatewayLabels(ctx, aitenant, previous))
	}
	return err
}

func (r *AITenantReconciler) releaseClaimedGatewayLabels(ctx context.Context, aitenant *maasv1alpha1.AITenant, gatewayRef maasv1alpha1.TenantGatewayRef) error {
	if gatewayRef.Name == "" || gatewayRef.Namespace == "" {
		return nil
	}

	var infraNs corev1.Namespace
	if err := r.get(ctx, client.ObjectKey{Name: r.AppNamespace}, &infraNs); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("read infra namespace %s: %w", r.AppNamespace, err)
	}

	log := oteljson.FromContext(ctx)

	patch := client.MergeFromWithOptions(infraNs.DeepCopy(), client.MergeFromWithOptimisticLock{})
	keysToRemove, keysToUnown, err := releaseGatewayLabels(&infraNs, gatewayRef.Name)
	if err != nil {
		log.Error(err, "failed to release gateway label ownership, skipping label cleanup",
			"infraNamespace", r.AppNamespace, "gateway", gatewayRef.Name)
		return nil
	}
	if len(keysToRemove) == 0 && len(keysToUnown) == 0 {
		return nil
	}
	if ok, err := r.canCleanUpGateway(ctx, aitenant, gatewayRef, "labels of namespace "+infraNs.Name); err != nil || !ok {
		return err
	}

	if err := r.Patch(ctx, &infraNs, patch); err != nil {
		return fmt.Errorf("cleanup gateway labels on infra namespace %s: %w", r.AppNamespace, err)
	}

	log.Info("cleaned up gateway namespace-selector labels from infrastructure namespace",
		"infraNamespace", r.AppNamespace, "gateway", gatewayRef.Name,
		"removed", keysToRemove, "unowned", keysToUnown)
	return nil
}

// releaseGatewayLabels drops gatewayName from the label ownership annotation on
// ns and removes the labels that no other gateway still owns. It returns the
// removed and the still co-owned keys; ns is unchanged when gatewayName owns
// no labels or on error.
func releaseGatewayLabels(ns *corev1.Namespace, gatewayName string) (removed, unowned []string, err error) {
	ownership, err := parseOwnershipAnnotation(ns.Annotations[gatewayLabelsAnnotation])
	if err != nil {
		return nil, nil, fmt.Errorf("unmarshal %s annotation on namespace %s: %w", gatewayLabelsAnnotation, ns.Name, err)
	}

	// Find label keys owned (or co-owned) by the gateway.
	for k, owners := range ownership {
		if !slices.Contains(owners, gatewayName) {
			continue
		}
		if len(owners) == 1 {
			removed = append(removed, k)
		} else {
			unowned = append(unowned, k)
		}
	}
	if len(removed) == 0 && len(unowned) == 0 {
		return nil, nil, nil
	}

	for _, k := range removed {
		delete(ownership, k)
	}
	for _, k := range unowned {
		ownership[k] = slices.DeleteFunc(ownership[k], func(s string) bool { return s == gatewayName })
	}
	var ownershipJSON []byte
	if len(ownership) > 0 {
		if ownershipJSON, err = json.Marshal(ownership); err != nil {
			return nil, nil, fmt.Errorf("marshal %s annotation: %w", gatewayLabelsAnnotation, err)
		}
	}

	for _, k := range removed {
		delete(ns.Labels, k)
	}
	if ownershipJSON == nil {
		delete(ns.Annotations, gatewayLabelsAnnotation)
	} else {
		ns.Annotations[gatewayLabelsAnnotation] = string(ownershipJSON)
	}
	return removed, unowned, nil
}

// releaseGatewayLabelsExcept releases, as releaseGatewayLabels does, every
// gateway in the label ownership annotation on ns other than keep. An empty
// keep releases them all. It returns the released gateways.
func releaseGatewayLabelsExcept(ns *corev1.Namespace, keep string) ([]string, error) {
	ownership, err := parseOwnershipAnnotation(ns.Annotations[gatewayLabelsAnnotation])
	if err != nil {
		return nil, fmt.Errorf("unmarshal %s annotation on namespace %s: %w", gatewayLabelsAnnotation, ns.Name, err)
	}
	var released []string
	for _, owners := range ownership {
		for _, owner := range owners {
			if owner != keep && !slices.Contains(released, owner) {
				released = append(released, owner)
			}
		}
	}
	slices.Sort(released)
	for _, gatewayName := range released {
		if _, _, err := releaseGatewayLabels(ns, gatewayName); err != nil {
			return nil, err
		}
	}
	return released, nil
}

// enqueueAITenantForGateway maps Gateway events back to the AITenants that
// reference them. This ensures that changes to a Gateway's allowedRoutes
// selector are reflected on the infrastructure and tenant namespace labels.
func (r *AITenantReconciler) enqueueAITenantForGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.requestsForGateway(ctx, maasv1alpha1.TenantGatewayRef{Namespace: obj.GetNamespace(), Name: obj.GetName()})
}

// enqueueAITenantsForReleasedClaim maps a deleted Gateway claim to the AITenants that
// wait for the Gateway.
func (r *AITenantReconciler) enqueueAITenantsForReleasedClaim(ctx context.Context, obj client.Object) []reconcile.Request {
	claim, ok := obj.(*corev1.ConfigMap)
	if !ok || claim.Namespace != r.aitenantNamespace() {
		return nil
	}
	gatewayRef, ok := claimedGateway(claim)
	if !ok {
		return nil
	}
	return r.requestsForGateway(ctx, gatewayRef)
}

// enqueueAITenantForMaaSAPIRoute maps the maas-api HTTPRoute of a tenant to its AITenant,
// which may still hold a claim on the Gateway that the route has left. It goes by the name,
// because nothing restores the labels of a route that opted out of reconciliation.
func (r *AITenantReconciler) enqueueAITenantForMaaSAPIRoute(_ context.Context, obj client.Object) []reconcile.Request {
	name, ok := strings.CutPrefix(obj.GetName(), tenantreconcile.MaaSAPIRouteName("")+"-")
	if !ok {
		name = tenantreconcile.DefaultAITenantName
	}
	if client.ObjectKeyFromObject(obj) != r.maasAPIRouteKey(name) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: r.aitenantNamespace(), Name: name}}}
}

func (r *AITenantReconciler) requestsForGateway(ctx context.Context, gatewayRef maasv1alpha1.TenantGatewayRef) []reconcile.Request {
	var list maasv1alpha1.AITenantList
	if err := r.APIReader.List(ctx, &list, client.InNamespace(r.aitenantNamespace())); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list AITenants for gateway mapper")
		return nil
	}

	var requests []reconcile.Request
	for i := range list.Items {
		if r.gatewayRefFor(&list.Items[i]) == gatewayRef {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      list.Items[i].Name,
					Namespace: list.Items[i].Namespace,
				},
			})
		}
	}
	return requests
}

// requeueWithStatus writes the status and ends the pass, with the next one after the delay.
func (r *AITenantReconciler) requeueWithStatus(ctx context.Context, aitenant *maasv1alpha1.AITenant, statusSnapshot *maasv1alpha1.AITenantStatus, after time.Duration) (ctrl.Result, error) {
	if err := r.updateAITenantStatus(ctx, aitenant, statusSnapshot); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// migrateLegacyTenantPlatformContext returns the delay before the next pass.
// Retry failed reads and patches because neither the legacy Tenant nor the
// Gateway claim blocking a migration patch is watched by this controller.
func (r *AITenantReconciler) migrateLegacyTenantPlatformContext(ctx context.Context, aitenant *maasv1alpha1.AITenant, tenantNamespace string) (time.Duration, error) {
	var legacy maasv1alpha1.Tenant
	key := client.ObjectKey{Name: maasv1alpha1.TenantInstanceName, Namespace: tenantNamespace}
	if err := r.get(ctx, key, &legacy); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 30 * time.Second, err
	}
	// Also when the migration fails: it shows that the tenant existed before, even if
	// the legacy Tenant is deleted later (see recordExistingTenantIdentityMode).
	aitenant.Status.TenantNamespace = tenantNamespace

	base := aitenant.DeepCopy()
	if aitenant.Spec.OIDC == nil && legacy.Spec.ExternalOIDC != nil {
		aitenant.Spec.OIDC = legacy.Spec.ExternalOIDC.DeepCopy()
	}
	if legacy.Spec.GatewayRef.Namespace != "" && legacy.Spec.GatewayRef.Namespace != r.GatewayNamespace {
		return 0, fmt.Errorf(
			"legacy Tenant %s/%s spec.gatewayRef.namespace=%q does not match configured gateway namespace %q; "+
				"AITenant supports gateway name migration only, so update --gateway-namespace or clear the legacy namespace before migration",
			legacy.Namespace, legacy.Name, legacy.Spec.GatewayRef.Namespace, r.GatewayNamespace)
	}
	shouldCopyLegacyGateway := legacy.Spec.GatewayRef.Name != "" &&
		(aitenant.Spec.Gateway == nil || aitenant.Spec.Gateway.Name == "") &&
		(aitenant.Name == tenantreconcile.DefaultAITenantName || !r.isDefaultGateway(legacy.Spec.GatewayRef.Name))
	if shouldCopyLegacyGateway {
		if aitenant.Spec.Gateway == nil {
			aitenant.Spec.Gateway = &maasv1alpha1.AITenantGatewayRef{}
		}
		aitenant.Spec.Gateway.Name = legacy.Spec.GatewayRef.Name
	}
	if equality.Semantic.DeepEqual(base.Spec, aitenant.Spec) {
		return 0, nil
	}
	if err := r.Patch(ctx, aitenant, client.MergeFrom(base)); err != nil {
		return 30 * time.Second, fmt.Errorf("patch AITenant with legacy Tenant platform context: %w", err)
	}
	// The reply to the patch has the stored status.
	aitenant.Status.TenantNamespace = tenantNamespace
	return time.Second, nil
}

func (r *AITenantReconciler) isDefaultGateway(gatewayName string) bool {
	defaultGatewayName := r.GatewayName
	if defaultGatewayName == "" {
		defaultGatewayName = legacyDefaultGatewayName
	}
	return gatewayName == defaultGatewayName
}

func (r *AITenantReconciler) ensureTenantConfig(ctx context.Context, aitenant *maasv1alpha1.AITenant) (bool, bool, error) {
	tenantNamespace := r.tenantNamespaceName(aitenant)

	config := &maasv1alpha1.MaasTenantConfig{
		TypeMeta: metav1.TypeMeta{
			APIVersion: maasv1alpha1.GroupVersion.String(),
			Kind:       maasv1alpha1.MaasTenantConfigKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantNamespace,
		},
	}
	if err := r.upsertWithCreate(ctx, config, aitenant, func(obj client.Object) error {
		t, ok := obj.(*maasv1alpha1.MaasTenantConfig)
		if !ok {
			return fmt.Errorf("expected MaasTenantConfig, got %T", obj)
		}
		if !t.DeletionTimestamp.IsZero() {
			return fmt.Errorf("MaasTenantConfig %s/%s is being deleted; waiting for cleanup to finish before recreating", t.Namespace, t.Name)
		}
		applyAITenantMetadata(t, aitenant, tenantNamespace)
		if err := r.copyLegacyTenantConfig(ctx, t); err != nil {
			return err
		}
		return nil
	}, seedPayloadProcessingStatusOnCreate); err != nil {
		if isNamespaceMissingError(err) {
			return false, true, nil
		}
		return false, false, err
	}
	if err := r.clearTenantConfigAPIKeysRetained(ctx, aitenant); err != nil {
		return false, false, err
	}
	if err := r.markLegacyTenantDeprecated(ctx, aitenant, tenantNamespace); err != nil {
		return false, false, err
	}
	if err := r.cleanupMigratedLegacyTenant(ctx, aitenant, tenantNamespace); err != nil {
		return false, false, err
	}
	if err := r.get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
		return false, false, fmt.Errorf("get MaasTenantConfig %s/%s readiness: %w", config.Namespace, config.Name, err)
	}
	ready := apimeta.FindStatusCondition(config.Status.Conditions, tenantreconcile.ReadyConditionType)
	return ready != nil &&
		ready.Status == metav1.ConditionTrue &&
		ready.ObservedGeneration == config.Generation, false, nil
}

// seedPayloadProcessingStatusOnCreate is the mutateCreate hook for
// ensureTenantConfig: it seeds tenantreconcile.AnnotationPayloadProcessingStatus
// to cleanup-complete only at the moment a MaasTenantConfig is first created,
// so a brand-new tenant's first-ever deploy is never blocked by the payload-
// processing backend swap handshake (see that annotation's doc comment).
// This must never run on the update path (upsertWithCreate's plain mutate
// callback): once a tenant has swapped backends, absent correctly means
// legacy steady / blocked for praxis — re-seeding cleanup-complete on every
// reconcile would incorrectly clear that.
func seedPayloadProcessingStatusOnCreate(obj client.Object) error {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[tenantreconcile.AnnotationPayloadProcessingStatus] = tenantreconcile.PayloadProcessingStatusCleanupComplete
	obj.SetAnnotations(annotations)
	return nil
}

func (r *AITenantReconciler) copyLegacyTenantConfig(ctx context.Context, config *maasv1alpha1.MaasTenantConfig) error {
	var legacy maasv1alpha1.Tenant
	key := client.ObjectKey{Name: maasv1alpha1.TenantInstanceName, Namespace: config.Namespace}
	if err := r.get(ctx, key, &legacy); err != nil {
		return client.IgnoreNotFound(err)
	}
	if config.Spec.APIKeys == nil && legacy.Spec.APIKeys != nil {
		config.Spec.APIKeys = legacy.Spec.APIKeys.DeepCopy()
	}
	if config.Spec.Telemetry == nil && legacy.Spec.Telemetry != nil {
		config.Spec.Telemetry = legacy.Spec.Telemetry.DeepCopy()
	}
	return nil
}

func (r *AITenantReconciler) markLegacyTenantDeprecated(ctx context.Context, aitenant *maasv1alpha1.AITenant, tenantNamespace string) error {
	var legacy maasv1alpha1.Tenant
	key := client.ObjectKey{Name: maasv1alpha1.TenantInstanceName, Namespace: tenantNamespace}
	if err := r.get(ctx, key, &legacy); err != nil {
		return client.IgnoreNotFound(err)
	}
	if hasAITenantOwnerAnnotations(&legacy) && !ownedByAITenant(&legacy, aitenant) {
		return nil
	}
	base := legacy.DeepCopy()
	annotations := legacy.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[legacyDeprecatedByAnnotation] = maasv1alpha1.MaasTenantConfigKind
	annotations[legacyMigratedToAnnotation] = maasv1alpha1.MaasTenantConfigInstanceName
	legacy.SetAnnotations(annotations)
	controllerutil.RemoveFinalizer(&legacy, tenantFinalizer)
	controllerutil.RemoveFinalizer(&legacy, legacyTenantFinalizer)
	if equality.Semantic.DeepEqual(base, &legacy) {
		return nil
	}
	return r.Patch(ctx, &legacy, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *AITenantReconciler) cleanupMigratedLegacyTenant(
	ctx context.Context,
	aitenant *maasv1alpha1.AITenant,
	tenantNamespace string,
) error {
	configKey := client.ObjectKey{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: tenantNamespace,
	}
	var config maasv1alpha1.MaasTenantConfig
	if err := r.get(ctx, configKey, &config); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !isExpectedAITenantManagedConfig(&config, aitenant, tenantNamespace) {
		return nil
	}

	legacyKey := client.ObjectKey{
		Name:      maasv1alpha1.TenantInstanceName,
		Namespace: tenantNamespace,
	}
	var legacy maasv1alpha1.Tenant
	if err := r.get(ctx, legacyKey, &legacy); err != nil {
		return client.IgnoreNotFound(err)
	}
	if hasAITenantOwnerAnnotations(&legacy) && !ownedByAITenant(&legacy, aitenant) {
		return nil
	}
	if legacy.Annotations[legacyDeprecatedByAnnotation] != maasv1alpha1.MaasTenantConfigKind ||
		legacy.Annotations[legacyMigratedToAnnotation] != maasv1alpha1.MaasTenantConfigInstanceName {
		return nil
	}
	if legacy.Spec.APIKeys != nil &&
		!equality.Semantic.DeepEqual(legacy.Spec.APIKeys, config.Spec.APIKeys) {
		return nil
	}
	if legacy.Spec.Telemetry != nil &&
		!equality.Semantic.DeepEqual(legacy.Spec.Telemetry, config.Spec.Telemetry) {
		return nil
	}

	uid := legacy.UID
	resourceVersion := legacy.ResourceVersion
	preconditions := client.Preconditions{}
	if uid != "" {
		preconditions.UID = &uid
	}
	if resourceVersion != "" {
		preconditions.ResourceVersion = &resourceVersion
	}
	if err := r.Delete(ctx, &legacy, preconditions); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete migrated legacy Tenant %s/%s: %w", legacy.Namespace, legacy.Name, err)
	}
	return nil
}

func isExpectedAITenantManagedConfig(
	config *maasv1alpha1.MaasTenantConfig,
	aitenant *maasv1alpha1.AITenant,
	tenantNamespace string,
) bool {
	if config == nil || aitenant == nil || config.Name != maasv1alpha1.MaasTenantConfigInstanceName ||
		config.Namespace != tenantNamespace || !config.DeletionTimestamp.IsZero() ||
		!ownedByAITenant(config, aitenant) {
		return false
	}
	labels := config.GetLabels()
	return labels["app.kubernetes.io/managed-by"] == "maas-controller" &&
		labels[aitenantManagedLabel] == "true" &&
		labels[tenantreconcile.LabelTenantName] == aitenant.Name &&
		labels[tenantreconcile.LabelTenantNamespace] == tenantNamespace
}

func (r *AITenantReconciler) ensureTenantAdminRBAC(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	if err := r.ensureTenantNamespaceRole(ctx, aitenant); err != nil {
		return err
	}
	return r.ensureAITenantObjectRole(ctx, aitenant)
}

func (r *AITenantReconciler) ensureTenantNamespaceRole(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	tenantNamespace := r.tenantNamespaceName(aitenant)
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantAdminRoleName(aitenant),
			Namespace: tenantNamespace,
		},
	}
	return r.upsert(ctx, role, aitenant, func(obj client.Object) error {
		role, ok := obj.(*rbacv1.Role)
		if !ok {
			return fmt.Errorf("expected Role, got %T", obj)
		}
		applyAITenantMetadata(role, aitenant, tenantNamespace)
		role.Rules = []rbacv1.PolicyRule{
			{
				APIGroups: []string{maasv1alpha1.GroupVersion.Group},
				Resources: []string{
					"maasauthpolicies",
					"maassubscriptions",
				},
				Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
			{
				APIGroups:     []string{maasv1alpha1.GroupVersion.Group},
				Resources:     []string{"maastenantconfigs"},
				ResourceNames: []string{maasv1alpha1.MaasTenantConfigInstanceName},
				Verbs:         []string{"get", "update", "patch"},
			},
			{
				APIGroups: []string{maasv1alpha1.GroupVersion.Group},
				Resources: []string{
					"maasmodelrefs",
				},
				Verbs: []string{"get", "list", "watch"},
			},
		}
		return nil
	})
}

func (r *AITenantReconciler) ensureAITenantObjectRole(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	tenantNamespace := r.tenantNamespaceName(aitenant)
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      aitenantAccessRoleName(aitenant),
			Namespace: aitenant.Namespace,
		},
	}
	return r.upsert(ctx, role, aitenant, func(obj client.Object) error {
		role, ok := obj.(*rbacv1.Role)
		if !ok {
			return fmt.Errorf("expected Role, got %T", obj)
		}
		applyAITenantMetadata(role, aitenant, tenantNamespace)
		role.Rules = []rbacv1.PolicyRule{
			{
				APIGroups:     []string{maasv1alpha1.GroupVersion.Group},
				Resources:     []string{"aitenants"},
				ResourceNames: []string{aitenant.Name},
				Verbs:         []string{"get"},
			},
		}
		return nil
	})
}

func (r *AITenantReconciler) reconcileAITenantDelete(ctx context.Context, aitenant *maasv1alpha1.AITenant) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(aitenant, aitenantFinalizer) {
		return ctrl.Result{}, nil
	}

	// Never bypass the security cleanup gate. The timeout may only accelerate
	// best-effort cleanup after API-key invalidation has completed.
	if r.DeletionTimeout > 0 && time.Since(aitenant.DeletionTimestamp.Time) >= r.DeletionTimeout && tenantAPIKeysRevoked(aitenant) {
		return r.forceRemoveAITenantFinalizer(ctx, aitenant)
	}

	tenantNamespace := r.tenantNamespaceName(aitenant)
	statusSnapshot := aitenant.Status.DeepCopy()
	aitenant.Status.TenantNamespace = tenantNamespace
	setAITenantPhase(aitenant, "Terminating", "DeletionInProgress", "AITenant deletion cleanup is in progress")
	if err := r.updateAITenantStatus(ctx, aitenant, statusSnapshot); err != nil {
		return ctrl.Result{}, err
	}

	apiKeysRevoked, err := r.ensureTenantAPIKeysRevoked(ctx, aitenant)
	if err != nil {
		statusSnapshot = aitenant.Status.DeepCopy()
		setAITenantPhase(aitenant, "Terminating", "DeletionBlocked", err.Error())
		if r.Recorder != nil {
			r.Recorder.Eventf(aitenant, nil, corev1.EventTypeWarning, "APIKeyCleanupFailed", "InvalidateAPIKeys",
				"failed to invalidate API keys for tenant %s: %v", aitenant.Name, err)
		}
		if err2 := r.updateAITenantStatus(ctx, aitenant, statusSnapshot); err2 != nil {
			return ctrl.Result{}, err2
		}
		if errors.Is(err, errTenantAPIKeyRevocationJobFailed) {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	if !apiKeysRevoked {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	tenantDeleted, err := r.deleteTenantConfig(ctx, aitenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !tenantDeleted {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	if err := r.deleteMaaSAPIRoute(ctx, aitenant); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.deleteAITenantScopedChildren(ctx, aitenant); err != nil {
		return ctrl.Result{}, err
	}

	// Keep the tenant namespace so user-created objects (Secrets, RoleBindings, etc.)
	// survive. Only strip AITenant ownership metadata so discovery no longer treats
	// it as an active MaaS tenant namespace.
	if err := r.releaseTenantNamespace(ctx, aitenant); err != nil {
		statusSnapshot = aitenant.Status.DeepCopy()
		setAITenantPhase(aitenant, "Terminating", "DeletionBlocked", err.Error())
		if err2 := r.updateAITenantStatus(ctx, aitenant, statusSnapshot); err2 != nil {
			return ctrl.Result{}, err2
		}
		return ctrl.Result{}, err
	}

	if err := r.deleteTenantGatewayAuthPolicy(ctx, aitenant); err != nil {
		return ctrl.Result{}, err
	}

	// Keep the claim until both shared resources are cleaned up, including on retries.
	if err := r.cleanupGatewayLabelsOnDelete(ctx, aitenant); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.deleteGatewayClaim(ctx, aitenant); err != nil {
		return ctrl.Result{}, err
	}

	base := aitenant.DeepCopy()
	controllerutil.RemoveFinalizer(aitenant, aitenantFinalizer)
	if err := r.Patch(ctx, aitenant, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}
	// Keep the completed Job as durable proof of revocation until every other
	// cleanup step and the AITenant finalizer removal have succeeded. Deleting it
	// earlier can cause a later reconciliation to run revocation again after the
	// per-tenant maas-api workload has already been removed.
	if err := r.deleteTenantAPIKeyRevocationJob(ctx, aitenant); err != nil {
		// The AITenant is already unblocked. The Job TTL is a fallback for this
		// narrow failure window, so report the error without making deletion fail.
		oteljson.FromContext(ctx).Error(err, "failed to delete completed API key revocation Job")
	}
	return ctrl.Result{}, nil
}

func (r *AITenantReconciler) forceRemoveAITenantFinalizer(ctx context.Context, aitenant *maasv1alpha1.AITenant) (ctrl.Result, error) {
	if !tenantAPIKeysRevoked(aitenant) {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	log := oteljson.FromContext(ctx)
	msg := fmt.Sprintf("Deletion timeout (%s) reached after API-key invalidation; remaining cleanup is best effort", r.DeletionTimeout)
	log.Info("AITenant deletion timeout reached, forcing finalizer removal",
		"deletionTimestamp", aitenant.DeletionTimestamp.Time,
		"timeout", r.DeletionTimeout)

	statusSnapshot := aitenant.Status.DeepCopy()
	setAITenantPhase(aitenant, "Terminating", "CleanupForced", msg)
	if err := r.updateAITenantStatus(ctx, aitenant, statusSnapshot); err != nil {
		log.Error(err, "failed to update AITenant status during forced finalizer removal, proceeding with finalizer removal")
	}

	if r.Recorder != nil {
		r.Recorder.Eventf(aitenant, nil, corev1.EventTypeWarning, "AITenantCleanupForced", "Cleanup",
			"Deletion timeout (%s) reached for AITenant %s/%s after API-key invalidation; remaining cleanup is best effort",
			r.DeletionTimeout, aitenant.Namespace, aitenant.Name)
	}

	if _, err := r.deleteTenantConfig(ctx, aitenant); err != nil {
		log.Error(err, "best-effort deleteTenantConfig failed during forced finalizer removal")
	}
	if err := r.deleteMaaSAPIRoute(ctx, aitenant); err != nil {
		log.Error(err, "best-effort deleteMaaSAPIRoute failed during forced finalizer removal")
	}
	if err := r.deleteAITenantScopedChildren(ctx, aitenant); err != nil {
		log.Error(err, "best-effort deleteAITenantScopedChildren failed during forced finalizer removal")
	}
	// There is no later pass, so a concurrent write must not end the cleanup.
	// Every step reads its target and the claim again.
	retryOnConflict := func(cleanup func(context.Context, *maasv1alpha1.AITenant) error) error {
		return retry.RetryOnConflict(retry.DefaultBackoff, func() error { return cleanup(ctx, aitenant) })
	}
	if err := retryOnConflict(r.releaseTenantNamespace); err != nil {
		log.Error(err, "best-effort releaseTenantNamespace failed during forced finalizer removal")
	}
	if err := retryOnConflict(r.deleteTenantGatewayAuthPolicy); err != nil {
		log.Error(err, "best-effort deleteTenantGatewayAuthPolicy failed during forced finalizer removal")
	}
	if err := retryOnConflict(r.cleanupGatewayLabelsOnDelete); err != nil {
		log.Error(err, "best-effort cleanupGatewayLabelsOnDelete failed during forced finalizer removal")
	}
	if err := retryOnConflict(r.deleteGatewayClaim); err != nil {
		log.Error(err, "best-effort deleteGatewayClaim failed during forced finalizer removal")
	}

	base := aitenant.DeepCopy()
	controllerutil.RemoveFinalizer(aitenant, aitenantFinalizer)
	if err := r.Patch(ctx, aitenant, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deleteTenantAPIKeyRevocationJob(ctx, aitenant); err != nil {
		log.Error(err, "best-effort deleteTenantAPIKeyRevocationJob failed during forced finalizer removal")
	}
	return ctrl.Result{}, nil
}

// deleteMaaSAPIRoute deletes the route before the claims are released. TenantReconciler does it
// at the end of its own cleanup, which can be stuck, or skipped when MaasTenantConfig is gone
// without it. A finalizer can keep the route on the Gateway after that. The deletion of the
// tenant doesn't wait for it.
func (r *AITenantReconciler) deleteMaaSAPIRoute(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	if aitenant.Namespace != r.aitenantNamespace() {
		// The name of the route doesn't tell a misplaced AITenant from the tenant that owns it.
		return nil
	}
	key := r.maasAPIRouteKey(aitenant.Name)
	route := &gatewayapiv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	if err := r.Delete(ctx, route); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("delete HTTPRoute %s: %w", key, err)
	}
	if err := r.get(ctx, key, route); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("get HTTPRoute %s after its deletion: %w", key, err)
	}
	oteljson.FromContext(ctx).Info("the maas-api HTTPRoute is still on its gateway while the claims of the AITenant are released",
		"httpRoute", key, "finalizers", route.Finalizers)
	return nil
}

func (r *AITenantReconciler) deleteTenantConfig(ctx context.Context, aitenant *maasv1alpha1.AITenant) (bool, error) {
	tenantNamespace := r.tenantNamespaceName(aitenant)

	var tenant maasv1alpha1.MaasTenantConfig
	key := client.ObjectKey{Namespace: tenantNamespace, Name: maasv1alpha1.MaasTenantConfigInstanceName}
	if err := r.get(ctx, key, &tenant); err != nil {
		if isNotFoundError(err) {
			return true, nil
		}
		return false, fmt.Errorf("get MaasTenantConfig %s/%s during AITenant deletion: %w", key.Namespace, key.Name, err)
	}
	if !ownedByAITenant(&tenant, aitenant) {
		return true, nil
	}
	if !tenant.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if !controllerutil.ContainsFinalizer(&tenant, tenantFinalizer) {
		base := tenant.DeepCopy()
		controllerutil.AddFinalizer(&tenant, tenantFinalizer)
		if err := r.Patch(ctx, &tenant, client.MergeFrom(base)); err != nil {
			return false, fmt.Errorf("add cleanup finalizer to MaasTenantConfig %s/%s: %w", key.Namespace, key.Name, err)
		}
		return false, nil
	}
	if err := r.Delete(ctx, &tenant); client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("delete MaasTenantConfig %s/%s: %w", key.Namespace, key.Name, err)
	}
	return false, nil
}

func (r *AITenantReconciler) deleteAITenantScopedChildren(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	tenantNamespace := r.tenantNamespaceName(aitenant)
	if err := r.deleteOwned(ctx, aitenant, &rbacv1.RoleBinding{}, client.ObjectKey{Namespace: tenantNamespace, Name: tenantAdminRoleName(aitenant)}); err != nil {
		return err
	}
	if err := r.deleteOwned(ctx, aitenant, &rbacv1.Role{}, client.ObjectKey{Namespace: tenantNamespace, Name: tenantAdminRoleName(aitenant)}); err != nil {
		return err
	}
	if err := r.deleteOwned(ctx, aitenant, &rbacv1.RoleBinding{}, client.ObjectKey{Namespace: aitenant.Namespace, Name: aitenantAccessRoleName(aitenant)}); err != nil {
		return err
	}
	if err := r.deleteOwned(ctx, aitenant, &rbacv1.Role{}, client.ObjectKey{Namespace: aitenant.Namespace, Name: aitenantAccessRoleName(aitenant)}); err != nil {
		return err
	}
	return nil
}

// releaseTenantNamespace clears AITenant ownership labels/annotations and the
// tenant Gateway's namespace-selector labels from the tenant namespace without
// deleting it. User-created content in the namespace is preserved. If the
// namespace is missing, already terminating, or not owned by this AITenant,
// release is a no-op.
func (r *AITenantReconciler) releaseTenantNamespace(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	var ns corev1.Namespace
	key := client.ObjectKey{Name: r.tenantNamespaceName(aitenant)}
	if err := r.get(ctx, key, &ns); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("get tenant namespace %q during AITenant deletion: %w", key.Name, err)
	}
	if !ownedByAITenant(&ns, aitenant) {
		return nil
	}
	if !ns.DeletionTimestamp.IsZero() {
		// Namespace is already terminating (e.g. admin-deleted). Do not block
		// AITenant cleanup on namespace finalizers.
		return nil
	}

	base := ns.DeepCopy()
	removeAITenantMetadata(&ns, aitenant, key.Name)
	labels := ns.GetLabels()
	removeMapValueIfEqual(&labels, "opendatahub.io/generated-namespace", "true")
	ns.SetLabels(labels)
	if key.Name == r.AppNamespace {
		// Selector keys can overlap tenant metadata. Only cleanupGatewayLabelsOnDelete
		// can release them on the shared namespace, after checking the claim.
		ownership, err := parseOwnershipAnnotation(ns.Annotations[gatewayLabelsAnnotation])
		if err != nil {
			oteljson.FromContext(ctx).Error(err, "cannot identify shared gateway labels, preserving namespace labels")
			ns.Labels = base.Labels
		}
		for label := range ownership {
			if value, ok := base.Labels[label]; ok {
				setMapValue(&ns.Labels, label, value)
			}
		}
	} else if _, err := releaseGatewayLabelsExcept(&ns, ""); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to release gateway labels from tenant namespace, skipping",
			"namespace", key.Name)
	}
	if equality.Semantic.DeepEqual(base, &ns) {
		return nil
	}
	if err := r.Patch(ctx, &ns, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("release tenant namespace %q during AITenant deletion: %w", key.Name, err)
	}
	return nil
}

// deleteTenantGatewayAuthPolicy covers the Gateways in spec and status. They
// differ when the spec changed shortly before the deletion, and other deleted
// tenants leave both to this one.
func (r *AITenantReconciler) deleteTenantGatewayAuthPolicy(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	current, previous := r.gatewayRefFor(aitenant), aitenant.Status.GatewayRef
	err := r.deleteGatewayAuthPolicy(ctx, aitenant, current)
	if previous != current {
		err = errors.Join(err, r.deleteGatewayAuthPolicy(ctx, aitenant, previous))
	}
	return err
}

func (r *AITenantReconciler) deleteGatewayAuthPolicy(ctx context.Context, aitenant *maasv1alpha1.AITenant, gatewayRef maasv1alpha1.TenantGatewayRef) error {
	if gatewayRef.Name == "" || gatewayRef.Namespace == "" {
		return nil
	}

	authPolicyName := fmt.Sprintf("%s-maas-auth", gatewayRef.Name)
	defaultGateway := gatewayRef.Namespace == r.GatewayNamespace && r.isDefaultGateway(gatewayRef.Name)
	if defaultGateway {
		authPolicyName = maasGatewayAuthPolicyName
	}

	authPolicy := &unstructured.Unstructured{}
	authPolicy.SetGroupVersionKind(tenantreconcile.GVKAuthPolicy)
	authPolicy.SetName(authPolicyName)
	authPolicy.SetNamespace(gatewayRef.Namespace)

	if err := r.get(ctx, client.ObjectKeyFromObject(authPolicy), authPolicy); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("get tenant gateway AuthPolicy %s/%s during AITenant deletion: %w", authPolicy.GetNamespace(), authPolicy.GetName(), err)
	}
	if !isManaged(authPolicy) {
		return nil
	}
	target, _, _ := unstructured.NestedMap(authPolicy.Object, "spec", "targetRef")
	if target["group"] != gatewayapiv1.GroupVersion.Group || target["kind"] != "Gateway" || target["name"] != gatewayRef.Name {
		return nil
	}
	resource := "AuthPolicy " + authPolicyName
	ok, err := r.canCleanUpGateway(ctx, aitenant, gatewayRef, resource)
	if ok && defaultGateway && aitenant.Name != tenantreconcile.DefaultAITenantName {
		// The default tenant uses this policy even while another tenant holds the claim.
		ok, err = r.isLastTenantOnGateway(ctx, aitenant, gatewayRef, resource)
	}
	if err != nil || !ok {
		return err
	}
	version := authPolicy.GetResourceVersion()
	if err := r.Delete(ctx, authPolicy, client.Preconditions{ResourceVersion: &version}); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("delete tenant gateway AuthPolicy %s/%s: %w", authPolicy.GetNamespace(), authPolicy.GetName(), err)
	}
	oteljson.FromContext(ctx).Info("deleted the AuthPolicy of the gateway",
		"authPolicy", authPolicyName, "gateway", gatewayRef.Name, "gatewayNamespace", gatewayRef.Namespace)
	return nil
}

func (r *AITenantReconciler) ensureTenantAPIKeysRevoked(ctx context.Context, aitenant *maasv1alpha1.AITenant) (bool, error) {
	if tenantAPIKeysRevoked(aitenant) {
		return true, nil
	}
	if aitenant.Annotations[retainAPIKeysOnDeleteAnnotation] == "true" {
		return r.retainTenantAPIKeys(ctx, aitenant)
	}
	if strings.TrimSpace(r.AppNamespace) == "" {
		return false, errors.New("app namespace is required to revoke tenant API keys")
	}

	job := tenantAPIKeyRevocationJob(aitenant, r.AppNamespace)
	var existing batcv1.Job
	if err := r.get(ctx, client.ObjectKeyFromObject(job), &existing); err != nil {
		if !isNotFoundError(err) {
			return false, fmt.Errorf("get API key revocation Job %s/%s: %w", job.Namespace, job.Name, err)
		}
		operandsReady, err := r.prepareRevocationOperands(ctx, aitenant)
		if err != nil {
			return false, err
		}
		if tenantAPIKeysRevoked(aitenant) {
			return true, nil
		}
		if !operandsReady {
			return false, nil
		}
		if err := createAPIKeyRevocationJob(ctx, r.Client, job, r.IsXKS); err != nil {
			if !isAlreadyExistsError(err) {
				return false, fmt.Errorf("create API key revocation Job %s/%s: %w", job.Namespace, job.Name, err)
			}
		}
		return false, nil
	}
	if !tenantAPIKeyRevocationJobMatchesAITenant(&existing, aitenant) {
		if err := r.Delete(ctx, &existing, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("delete stale API key revocation Job %s/%s: %w", existing.Namespace, existing.Name, err)
		}
		return false, nil
	}

	if jobComplete(&existing) {
		if err := r.markTenantAPIKeysRevoked(ctx, aitenant); err != nil {
			return false, err
		}
		return true, nil
	}
	if jobFailed(&existing) {
		if err := r.Delete(ctx, &existing, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("delete failed API key revocation Job %s/%s: %w", existing.Namespace, existing.Name, err)
		}
		return false, fmt.Errorf("%w: %s/%s", errTenantAPIKeyRevocationJobFailed, existing.Namespace, existing.Name)
	}
	return false, nil
}

func (r *AITenantReconciler) deleteTenantAPIKeyRevocationJob(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	job := tenantAPIKeyRevocationJob(aitenant, r.AppNamespace)
	var existing batcv1.Job
	if err := r.get(ctx, client.ObjectKeyFromObject(job), &existing); err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("get completed API key revocation Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	if err := r.Delete(ctx, &existing, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete completed API key revocation Job %s/%s: %w", existing.Namespace, existing.Name, err)
	}
	return nil
}

func (r *AITenantReconciler) markTenantAPIKeysRevoked(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	statusSnapshot := aitenant.Status.DeepCopy()
	apimeta.SetStatusCondition(&aitenant.Status.Conditions, metav1.Condition{
		Type:               aitenantAPIKeysRevokedCondition,
		Status:             metav1.ConditionTrue,
		Reason:             aitenantAPIKeysRevokedReasonJobCompleted,
		Message:            "Tenant API keys were revoked",
		ObservedGeneration: aitenant.Generation,
		LastTransitionTime: metav1.Now(),
	})
	if err := r.updateAITenantStatus(ctx, aitenant, statusSnapshot); err != nil {
		return fmt.Errorf("mark tenant API keys revoked on AITenant %s/%s: %w", aitenant.Namespace, aitenant.Name, err)
	}
	return nil
}

func tenantAPIKeysRevoked(aitenant *maasv1alpha1.AITenant) bool {
	if aitenant.Annotations != nil && aitenant.Annotations[aitenantAPIKeysRevokedAnnotation] == "true" {
		return true
	}
	condition := apimeta.FindStatusCondition(aitenant.Status.Conditions, aitenantAPIKeysRevokedCondition)
	return condition != nil && condition.Status == metav1.ConditionTrue
}

func tenantAPIKeyRevocationJobMatchesAITenant(job *batcv1.Job, aitenant *maasv1alpha1.AITenant) bool {
	return apiKeyRevocationJobMatchesUID(job, string(aitenant.UID))
}

func apiKeyRevocationJobMatchesUID(job *batcv1.Job, uid string) bool {
	return job.Annotations != nil && job.Annotations[aitenantUIDAnnotation] == uid
}

func tenantAPIKeyRevocationJob(aitenant *maasv1alpha1.AITenant, namespace string) *batcv1.Job {
	tenantID := aitenant.Name
	if tenantID == tenantreconcile.DefaultAITenantName {
		tenantID = ""
	}
	return apiKeyRevocationJob(
		aitenantAPIKeyRevocationJobName(aitenant.Name),
		aitenant.Name, aitenant.Namespace, string(aitenant.UID),
		aitenant.Name, "", tenantID, namespace,
	)
}

func createAPIKeyRevocationJob(ctx context.Context, c client.Client, job *batcv1.Job, isXKS bool) error {
	if isXKS {
		// UBI minimal defaults to root. Match the xKS key cleanup CronJob
		// and leave OpenShift free to assign a UID from the namespace range.
		job.Spec.Template.Spec.SecurityContext.RunAsUser = ptr.To(int64(1001))
	}
	return c.Create(ctx, job)
}

func apiKeyRevocationJob(jobName, ownerName, ownerNamespace, ownerUID, tenantName, subscription, tenantID, namespace string) *batcv1.Job {
	serviceName := tenantreconcile.MaaSAPIServiceName(tenantID)
	image := tenantreconcile.DefaultMaaSAPIKeyCleanupImage
	if related := os.Getenv("RELATED_IMAGE_UBI_MINIMAL_IMAGE"); related != "" {
		image = related
	}
	backoffLimit := int32(2)
	activeDeadlineSeconds := int64(120)
	ttlSecondsAfterFinished := aitenantAPIKeyCleanupTTLSeconds
	serviceHost := fmt.Sprintf("%s.%s.svc", serviceName, namespace)
	endpoint := fmt.Sprintf("https://%s/internal/v1/tenants/%s/api-keys", net.JoinHostPort(serviceHost, "8443"), tenantName)
	if subscription != "" {
		endpoint = fmt.Sprintf("https://%s/internal/v1/tenants/%s/subscriptions/%s/api-keys",
			net.JoinHostPort(serviceHost, "8443"), tenantName, url.PathEscape(subscription))
	}
	cleanupCommand := fmt.Sprintf(
		"if [ -s %s ]; then CA_BUNDLE=%s; elif [ -s %s ]; then CA_BUNDLE=%s; else echo 'no MaaS API CA bundle found' >&2; exit 1; fi "+
			"&& TOKEN=\"$(cat /var/run/secrets/kubernetes.io/serviceaccount/token)\" "+
			"&& exec curl --fail --silent --show-error --max-time 30 "+
			"--cacert \"${CA_BUNDLE}\" -H \"Authorization: Bearer ${TOKEN}\" -X DELETE %s",
		aitenantAPIKeyCleanupOpenShiftCAPath, aitenantAPIKeyCleanupOpenShiftCAPath,
		aitenantAPIKeyCleanupXKSCAPath, aitenantAPIKeyCleanupXKSCAPath, endpoint)

	return &batcv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: namespace,
			Labels: map[string]string{
				"app":                           "maas-api-cleanup",
				"app.kubernetes.io/component":   "api",
				"app.kubernetes.io/managed-by":  "maas-controller",
				"app.kubernetes.io/name":        "maas-api",
				"app.kubernetes.io/part-of":     "models-as-a-service",
				tenantreconcile.LabelTenantName: tenantName,
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      ownerName,
				aitenantNamespaceAnnotation: ownerNamespace,
				aitenantUIDAnnotation:       ownerUID,
				"maas.opendatahub.io/cleanup-scope": func() string {
					if subscription == "" {
						return "tenant"
					}
					return "subscription"
				}(),
			},
		},
		Spec: batcv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			ActiveDeadlineSeconds:   &activeDeadlineSeconds,
			TTLSecondsAfterFinished: &ttlSecondsAfterFinished,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":                         "maas-api-cleanup",
						"app.kubernetes.io/component": "api",
						"app.kubernetes.io/name":      "maas-api",
						"app.kubernetes.io/part-of":   "models-as-a-service",
					},
				},
				Spec: corev1.PodSpec{
					ServiceAccountName:           aitenantAPIKeyCleanupServiceAccountName,
					AutomountServiceAccountToken: boolPtr(true),
					RestartPolicy:                corev1.RestartPolicyOnFailure,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: boolPtr(true),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "maas-api-openshift-ca",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: aitenantAPIKeyCleanupOpenShiftCABundleName,
									},
									Optional: boolPtr(true),
									Items: []corev1.KeyToPath{
										{Key: "service-ca.crt", Path: "service-ca.crt"},
									},
								},
							},
						},
						{
							Name: "maas-api-xks-ca",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: aitenantAPIKeyCleanupXKSCABundleName,
									Optional:   boolPtr(true),
									Items: []corev1.KeyToPath{
										{Key: "tls.crt", Path: "service-ca.crt"},
									},
								},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name:    "revoke-keys",
							Image:   image,
							Command: []string{"/bin/sh", "-c"},
							Args: []string{
								cleanupCommand,
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "maas-api-openshift-ca",
									MountPath: "/etc/pki/maas-api/openshift",
									ReadOnly:  true,
								},
								{
									Name:      "maas-api-xks-ca",
									MountPath: "/etc/pki/maas-api/xks",
									ReadOnly:  true,
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: resourceQuantity("16Mi"),
									corev1.ResourceCPU:    resourceQuantity("10m"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory: resourceQuantity("32Mi"),
									corev1.ResourceCPU:    resourceQuantity("50m"),
								},
							},
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: boolPtr(false),
								ReadOnlyRootFilesystem:   boolPtr(true),
								RunAsNonRoot:             boolPtr(true),
								Capabilities: &corev1.Capabilities{
									Drop: []corev1.Capability{"ALL"},
								},
								SeccompProfile: &corev1.SeccompProfile{
									Type: corev1.SeccompProfileTypeRuntimeDefault,
								},
							},
						},
					},
				},
			},
		},
	}
}

func aitenantAPIKeyRevocationJobName(aitenantName string) string {
	// Job-created pod names append "-<suffix>", so keep the Job name below the
	// label limit rather than merely fitting the Job object's own name.
	const maxJobNameForGeneratedPods = validation.DNS1123LabelMaxLength - 6
	return tenantreconcile.BoundedName("maas-api-revoke-keys-", aitenantName, "", maxJobNameForGeneratedPods)
}

func jobComplete(job *batcv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batcv1.JobComplete && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func jobFailed(job *batcv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == batcv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func boolPtr(v bool) *bool {
	return &v
}

func resourceQuantity(value string) resource.Quantity {
	return resource.MustParse(value)
}

func (r *AITenantReconciler) deleteOwned(ctx context.Context, aitenant *maasv1alpha1.AITenant, obj client.Object, key client.ObjectKey) error {
	if key.Name == "" {
		return nil
	}
	if err := r.get(ctx, key, obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !ownedByAITenant(obj, aitenant) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, obj))
}

func (r *AITenantReconciler) get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	if r.APIReader != nil {
		return r.APIReader.Get(ctx, key, obj)
	}
	return r.Get(ctx, key, obj)
}

func (r *AITenantReconciler) upsert(ctx context.Context, obj client.Object, aitenant *maasv1alpha1.AITenant, mutate func(client.Object) error) error {
	return r.upsertWithCreate(ctx, obj, aitenant, mutate, nil)
}

func (r *AITenantReconciler) upsertWithCreate(ctx context.Context, obj client.Object, aitenant *maasv1alpha1.AITenant, mutate, mutateCreate func(client.Object) error) error {
	key := client.ObjectKeyFromObject(obj)
	current, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("expected client.Object copy, got %T", obj.DeepCopyObject())
	}
	err := r.get(ctx, key, current)
	if err != nil {
		if !isNotFoundError(err) {
			return fmt.Errorf("get %s %s/%s: %w", objectKind(obj), key.Namespace, key.Name, err)
		}
		if err := mutate(obj); err != nil {
			return err
		}
		if mutateCreate != nil {
			if err := mutateCreate(obj); err != nil {
				return err
			}
		}
		if createErr := r.Create(ctx, obj); createErr != nil {
			if !isAlreadyExistsError(createErr) {
				return fmt.Errorf("create %s %s/%s: %w", objectKind(obj), key.Namespace, key.Name, createErr)
			}
			if err := r.get(ctx, key, current); err != nil {
				return fmt.Errorf("get %s %s/%s after create conflict: %w", objectKind(obj), key.Namespace, key.Name, err)
			}
		} else {
			return nil
		}
	}
	if hasAITenantOwnerAnnotations(current) && !ownedByAITenant(current, aitenant) {
		return fmt.Errorf("%s %s/%s is managed by another AITenant", objectKind(obj), key.Namespace, key.Name)
	}
	base, ok := current.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("expected client.Object copy, got %T", current.DeepCopyObject())
	}
	if err := mutate(current); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(base, current) {
		return nil
	}
	if err := r.Patch(ctx, current, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch %s %s/%s: %w", objectKind(obj), key.Namespace, key.Name, err)
	}
	return nil
}

func gatewayClaimName(ref maasv1alpha1.TenantGatewayRef) string {
	return tenantreconcile.GatewayClaimName(ref)
}

func isClaimOwnedByAITenant(claim *corev1.ConfigMap, tenant *maasv1alpha1.AITenant) bool {
	return tenantreconcile.GatewayClaimOwnedBy(claim, tenant)
}

// canCleanUpGateway reports whether the deleted tenant may remove a resource that
// belongs to the holder of the Gateway, and logs what it keeps. Status records the
// requested Gateway even when the claim failed. Check the live claim after reading
// the target so a handoff cannot authorize a write against a newer owner's version
// of the target.
//
// The claim is already gone when the AITenant is deleted in the foreground or
// together with its namespace: the garbage collector does not wait for the
// AITenant finalizer. Then the last tenant that names the Gateway cleans up.
// Until then the resource stays for the tenant that takes over the Gateway.
func (r *AITenantReconciler) canCleanUpGateway(ctx context.Context, aitenant *maasv1alpha1.AITenant, ref maasv1alpha1.TenantGatewayRef, resource string) (bool, error) {
	key := client.ObjectKey{Namespace: r.aitenantNamespace(), Name: gatewayClaimName(ref)}
	var claim corev1.ConfigMap
	err := r.get(ctx, key, &claim)
	if err == nil {
		owned := claimsGateway(&claim, aitenant, ref)
		if !owned {
			oteljson.FromContext(ctx).Info("keeping a resource of a gateway that this AITenant does not hold",
				"resource", resource, "gateway", ref.Name, "gatewayNamespace", ref.Namespace,
				"claim", key.Name, "claimedBy", claim.Annotations[aitenantNameAnnotation])
		}
		return owned, nil
	}
	if !isNotFoundError(err) {
		return false, fmt.Errorf("get gateway claim %s during AITenant deletion: %w", key, err)
	}
	return r.isLastTenantOnGateway(ctx, aitenant, ref, resource)
}

func claimsGateway(claim *corev1.ConfigMap, aitenant *maasv1alpha1.AITenant, ref maasv1alpha1.TenantGatewayRef) bool {
	if !isClaimOwnedByAITenant(claim, aitenant) {
		return false
	}
	// Keep the annotation-only fallback for legacy claims, never for a
	// controller-owned claim with missing Gateway data.
	if len(claim.Data) == 0 {
		return metav1.GetControllerOf(claim) == nil && claim.Labels["maas.opendatahub.io/gateway-claim"] == "true"
	}
	return claim.Data["gatewayName"] == ref.Name && claim.Data["gatewayNamespace"] == ref.Namespace
}

// isLastTenantOnGateway reports whether no other AITenant names the Gateway in its
// spec or status, and logs what it keeps for one that does. A cached list could
// miss one. Deleted tenants count until their own cleanup is done, so the last of
// them finds no other.
func (r *AITenantReconciler) isLastTenantOnGateway(ctx context.Context, aitenant *maasv1alpha1.AITenant, ref maasv1alpha1.TenantGatewayRef, resource string) (bool, error) {
	var tenants maasv1alpha1.AITenantList
	if err := cmp.Or[client.Reader](r.APIReader, r.Client).List(ctx, &tenants, client.InNamespace(r.aitenantNamespace())); err != nil {
		return false, fmt.Errorf("list AITenants on gateway %s/%s during AITenant deletion: %w", ref.Namespace, ref.Name, err)
	}
	for i := range tenants.Items {
		other := &tenants.Items[i]
		if other.Name == aitenant.Name && other.UID == aitenant.UID {
			continue
		}
		if !other.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(other, aitenantFinalizer) {
			continue
		}
		if r.gatewayRefFor(other) == ref || other.Status.GatewayRef == ref {
			oteljson.FromContext(ctx).Info("keeping a resource of a gateway that another AITenant names",
				"resource", resource, "gateway", ref.Name, "gatewayNamespace", ref.Namespace, "otherTenant", other.Name)
			return false, nil
		}
	}
	return true, nil
}

// ensureGatewayClaim reports ownership separately from the outcome of cleanup.
// A failed release does not undo a successful claim on the requested Gateway.
func (r *AITenantReconciler) ensureGatewayClaim(ctx context.Context, tenant *maasv1alpha1.AITenant, ref maasv1alpha1.TenantGatewayRef) error {
	holder, err := r.acquireGatewayClaim(ctx, tenant, ref)
	switch {
	case holder == "":
		setGatewayClaimed(tenant, metav1.ConditionUnknown, string(maasv1alpha1.ReasonGetFailed),
			fmt.Sprintf("cannot verify the holder of the claim on gateway %s/%s", ref.Namespace, ref.Name))
	case holder != tenant.Name:
		message := fmt.Sprintf("gateway %s/%s is already claimed by AITenant %s/%s", ref.Namespace, ref.Name, tenant.Namespace, holder)
		if r.waitsForRouteOf(ctx, client.ObjectKey{Namespace: tenant.Namespace, Name: holder}, ref) {
			message += fmt.Sprintf(" and becomes free once HTTPRoute %s has left it", r.maasAPIRouteKey(holder))
			err = errors.New(message)
		}
		setGatewayClaimed(tenant, metav1.ConditionFalse, reasonClaimedByAnotherTenant, message)
	default:
		setGatewayClaimed(tenant, metav1.ConditionTrue, "Claimed", "this AITenant holds the claim on the gateway in status.gatewayRef")
	}
	if err != nil {
		return err
	}
	return r.cleanupStaleClaims(ctx, tenant, ref)
}

// gatewayClaimHolder returns a name only if the record identifies a tenant in
// the claim namespace. Reporting ownership must not change adoption or deletion.
func gatewayClaimHolder(claim *corev1.ConfigMap, tenant *maasv1alpha1.AITenant, ref maasv1alpha1.TenantGatewayRef) string {
	if claim.Namespace != tenant.Namespace || claim.Data["gatewayNamespace"] != ref.Namespace || claim.Data["gatewayName"] != ref.Name {
		return ""
	}
	name := claim.Annotations[aitenantNameAnnotation]
	namespace := claim.Annotations[aitenantNamespaceAnnotation]
	if owner := metav1.GetControllerOf(claim); owner != nil {
		gv, err := schema.ParseGroupVersion(owner.APIVersion)
		if err != nil || gv.Group != maasv1alpha1.GroupVersion.Group || len(validation.IsDNS1035Label(gv.Version)) != 0 ||
			owner.Kind != maasv1alpha1.AITenantKind || owner.UID == "" {
			return ""
		}
		// A recreated tenant has the same name but a different UID. The
		// converse is also inconsistent, as is a conflicting annotation.
		if (owner.Name == tenant.Name) != (owner.UID == tenant.UID) ||
			(name != "" && name != owner.Name) || (namespace != "" && namespace != claim.Namespace) {
			return ""
		}
		name = owner.Name
	} else if len(claim.OwnerReferences) != 0 || namespace != claim.Namespace {
		// Legacy claims identify their holder by annotations alone.
		return ""
	}
	// Match the AITenant CRD, including the limit for per-tenant resource names.
	if len(name) > 41 || len(validation.IsDNS1123Label(name)) != 0 {
		return ""
	}
	return name
}

// acquireGatewayClaim returns the verified holder's name, if known, and the
// original reconciliation error used by Ready. Create is atomic even when
// concurrent admissions both passed the webhook's uniqueness check.
func (r *AITenantReconciler) acquireGatewayClaim(ctx context.Context, aitenant *maasv1alpha1.AITenant, gatewayRef maasv1alpha1.TenantGatewayRef) (string, error) {
	if gatewayRef.Namespace == "" || gatewayRef.Name == "" {
		return "", fmt.Errorf("gateway reference must have both namespace and name set (got namespace=%q, name=%q)", gatewayRef.Namespace, gatewayRef.Name)
	}
	claimName := gatewayClaimName(gatewayRef)
	claimNamespace := r.aitenantNamespace()

	claim := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: claimNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":      "maas-controller",
				"maas.opendatahub.io/gateway-claim": "true",
				aitenantManagedLabel:                "true",
			},
			Annotations: map[string]string{
				aitenantNameAnnotation:      aitenant.Name,
				aitenantNamespaceAnnotation: aitenant.Namespace,
			},
		},
		Data: map[string]string{
			"gatewayNamespace": gatewayRef.Namespace,
			"gatewayName":      gatewayRef.Name,
		},
	}

	// Set controller owner reference so K8s garbage collection removes the
	// claim if the finalizer is skipped. This works because the AITenant and
	// the claim ConfigMap live in the same namespace (AITenantNamespace).
	if err := controllerutil.SetControllerReference(aitenant, claim, r.Scheme); err != nil {
		return "", fmt.Errorf("set owner reference on gateway claim %s/%s: %w", claimNamespace, claimName, err)
	}

	if err := r.Create(ctx, claim); err != nil {
		if !isAlreadyExistsError(err) {
			return "", fmt.Errorf("create gateway claim %s/%s: %w", claimNamespace, claimName, err)
		}
		// ConfigMap already exists -- check if it belongs to this AITenant.
		var existing corev1.ConfigMap
		if err := r.get(ctx, client.ObjectKey{Namespace: claimNamespace, Name: claimName}, &existing); err != nil {
			return "", fmt.Errorf("get existing gateway claim %s/%s: %w", claimNamespace, claimName, err)
		}
		if !existing.DeletionTimestamp.IsZero() {
			return "", fmt.Errorf("gateway claim %s/%s is being released", claimNamespace, claimName)
		}
		if isClaimOwnedByAITenant(&existing, aitenant) {
			// Validate that the existing claim's Data matches the current gateway reference.
			// This prevents silent drift if a hash collision occurs or the tenant retargets
			// to a different gateway that happens to produce the same claim name.
			if existing.Data["gatewayNamespace"] != gatewayRef.Namespace ||
				existing.Data["gatewayName"] != gatewayRef.Name {
				return "", fmt.Errorf(
					"claim %s/%s already exists for gateway %s/%s but tenant %s/%s needs %s/%s; "+
						"this indicates a hash collision or stale claim",
					claimNamespace, claimName,
					existing.Data["gatewayNamespace"], existing.Data["gatewayName"],
					aitenant.Namespace, aitenant.Name,
					gatewayRef.Namespace, gatewayRef.Name,
				)
			}
			prevRefs := make([]metav1.OwnerReference, len(existing.OwnerReferences))
			copy(prevRefs, existing.OwnerReferences)
			if err := controllerutil.SetControllerReference(aitenant, &existing, r.Scheme); err != nil {
				return "", fmt.Errorf("set owner reference on existing gateway claim %s/%s: %w", claimNamespace, claimName, err)
			}
			if !equality.Semantic.DeepEqual(prevRefs, existing.OwnerReferences) {
				if err := r.Update(ctx, &existing); err != nil {
					return "", fmt.Errorf("update owner reference on gateway claim %s/%s: %w", claimNamespace, claimName, err)
				}
			}
			return gatewayClaimHolder(&existing, aitenant, gatewayRef), nil
		}
		ownerName := existing.Annotations[aitenantNameAnnotation]
		ownerNamespace := existing.Annotations[aitenantNamespaceAnnotation]
		for _, ref := range existing.GetOwnerReferences() {
			if ref.Controller != nil && *ref.Controller && ref.Kind == "AITenant" {
				ownerName = ref.Name
				break
			}
		}
		return gatewayClaimHolder(&existing, aitenant, gatewayRef), fmt.Errorf(
			"gateway %s/%s is already claimed by AITenant %s/%s; "+
				"each AITenant requires a dedicated Gateway for isolation",
			gatewayRef.Namespace, gatewayRef.Name,
			ownerNamespace, ownerName,
		)
	}

	return gatewayClaimHolder(claim, aitenant, gatewayRef), nil
}

// deleteGatewayClaim removes all gateway claim ConfigMaps owned by the given AITenant.
// It deletes both the current claim and any stale claims left from prior gateway references.
func (r *AITenantReconciler) deleteGatewayClaim(ctx context.Context, aitenant *maasv1alpha1.AITenant) error {
	claimNamespace := r.aitenantNamespace()
	var claimList corev1.ConfigMapList
	if err := r.List(ctx, &claimList,
		client.InNamespace(claimNamespace),
		client.MatchingLabels{"maas.opendatahub.io/gateway-claim": "true"},
	); err != nil {
		return fmt.Errorf("list gateway claims in %s: %w", claimNamespace, err)
	}
	for i := range claimList.Items {
		cm := &claimList.Items[i]
		if !isClaimOwnedByAITenant(cm, aitenant) {
			continue
		}
		if err := r.Delete(ctx, cm, client.Preconditions{UID: &cm.UID, ResourceVersion: &cm.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete gateway claim %s/%s: %w", claimNamespace, cm.Name, err)
		}
	}
	return nil
}

// waitsForRouteOf reports whether the holder of the claim has asked for another Gateway while
// its maas-api route is still on this one. It only explains why the claim is still there, so
// a failed read is logged.
func (r *AITenantReconciler) waitsForRouteOf(ctx context.Context, holder client.ObjectKey, ref maasv1alpha1.TenantGatewayRef) bool {
	var aitenant maasv1alpha1.AITenant
	if err := r.get(ctx, holder, &aitenant); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to read the holder of a gateway claim", "holder", holder, "gateway", ref.Name)
		return false
	}
	if r.gatewayRefFor(&aitenant) == ref {
		return false
	}
	attached, err := r.maasAPIRouteOn(ctx, holder.Name, ref)
	if err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to read the maas-api route of the holder of a gateway claim", "holder", holder, "gateway", ref.Name)
	}
	return attached
}

func (r *AITenantReconciler) maasAPIRouteKey(aitenantName string) client.ObjectKey {
	return client.ObjectKey{Namespace: r.AppNamespace, Name: tenantreconcile.MaaSAPIRouteName(maasAPITenantID(aitenantName))}
}

// maasAPIRouteOn reads the live route, because a claim released too early can't be taken back.
func (r *AITenantReconciler) maasAPIRouteOn(ctx context.Context, aitenantName string, ref maasv1alpha1.TenantGatewayRef) (bool, error) {
	route := r.maasAPIRouteKey(aitenantName)
	err := validateHTTPRouteReferencesGateway(ctx, cmp.Or[client.Reader](r.APIReader, r.Client), route.Name, route.Namespace, ref)
	if errors.Is(err, ErrHTTPRouteNotOnTenantGateway) || apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// claimedGateway returns false for a record that does not name the Gateway it is about.
func claimedGateway(claim *corev1.ConfigMap) (maasv1alpha1.TenantGatewayRef, bool) {
	ref := maasv1alpha1.TenantGatewayRef{Namespace: claim.Data["gatewayNamespace"], Name: claim.Data["gatewayName"]}
	return ref, ref.Namespace != "" && ref.Name != "" && claim.Name == gatewayClaimName(ref)
}

// cleanupStaleClaims removes gateway claim ConfigMaps left over from a previous
// gateway reference. When an AITenant retargets to a different gateway, the old
// claim must be removed so the gateway becomes available for other tenants.
// It stays while the tenant's maas-api route is attached there: TenantReconciler
// moves the route later, or not at all while the tenant is blocked or Unmanaged.
func (r *AITenantReconciler) cleanupStaleClaims(ctx context.Context, aitenant *maasv1alpha1.AITenant, currentRef maasv1alpha1.TenantGatewayRef) error {
	claimNamespace := r.aitenantNamespace()
	var claimList corev1.ConfigMapList
	if err := r.List(ctx, &claimList,
		client.InNamespace(claimNamespace),
		client.MatchingLabels{"maas.opendatahub.io/gateway-claim": "true"},
	); err != nil {
		return fmt.Errorf("list gateway claims in %s: %w", claimNamespace, err)
	}
	currentClaimName := gatewayClaimName(currentRef)
	var kept []string
	for i := range claimList.Items {
		cm := &claimList.Items[i]
		if cm.Name == currentClaimName {
			continue // Skip the current (valid) claim.
		}
		if !isClaimOwnedByAITenant(cm, aitenant) {
			continue // Belongs to a different AITenant.
		}
		if ref, ok := claimedGateway(cm); ok {
			attached, err := r.maasAPIRouteOn(ctx, aitenant.Name, ref)
			if err != nil {
				return fmt.Errorf("check whether gateway claim %s/%s can be released: %w", claimNamespace, cm.Name, err)
			}
			if attached {
				kept = append(kept, ref.Namespace+"/"+ref.Name)
				continue
			}
		}
		if err := r.Delete(ctx, cm, client.Preconditions{UID: &cm.UID, ResourceVersion: &cm.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete stale gateway claim %s/%s: %w", claimNamespace, cm.Name, err)
		}
	}
	if len(kept) > 0 {
		slices.Sort(kept) // The cache lists claims in no fixed order.
		setGatewayClaimed(aitenant, metav1.ConditionTrue, "Claimed", fmt.Sprintf(
			"this AITenant holds the claim on the gateway in status.gatewayRef, and keeps gateway %s until HTTPRoute %s has left it",
			strings.Join(kept, " and "), r.maasAPIRouteKey(aitenant.Name)))
	}
	return nil
}

func setAITenantPhase(aitenant *maasv1alpha1.AITenant, phase, reason, message string) {
	aitenant.Status.Phase = phase
	status := metav1.ConditionFalse
	if phase == "Active" {
		status = metav1.ConditionTrue
	}
	apimeta.SetStatusCondition(&aitenant.Status.Conditions, metav1.Condition{
		Type:               maasv1alpha1.AITenantConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: aitenant.Generation,
		LastTransitionTime: metav1.Now(),
	})
}

func setGatewayClaimed(aitenant *maasv1alpha1.AITenant, status metav1.ConditionStatus, reason, message string) {
	apimeta.SetStatusCondition(&aitenant.Status.Conditions, metav1.Condition{
		Type:               maasv1alpha1.AITenantConditionGatewayClaimed,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: aitenant.Generation,
	})
}

// setAITenantGatewayRef withdraws GatewayClaimed together with the gateway it was
// about. The generation does not show every change: the gateway namespace is a
// controller flag.
func setAITenantGatewayRef(aitenant *maasv1alpha1.AITenant, gatewayRef maasv1alpha1.TenantGatewayRef) {
	if aitenant.Status.GatewayRef == gatewayRef {
		return
	}
	aitenant.Status.GatewayRef = gatewayRef
	setGatewayClaimed(aitenant, metav1.ConditionUnknown, gatewayClaimPendingReason, "the gateway in status.gatewayRef has not been claimed yet")
}

// setGatewayClaimUnchecked keeps ClaimPending until the first claim on a new
// Gateway, so a tenant that waits for its Gateway shows why.
func setGatewayClaimUnchecked(aitenant *maasv1alpha1.AITenant) {
	reason, message := string(maasv1alpha1.ReasonUnknown), "the last pass ended before the claim was checked, see the Ready condition"
	if current := apimeta.FindStatusCondition(aitenant.Status.Conditions, maasv1alpha1.AITenantConditionGatewayClaimed); current != nil && current.Reason == gatewayClaimPendingReason {
		reason, message = current.Reason, current.Message
	}
	setGatewayClaimed(aitenant, metav1.ConditionUnknown, reason, message)
}

// aitenantOwnedConditionTypes are the condition types this controller owns
// on the AITenant status. Other condition types are owned by other
// controllers (for example the consumer portal's ConsumerPortalProxyReady, written by
// ai-gateway-controller) and must survive this controller's status
// writes: per-condition ownership is the contract that allows more than one
// writer on the AITenant status subresource.
var aitenantOwnedConditionTypes = map[string]struct{}{ //nolint:gochecknoglobals // Constant set.
	maasv1alpha1.AITenantConditionReady:          {},
	maasv1alpha1.AITenantConditionOIDCReady:      {},
	maasv1alpha1.AITenantConditionGatewayClaimed: {},
	tenantreconcile.ConditionTypeDegraded:        {},
	aitenantAPIKeysRevokedCondition:              {},
}

// mergeAITenantConditions keeps this controller's own condition types from
// desired (its fresh values) and every other type from live (whoever wrote it
// last), so a status write cannot clobber a foreign condition — not even
// a stale copy of one carried in desired from an older cached read.
func mergeAITenantConditions(desired, live []metav1.Condition) []metav1.Condition {
	merged := make([]metav1.Condition, 0, len(desired)+len(live))
	for _, condition := range desired {
		if _, owned := aitenantOwnedConditionTypes[condition.Type]; owned {
			merged = append(merged, condition)
		}
	}
	for _, condition := range live {
		if _, owned := aitenantOwnedConditionTypes[condition.Type]; !owned {
			merged = append(merged, condition)
		}
	}
	return merged
}

// updateAITenantStatus persists the reconciler's desired AITenant status.
//
// The desired status is computed from a cached read, and the object's
// resourceVersion can lose races against concurrent writers on the same
// AITenant (e.g. the ai-gateway-controller or another maas-controller
// reconciler). A plain Update then 409s and fails the whole reconcile into
// backoff, so the phase/Ready stamp the ai-gateway-controller gates on can
// stay missing for minutes (observed in CI as "AITenant is not DeployReady
// yet" loops). Retry on conflict with a fresh read so the stamp converges
// promptly.
func (r *AITenantReconciler) updateAITenantStatus(ctx context.Context, aitenant *maasv1alpha1.AITenant, statusSnapshot *maasv1alpha1.AITenantStatus) error {
	if equality.Semantic.DeepEqual(*statusSnapshot, aitenant.Status) {
		return nil
	}
	desired := &aitenant.Status
	return retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
		// Read through the APIReader: after a conflict the informer cache can
		// still serve the stale resourceVersion that just lost the race, which
		// would make every retry conflict again.
		live := &maasv1alpha1.AITenant{}
		if err := r.get(ctx, client.ObjectKeyFromObject(aitenant), live); err != nil {
			return err
		}
		base := live.DeepCopy()
		// Only the fields this controller owns. consumerPortal and dataPlane
		// belong to ai-gateway-controller, and the copies read at the start of
		// this reconcile may predate its latest write.
		live.Status.Phase = desired.Phase
		live.Status.TenantNamespace = desired.TenantNamespace
		live.Status.GatewayRef = desired.GatewayRef
		live.Status.Conditions = mergeAITenantConditions(desired.Conditions, live.Status.Conditions)
		// A patch leaves out what did not change, including status fields this
		// build does not know. A merge patch replaces the whole conditions list,
		// so it needs the lock to not revert another writer's condition.
		if err := r.Status().Patch(ctx, live, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		// Keep the in-memory object's resourceVersion fresh so later patches
		// within the same reconcile do not race the update we just landed.
		aitenant.ResourceVersion = live.ResourceVersion
		return nil
	})
}

func applyAITenantMetadata(obj client.Object, aitenant *maasv1alpha1.AITenant, tenantNamespace string) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels["app.kubernetes.io/managed-by"] = "maas-controller"
	labels["app.kubernetes.io/part-of"] = tenantreconcile.ComponentName
	labels[aitenantManagedLabel] = "true"
	labels[aiGatewayTenantLabel] = aitenant.Name
	labels[tenantreconcile.LabelTenantName] = aitenant.Name
	labels[tenantreconcile.LabelTenantNamespace] = tenantNamespace
	labels[tenantreconcile.LabelGatewayAccess] = "true"
	obj.SetLabels(labels)

	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[aitenantNameAnnotation] = aitenant.Name
	annotations[aitenantNamespaceAnnotation] = aitenant.Namespace
	obj.SetAnnotations(annotations)
}

func removeAITenantMetadata(obj client.Object, aitenant *maasv1alpha1.AITenant, tenantNamespace string) {
	labels := obj.GetLabels()
	removeMapValueIfEqual(&labels, "app.kubernetes.io/managed-by", "maas-controller")
	removeMapValueIfEqual(&labels, "app.kubernetes.io/part-of", tenantreconcile.ComponentName)
	removeMapValueIfEqual(&labels, aitenantManagedLabel, "true")
	removeMapValueIfEqual(&labels, aiGatewayTenantLabel, aitenant.Name)
	removeMapValueIfEqual(&labels, tenantreconcile.LabelTenantName, aitenant.Name)
	removeMapValueIfEqual(&labels, tenantreconcile.LabelTenantNamespace, tenantNamespace)
	removeMapValueIfEqual(&labels, tenantreconcile.LabelGatewayAccess, "true")
	obj.SetLabels(labels)

	annotations := obj.GetAnnotations()
	removeMapValueIfEqual(&annotations, aitenantNameAnnotation, aitenant.Name)
	removeMapValueIfEqual(&annotations, aitenantNamespaceAnnotation, aitenant.Namespace)
	removeMapValueIfEqual(&annotations, aitenantCreatedAnnotation, "true")
	obj.SetAnnotations(annotations)
}

func ownedByAITenant(obj client.Object, aitenant *maasv1alpha1.AITenant) bool {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		return false
	}
	if aitenant == nil {
		return annotations[aitenantNameAnnotation] != "" && annotations[aitenantNamespaceAnnotation] != ""
	}
	return annotations[aitenantNameAnnotation] == aitenant.Name &&
		annotations[aitenantNamespaceAnnotation] == aitenant.Namespace
}

func isNotFoundError(err error) bool {
	if apierrors.IsNotFound(err) {
		return true
	}
	if apierrors.ReasonForError(err) == metav1.StatusReasonNotFound {
		return true
	}
	return hasAPIStatusReason(err, metav1.StatusReasonNotFound)
}

func isAlreadyExistsError(err error) bool {
	if apierrors.IsAlreadyExists(err) {
		return true
	}
	if apierrors.ReasonForError(err) == metav1.StatusReasonAlreadyExists {
		return true
	}
	return hasAPIStatusReason(err, metav1.StatusReasonAlreadyExists)
}

func isNamespaceMissingError(err error) bool {
	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	if statusErr.Status().Reason != metav1.StatusReasonNotFound {
		return false
	}
	details := statusErr.Status().Details
	if details != nil {
		kind := strings.ToLower(details.Kind)
		if kind == "namespace" || kind == "namespaces" {
			return true
		}
	}
	msg := strings.ToLower(statusErr.Status().Message)
	return strings.HasPrefix(msg, "namespaces ") && strings.Contains(msg, "not found")
}

func hasAPIStatusReason(err error, reason metav1.StatusReason) bool {
	for err != nil {
		status, ok := err.(apierrors.APIStatus)
		if ok && status.Status().Reason == reason {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

func hasAITenantOwnerAnnotations(obj client.Object) bool {
	annotations := obj.GetAnnotations()
	return annotations != nil &&
		(annotations[aitenantNameAnnotation] != "" || annotations[aitenantNamespaceAnnotation] != "")
}

func setMapValue(m *map[string]string, key, value string) {
	if key == "" {
		return
	}
	if *m == nil {
		*m = map[string]string{}
	}
	(*m)[key] = value
}

func removeMapValueIfEqual(m *map[string]string, key, value string) {
	if *m == nil {
		return
	}
	if (*m)[key] == value {
		delete(*m, key)
	}
	if len(*m) == 0 {
		*m = nil
	}
}

func tenantAdminRoleName(aitenant *maasv1alpha1.AITenant) string {
	return aitenantChildName(aitenant.Name, aitenantTenantAdminRoleSuffix)
}

func aitenantAccessRoleName(aitenant *maasv1alpha1.AITenant) string {
	return aitenantChildName(aitenant.Name, aitenantAccessRoleSuffix)
}

func aitenantChildName(aitenantName, suffix string) string {
	const prefix = "aitenant-"
	return tenantreconcile.BoundedName(prefix, aitenantName, "-"+suffix, validation.DNS1123LabelMaxLength)
}

func objectKind(obj client.Object) string {
	if gvk := obj.GetObjectKind().GroupVersionKind(); gvk.Kind != "" {
		return gvk.Kind
	}
	t := fmt.Sprintf("%T", obj)
	if i := strings.LastIndex(t, "."); i >= 0 {
		return strings.TrimPrefix(t[i+1:], "*")
	}
	return strings.TrimPrefix(t, "*")
}
