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
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	netwv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// TenantReconciler reconciles the MaasTenantConfig CR (platform singleton).
// Platform manifest logic follows the ODH operator's component deploy pattern (kustomize + post-render + SSA apply).
// The MaasTenantConfig CR is the runtime object; DSC.modelsAsService controls only enablement.
type TenantReconciler struct {
	client.Client
	// APIReader bypasses the informer cache for migration safety decisions that
	// must observe current ExternalModel and IPP ConfigMap state.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// OperatorNamespace overrides POD_NAMESPACE / WATCH_NAMESPACE when discovering namespaced platform workloads (tests).
	OperatorNamespace string
	// ManifestPath is the directory containing kustomization.yaml for the ODH maas-api overlay (e.g. maas-api/deploy/overlays/odh).
	ManifestPath string
	// AppNamespace is the namespace where maas-api workloads are deployed (--infra-namespace,
	// default opendatahub for ODH, redhat-ods-applications for RHOAI).
	// Used by appNamespaceForTenant() and isProtectedNamespace().
	AppNamespace string
	// ControllerNamespace is the namespace where maas-controller runs (--controller-namespace).
	// Used for automatic legacy cleanup when infrastructure namespace differs from controller namespace.
	ControllerNamespace string
	// TenantNamespace is the namespace where MaasTenantConfig lives (--maas-subscription-namespace, default models-as-a-service).
	TenantNamespace string
	// GatewayName is the name of the Gateway resource resolved from cmd/manager flags.
	GatewayName string
	// GatewayNamespace is the namespace of the Gateway resource resolved from cmd/manager flags.
	GatewayNamespace string
	// cleanupOnce ensures legacy maas-api cleanup runs at most once per controller lifetime
	cleanupOnce sync.Once
	// cleanupMu protects cleanupCompleted
	cleanupMu sync.Mutex
	// cleanupCompleted tracks whether legacy cleanup succeeded
	cleanupCompleted bool
	// ClusterAudience is the OIDC audience resolved at startup (auto-detected issuer or default).
	ClusterAudience string
	// ClusterID is the kube-system namespace UID used to namespace shared-database state.
	ClusterID string
	// TenantNamespaceDiscoveryEnabled allows reconciling MaasTenantConfig CRs across all namespaces
	// instead of only TenantNamespace (enables AITenant multi-tenancy).
	TenantNamespaceDiscoveryEnabled bool
	// MetadataCacheTTL is the TTL in seconds for Authorino metadata HTTP caching.
	// Applies to apiKeyValidation and subscription-info metadata evaluators.
	MetadataCacheTTL int64
	// SubscriptionIdentityMode controls strict-phase cache safety for gateway policies.
	SubscriptionIdentityMode string
	// MonitoringNamespace is the namespace where the platform monitoring stack is deployed.
	MonitoringNamespace string
	// UsageLogsManifestPath is the directory containing usage-logs kustomize manifests
	// (--usage-logs-manifest-path). The EnvoyFilter YAML is resolved from this path at reconcile time.
	UsageLogsManifestPath string
	// Recorder emits events on the MaasTenantConfig about its payload-processing EnvoyFilter.
	Recorder events.EventRecorder
}

// Tenant platform pipeline — resources the TenantReconciler creates and manages on behalf of maas-api.
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=maastenantconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=configs,verbs=get;list;watch
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=maastenantconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;patch;update;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch
// +kubebuilder:rbac:groups=dscinitialization.opendatahub.io,resources=dscinitializations,verbs=get;list;watch
// +kubebuilder:rbac:groups=operator.authorino.kuadrant.io,resources=authorinos,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuadrant.io,resources=ratelimitpolicies,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=extensions.kuadrant.io,resources=telemetrypolicies,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=networking.istio.io,resources=destinationrules,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=networking.istio.io,resources=envoyfilters,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=extensions.istio.io,resources=wasmplugins,verbs=get
// +kubebuilder:rbac:groups=telemetry.istio.io,resources=telemetries,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=podmonitors;servicemonitors,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;patch;delete

