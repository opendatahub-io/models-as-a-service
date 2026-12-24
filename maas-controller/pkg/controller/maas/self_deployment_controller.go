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
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netwv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/oteljson"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// CleanupFinalizer was historically added to the maas-controller Deployment for coordinated
// teardown when ODH removed MaaS. It is no longer set; this constant remains so reconciles
// can strip it from older installs.
const CleanupFinalizer = "maas.opendatahub.io/cleanup"

// usageLogsCollectorClusterRoleBindingName grants the usage-logs collector write
// access to application logs. It is removed when the collector CRD is unavailable
// (CWE-863). Disabling usageLogging removes it with the rest of the usage-logs-only
// resources.
const usageLogsCollectorClusterRoleBindingName = "usage-collector-application-logs-write"

// usageLogsDsciManagedKustomizeDir is the kustomization rendered when usageLogging is false or omitted.
const usageLogsDsciManagedKustomizeDir = "dsci-managed"

// usageLogsMaaSAPILokiDatasourceURL is the Perses datasource base URL for the
// maas-api read-only Loki proxy (GET /v1/logs*). Hardcoded to the RHOAI
// infra namespace for now; maas-api serves TLS on 8443 with a service-ca
// signed serving cert. The multi-tenancy datasource appends ?only_user=true.
const usageLogsMaaSAPILokiDatasourceURL = "https://maas-api.redhat-ai-gateway-infra.svc.cluster.local:8443/v1/logs"

// usageLogsMaaSAPILokiCACertPath is the cluster service-ca bundle mounted in
// every pod's service account volume; it verifies maas-api's serving cert.
const usageLogsMaaSAPILokiCACertPath = "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt"

// usageLogsTenancyProxyDeploymentName is the Deployment for the Loki query tenancy proxy.
const usageLogsTenancyProxyDeploymentName = "usage-logs-tenancy-proxy"

// usageLogsTenancyProxyContainerName is the proxy container in the tenancy proxy Deployment.
const usageLogsTenancyProxyContainerName = "proxy"

// These names are duplicated in the usage-log Perses manifests. Keep them in
// sync with deployment/components/observability/usage-logs/dsci-managed.
const (
	usageLogsUserDashboardName                = "dashboard-5-maas-usage-logs"
	usageLogsAdminDashboardName               = "dashboard-4-maas-usage-logs-admin"
	usageLogsMultiTenancyDatasourceName       = "usage-logs-multi-tenancy"
	usageLogsAllDatasourceName                = "usage-logs-all"
	usageLogsPortalUserDashboardName          = "maas-portal-usage-logs"
	usageLogsPortalAdminDashboardName         = "maas-portal-usage-logs-admin"
	usageLogsPortalMultiTenancyDatasourceName = "maas-portal-usage-logs-multi-tenancy"
	usageLogsPortalAllDatasourceName          = "maas-portal-usage-logs-all"
)

const (
	persesDatasourceCRDName = "persesdatasources.perses.dev"
	persesDashboardCRDName  = "persesdashboards.perses.dev"
)

// usageLogsPortalCopies maps the shared usage-log Perses resources to
// Portal-only copies. The copy names intentionally do not start with
// "dashboard-", so the RHOAI Dashboard does not list them.
var usageLogsPortalCopies = []struct {
	source      string
	destination string
}{
	{source: usageLogsUserDashboardName, destination: usageLogsPortalUserDashboardName},
	{source: usageLogsAdminDashboardName, destination: usageLogsPortalAdminDashboardName},
	{source: usageLogsMultiTenancyDatasourceName, destination: usageLogsPortalMultiTenancyDatasourceName},
	{source: usageLogsAllDatasourceName, destination: usageLogsPortalAllDatasourceName},
}

// LifecycleReconciler watches the maas-controller Deployment. It is the sole creator of the
// cluster-scoped Config/default anchor when the Deployment exists and is not terminating (so
// standalone installs do not race applying a Config manifest before the Config CRD is ready).
// It links the default AITenant and default MaasTenantConfig to Config via non-controller
// ownerReferences. The Deployment itself deliberately does NOT get an ownerReference to
// Config: this reconciler's own workload must keep running independent of Config's lifecycle
// (self-heal after an accidental Config deletion, and reporting TeardownCompletedAnnotation
// once Config is deleted during teardown), so it must not be a GC dependent of the resource
// it manages. Legacy CleanupFinalizer entries and any legacy Deployment->Config
// ownerReference (set by older maas-controller versions) are removed when present.
type LifecycleReconciler struct {
	client.Client
	Scheme                      *runtime.Scheme
	DeploymentName              string
	DeploymentNS                string
	TenantSubscriptionNamespace string
	AITenantNamespace           string
	GatewayName                 string
	GatewayNamespace            string
	ObservabilityManifestsPath  string
	AuthDecisionDashboardPath   string
	MonitoringNamespace         string
	UsageLogsManifestPath       string
	// InfraNamespace is where maas-api runs; the usage-logs-loki Secret is
	// looked up there to switch the Perses datasources to the maas-api Loki
	// proxy (see ensureUsageLogs / patchPersesDatasourceMaaSAPILoki).
	InfraNamespace        string
	DiscoveryEnabled      bool
	DiscoveryManifestPath string
	DiscoveryImage        string
	DiscoveryLogLevel     string
	DiscoveryNamespace    string
	DiscoveryReplicas     *int32

	staleResourcesCleanupMu        sync.Mutex
	staleResourcesCleanupCompleted bool
}

//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=apps,resources=deployments/finalizers,verbs=update
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=configs,verbs=get;list;watch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=configs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maastenantconfigs,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=aitenants,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch
//+kubebuilder:rbac:groups=perses.dev,resources=persesdashboards;persesdatasources,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=authorization.observability.openshift.io,resources=persesdashboards;persesdatasources,verbs=create;delete;update
//+kubebuilder:rbac:groups=opentelemetry.io,resources=opentelemetrycollectors,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings;rolebindings,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=loki.grafana.com,resources=application,resourceNames=logs,verbs=create;get
//+kubebuilder:rbac:groups="",resources=pods/log,verbs=get
//+kubebuilder:rbac:groups=security.openshift.io,resources=securitycontextconstraints,resourceNames=nonroot-v2,verbs=use