// clusterroles/clusterrolebindings: TenantReconciler SSA-applies the maas-api and payload-processing-reader
// ClusterRoles. The API-server escalation check requires the applying SA to already hold every permission those
// ClusterRoles grant — which is why secrets get;list;watch must remain unrestricted (payload-processing-reader
// grants unrestricted get on secrets; Kubernetes also does not support resourceNames on list/watch).
// The client-side predicate watchedPlatformSecrets() filters informer events to
// maas-db-config and usage-logs-loki only.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;patch;delete

// Escalation-check mirror for maas-api ClusterRole — maas-controller must hold every verb it grants.
// namespaces create: bootstrap the subscription namespace at startup (ensureSubscriptionNamespaceWithClient).
// endpoints, pods: used by controller for service discovery and health checks.
// tokenreviews, subjectaccessreviews: required by maas-api for bound SA token
// projection and access checks. maasmodelrefs/maassubscriptions: read-only cross-reconciler references.
// gateways, routes: NOT included here - maas-api gets these via its own ClusterRole, not escalated from controller.
// +kubebuilder:rbac:groups="",resources=endpoints,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasmodelrefs,verbs=get;list;watch
// +kubebuilder:rbac:groups=maas.opendatahub.io,resources=maassubscriptions,verbs=get;list;watch
// aiguardrails: read by the maas-api guardrail resolver (aitenants/maastenantconfigs are covered by full-verb rules).
// +kubebuilder:rbac:groups=aigateway.opendatahub.io,resources=aiguardrails,verbs=get;list;watch

// Escalation-check mirror for payload-processing-reader ClusterRole — maas-controller must hold every verb it grants.
// +kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels;externalproviders,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels/status;externalproviders/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels/finalizers;externalproviders/finalizers,verbs=update
// +kubebuilder:rbac:groups=networking.istio.io,resources=serviceentries,verbs=delete

// Reconcile drives the MaasTenantConfig platform lifecycle. ODH deploys maas-controller; the controller
// owns the full deploy pipeline via the MaasTenantConfig CR (no standalone ModelsAsService instance CR exists).
func (r *TenantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = oteljson.IntoContext(ctx)
	result, err := r.reconcile(ctx, req)
	if apierrors.IsConflict(err) && isMaasTenantConfigConflict(err, req) {
		// Stale-cache conflict on the MaasTenantConfig itself: the in-memory object's
		// UID/ResourceVersion diverged from etcd (e.g. deleted and recreated between
		// Get and Status.Update). Retry after a short fixed delay without surfacing an
		// error, so controller-runtime doesn't log "Reconciler error" or apply its
		// exponential back-off; by then the informer has caught up and the next
		// reconcile reads a fresh copy. Conflicts on child resources are propagated unchanged.
		oteljson.FromContext(ctx).V(1).Info("requeuing after stale-cache conflict on MaasTenantConfig", "error", err)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return result, err
}

// isMaasTenantConfigConflict returns true when the conflict error originates from
// the MaasTenantConfig being reconciled (identified by object name in the Status
// details), as opposed to a conflict on a child resource managed by the reconciler.
func isMaasTenantConfigConflict(err error, req ctrl.Request) bool {
	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	details := statusErr.ErrStatus.Details
	return details != nil && details.Name == req.Name
}

const openshiftAuthenticationClusterName = "cluster"

func (r *TenantReconciler) enqueueDefaultTenant(_ context.Context, _ client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: r.TenantNamespace,
	}}}
}

func (r *TenantReconciler) enqueueTenantForAITenant(_ context.Context, obj client.Object) []reconcile.Request {
	aitenant, ok := obj.(*maasv1alpha1.AITenant)
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Name:      maasv1alpha1.MaasTenantConfigInstanceName,
		Namespace: tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, r.TenantNamespace),
	}}}
}

// mapConfigToMaasTenantConfigs maps a Config change to reconcile requests for MaasTenantConfig
// resources so platform operands stay aligned with the cluster Config.
func (r *TenantReconciler) mapConfigToMaasTenantConfigs(ctx context.Context, _ client.Object) []reconcile.Request {
	if !r.TenantNamespaceDiscoveryEnabled {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: r.TenantNamespace,
		}}}
	}

	var tenantList maasv1alpha1.MaasTenantConfigList
	if err := r.List(ctx, &tenantList); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list MaasTenantConfigs for Config change mapping")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(tenantList.Items))
	for i := range tenantList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&tenantList.Items[i]),
		})
	}
	return requests
}

// crdLabeledForMaaSComponent matches CRDs labeled app.opendatahub.io/modelsasservice=true.
func crdLabeledForMaaSComponent() predicate.Predicate {
	key := tenantreconcile.LabelODHAppPrefix + "/" + tenantreconcile.ComponentName
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		l := o.GetLabels()
		return l != nil && l[key] == "true"
	})
}

// watchedPlatformSecrets matches Secrets whose lifecycle must trigger a tenant
// platform reconcile: maas-db-config gates maas-api startup, and usage-logs-loki
// toggles the maas-api Loki read proxy (LOKI_READ_ENDPOINT).
func watchedPlatformSecrets() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		name := o.GetName()
		return name == tenantreconcile.MaaSDBSecretName || name == tenantreconcile.LokiReadSecretName
	})
}

// inTenantWorkNamespaces limits watches to the namespaces where tenant config children live,
// avoiding cluster-wide informer noise on busy clusters.
func (r *TenantReconciler) inTenantWorkNamespaces() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		ns := o.GetNamespace()
		return ns == r.AppNamespace || ns == r.TenantNamespace || ns == r.operatorNamespace()
	})
}

// inTenantPlatformNamespaces extends inTenantWorkNamespaces with the gateway namespace
// where payload-processing NetworkPolicies are reconciled.
func (r *TenantReconciler) inTenantPlatformNamespaces() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		ns := o.GetNamespace()
		return ns == r.AppNamespace || ns == r.TenantNamespace || ns == r.GatewayNamespace || ns == r.operatorNamespace()
	})
}

// managedTenantNetworkPolicy matches operand NetworkPolicies owned by TenantReconciler.
func managedTenantNetworkPolicy() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		return isManagedTenantNetworkPolicyLabels(o.GetLabels())
	})
}

func isManagedTenantNetworkPolicyLabels(labels map[string]string) bool {
	if labels == nil {
		return false
	}
	if labels[tenantreconcile.LabelODHAppPrefix+"/"+tenantreconcile.ComponentName] == "true" {
		return true
	}
	switch labels["app.kubernetes.io/part-of"] {
	case "models-as-a-service", "maas":
		return true
	}
	return labels[tenantreconcile.LabelTenantName] != "" || labels[tenantreconcile.LabelTenantNamespace] != ""
}

func (r *TenantReconciler) isTenantPlatformNamespace(ns string) bool {
	return ns == r.AppNamespace || ns == r.TenantNamespace || ns == r.GatewayNamespace || ns == r.operatorNamespace()
}

func (r *TenantReconciler) mapNetworkPolicyToMaasTenantConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	np, ok := obj.(*netwv1.NetworkPolicy)
	if !ok {
		return nil
	}
	if !r.isTenantPlatformNamespace(np.GetNamespace()) || !isManagedTenantNetworkPolicyLabels(np.GetLabels()) {
		return nil
	}
	return r.enqueueLabeledTenant(ctx, obj)
}

// mapPluginsConfigMapToMaasTenantConfigs enqueues the tenant whose ipp response modes the
// plugins ConfigMap decides, so adding or removing a response plugin re-renders the
// payload-processing EnvoyFilter.
func (r *TenantReconciler) mapPluginsConfigMapToMaasTenantConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || !r.isTenantPlatformNamespace(cm.GetNamespace()) || !isIPPPluginsConfigMap(cm) {
		return nil
	}
	return r.enqueueLabeledTenant(ctx, obj)
}

// enqueueLabeledTenant enqueues the tenant named by obj's tenant-namespace tracking label
// when namespace discovery is on, and the default tenant otherwise.
func (r *TenantReconciler) enqueueLabeledTenant(ctx context.Context, obj client.Object) []reconcile.Request {
	if r.TenantNamespaceDiscoveryEnabled {
		tenantNs := obj.GetLabels()[tenantreconcile.LabelTenantNamespace]
		if tenantNs != "" {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{
				Name:      maasv1alpha1.MaasTenantConfigInstanceName,
				Namespace: tenantNs,
			}}}
		}
	}
	return r.enqueueDefaultTenant(ctx, obj)
}