func (r *LifecycleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = oteljson.IntoContext(ctx)
	log := oteljson.FromContext(ctx).WithName("self-deployment").WithValues("deployment", req.NamespacedName)

	var dep appsv1.Deployment
	if err := r.Get(ctx, req.NamespacedName, &dep); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Older versions left a finalizer on this controller's own Deployment. Remove it
	// before any setup or teardown step can requeue or fail, so namespace deletion never
	// waits for this controller to clean up its own workload.
	if err := r.stripLegacyCleanupFinalizer(ctx, log, req.NamespacedName); err != nil {
		return ctrl.Result{}, err
	}

	if dep.DeletionTimestamp.IsZero() {
		// Strip before any Config work below so that, if teardown is requested, Config
		// deletion can never cascade-delete the Deployment via a stale ownerReference
		// from a pre-self-teardown install.
		if err := r.stripLegacyDeploymentConfigOwnerReference(ctx, log, req.NamespacedName); err != nil {
			return ctrl.Result{}, err
		}
		teardownRequested := TeardownRequestedOnDeployment(&dep)
		cfg, res, err := r.ensureSingletonConfig(ctx, &dep)
		if err != nil {
			return ctrl.Result{}, err
		}
		if res != nil {
			return *res, nil
		}
		if teardownRequested {
			if cfg == nil {
				log.Info("teardown requested on maas-controller Deployment; running best-effort cleanup without Config/default")
			}
			return r.handleRequestedTeardown(ctx, &dep, cfg)
		}
		if res, err := r.ensureDefaultAITenantReferencesConfig(ctx); err != nil {
			return ctrl.Result{}, err
		} else if res != nil {
			return *res, nil
		}
		if res, err := r.ensureTenantReferencesConfig(ctx); err != nil {
			return ctrl.Result{}, err
		} else if res != nil {
			return *res, nil
		}
		// Upgrade cleanup is independent of observability and other module setup.
		if err := r.cleanupStaleResources(ctx, log); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.ensureObservability(ctx, log); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.ensureDiscoveryService(ctx, log); err != nil {
			return ctrl.Result{}, err
		}
		if cfg != nil {
			if err := r.syncModuleStatus(ctx, cfg); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.syncTenantsHealth(ctx, cfg); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Terminating: the legacy finalizer was already stripped above.
	return ctrl.Result{}, nil
}

// ensureDefaultAITenantReferencesConfig links the automatically bootstrapped
// default AITenant to Config/default. The bootstrap runnable may create the
// AITenant shell before owner refs converge.
func (r *LifecycleReconciler) ensureDefaultAITenantReferencesConfig(ctx context.Context) (*ctrl.Result, error) {
	if r.AITenantNamespace == "" {
		return nil, nil
	}
	if r.Scheme == nil {
		return nil, nil
	}
	log := oteljson.FromContext(ctx)
	cfgKey := client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}
	var cfg maasv1alpha1.Config
	if err := r.Get(ctx, cfgKey, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Config anchor not found when linking default AITenant; requeueing")
			res := ctrl.Result{RequeueAfter: 2 * time.Second}
			return &res, nil
		}
		return nil, err
	}
	if !cfg.DeletionTimestamp.IsZero() {
		log.Info("Config anchor is terminating when linking default AITenant; requeueing")
		res := ctrl.Result{RequeueAfter: 10 * time.Second}
		return &res, nil
	}
	if cfg.UID == "" {
		res := ctrl.Result{RequeueAfter: 2 * time.Second}
		return &res, nil
	}

	aitenantKey := client.ObjectKey{Name: tenantreconcile.DefaultAITenantName, Namespace: r.AITenantNamespace}
	var aitenant maasv1alpha1.AITenant
	if err := r.Get(ctx, aitenantKey, &aitenant); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !aitenant.DeletionTimestamp.IsZero() || aitenant.Status.Phase == "Terminating" {
		log.V(1).Info("skipping Config owner reference on terminating default AITenant",
			"namespace", r.AITenantNamespace)
		return nil, nil
	}
	if aitenantReferencesConfig(&aitenant, &cfg) {
		return nil, nil
	}
	base := aitenant.DeepCopy()
	if err := controllerutil.SetOwnerReference(&cfg, &aitenant, r.Scheme); err != nil {
		return nil, fmt.Errorf("set Config owner reference on default AITenant: %w", err)
	}
	if err := r.Patch(ctx, &aitenant, client.MergeFrom(base)); err != nil {
		return nil, fmt.Errorf("patch default AITenant ownerReferences: %w", err)
	}
	log.Info("set Config owner reference on default AITenant", "namespace", r.AITenantNamespace)
	return nil, nil
}

func (r *LifecycleReconciler) stripLegacyCleanupFinalizer(ctx context.Context, log logr.Logger, key types.NamespacedName) error {
	var dep appsv1.Deployment
	if err := r.Get(ctx, key, &dep); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !controllerutil.ContainsFinalizer(&dep, CleanupFinalizer) {
		return nil
	}
	base := dep.DeepCopy()
	controllerutil.RemoveFinalizer(&dep, CleanupFinalizer)
	if err := r.Patch(ctx, &dep, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("remove legacy cleanup finalizer from Deployment: %w", err)
	}
	log.Info("removed legacy cleanup finalizer from Deployment")
	return nil
}

// stripLegacyDeploymentConfigOwnerReference removes an ownerReference from the Deployment
// to Config/default if present. Pre-self-teardown maas-controller versions set this
// non-controller ownerReference (see the removed ensureDeploymentReferencesConfig); it must
// not survive an upgrade, or deleting Config could cascade-delete the Deployment itself
// before this reconciler can report TeardownCompletedAnnotation. New installs never set
// this ownerReference, so this is a no-op for them.
func (r *LifecycleReconciler) stripLegacyDeploymentConfigOwnerReference(ctx context.Context, log logr.Logger, key types.NamespacedName) error {
	var dep appsv1.Deployment
	if err := r.Get(ctx, key, &dep); err != nil {
		return client.IgnoreNotFound(err)
	}

	filtered := make([]metav1.OwnerReference, 0, len(dep.OwnerReferences))
	changed := false
	for _, ref := range dep.OwnerReferences {
		if isConfigOwnerReference(ref) {
			changed = true
			continue
		}
		filtered = append(filtered, ref)
	}
	if !changed {
		return nil
	}

	base := dep.DeepCopy()
	dep.OwnerReferences = filtered
	if err := r.Patch(ctx, &dep, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("remove legacy Config owner reference from Deployment: %w", err)
	}
	log.Info("removed legacy Config owner reference from Deployment")
	return nil
}

// isConfigOwnerReference reports whether ref points at the singleton Config/default
// resource. Config is cluster-scoped and singleton, so matching by name (in addition to
// kind and API version) is precise without needing to fetch Config to compare UIDs.
func isConfigOwnerReference(ref metav1.OwnerReference) bool {
	return ref.Kind == maasv1alpha1.ConfigKind &&
		ref.APIVersion == maasv1alpha1.GroupVersion.String() &&
		ref.Name == maasv1alpha1.ConfigInstanceName
}

// ensureSingletonConfig creates Config/default when it is missing and the watched Deployment
// is still running. If Config is terminating, requeues until teardown completes (avoids racing
// intentional anchor deletion). After accidental deletion while the Deployment remains, the
// anchor is recreated on a later reconcile.
func (r *LifecycleReconciler) ensureSingletonConfig(ctx context.Context, dep *appsv1.Deployment) (*maasv1alpha1.Config, *ctrl.Result, error) {
	if dep == nil || !dep.DeletionTimestamp.IsZero() {
		return nil, nil, nil
	}
	key := client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}
	var cfg maasv1alpha1.Config
	switch err := r.Get(ctx, key, &cfg); {
	case err == nil:
		if !cfg.DeletionTimestamp.IsZero() {
			return &cfg, nil, nil
		}
		if cfg.UID == "" {
			return nil, &ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		return &cfg, nil, nil
	case apierrors.IsNotFound(err):
		if TeardownRequestedOnDeployment(dep) {
			return nil, nil, nil
		}
		toCreate := &maasv1alpha1.Config{
			TypeMeta: metav1.TypeMeta{
				APIVersion: maasv1alpha1.GroupVersion.String(),
				Kind:       maasv1alpha1.ConfigKind,
			},
			ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName},
		}
		if err := r.Create(ctx, toCreate); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, nil, err
		}
		if err := r.Get(ctx, key, &cfg); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, &ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}
			return nil, nil, err
		}
		if cfg.UID == "" {
			return nil, &ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		return &cfg, nil, nil
	default:
		return nil, nil, err
	}
}