// isIPPPluginsConfigMap matches a tenant's IPP plugins ConfigMap by name and by the IPP
// config key; ai-gateway-controller writes praxis ConfigMaps under the same names.
func isIPPPluginsConfigMap(obj client.Object) bool {
	cm, ok := obj.(*corev1.ConfigMap)
	return ok && tenantreconcile.IsPayloadProcessingPluginsConfigMapName(cm.GetName()) &&
		tenantreconcile.HasIPPProcessingConfig(cm)
}

// ippPluginsConfigMapChanged passes events for IPP plugins ConfigMaps. An update passes when
// either side is one, so removing the IPP config also re-renders. ConfigMap edits do not
// bump metadata.generation, so no generation predicate applies.
func ippPluginsConfigMapChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isIPPPluginsConfigMap(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isIPPPluginsConfigMap(e.ObjectOld) || isIPPPluginsConfigMap(e.ObjectNew)
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return isIPPPluginsConfigMap(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return isIPPPluginsConfigMap(e.Object) },
	}
}

func authenticationClusterSingleton() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetName() == openshiftAuthenticationClusterName
	})
}

func configResourceDefault() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetName() == maasv1alpha1.ConfigInstanceName
	})
}

// SetupWithManager registers the MaasTenantConfig controller.
func (r *TenantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("maas-tenant-controller")
	}

	b := ctrl.NewControllerManagedBy(mgr).
		For(&maasv1alpha1.MaasTenantConfig{}, builder.WithPredicates(
			predicate.Or(
				predicate.GenerationChangedPredicate{},
				// E2E / ai-gateway-controller praxis handoff sets payload-processing
				// annotations without spec changes; reconcile must refresh Ready status.
				predicate.AnnotationChangedPredicate{},
			),
		)).
		Watches(
			&maasv1alpha1.Config{},
			handler.EnqueueRequestsFromMapFunc(r.mapConfigToMaasTenantConfigs),
			builder.WithPredicates(configResourceDefault()),
		).
		Watches(
			&maasv1alpha1.AITenant{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueTenantForAITenant),
		).
		Watches(
			&gatewayapiv1.Gateway{},
			handler.EnqueueRequestsFromMapFunc(r.mapGatewayToMaasTenantConfigs),
			builder.WithPredicates(predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.AnnotationChangedPredicate{},
			)),
		).
		WatchesMetadata(
			crdPartialMetadata(),
			handler.EnqueueRequestsFromMapFunc(r.enqueueDefaultTenant),
			builder.WithPredicates(crdLabeledForMaaSComponent()),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueDefaultTenant),
			builder.WithPredicates(watchedPlatformSecrets(), r.inTenantWorkNamespaces()),
		).
		Watches(
			&netwv1.NetworkPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.mapNetworkPolicyToMaasTenantConfigs),
			builder.WithPredicates(r.inTenantPlatformNamespaces(), managedTenantNetworkPolicy()),
		).
		// The plugins ConfigMap decides the ipp response modes in the payload-processing
		// EnvoyFilter. The IPP itself still loads it only on restart.
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.mapPluginsConfigMapToMaasTenantConfigs),
			builder.WithPredicates(r.inTenantPlatformNamespaces(), ippPluginsConfigMapChanged()),
		).
		// A route that serves the Batch API gets the tenant's batch creation limit.
		Watches(
			&gatewayapiv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.mapHTTPRouteToMaasTenantConfigs),
			builder.WithPredicates(batchRouteChanged()),
		).
		// Tenants that share a Batch API route report it when their creation limits
		// differ, so a change of one tenant's limit reaches the others on such a route.
		Watches(
			&maasv1alpha1.MaasTenantConfig{},
			handler.EnqueueRequestsFromMapFunc(r.mapMaasTenantConfigToRouteSharers),
			builder.WithPredicates(batchCreationRateChanged()),
		)

	const authCRD = "authentications.config.openshift.io"
	authExists := crdExists(ctx, mgr.GetAPIReader(), authCRD)
	if authExists {
		authMeta := &metav1.PartialObjectMetadata{}
		authMeta.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "config.openshift.io",
			Version: "v1",
			Kind:    "Authentication",
		})
		b = b.WatchesMetadata(
			authMeta,
			handler.EnqueueRequestsFromMapFunc(r.enqueueDefaultTenant),
			builder.WithPredicates(authenticationClusterSingleton()),
		)
	} else {
		ctrl.Log.Info("Authentication CRD not registered; skipping static watch")
	}

	const dsciCRD = "dscinitializations.dscinitialization.opendatahub.io"
	dsciExists := crdExists(ctx, mgr.GetAPIReader(), dsciCRD)
	if dsciExists {
		dsci := &unstructured.Unstructured{}
		dsci.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "dscinitialization.opendatahub.io",
			Version: "v1",
			Kind:    "DSCInitialization",
		})
		b = b.Watches(
			dsci,
			handler.EnqueueRequestsFromMapFunc(r.enqueueDefaultTenant),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		)
	} else {
		ctrl.Log.Info("DSCInitialization CRD not registered; skipping static watch")
	}

	c, err := b.Build(r)
	if err != nil {
		return err
	}

	// No dynamic watch for Authentication CRD: it ships with OpenShift itself,
	// so it is either present at boot (OCP) or will never appear (xKS).

	if !dsciExists {
		if err := registerWatchWhenCRDAppears(c, mgr, dsciCRD, func() source.Source {
			dsci := &unstructured.Unstructured{}
			dsci.SetGroupVersionKind(schema.GroupVersionKind{
				Group: "dscinitialization.opendatahub.io", Version: "v1", Kind: "DSCInitialization",
			})
			return source.Kind(mgr.GetCache(), dsci,
				handler.TypedEnqueueRequestsFromMapFunc[*unstructured.Unstructured](
					func(ctx context.Context, obj *unstructured.Unstructured) []reconcile.Request {
						return r.enqueueDefaultTenant(ctx, obj)
					},
				),
				predicate.TypedResourceVersionChangedPredicate[*unstructured.Unstructured]{},
			)
		}); err != nil {
			return fmt.Errorf("failed to register CRD watcher for DSCInitialization: %w", err)
		}
	}

	return nil
}