// ensureTenantReferencesConfig links MaasTenantConfig/default-tenant to Config/default via the same non-controller
// ownerReference pattern as the Deployment. The cluster bootstrap runnable may create the config
// shell without owner refs; this reconciler converges them once Config has a UID.
func (r *LifecycleReconciler) ensureTenantReferencesConfig(ctx context.Context) (*ctrl.Result, error) {
	if r.TenantSubscriptionNamespace == "" {
		return nil, nil
	}
	if r.Scheme == nil {
		return nil, nil
	}
	log := oteljson.FromContext(ctx)
	cfgKey := client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}
	var cfg maasv1alpha1.Config
	if err := r.Get(ctx, cfgKey, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Config anchor not found when linking MaasTenantConfig; requeueing")
			res := ctrl.Result{RequeueAfter: 2 * time.Second}
			return &res, nil
		}
		return nil, err
	}
	if !cfg.DeletionTimestamp.IsZero() {
		log.Info("Config anchor is terminating when linking MaasTenantConfig; requeueing")
		res := ctrl.Result{RequeueAfter: 10 * time.Second}
		return &res, nil
	}
	if cfg.UID == "" {
		res := ctrl.Result{RequeueAfter: 2 * time.Second}
		return &res, nil
	}
	tKey := client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: r.TenantSubscriptionNamespace}
	var tenant maasv1alpha1.MaasTenantConfig
	if err := r.Get(ctx, tKey, &tenant); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	// Never link a terminating MaasTenantConfig to the current Config. Re-parenting it
	// is wrong, and the patch fails when its namespace is already gone, which turns
	// into a reconciler error loop during teardown.
	if !tenant.DeletionTimestamp.IsZero() {
		log.Info("default MaasTenantConfig is terminating; skipping Config owner reference link",
			"namespace", r.TenantSubscriptionNamespace)
		return nil, nil
	}
	if tenantReferencesConfig(&tenant, &cfg) {
		return nil, nil
	}
	base := tenant.DeepCopy()
	if err := controllerutil.SetOwnerReference(&cfg, &tenant, r.Scheme); err != nil {
		return nil, fmt.Errorf("set Config owner reference on MaasTenantConfig: %w", err)
	}
	if err := r.Patch(ctx, &tenant, client.MergeFrom(base)); err != nil {
		return nil, fmt.Errorf("patch MaasTenantConfig ownerReferences: %w", err)
	}
	log.Info("set Config owner reference on MaasTenantConfig/default-tenant", "namespace", r.TenantSubscriptionNamespace)
	return nil, nil
}

func tenantReferencesConfig(tenant *maasv1alpha1.MaasTenantConfig, ct *maasv1alpha1.Config) bool {
	for _, ref := range tenant.OwnerReferences {
		if ref.UID == ct.UID &&
			ref.Kind == maasv1alpha1.ConfigKind &&
			ref.APIVersion == maasv1alpha1.GroupVersion.String() {
			return true
		}
	}
	return false
}

func aitenantReferencesConfig(aitenant *maasv1alpha1.AITenant, ct *maasv1alpha1.Config) bool {
	for _, ref := range aitenant.OwnerReferences {
		if ref.UID == ct.UID &&
			ref.Kind == maasv1alpha1.ConfigKind &&
			ref.APIVersion == maasv1alpha1.GroupVersion.String() {
			return true
		}
	}
	return false
}

func (r *LifecycleReconciler) ensureObservability(ctx context.Context, log logr.Logger) error {
	if r.MonitoringNamespace == "" {
		log.V(1).Info("monitoring namespace not configured; skipping observability setup")
		return nil
	}

	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: r.MonitoringNamespace}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("monitoring namespace does not exist; skipping observability setup",
				"namespace", r.MonitoringNamespace)
			return nil
		}
		return fmt.Errorf("checking monitoring namespace %q: %w", r.MonitoringNamespace, err)
	}

	if err := r.ensureLimitadorServiceMonitor(ctx); err != nil {
		return err
	}
	if err := r.ensureAuthDecisionsDashboard(ctx, log); err != nil {
		return err
	}
	if err := r.ensureUsageDashboard(ctx, log); err != nil {
		return err
	}
	if err := r.ensureUsageLogs(ctx, log); err != nil {
		return err
	}
	return nil
}

// ensureLimitadorServiceMonitor creates or updates the Limitador ServiceMonitor in the operator namespace.
// This ServiceMonitor ensures metrics are scraped from the Limitador pod and get to the DSC's monitoring stack.
// If the ServiceMonitor CRD is not available, this is a no-op (allows running without the monitoring stack).
// TODO: need to set the overall status of MaaS to Degraded if COO is missing.
func (r *LifecycleReconciler) ensureLimitadorServiceMonitor(ctx context.Context) error {
	var cfg maasv1alpha1.Config
	if err := r.Get(ctx, client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	scrapeInterval := cfg.Spec.LimitadorScrapeInterval
	if scrapeInterval == "" {
		scrapeInterval = "30s"
	}

	sm := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "monitoring.coreos.com/v1",
			"kind":       "ServiceMonitor",
			"metadata": map[string]any{
				"name":      "limitador-metrics",
				"namespace": r.MonitoringNamespace,
				"labels": map[string]any{
					"app":                              "limitador",
					"monitoring.opendatahub.io/scrape": "true",
				},
			},
			"spec": map[string]any{
				"endpoints": []any{
					map[string]any{
						"interval": scrapeInterval,
						"path":     "/metrics",
						"port":     "http",
					},
				},
				"namespaceSelector": map[string]any{
					"any": true,
				},
				"selector": map[string]any{
					"matchLabels": map[string]any{
						"app": "limitador",
					},
				},
			},
		},
	}

	if err := controllerutil.SetOwnerReference(&cfg, sm, r.Scheme); err != nil {
		return fmt.Errorf("set owner reference on ServiceMonitor: %w", err)
	}

	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(sm), client.ForceOwnership, client.FieldOwner("maas-controller")); err != nil {
		// If ServiceMonitor CRD is not installed, skip creation (monitoring stack is optional)
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("apply ServiceMonitor: %w", err)
	}

	return nil
}

// ensureUsageDashboard deploys or removes the legacy metrics-based usage dashboard
// based on the Config's usageMetricsDashboard feature gate.
// Uses the existing kustomize infrastructure to render manifests from ObservabilityManifestsPath.
// If ObservabilityManifestsPath is not set or Perses CRDs are not installed, gracefully skips.
func (r *LifecycleReconciler) ensureUsageDashboard(ctx context.Context, log logr.Logger) error {
	// Skip if observability manifests path not configured
	if r.ObservabilityManifestsPath == "" {
		log.Info("WARNING: Observability manifests path not configured; skipping observability dashboards")
		return nil
	}

	var cfg maasv1alpha1.Config
	if err := r.Get(ctx, client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	// Render kustomization (reuses tenant reconciler's kustomize logic)
	// TODO: move kustomize logic to a separate package and reuse it here.
	resources, err := tenantreconcile.RenderKustomize(r.ObservabilityManifestsPath, r.MonitoringNamespace)
	if err != nil {
		return fmt.Errorf("render observability dashboards: %w", err)
	}

	if !ptr.Deref(cfg.Spec.UsageMetricsDashboard, false) {
		return r.deleteOwnedRenderedResources(ctx, log, cfg, resources, "usageMetricsDashboard")
	}

	return r.applyRenderedResources(ctx, &cfg, resources)
}

// ensureAuthDecisionsDashboard deploys the admin-scoped auth decisions dashboard.
//
// This is unconditional by design. The dashboard surfaces a delivered platform feature, so it
// must not inherit Config.spec.usageMetricsDashboard: that gate defaults to false, its CRD
// description marks it legacy in favour of the logs-based dashboards, and the false branch of
// ensureUsageDashboard deletes every controller-owned object rendered from its own manifests
// path. Bundling this dashboard into that path meant a default install never received it.
//
// If the manifests path is not configured or the Perses CRDs are not installed, it skips
// gracefully (same treatment as the usage dashboard).
func (r *LifecycleReconciler) ensureAuthDecisionsDashboard(ctx context.Context, log logr.Logger) error {
	if r.AuthDecisionDashboardPath == "" {
		log.V(1).Info("auth decision dashboard path not configured; skipping")
		return nil
	}

	var cfg maasv1alpha1.Config
	if err := r.Get(ctx, client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	resources, err := tenantreconcile.RenderKustomize(r.AuthDecisionDashboardPath, r.MonitoringNamespace)
	if err != nil {
		return fmt.Errorf("render auth decision dashboard: %w", err)
	}

	return r.applyRenderedResources(ctx, &cfg, resources)
}

// applyRenderedResources sets Config as the controller owner of each rendered object and
// server-side applies it. Resources whose API group is an optional dependency that is not yet
// registered (for example the Perses CRDs installed by COO) are skipped rather than failing the
// reconcile; the CRD watch re-triggers once they appear.
func (r *LifecycleReconciler) applyRenderedResources(ctx context.Context, cfg *maasv1alpha1.Config, resources []unstructured.Unstructured) error {
	for _, resource := range resources {
		res := resource // avoid loop variable aliasing
		if err := controllerutil.SetControllerReference(cfg, &res, r.Scheme); err != nil {
			return fmt.Errorf("set controller reference on %s %s: %w", res.GetKind(), res.GetName(), err)
		}

		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(&res), client.ForceOwnership, client.FieldOwner("maas-controller")); err != nil {
			if isOptionalAPIGroup(res.GroupVersionKind().Group) && (apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err)) {
				oteljson.FromContext(ctx).Info("skipping resource: optional CRD not yet registered, will apply once installed",
					"group", res.GroupVersionKind().Group, "kind", res.GetKind(),
					"name", res.GetName(), "namespace", res.GetNamespace())
				continue
			}
			return fmt.Errorf("apply %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}
	}

	return nil
}

// ensureUsageLogs deploys usage-log dashboards, the tenancy proxy, and related RBAC.
// usageLogging true renders usage-logs. false and omitted render dsci-managed.
// Objects rendered by both bundles are applied in place. Controller-owned objects
// rendered only by the other bundle are deleted.
func (r *LifecycleReconciler) ensureUsageLogs(ctx context.Context, log logr.Logger) error {
	if r.UsageLogsManifestPath == "" {
		log.Info("WARNING: Usage logs manifest path not configured; skipping usage logs")
		return nil
	}

	var cfg maasv1alpha1.Config
	if err := r.Get(ctx, client.ObjectKey{Name: maasv1alpha1.ConfigInstanceName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	usageLogging := ptr.Deref(cfg.Spec.UsageLogging, false)
	manifestPath := usageLogsKustomizeDir(r.UsageLogsManifestPath, usageLogging)
	inactivePath := usageLogsKustomizeDir(r.UsageLogsManifestPath, !usageLogging)
	resources, err := tenantreconcile.RenderKustomize(manifestPath, r.MonitoringNamespace)
	if err != nil {
		return fmt.Errorf("render usage logs: %w", err)
	}
	inactive, err := tenantreconcile.RenderKustomize(inactivePath, r.MonitoringNamespace)
	if err != nil {
		return fmt.Errorf("render inactive usage logs: %w", err)
	}

	// The usage-logs-loki Secret in the infra namespace enables the maas-api
	// Loki proxy. Portal-only copies use that proxy while the shared resources
	// keep their rendered LokiStack gateway / tenancy proxy defaults.
	maasAPILoki, err := r.maasAPILokiEnabled(ctx, log)
	if err != nil {
		return err
	}
	portalCopies, err := usageLogsPortalPersesCopies(resources)
	if err != nil {
		return err
	}
	if maasAPILoki {
		resources = append(resources, portalCopies...)
	} else if err := r.deleteOwnedRenderedResources(ctx, log, cfg, portalCopies, "maasAPILoki"); err != nil {
		return err
	}

	// Track if the collector is skipped due to missing CRD (CWE-863).
	// If the OpenTelemetryCollector CRD is unavailable, we must skip the entire
	// bundle to prevent orphaned ClusterRoleBinding from granting cluster-logging-application-write
	// permissions to a ServiceAccount (usage-logs-collector) that anyone could then create and exploit.
	collectorSkipped := false
	portalDatasourceReady := make(map[string]bool)
	portalDashboards := make(map[string]unstructured.Unstructured, 2)
	for _, portalCopy := range portalCopies {
		if portalCopy.GetKind() == tenantreconcile.GVKPersesDashboard.Kind {
			portalDashboards[usageLogsPortalDatasourceName(portalCopy.GetName())] = portalCopy
		}
	}

	for _, resource := range resources {
		if collectorSkipped {
			continue
		}
		res := resource // avoid loop variable aliasing
		if err := patchTenancyProxyImage(&res); err != nil {
			return fmt.Errorf("patch %s %s: %w", res.GetKind(), res.GetName(), err)
		}
		if err := patchPersesDatasourceURL(&res); err != nil {
			return fmt.Errorf("patch %s %s: %w", res.GetKind(), res.GetName(), err)
		}
		if maasAPILoki {
			if err := patchPersesDatasourceMaaSAPILoki(&res); err != nil {
				return fmt.Errorf("patch %s %s: %w", res.GetKind(), res.GetName(), err)
			}
		}
		if err := controllerutil.SetControllerReference(&cfg, &res, r.Scheme); err != nil {
			return fmt.Errorf("set controller reference on %s %s: %w", res.GetKind(), res.GetName(), err)
		}

		if isUsageLogsPortalDatasource(&res) || isUsageLogsPortalDashboard(&res) {
			applied, err := r.reconcileUsageLogsPortalCopy(ctx, log, cfg, &res,
				portalDashboards, portalDatasourceReady[usageLogsPortalDatasourceName(res.GetName())])
			if err != nil {
				return err
			}
			if isUsageLogsPortalDatasource(&res) && applied {
				portalDatasourceReady[res.GetName()] = true
			}
			continue
		}

		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(&res), client.ForceOwnership, client.FieldOwner("maas-controller")); err != nil {
			if isOptionalAPIGroup(res.GroupVersionKind().Group) && (apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err)) {
				log.Info("skipping usage-logs resource: optional CRD not yet registered, will apply once installed",
					"group", res.GroupVersionKind().Group, "kind", res.GetKind(),
					"name", res.GetName(), "namespace", res.GetNamespace())
				if res.GetKind() == "OpenTelemetryCollector" {
					collectorSkipped = true
				}
				continue
			}
			return fmt.Errorf("apply %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}
	}

	// If the collector was skipped, delete any orphaned RBAC resources that may have
	// been created in a prior reconcile when the CRD was available (CWE-863).
	if collectorSkipped {
		gvkClusterRoleBinding := schema.GroupVersionKind{
			Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding",
		}
		crb := &unstructured.Unstructured{}
		crb.SetGroupVersionKind(gvkClusterRoleBinding)
		crb.SetName(usageLogsCollectorClusterRoleBindingName)

		if err := r.Get(ctx, client.ObjectKeyFromObject(crb), crb); err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("get orphaned ClusterRoleBinding after collector skip: %w", err)
			}
		} else if isOwnedByConfigOrController(crb, cfg.UID) {
			if err := r.Delete(ctx, crb); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete orphaned ClusterRoleBinding after collector skip: %w", err)
			}
			log.Info("deleted orphaned usage-logs ClusterRoleBinding (collector CRD unavailable)")
		}
	}

	// Delete controller-owned objects that only the inactive bundle renders.
	// Shared objects stay and were updated by the apply above. Unowned objects
	// with the same names are left in place.
	if err := r.deleteOwnedRenderedResources(ctx, log, cfg, resourcesAbsentFrom(inactive, resources), "usageLogging"); err != nil {
		return err
	}

	return nil
}

func (r *LifecycleReconciler) reconcileUsageLogsPortalCopy(
	ctx context.Context,
	log logr.Logger,
	cfg maasv1alpha1.Config,
	res *unstructured.Unstructured,
	portalDashboards map[string]unstructured.Unstructured,
	datasourceReady bool,
) (bool, error) {
	if isUsageLogsPortalDashboard(res) && !datasourceReady {
		log.Info("skipping Portal usage-log dashboard because its datasource was not reconciled",
			"kind", res.GetKind(), "name", res.GetName(), "namespace", res.GetNamespace())
		return false, nil
	}

	owned, uid, resourceVersion, err := r.ensureUsageLogsPortalCopyOwnership(ctx, log, cfg.UID, res)
	if err != nil {
		if isOptionalAPIGroup(res.GroupVersionKind().Group) && (apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err)) {
			log.Info("skipping usage-logs resource: optional CRD not yet registered, will apply once installed",
				"group", res.GroupVersionKind().Group, "kind", res.GetKind(),
				"name", res.GetName(), "namespace", res.GetNamespace())
			return false, nil
		}
		return false, err
	}
	if !owned {
		if dashboard, ok := portalDashboards[res.GetName()]; ok {
			if err := r.deleteOwnedRenderedResources(ctx, log, cfg,
				[]unstructured.Unstructured{dashboard}, "maasAPILoki"); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	res.SetUID(uid)
	res.SetResourceVersion(resourceVersion)
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(res),
		client.ForceOwnership, client.FieldOwner("maas-controller")); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Errorf("apply %s %s/%s: %w",
				res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}
		if isOptionalAPIGroup(res.GroupVersionKind().Group) && apimeta.IsNoMatchError(err) {
			log.Info("skipping usage-logs resource: optional CRD not yet registered, will apply once installed",
				"group", res.GroupVersionKind().Group, "kind", res.GetKind(),
				"name", res.GetName(), "namespace", res.GetNamespace())
			return false, nil
		}
		return false, fmt.Errorf("apply %s %s/%s: %w",
			res.GetKind(), res.GetNamespace(), res.GetName(), err)
	}
	return true, nil
}