// batchRouteChanged passes HTTPRoute events that can add or remove a Batch API route. An
// update passes when either side is one, so a route that stops being one loses its
// policy, and only when its spec or the Gateways that accept it changed: other status
// updates, such as the conditions Kuadrant writes, change neither.
func batchRouteChanged() predicate.Predicate {
	batchRoute := func(obj client.Object) (*gatewayapiv1.HTTPRoute, bool) {
		route, ok := obj.(*gatewayapiv1.HTTPRoute)
		return route, ok && isBatchRoute(route)
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { _, ok := batchRoute(e.Object); return ok },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRoute, wasBatch := batchRoute(e.ObjectOld)
			newRoute, isBatch := batchRoute(e.ObjectNew)
			if !wasBatch && !isBatch {
				return false
			}
			return oldRoute.GetGeneration() != newRoute.GetGeneration() ||
				!acceptedRouteParents(oldRoute).Equal(acceptedRouteParents(newRoute))
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { _, ok := batchRoute(e.Object); return ok },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// batchCreationRateChanged passes MaasTenantConfig events that change which creation limit
// a tenant has: a new or deleted tenant, and an update of the limit.
func batchCreationRateChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldTenant, okOld := e.ObjectOld.(*maasv1alpha1.MaasTenantConfig)
			newTenant, okNew := e.ObjectNew.(*maasv1alpha1.MaasTenantConfig)
			return okOld && okNew && !sameBatchCreationRate(batchCreationRate(oldTenant), batchCreationRate(newTenant))
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// mapMaasTenantConfigToRouteSharers maps a tenant to the other tenants on a shared Batch
// API route: one that more than one Gateway accepted, or whose Gateway more than one
// tenant uses. Only those tenants report another tenant's limit, so without such a route
// a tenant event reconciles no other tenant. Whether the limits differ is decided in
// their reconcile.
//
// The Gateways are counted as well as the tenants because a deleted tenant may no longer
// resolve to its Gateway, and the tenant it shared the route with still has to drop its
// warning.
func (r *TenantReconciler) mapMaasTenantConfigToRouteSharers(ctx context.Context, obj client.Object) []reconcile.Request {
	var routes gatewayapiv1.HTTPRouteList
	if err := r.List(ctx, &routes); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list HTTPRoutes for a batch creation limit change")
		return nil
	}
	var requests []reconcile.Request
	for i := range routes.Items {
		route := &routes.Items[i]
		if !isBatchRoute(route) {
			continue
		}
		gateways := acceptedRouteParents(route)
		var tenants []reconcile.Request
		for gateway := range gateways {
			for _, request := range r.maasTenantConfigsForGateway(ctx, gateway) {
				if !slices.Contains(tenants, request) {
					tenants = append(tenants, request)
				}
			}
		}
		if gateways.Len() < 2 && len(tenants) < 2 {
			continue
		}
		for _, request := range tenants {
			if request.Namespace != obj.GetNamespace() && !slices.Contains(requests, request) {
				requests = append(requests, request)
			}
		}
	}
	return requests
}

// mapHTTPRouteToMaasTenantConfigs maps a route to the tenants whose Gateway it attaches to
// or has a status from. A route moved off a Gateway keeps that Gateway's status entry
// until the Gateway's controller removes it, and only then does the tenant delete its
// policy: the route as it was before that update names the Gateway in its status alone.
func (r *TenantReconciler) mapHTTPRouteToMaasTenantConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayapiv1.HTTPRoute)
	if !ok {
		return nil
	}
	parentRefs := slices.Clone(route.Spec.ParentRefs)
	for _, parent := range route.Status.Parents {
		parentRefs = append(parentRefs, parent.ParentRef)
	}
	var requests []reconcile.Request
	for _, parentRef := range parentRefs {
		if !parentRefTargetsGateway(parentRef) {
			continue
		}
		for _, request := range r.maasTenantConfigsForGateway(ctx, routeParentGateway(route, parentRef)) {
			if !slices.Contains(requests, request) {
				requests = append(requests, request)
			}
		}
	}
	return requests
}