// resourcesAbsentFrom returns objects in have whose group, version, kind,
// namespace, and name are not present in keep.
func resourcesAbsentFrom(have, keep []unstructured.Unstructured) []unstructured.Unstructured {
	present := make(map[string]struct{}, len(keep))
	for _, obj := range keep {
		present[renderedResourceID(obj)] = struct{}{}
	}
	stale := make([]unstructured.Unstructured, 0)
	for _, obj := range have {
		if _, ok := present[renderedResourceID(obj)]; ok {
			continue
		}
		stale = append(stale, obj)
	}
	return stale
}

func renderedResourceID(obj unstructured.Unstructured) string {
	gvk := obj.GroupVersionKind()
	return strings.Join([]string{gvk.Group, gvk.Version, gvk.Kind, obj.GetNamespace(), obj.GetName()}, "/")
}

// usageLogsPortalPersesCopies clones the shared usage-log Perses resources.
// Dashboard clones are rewritten to reference the cloned datasources, so the
// copies never fall back to the shared datasources.
func usageLogsPortalPersesCopies(resources []unstructured.Unstructured) ([]unstructured.Unstructured, error) {
	renames := make(map[string]string, len(usageLogsPortalCopies))
	for _, mapping := range usageLogsPortalCopies {
		renames[mapping.source] = mapping.destination
	}

	found := make(map[string]struct{}, len(renames))
	dashboardCopies := make([]unstructured.Unstructured, 0, 2)
	datasourceCopies := make([]unstructured.Unstructured, 0, 2)
	for i := range resources {
		newName, ok := renames[resources[i].GetName()]
		if !ok {
			continue
		}
		if resources[i].GetKind() != tenantreconcile.GVKPersesDashboard.Kind &&
			resources[i].GetKind() != tenantreconcile.GVKPersesDatasource.Kind {
			continue
		}
		if _, exists := found[resources[i].GetName()]; exists {
			return nil, fmt.Errorf("duplicate usage-log resource %s %s", resources[i].GetKind(), resources[i].GetName())
		}
		found[resources[i].GetName()] = struct{}{}

		portalCopy := resources[i].DeepCopy()
		portalCopy.SetName(newName)
		if portalCopy.GetKind() == tenantreconcile.GVKPersesDashboard.Kind {
			renameNestedNames(portalCopy.Object, renames)
			dashboardCopies = append(dashboardCopies, *portalCopy)
		} else {
			if err := unstructured.SetNestedField(portalCopy.Object, newName+"-secret",
				"spec", "config", "plugin", "spec", "proxy", "spec", "secret"); err != nil {
				return nil, fmt.Errorf("set Portal datasource secret for %s: %w", newName, err)
			}
			datasourceCopies = append(datasourceCopies, *portalCopy)
		}
	}

	for name := range renames {
		if _, ok := found[name]; !ok {
			return nil, fmt.Errorf("usage-log resource %s is missing from rendered manifests", name)
		}
	}
	return append(datasourceCopies, dashboardCopies...), nil
}

func renameNestedNames(value any, renames map[string]string) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if key == "name" {
				if name, ok := child.(string); ok {
					if newName, renamed := renames[name]; renamed {
						typed[key] = newName
					}
				}
			}
			renameNestedNames(typed[key], renames)
		}
	case []any:
		for _, child := range typed {
			renameNestedNames(child, renames)
		}
	}
}

func isUsageLogsPortalDatasource(res *unstructured.Unstructured) bool {
	return res.GetKind() == tenantreconcile.GVKPersesDatasource.Kind && isUsageLogsPortalDatasourceName(res.GetName())
}

func isUsageLogsPortalDatasourceName(name string) bool {
	return name == usageLogsPortalMultiTenancyDatasourceName || name == usageLogsPortalAllDatasourceName
}

func isUsageLogsPortalDashboard(res *unstructured.Unstructured) bool {
	return res.GetKind() == tenantreconcile.GVKPersesDashboard.Kind && usageLogsPortalDatasourceName(res.GetName()) != ""
}

func usageLogsPortalDatasourceName(name string) string {
	switch name {
	case usageLogsPortalUserDashboardName:
		return usageLogsPortalMultiTenancyDatasourceName
	case usageLogsPortalAdminDashboardName:
		return usageLogsPortalAllDatasourceName
	case usageLogsPortalMultiTenancyDatasourceName, usageLogsPortalAllDatasourceName:
		return name
	default:
		return ""
	}
}

// ensureUsageLogsPortalCopyOwnership creates a new copy atomically. If an object
// with the same identity already exists, it is applied only when MaaS owns it.
// This prevents forced SSA from taking over a foreign object with a Portal name.
func (r *LifecycleReconciler) ensureUsageLogsPortalCopyOwnership(
	ctx context.Context,
	log logr.Logger,
	configUID types.UID,
	res *unstructured.Unstructured,
) (bool, types.UID, string, error) {
	created := res.DeepCopy()
	if err := r.Create(ctx, created); err == nil {
		return true, created.GetUID(), created.GetResourceVersion(), nil
	} else if !apierrors.IsAlreadyExists(err) {
		return false, "", "", fmt.Errorf("create %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
	}

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(res.GroupVersionKind())
	if err := r.Get(ctx, client.ObjectKeyFromObject(res), existing); err != nil {
		return false, "", "", fmt.Errorf("get %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
	}
	if !isOwnedByConfigOrController(existing, configUID) {
		log.Info("skipping unowned Portal usage-log copy",
			"kind", res.GetKind(), "name", res.GetName(), "namespace", res.GetNamespace())
		return false, "", "", nil
	}
	return true, existing.GetUID(), existing.GetResourceVersion(), nil
}

// usageLogsKustomizeDir selects the usage-logs kustomization.
// usageLogging true uses the usage-logs directory; false and omitted use dsci-managed.
func usageLogsKustomizeDir(base string, usageLogging bool) string {
	if usageLogging {
		return base
	}
	return filepath.Join(base, usageLogsDsciManagedKustomizeDir)
}

// deleteOwnedRenderedResources deletes resources from a rendered kustomize bundle
// that are owned by Config or labeled as managed by maas-controller. Unowned
// resources with the same names are left untouched (CWE-284).
func (r *LifecycleReconciler) deleteOwnedRenderedResources(
	ctx context.Context,
	log logr.Logger,
	cfg maasv1alpha1.Config,
	resources []unstructured.Unstructured,
	disabledFeature string,
) error {
	for _, resource := range resources {
		res := resource.DeepCopy()
		key := client.ObjectKeyFromObject(res)
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(res.GroupVersionKind())

		if err := r.Get(ctx, key, existing); err != nil {
			if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("get %s %s/%s before delete: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}

		if !isOwnedByConfigOrController(existing, cfg.UID) {
			log.V(1).Info("skipping deletion of unowned resource",
				"feature", disabledFeature,
				"kind", res.GetKind(), "name", res.GetName(), "namespace", res.GetNamespace())
			continue
		}

		uid := existing.GetUID()
		resourceVersion := existing.GetResourceVersion()
		preconditions := client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}
		if err := r.Delete(ctx, existing, preconditions); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("delete %s %s/%s: %w", res.GetKind(), res.GetNamespace(), res.GetName(), err)
		}
		log.V(1).Info("deleted controller-owned rendered resource",
			"feature", disabledFeature,
			"kind", res.GetKind(), "name", res.GetName(), "namespace", res.GetNamespace())
	}
	return nil
}

// isOwnedByConfigOrController verifies whether a resource is owned by the Config controller
// or has the trusted managed-by label. This prevents accidental deletion of pre-existing
// foreign resources with the same name (CWE-284).
func isOwnedByConfigOrController(obj client.Object, configUID types.UID) bool {
	// Check if owned by Config via OwnerReferences
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == configUID && ref.Controller != nil && *ref.Controller {
			return true
		}
	}

	// Check for trusted managed-by label
	labels := obj.GetLabels()
	if labels != nil && labels["app.kubernetes.io/managed-by"] == "maas-controller" {
		return true
	}

	return false
}

// patchPersesDatasourceURL expands short service references in PersesDatasource URLs to FQDNs.
// Rewrites URLs like "https://service-name:port" to "https://service-name.{namespace}.svc:port"
// using the datasource's deployed namespace. This allows YAML to use simple service references
// while ensuring they work correctly in any namespace.
func patchPersesDatasourceURL(res *unstructured.Unstructured) error {
	if res.GetKind() != tenantreconcile.GVKPersesDatasource.Kind {
		return nil
	}

	namespace := res.GetNamespace()
	if namespace == "" {
		// No namespace set, skip patching
		return nil
	}

	urlPath := []string{"spec", "config", "plugin", "spec", "proxy", "spec", "url"}
	url, found, err := unstructured.NestedString(res.Object, urlPath...)
	if err != nil {
		return fmt.Errorf("read datasource URL: %w", err)
	}
	if !found {
		// URL field doesn't exist in this datasource
		return nil
	}

	// Only patch if URL doesn't already have .svc (i.e., it's a short service reference)
	if !strings.Contains(url, ".svc") {
		// Pattern: https://service-name:port/path -> https://service-name.{namespace}.svc:port/path
		// Use regex to insert .{namespace}.svc before the port
		re := regexp.MustCompile(`(https?://[^:]+)(:\d+)`)
		patchedURL := re.ReplaceAllString(url, fmt.Sprintf("$1.%s.svc$2", namespace))

		if err := unstructured.SetNestedField(res.Object, patchedURL, urlPath...); err != nil {
			return fmt.Errorf("set datasource URL: %w", err)
		}
	}

	return nil
}

// maasAPILokiEnabled reports whether the usage-logs-loki Secret exists in the
// infra namespace, which enables the maas-api Loki proxy. A missing
// InfraNamespace leaves the feature off.
func (r *LifecycleReconciler) maasAPILokiEnabled(ctx context.Context, log logr.Logger) (bool, error) {
	if r.InfraNamespace == "" {
		return false, nil
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.InfraNamespace, Name: tenantreconcile.LokiReadSecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("usage-logs-loki Secret not found; Perses datasources keep rendered defaults",
				"name", tenantreconcile.LokiReadSecretName, "namespace", r.InfraNamespace)
			return false, nil
		}
		return false, fmt.Errorf("get Secret %s/%s: %w", r.InfraNamespace, tenantreconcile.LokiReadSecretName, err)
	}
	log.Info("usage-logs-loki Secret present; Portal usage-log copies use the maas-api Loki proxy")
	return true, nil
}

// patchPersesDatasourceMaaSAPILoki repoints the Portal-only usage-log
// PersesDatasources at the maas-api read-only Loki proxy. The admin datasource
// keeps the organization-wide view; the multi-tenancy datasource appends
// only_user=true for the caller-scoped view. The CA switches from a ConfigMap
// bundle to the service-ca.crt file mounted in every pod, which verifies
// maas-api's service-ca-signed serving certificate.
func patchPersesDatasourceMaaSAPILoki(res *unstructured.Unstructured) error {
	if res.GetKind() != tenantreconcile.GVKPersesDatasource.Kind {
		return nil
	}

	var onlyUser bool
	switch res.GetName() {
	case usageLogsPortalAllDatasourceName:
	case usageLogsPortalMultiTenancyDatasourceName:
		onlyUser = true
	default:
		return nil
	}

	url := usageLogsMaaSAPILokiDatasourceURL
	if onlyUser {
		url += "?only_user=true"
	}
	if err := unstructured.SetNestedField(res.Object, url, "spec", "config", "plugin", "spec", "proxy", "spec", "url"); err != nil {
		return fmt.Errorf("set datasource URL: %w", err)
	}

	// The remaining /loki/api/v1/* endpoint patterns are unchanged: the base
	// URL's /v1/logs path prefix routes them through the maas-api Loki proxy.
	caCert := map[string]any{
		"type":     "file",
		"certPath": usageLogsMaaSAPILokiCACertPath,
	}
	if err := unstructured.SetNestedMap(res.Object, caCert, "spec", "client", "tls", "caCert"); err != nil {
		return fmt.Errorf("set datasource CA cert: %w", err)
	}
	// The service-ca file verifies the serving cert; drop any leftover
	// configmap-specific fields and skip-verify flags on a best-effort basis.
	unstructured.RemoveNestedField(res.Object, "spec", "client", "tls", "caCert", "name")
	unstructured.RemoveNestedField(res.Object, "spec", "client", "tls", "insecureSkipVerify")

	return nil
}

// patchTenancyProxyImage sets the tenancy-proxy container image to RELATED_IMAGE_ODH_PYTHON_312_IMAGE
// if configured, otherwise uses DefaultUsageLogsTenancyProxyImage. This enables disconnected deployments
// to mirror the image while maintaining a code-defined default.
func patchTenancyProxyImage(res *unstructured.Unstructured) error {
	if res.GetKind() != "Deployment" || res.GetName() != usageLogsTenancyProxyDeploymentName {
		return nil
	}

	image := os.Getenv("RELATED_IMAGE_ODH_PYTHON_312_IMAGE")
	if image == "" {
		image = DefaultUsageLogsTenancyProxyImage
	}

	containers, found, err := unstructured.NestedSlice(res.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return fmt.Errorf("read containers in deployment: %w", err)
	}
	if !found {
		return errors.New("containers not found in usage-logs-tenancy-proxy deployment")
	}

	for i, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok || cm["name"] != usageLogsTenancyProxyContainerName {
			continue
		}
		cm["image"] = image
		containers[i] = cm
		return unstructured.SetNestedSlice(res.Object, containers, "spec", "template", "spec", "containers")
	}

	return errors.New("proxy container not found in usage-logs-tenancy-proxy deployment")
}

// tenantsHealthReason enumerates reasons used for ConfigConditionTenantsHealthy.
type tenantsHealthReason string