// mapGatewayToMaasTenantConfigs re-renders every tenant whose resolved Gateway
// matches the changed Gateway. The configured default Gateway is always mapped
// because legacy/default installations may not have an AITenant object yet.
func (r *TenantReconciler) mapGatewayToMaasTenantConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	gateway, ok := obj.(*gatewayapiv1.Gateway)
	if !ok {
		return nil
	}
	return r.maasTenantConfigsForGateway(ctx, client.ObjectKeyFromObject(gateway))
}

// maasTenantConfigsForGateway returns the tenants whose resolved Gateway is gateway.
func (r *TenantReconciler) maasTenantConfigsForGateway(ctx context.Context, gateway types.NamespacedName) []reconcile.Request {
	requests := map[types.NamespacedName]struct{}{}
	if gateway.Namespace == r.GatewayNamespace && gateway.Name == r.GatewayName {
		requests[types.NamespacedName{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: r.TenantNamespace,
		}] = struct{}{}
	}
	enqueueRequests := func() []reconcile.Request {
		result := make([]reconcile.Request, 0, len(requests))
		for key := range requests {
			result = append(result, reconcile.Request{NamespacedName: key})
		}
		return result
	}
	var tenants maasv1alpha1.AITenantList
	if err := r.List(ctx, &tenants); err != nil {
		oteljson.FromContext(ctx).Error(err, "failed to list AITenants for Gateway annotation change")
		return enqueueRequests()
	}
	for i := range tenants.Items {
		ref := tenants.Items[i].Status.GatewayRef
		if ref.Namespace != gateway.Namespace || ref.Name != gateway.Name {
			continue
		}
		requests[types.NamespacedName{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: tenantreconcile.TenantNamespaceForAITenant(tenants.Items[i].Name, r.TenantNamespace),
		}] = struct{}{}
	}
	return enqueueRequests()
}