// Tenant health aggregation reasons (ADR ODH-ADR-MS-0003 three-state model).
const (
	tenantsHealthReasonAllTenantsHealthy tenantsHealthReason = "AllTenantsHealthy"
	tenantsHealthReasonTenantsDegraded   tenantsHealthReason = "TenantsDegraded"
	tenantsHealthReasonTenantsBlocked    tenantsHealthReason = "TenantsBlocked"
	tenantsHealthReasonNoTenantsFound    tenantsHealthReason = "NoTenantsFound"
)

// conditionMessageMaxLen is the maximum length enforced by the Kubernetes condition message
// schema (maxLength: 32768). Messages that exceed this limit are truncated on a valid UTF-8
// rune boundary and suffixed with "…" so the stored value is always within spec.
const conditionMessageMaxLen = 32768

func truncateConditionMessage(msg string) string {
	return truncateMessage(msg, conditionMessageMaxLen)
}

// truncateMessage truncates msg to at most maxLen bytes on a UTF-8 boundary, suffixed with "…".
func truncateMessage(msg string, maxLen int) string {
	if len(msg) <= maxLen {
		return msg
	}
	const suffix = "…"
	limit := maxLen - len(suffix)
	truncated := msg[:limit]
	// Walk back until the prefix is valid UTF-8. This handles both continuation
	// bytes and incomplete leading bytes (e.g. 0xE2 without its two following
	// bytes) that may appear at the truncation boundary.
	for len(truncated) > 0 && !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated + suffix
}

// syncModuleStatus aggregates the Ready condition from the default AITenant and the default
// MaasTenantConfig into Config.Status.Conditions so that the platform operator (DSC) can
// surface configuration errors (e.g. missing gateway, missing postgres secret) without
// watching MaaS operands directly.
func (r *LifecycleReconciler) syncModuleStatus(ctx context.Context, cfg *maasv1alpha1.Config) error {
	if cfg == nil || cfg.UID == "" {
		return nil
	}

	// Fetch the default AITenant.
	var aitenantReady bool
	var aitenantMsg string
	if r.AITenantNamespace != "" {
		aitenantKey := client.ObjectKey{Name: tenantreconcile.DefaultAITenantName, Namespace: r.AITenantNamespace}
		var aitenant maasv1alpha1.AITenant
		switch err := r.Get(ctx, aitenantKey, &aitenant); {
		case err == nil:
			aitenantReady = apimeta.IsStatusConditionTrue(aitenant.Status.Conditions, maasv1alpha1.AITenantConditionReady)
			if !aitenantReady {
				if cond := apimeta.FindStatusCondition(aitenant.Status.Conditions, maasv1alpha1.AITenantConditionReady); cond != nil {
					aitenantMsg = cond.Message
				} else {
					aitenantMsg = fmt.Sprintf("AITenant phase=%s", aitenant.Status.Phase)
				}
			}
		case apierrors.IsNotFound(err):
			aitenantMsg = "default AITenant not yet created"
		default:
			return fmt.Errorf("get default AITenant for module status: %w", err)
		}
	} else {
		aitenantReady = true // AITenant namespace not configured; skip the check.
	}

	// Fetch the default MaasTenantConfig.
	var tenantReady bool
	var tenantMsg string
	if r.TenantSubscriptionNamespace != "" {
		tKey := client.ObjectKey{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: r.TenantSubscriptionNamespace}
		var tenant maasv1alpha1.MaasTenantConfig
		switch err := r.Get(ctx, tKey, &tenant); {
		case err == nil:
			tenantReady = apimeta.IsStatusConditionTrue(tenant.Status.Conditions, tenantreconcile.ReadyConditionType)
			if !tenantReady {
				if cond := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ReadyConditionType); cond != nil {
					tenantMsg = cond.Message
				} else {
					tenantMsg = fmt.Sprintf("MaasTenantConfig phase=%s", tenant.Status.Phase)
				}
			}
		case apierrors.IsNotFound(err):
			tenantMsg = "default MaasTenantConfig not yet created"
		default:
			return fmt.Errorf("get default MaasTenantConfig for module status: %w", err)
		}
	} else {
		tenantReady = true // namespace not configured; skip the check.
	}

	readyStatus := metav1.ConditionTrue
	readyReason := "AllOperandsReady"
	readyMessage := "Default AITenant and tenant configuration are ready"
	if !aitenantReady || !tenantReady {
		readyStatus = metav1.ConditionFalse
		readyReason = "OperandNotReady"
		var parts []string
		if !aitenantReady && aitenantMsg != "" {
			parts = append(parts, "AITenant: "+aitenantMsg)
		}
		if !tenantReady && tenantMsg != "" {
			parts = append(parts, "MaasTenantConfig: "+tenantMsg)
		}
		if len(parts) > 0 {
			readyMessage = truncateConditionMessage(strings.Join(parts, "; "))
		} else {
			readyMessage = "one or more MaaS operands are not ready"
		}
	}

	base := cfg.DeepCopy()
	apimeta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
		Type:               tenantreconcile.ReadyConditionType,
		Status:             readyStatus,
		Reason:             readyReason,
		Message:            readyMessage,
		ObservedGeneration: cfg.Generation,
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Status().Patch(ctx, cfg, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch Config status: %w", err)
	}
	return nil
}

// syncTenantsHealth aggregates the Ready condition from all AITenant CRs across the cluster
// into a TenantsHealthy condition on Config.Status using the ADR ODH-ADR-MS-0003 three-state
// model so that the platform operator (ai-gateway-operator / DSC) can observe per-tenant
// health without listing MaaS operands directly.
func (r *LifecycleReconciler) syncTenantsHealth(ctx context.Context, cfg *maasv1alpha1.Config) error {
	if cfg == nil || cfg.UID == "" {
		return nil
	}

	var allTenants maasv1alpha1.AITenantList
	if err := r.List(ctx, &allTenants, client.InNamespace(r.AITenantNamespace)); err != nil {
		return fmt.Errorf("list AITenants for tenant health aggregation: %w", err)
	}

	base := cfg.DeepCopy()

	if len(allTenants.Items) == 0 {
		apimeta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
			Type:               maasv1alpha1.ConfigConditionTenantsHealthy,
			Status:             metav1.ConditionTrue,
			Reason:             string(tenantsHealthReasonNoTenantsFound),
			Message:            "no AITenant resources found",
			ObservedGeneration: cfg.Generation,
		})
		if err := r.Status().Patch(ctx, cfg, client.MergeFrom(base)); err != nil {
			return fmt.Errorf("patch Config TenantsHealthy status: %w", err)
		}
		return nil
	}

	var unhealthy []string
	total := len(allTenants.Items)
	for i := range allTenants.Items {
		at := &allTenants.Items[i]
		if !apimeta.IsStatusConditionTrue(at.Status.Conditions, maasv1alpha1.AITenantConditionReady) {
			unhealthy = append(unhealthy, at.Namespace+"/"+at.Name)
		}
	}

	var cond metav1.Condition
	switch {
	case len(unhealthy) == 0:
		cond = metav1.Condition{
			Type:               maasv1alpha1.ConfigConditionTenantsHealthy,
			Status:             metav1.ConditionTrue,
			Reason:             string(tenantsHealthReasonAllTenantsHealthy),
			Message:            fmt.Sprintf("all %d tenant(s) healthy", total),
			ObservedGeneration: cfg.Generation,
		}
	case len(unhealthy) == total:
		cond = metav1.Condition{
			Type:               maasv1alpha1.ConfigConditionTenantsHealthy,
			Status:             metav1.ConditionFalse,
			Reason:             string(tenantsHealthReasonTenantsBlocked),
			Message:            truncateConditionMessage(fmt.Sprintf("all %d tenant(s) unhealthy: %s", total, formatTenantList(unhealthy, 5))),
			ObservedGeneration: cfg.Generation,
		}
	default:
		cond = metav1.Condition{
			Type:               maasv1alpha1.ConfigConditionTenantsHealthy,
			Status:             metav1.ConditionFalse,
			Reason:             string(tenantsHealthReasonTenantsDegraded),
			Message:            truncateConditionMessage(fmt.Sprintf("%d of %d tenant(s) unhealthy: %s", len(unhealthy), total, formatTenantList(unhealthy, 5))),
			ObservedGeneration: cfg.Generation,
		}
	}

	apimeta.SetStatusCondition(&cfg.Status.Conditions, cond)
	if err := r.Status().Patch(ctx, cfg, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch Config TenantsHealthy status: %w", err)
	}
	return nil
}

func formatTenantList(tenants []string, maxItems int) string {
	if len(tenants) <= maxItems {
		return strings.Join(tenants, ", ")
	}
	return strings.Join(tenants[:maxItems], ", ") + fmt.Sprintf(" (and %d more)", len(tenants)-maxItems)
}

// enqueueLokiReadSecret schedules the lifecycle reconcile when the Secret that
// switches the shared Perses datasources changes in the infrastructure namespace.
func (r *LifecycleReconciler) enqueueLokiReadSecret(_ context.Context, obj client.Object) []reconcile.Request {
	if r.InfraNamespace == "" || obj.GetNamespace() != r.InfraNamespace || obj.GetName() != tenantreconcile.LokiReadSecretName {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: r.DeploymentNS,
		Name:      r.DeploymentName,
	}}}
}

func (r *LifecycleReconciler) enqueueSelf(_ context.Context, _ client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: r.DeploymentNS,
		Name:      r.DeploymentName,
	}}}
}

func (r *LifecycleReconciler) isUsageLogsPortalDatasource(obj client.Object) bool {
	return obj.GetNamespace() == r.MonitoringNamespace && isUsageLogsPortalDatasourceName(obj.GetName())
}

func (r *LifecycleReconciler) isUsageLogsPortalDashboardWatch(obj client.Object) bool {
	return obj.GetNamespace() == r.MonitoringNamespace &&
		(obj.GetName() == usageLogsPortalUserDashboardName || obj.GetName() == usageLogsPortalAdminDashboardName)
}

// SetupWithManager registers the lifecycle controller and its platform resource watches.
func (r *LifecycleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	selfOnly := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetName() == r.DeploymentName && o.GetNamespace() == r.DeploymentNS
	})
	cfgSingleton := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetName() == maasv1alpha1.ConfigInstanceName
	})
	defaultTenant := predicate.NewPredicateFuncs(func(o client.Object) bool {
		if r.TenantSubscriptionNamespace == "" {
			return false
		}
		return o.GetNamespace() == r.TenantSubscriptionNamespace && o.GetName() == maasv1alpha1.MaasTenantConfigInstanceName
	})
	// Watch all AITenants so that both the default tenant link
	// (ensureDefaultAITenantReferencesConfig) and the cross-tenant health
	// aggregation (syncTenantsHealth) stay current.

	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&appsv1.Deployment{}, builder.WithPredicates(selfOnly)).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueLokiReadSecret),
		).
		Watches(
			&maasv1alpha1.Config{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(cfgSingleton),
		).
		Watches(
			&maasv1alpha1.MaasTenantConfig{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(defaultTenant),
		).
		Watches(
			&maasv1alpha1.AITenant{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(aitenantReadyChanged()),
		).
		// Re-reconcile when optional operator CRDs (e.g. Perses from COO) are installed
		// so that resources previously skipped due to missing CRDs are applied immediately.
		// Metadata-only: avoids caching full CRD objects (50–200KB each with OpenAPI schemas).
		WatchesMetadata(
			crdPartialMetadata(),
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(crdInOptionalAPIGroup()),
		).
		// Watch managed usage-log resources so deletions/modifications trigger reconciliation
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return o.GetNamespace() == r.MonitoringNamespace &&
					o.GetLabels()["app.kubernetes.io/managed-by"] == "maas-controller"
			})),
		).
		Watches(
			&rbacv1.ClusterRoleBinding{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return o.GetLabels()["app.kubernetes.io/managed-by"] == "maas-controller"
			})),
		).
		Watches(
			&netwv1.NetworkPolicy{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return o.GetNamespace() == r.MonitoringNamespace &&
					o.GetLabels()["app.kubernetes.io/managed-by"] == "maas-controller"
			})),
		).
		// Watch maas-discovery Deployment for reconvergence on external changes
		Watches(
			&appsv1.Deployment{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: r.DeploymentNS,
					Name:      r.DeploymentName,
				}}}
			}),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				discoveryNS := r.DiscoveryNamespace
				if discoveryNS == "" {
					discoveryNS = r.DeploymentNS
				}
				return o.GetName() == discoveryDeploymentName && o.GetNamespace() == discoveryNS
			})),
		)

	persesWatches := []struct {
		gvk     schema.GroupVersionKind
		crdName string
		matches func(client.Object) bool
	}{
		{
			gvk:     tenantreconcile.GVKPersesDatasource,
			crdName: persesDatasourceCRDName,
			matches: r.isUsageLogsPortalDatasource,
		},
		{
			gvk:     tenantreconcile.GVKPersesDashboard,
			crdName: persesDashboardCRDName,
			matches: r.isUsageLogsPortalDashboardWatch,
		},
	}

	persesCRDsInstalled := make([]bool, len(persesWatches))
	for index, persesWatch := range persesWatches {
		persesCRDsInstalled[index] = crdExists(context.Background(), mgr.GetAPIReader(), persesWatch.crdName)
		if persesCRDsInstalled[index] {
			watchObject := &unstructured.Unstructured{}
			watchObject.SetGroupVersionKind(persesWatch.gvk)
			controllerBuilder = controllerBuilder.Watches(
				watchObject,
				handler.EnqueueRequestsFromMapFunc(r.enqueueSelf),
				builder.WithPredicates(predicate.NewPredicateFuncs(persesWatch.matches)),
			)
		}
	}

	lifecycleController, err := controllerBuilder.Build(r)
	if err != nil {
		return err
	}
	for index, persesWatch := range persesWatches {
		if persesCRDsInstalled[index] {
			continue
		}
		if err := registerWatchWhenCRDAppears(lifecycleController, mgr, persesWatch.crdName, func() source.Source {
			watchObject := &unstructured.Unstructured{}
			watchObject.SetGroupVersionKind(persesWatch.gvk)
			return source.Kind[client.Object](mgr.GetCache(), watchObject,
				handler.EnqueueRequestsFromMapFunc(r.enqueueSelf),
				predicate.NewPredicateFuncs(persesWatch.matches),
			)
		}); err != nil {
			return err
		}
	}
	return nil
}

// aitenantReadyChanged admits an AITenant event only when the Ready condition
// status changes or generation changes. Create, Delete, and Generic events pass
// by default so that adding or removing a tenant re-runs health aggregation.
func aitenantReadyChanged() predicate.Predicate {
	readyStatus := func(o client.Object) metav1.ConditionStatus {
		at, ok := o.(*maasv1alpha1.AITenant)
		if !ok {
			return metav1.ConditionUnknown
		}
		if cond := apimeta.FindStatusCondition(at.Status.Conditions, maasv1alpha1.AITenantConditionReady); cond != nil {
			return cond.Status
		}
		return metav1.ConditionUnknown
	}
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if readyStatus(e.ObjectOld) != readyStatus(e.ObjectNew) {
				return true
			}
			return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
		},
	}
}

// crdInOptionalAPIGroup matches CRDs belonging to optional platform operator API groups
// (e.g. perses.dev from COO). CRD names follow the pattern "<plural>.<group>", so a
// suffix check is sufficient to identify the group without parsing the spec.
func crdInOptionalAPIGroup() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		for group := range OptionalAPIGroups {
			if strings.HasSuffix(o.GetName(), "."+group) {
				return true
			}
		}
		return false
	})
}
