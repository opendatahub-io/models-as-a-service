package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/rest"
	k8scache "k8s.io/client-go/tools/cache"

	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/gateway"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/metrics"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/types"
)

const (
	rebuildDebounce   = 100 * time.Millisecond
	rebuildMaxWait    = 2 * time.Second
	routeSyncTimeout  = 15 * time.Second
	routeGroupVersion = "route.openshift.io/v1"
	routeResourceName = "routes"
)

var (
	aiTenantGVR = schema.GroupVersionResource{
		Group:    "maas.opendatahub.io",
		Version:  "v1alpha1",
		Resource: "aitenants",
	}
	gatewayGVR = schema.GroupVersionResource{
		Group:    "gateway.networking.k8s.io",
		Version:  "v1",
		Resource: "gateways",
	}
	serviceGVR = schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "services",
	}
	routeGVR = schema.GroupVersionResource{
		Group:    "route.openshift.io",
		Version:  "v1",
		Resource: "routes",
	}
	authPolicyGVR = schema.GroupVersionResource{
		Group:    "maas.opendatahub.io",
		Version:  "v1alpha1",
		Resource: "maasauthpolicies",
	}
)

const (
	defaultTenantNS = "models-as-a-service"
)

// InformerCache implements TenantCache backed by dynamic informer watches
// on AITenant and Gateway CRs. It rebuilds the in-memory tenant map whenever
// a watched resource changes.
type InformerCache struct {
	log              *slog.Logger
	tenantNamespace  string
	gatewayNamespace string
	restConfig       *rest.Config
	metrics          *metrics.Metrics

	metadataRebuildMu    sync.Mutex
	entitlementRebuildMu sync.Mutex
	mu                   sync.RWMutex
	tenants              []types.TenantInfo
	entitlementsByTenant map[string]tenantEntitlement
	tenantsBySubject     map[string]map[string]struct{}
	dirtyTenants         map[string]struct{}
	synced               atomic.Bool
}

type tenantEntitlement struct {
	policyModelsBySubject map[string]map[string]struct{}
}

// InformerCacheOptions configures an InformerCache.
type InformerCacheOptions struct {
	RestConfig       *rest.Config
	TenantNamespace  string
	GatewayNamespace string
	Log              *slog.Logger

	// Metrics receives cache and informer health updates. Optional; a nil
	// value disables instrumentation.
	Metrics *metrics.Metrics
}

// NewInformerCache creates an InformerCache. Call Start to begin watching.
func NewInformerCache(opts InformerCacheOptions) (*InformerCache, error) {
	if opts.RestConfig == nil {
		return nil, errors.New("rest config is required")
	}
	if opts.TenantNamespace == "" {
		return nil, errors.New("tenant namespace is required")
	}
	if opts.GatewayNamespace == "" {
		return nil, errors.New("gateway namespace is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	return &InformerCache{
		log:                  log,
		tenantNamespace:      opts.TenantNamespace,
		gatewayNamespace:     opts.GatewayNamespace,
		restConfig:           opts.RestConfig,
		metrics:              opts.Metrics,
		entitlementsByTenant: make(map[string]tenantEntitlement),
		tenantsBySubject:     make(map[string]map[string]struct{}),
		dirtyTenants:         make(map[string]struct{}),
	}, nil
}

// Start sets up informer watches, waits for the initial sync, performs the
// first rebuild, and returns. Informers continue running in the background
// until ctx is cancelled. Returns an error if setup or initial sync fails.
func (ic *InformerCache) Start(ctx context.Context) error {
	dynamicClient, err := dynamic.NewForConfig(ic.restConfig)
	if err != nil {
		return fmt.Errorf("creating dynamic client: %w", err)
	}

	tenantFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		dynamicClient, 0, ic.tenantNamespace, nil,
	)
	gatewayFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		dynamicClient, 0, ic.gatewayNamespace, nil,
	)

	tenantInformer := tenantFactory.ForResource(aiTenantGVR).Informer()
	gatewayInformer := gatewayFactory.ForResource(gatewayGVR).Informer()
	// Services informer in the gateway namespace — provides the Service
	// selector labels used to match Routes to Gateways (core API, always
	// available, so no availability gating is needed).
	serviceInformer := gatewayFactory.ForResource(serviceGVR).Informer()
	entitlementFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		dynamicClient, 0, "", nil,
	)
	authPolicyInformer := entitlementFactory.ForResource(authPolicyGVR).Informer()

	// Watch errors must be counted per resource family (the reflector
	// retries internally, so a watch that breaks after the initial sync is
	// otherwise invisible). The handler must be set before Start.
	setWatchErrorHandler := func(inf k8scache.SharedIndexInformer, resource string) {
		_ = inf.SetWatchErrorHandler(func(_ *k8scache.Reflector, err error) {
			ic.log.Warn("informer watch error", "resource", resource, "error", err)
			ic.metrics.IncrInformerWatchError(resource)
		})
	}
	setWatchErrorHandler(tenantInformer, metrics.ResourceAITenants)
	setWatchErrorHandler(gatewayInformer, metrics.ResourceGateways)
	setWatchErrorHandler(serviceInformer, metrics.ResourceServices)
	setWatchErrorHandler(authPolicyInformer, metrics.ResourceEntitlements)

	// Route informer (OpenShift only) — provides external hostnames for gateways
	// whose status.addresses only contain internal service names.
	var routeInformer k8scache.SharedIndexInformer
	if ic.routesAvailable() {
		routeFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
			dynamicClient, 0, ic.gatewayNamespace, nil,
		)
		routeInformer = routeFactory.ForResource(routeGVR).Informer()
		setWatchErrorHandler(routeInformer, metrics.ResourceRoutes)
	} else {
		ic.log.Info("OpenShift Route API not available, gateway external hostname resolution via Routes disabled")
	}

	rebuildCh := make(chan struct{}, 1)
	entitlementRebuildCh := make(chan struct{}, 1)
	triggerRebuild := func() {
		select {
		case rebuildCh <- struct{}{}:
		default:
		}
	}
	triggerEntitlementRebuild := func() {
		select {
		case entitlementRebuildCh <- struct{}{}:
		default:
		}
	}

	handler := k8scache.ResourceEventHandlerFuncs{
		AddFunc:    func(_ any) { triggerRebuild() },
		UpdateFunc: func(_, _ any) { triggerRebuild() },
		DeleteFunc: func(_ any) { triggerRebuild() },
	}

	if _, err := tenantInformer.AddEventHandler(handler); err != nil {
		return fmt.Errorf("adding AITenant event handler: %w", err)
	}
	if _, err := gatewayInformer.AddEventHandler(handler); err != nil {
		return fmt.Errorf("adding Gateway event handler: %w", err)
	}
	if _, err := serviceInformer.AddEventHandler(handler); err != nil {
		return fmt.Errorf("adding Service event handler: %w", err)
	}
	if routeInformer != nil {
		if _, err := routeInformer.AddEventHandler(handler); err != nil {
			return fmt.Errorf("adding Route event handler: %w", err)
		}
	}

	entitlementHandler := k8scache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			ic.markTenantDirtyFromObject(tenantInformer, obj)
			triggerEntitlementRebuild()
		},
		UpdateFunc: func(_, newObj any) {
			ic.markTenantDirtyFromObject(tenantInformer, newObj)
			triggerEntitlementRebuild()
		},
		DeleteFunc: func(obj any) {
			ic.markTenantDirtyFromObject(tenantInformer, obj)
			triggerEntitlementRebuild()
		},
	}

	if _, err := authPolicyInformer.AddEventHandler(entitlementHandler); err != nil {
		return fmt.Errorf("adding MaaSAuthPolicy event handler: %w", err)
	}

	ic.log.Info("starting informer watches",
		"tenantNamespace", ic.tenantNamespace,
		"gatewayNamespace", ic.gatewayNamespace,
		"routesAvailable", routeInformer != nil)

	stopCh := ctx.Done()
	tenantFactory.Start(stopCh)
	gatewayFactory.Start(stopCh)
	entitlementFactory.Start(stopCh)
	if routeInformer != nil {
		go routeInformer.Run(stopCh)
	}

	routesSynced, err := ic.waitForInitialSync(ctx, tenantFactory, gatewayFactory, authPolicyInformer, routeInformer)
	if err != nil {
		return err
	}
	if routeInformer != nil && !routesSynced {
		routeInformer = nil
	}

	// Drain any events queued during initial list before the authoritative rebuild.
	drainChannel(rebuildCh)
	drainChannel(entitlementRebuildCh)

	ic.rebuildFromInformers(tenantInformer, gatewayInformer, serviceInformer, routeInformer)
	ic.markAllTenantsDirty()
	ic.rebuildDirtyEntitlements(tenantInformer, authPolicyInformer)
	ic.synced.Store(true)
	ic.log.Info("informer cache synced and ready")

	// Debounced rebuild loop — coalesces bursts of events into a single rebuild.
	go func() {
		for {
			select {
			case <-rebuildCh:
				t := time.NewTimer(rebuildDebounce)
				drainLoop(ctx, rebuildCh, t, rebuildMaxWait)
				ic.rebuildFromInformers(tenantInformer, gatewayInformer, serviceInformer, routeInformer)
				ic.markAllTenantsDirty()
				triggerEntitlementRebuild()
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		for {
			select {
			case <-entitlementRebuildCh:
				t := time.NewTimer(rebuildDebounce)
				drainLoop(ctx, entitlementRebuildCh, t, rebuildMaxWait)
				ic.rebuildDirtyEntitlements(tenantInformer, authPolicyInformer)
			case <-ctx.Done():
				return
			}
		}
	}()

	return nil
}

// routesAvailable reports whether the OpenShift Route API is reachable. A
// failed availability check falls back to attempting the informer rather
// than silently disabling Route data.
func (ic *InformerCache) routesAvailable() bool {
	routesAvailable, routeCheckErr := routeAPIAvailable(ic.restConfig)
	if routeCheckErr != nil {
		ic.log.Warn("unable to verify OpenShift Route API availability, attempting Route informer startup",
			"error", routeCheckErr)
		routesAvailable = true
	}
	return routesAvailable
}

// waitForInitialSync blocks until the tenant, Gateway, Service, and
// entitlement informers complete their initial sync, then waits for the
// Route informer under a bounded timeout. Routes are optional: when it
// returns successfully with routesSynced false, the service continues in
// degraded mode without Route data and the caller must drop its Route
// informer.
func (ic *InformerCache) waitForInitialSync(
	ctx context.Context,
	tenantFactory, gatewayFactory dynamicinformer.DynamicSharedInformerFactory,
	authPolicyInformer, routeInformer k8scache.SharedIndexInformer,
) (bool, error) {
	stopCh := ctx.Done()
	for gvr, ok := range tenantFactory.WaitForCacheSync(stopCh) {
		if !ok {
			return false, fmt.Errorf("informer sync failed for %s", gvr.String())
		}
	}
	for gvr, ok := range gatewayFactory.WaitForCacheSync(stopCh) {
		if !ok {
			return false, fmt.Errorf("informer sync failed for %s", gvr.String())
		}
	}
	if !k8scache.WaitForCacheSync(stopCh, authPolicyInformer.HasSynced) {
		return false, errors.New("informer sync failed for entitlement informers")
	}
	ic.metrics.SetInformerSynced(metrics.ResourceAITenants, true)
	ic.metrics.SetInformerSynced(metrics.ResourceGateways, true)
	ic.metrics.SetInformerSynced(metrics.ResourceServices, true)
	ic.metrics.SetInformerSynced(metrics.ResourceEntitlements, true)

	if routeInformer == nil {
		return false, nil
	}

	routeSyncCtx, cancel := context.WithTimeout(ctx, routeSyncTimeout)
	defer cancel()
	if !k8scache.WaitForCacheSync(routeSyncCtx.Done(), routeInformer.HasSynced) {
		if errors.Is(routeSyncCtx.Err(), context.DeadlineExceeded) {
			ic.log.Warn("Route informer sync timed out, continuing without Route data", "timeout", routeSyncTimeout.String())
		} else {
			ic.log.Warn("Route informer sync failed, continuing without Route data")
		}
		ic.metrics.SetInformerSynced(metrics.ResourceRoutes, false)
		ic.metrics.IncrInformerSyncTimeout(metrics.ResourceRoutes)
		return false, nil
	}
	ic.metrics.SetInformerSynced(metrics.ResourceRoutes, true)
	return true, nil
}

func drainChannel(ch <-chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func drainLoop(ctx context.Context, ch <-chan struct{}, t *time.Timer, maxWait time.Duration) {
	maxTimer := time.NewTimer(maxWait)
	defer maxTimer.Stop()

	for {
		select {
		case <-ch:
			if !t.Stop() {
				<-t.C
			}
			t.Reset(rebuildDebounce)
		case <-t.C:
			return
		case <-maxTimer.C:
			return
		case <-ctx.Done():
			t.Stop()
			return
		}
	}
}

// List returns the current tenant list.
func (ic *InformerCache) List() []types.TenantInfo {
	ic.mu.RLock()
	defer ic.mu.RUnlock()
	return ic.tenants
}

// ListForSubjects returns tenants visible to at least one caller subject.
func (ic *InformerCache) ListForSubjects(username string, groups []string) []types.TenantInfo {
	callerSubjects := makeCallerSubjects(username, groups)
	if len(callerSubjects) == 0 {
		return nil
	}

	visibleByTenant := make(map[string]struct{})
	candidateTenants := make(map[string]struct{})

	ic.mu.RLock()
	for _, subject := range callerSubjects {
		for tenant := range ic.tenantsBySubject[subject] {
			candidateTenants[tenant] = struct{}{}
		}
	}

	for tenant := range candidateTenants {
		entitlement, ok := ic.entitlementsByTenant[tenant]
		if !ok {
			continue
		}
		if callerHasTenantAccess(entitlement, callerSubjects) {
			visibleByTenant[tenant] = struct{}{}
		}
	}

	tenantList := ic.tenants
	ic.mu.RUnlock()

	if len(visibleByTenant) == 0 {
		return nil
	}

	result := make([]types.TenantInfo, 0, len(visibleByTenant))
	for i := range tenantList {
		if _, ok := visibleByTenant[tenantList[i].Name]; ok {
			result = append(result, tenantList[i])
		}
	}
	return result
}

// Synced returns true after the initial informer sync and first rebuild.
func (ic *InformerCache) Synced() bool {
	return ic.synced.Load()
}

// rebuildFromInformers reads the current state from the informer stores and rebuilds
// the in-memory tenant list. Serialized by rebuildMu to prevent stale data from a
// slower concurrent rebuild overwriting a newer one.
func (ic *InformerCache) rebuildFromInformers(tenantInformer, gatewayInformer, serviceInformer, routeInformer k8scache.SharedIndexInformer) {
	ic.metadataRebuildMu.Lock()
	defer ic.metadataRebuildMu.Unlock()

	tenantObjs := tenantInformer.GetStore().List()
	gatewayObjs := gatewayInformer.GetStore().List()

	var tenants []unstructured.Unstructured
	for _, obj := range tenantObjs {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			tenants = append(tenants, *u)
		}
	}

	var gateways []unstructured.Unstructured
	for _, obj := range gatewayObjs {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			gateways = append(gateways, *u)
		}
	}

	var routes []unstructured.Unstructured
	if routeInformer != nil {
		for _, obj := range routeInformer.GetStore().List() {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				routes = append(routes, *u)
			}
		}
	}

	var services []unstructured.Unstructured
	for _, obj := range serviceInformer.GetStore().List() {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			services = append(services, *u)
		}
	}

	result := BuildTenantInfos(tenants, gateways, routes, services, ic.gatewayNamespace, ic.log)
	ic.metrics.SetTenantCounts(len(result), CountPartialMetadata(result))

	ic.mu.Lock()
	ic.tenants = result
	ic.mu.Unlock()

	ic.log.Debug("tenant cache rebuilt", "count", len(result))
}

// CountPartialMetadata returns how many of the tenant infos are missing
// their gateway external URL — i.e. degraded gateway metadata that today is
// only surfaced as warnings during extraction.
func CountPartialMetadata(infos []types.TenantInfo) int {
	partial := 0
	for i := range infos {
		if infos[i].Gateway.ExternalURL == "" {
			partial++
		}
	}
	return partial
}

func (ic *InformerCache) markTenantDirty(tenantName string) {
	tenantName = strings.TrimSpace(tenantName)
	if tenantName == "" {
		return
	}
	ic.mu.Lock()
	ic.dirtyTenants[tenantName] = struct{}{}
	ic.mu.Unlock()
}

func (ic *InformerCache) markAllTenantsDirty() {
	ic.mu.Lock()
	for i := range ic.tenants {
		ic.dirtyTenants[ic.tenants[i].Name] = struct{}{}
	}
	for tenantName := range ic.entitlementsByTenant {
		ic.dirtyTenants[tenantName] = struct{}{}
	}
	ic.mu.Unlock()
}

func (ic *InformerCache) markTenantDirtyFromObject(tenantInformer k8scache.SharedIndexInformer, obj any) {
	ns, ok := namespaceFromObject(obj)
	if !ok || ns == "" {
		ic.markAllTenantsDirty()
		return
	}

	tenantName := tenantNameForNamespace(tenantInformer, ns)
	if tenantName == "" {
		ic.markAllTenantsDirty()
		return
	}

	ic.markTenantDirty(tenantName)
}

func namespaceFromObject(obj any) (string, bool) {
	key, err := k8scache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		return "", false
	}
	namespace, _, err := k8scache.SplitMetaNamespaceKey(key)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(namespace), true
}

func tenantNameForNamespace(tenantInformer k8scache.SharedIndexInformer, namespace string) string {
	tenantObjs := listUnstructured(tenantInformer.GetStore().List())
	namespaceToTenant := buildNamespaceTenantMap(tenantObjs)
	return namespaceToTenant[strings.TrimSpace(namespace)]
}

func (ic *InformerCache) takeDirtyTenants() []string {
	ic.mu.Lock()
	defer ic.mu.Unlock()

	if len(ic.dirtyTenants) == 0 {
		return nil
	}

	tenants := make([]string, 0, len(ic.dirtyTenants))
	for tenant := range ic.dirtyTenants {
		tenants = append(tenants, tenant)
		delete(ic.dirtyTenants, tenant)
	}
	return tenants
}

func (ic *InformerCache) rebuildDirtyEntitlements(tenantInformer, authPolicyInformer k8scache.SharedIndexInformer) {
	ic.entitlementRebuildMu.Lock()
	defer ic.entitlementRebuildMu.Unlock()

	dirtyTenants := ic.takeDirtyTenants()
	if len(dirtyTenants) == 0 {
		return
	}

	policies := listUnstructured(authPolicyInformer.GetStore().List())
	tenants := listUnstructured(tenantInformer.GetStore().List())
	namespaceToTenant := buildNamespaceTenantMap(tenants)

	for _, tenantName := range dirtyTenants {
		entitlement := computeTenantEntitlement(tenantName, policies, namespaceToTenant)
		ic.applyTenantEntitlement(tenantName, entitlement)
		ic.log.Debug("tenant entitlement recomputed",
			"tenant", tenantName,
			"policy_subject_count", len(entitlement.policyModelsBySubject),
		)
	}

	ic.log.Debug("entitlement cache rebuilt", "dirtyTenants", len(dirtyTenants))
}

func (ic *InformerCache) applyTenantEntitlement(tenantName string, entitlement tenantEntitlement) {
	ic.mu.Lock()
	defer ic.mu.Unlock()

	oldSubjects := entitlementSubjects(ic.entitlementsByTenant[tenantName])
	for subject := range oldSubjects {
		tenants := ic.tenantsBySubject[subject]
		delete(tenants, tenantName)
		if len(tenants) == 0 {
			delete(ic.tenantsBySubject, subject)
		}
	}

	if !entitlementIsVisibleCandidate(entitlement) {
		delete(ic.entitlementsByTenant, tenantName)
		return
	}

	ic.entitlementsByTenant[tenantName] = entitlement
	for subject := range entitlementSubjects(entitlement) {
		tenants := ic.tenantsBySubject[subject]
		if tenants == nil {
			tenants = make(map[string]struct{})
			ic.tenantsBySubject[subject] = tenants
		}
		tenants[tenantName] = struct{}{}
	}
}

func entitlementIsVisibleCandidate(entitlement tenantEntitlement) bool {
	return len(entitlement.policyModelsBySubject) > 0
}

func entitlementSubjects(entitlement tenantEntitlement) map[string]struct{} {
	out := make(map[string]struct{}, len(entitlement.policyModelsBySubject))
	for subject := range entitlement.policyModelsBySubject {
		out[subject] = struct{}{}
	}
	return out
}

func listUnstructured(objs []any) []unstructured.Unstructured {
	result := make([]unstructured.Unstructured, 0, len(objs))
	for _, obj := range objs {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			result = append(result, *u)
		}
	}
	return result
}

func computeTenantEntitlement(
	tenantName string,
	policies []unstructured.Unstructured,
	namespaceToTenant map[string]string,
) tenantEntitlement {
	entitlement := tenantEntitlement{
		policyModelsBySubject: make(map[string]map[string]struct{}),
	}

	for i := range policies {
		if policies[i].GetDeletionTimestamp() != nil {
			continue
		}
		if namespaceToTenant[policies[i].GetNamespace()] != tenantName {
			continue
		}
		spec, ok := policies[i].Object["spec"].(map[string]any)
		if !ok {
			continue
		}
		policyModelRefs := modelRefKeys(spec["modelRefs"])
		if len(policyModelRefs) == 0 {
			continue
		}
		subjects, ok := spec["subjects"].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range userSubjects(subjects["users"]) {
			addSubjectModelRefs(entitlement.policyModelsBySubject, key, policyModelRefs)
		}
		for _, key := range groupSubjects(subjects["groups"]) {
			addSubjectModelRefs(entitlement.policyModelsBySubject, key, policyModelRefs)
		}
	}

	return entitlement
}

func addSubjectModelRefs(subjectModels map[string]map[string]struct{}, subject string, modelRefs map[string]struct{}) {
	if subject == "" || len(modelRefs) == 0 {
		return
	}
	models := subjectModels[subject]
	if models == nil {
		models = make(map[string]struct{}, len(modelRefs))
		subjectModels[subject] = models
	}
	for modelRef := range modelRefs {
		models[modelRef] = struct{}{}
	}
}

func makeCallerSubjects(username string, groups []string) []string {
	subjects := make([]string, 0, len(groups)+1)
	if user := userSubjectKey(username); user != "" {
		subjects = append(subjects, user)
	}
	for _, group := range groups {
		if subject := groupSubjectKey(group); subject != "" {
			subjects = append(subjects, subject)
		}
	}
	return subjects
}

func callerHasTenantAccess(entitlement tenantEntitlement, callerSubjects []string) bool {
	if len(callerSubjects) == 0 {
		return false
	}

	for _, subject := range callerSubjects {
		if len(entitlement.policyModelsBySubject[subject]) > 0 {
			return true
		}
	}

	return false
}

func modelRefKeys(raw any) map[string]struct{} {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make(map[string]struct{}, len(items))
	for _, item := range items {
		modelRef, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := modelRef["name"].(string)
		namespace, _ := modelRef["namespace"].(string)
		name = strings.TrimSpace(name)
		namespace = strings.TrimSpace(namespace)
		if name == "" || namespace == "" {
			continue
		}
		out[namespace+"/"+name] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildNamespaceTenantMap(tenants []unstructured.Unstructured) map[string]string {
	out := make(map[string]string, len(tenants)+1)
	for i := range tenants {
		tenant := tenants[i]
		tenantName := strings.TrimSpace(tenant.GetName())
		if tenantName == "" {
			continue
		}

		nsName, _, _ := unstructured.NestedString(tenant.Object, "status", "tenantNamespace")
		nsName = strings.TrimSpace(nsName)
		if nsName == "" {
			continue
		}
		out[nsName] = tenantName
	}

	if _, ok := out[defaultTenantNS]; !ok {
		out[defaultTenantNS] = defaultTenantNS
	}

	return out
}

func userSubjects(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		user, ok := item.(string)
		if !ok {
			continue
		}
		key := userSubjectKey(user)
		if key != "" {
			out = append(out, key)
		}
	}
	return out
}

func groupSubjects(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		groupMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := groupMap["name"].(string)
		key := groupSubjectKey(name)
		if key != "" {
			out = append(out, key)
		}
	}
	return out
}

func userSubjectKey(username string) string {
	username = strings.TrimSpace(username)
	if username == "" {
		return ""
	}
	return "u:" + username
}

func groupSubjectKey(group string) string {
	group = strings.TrimSpace(group)
	if group == "" {
		return ""
	}
	return "g:" + group
}

// BuildTenantInfos builds the tenant info list from raw AITenant, Gateway, Route,
// and Service objects. Exported for testing.
func BuildTenantInfos(
	tenants []unstructured.Unstructured,
	gateways []unstructured.Unstructured,
	routes []unstructured.Unstructured,
	services []unstructured.Unstructured,
	gatewayNamespace string,
	log *slog.Logger,
) []types.TenantInfo {
	gwByName := make(map[string]*unstructured.Unstructured, len(gateways))
	for i := range gateways {
		gwByName[gateways[i].GetName()] = &gateways[i]
	}

	routeHosts := gateway.BuildRouteHostMap(routes)

	// Services selecting each Gateway, used to match Routes to Gateways
	// via selector labels rather than internal-hostname parsing, and to
	// reject Route backends that do not reach a Gateway listener.
	svcByGateway := make(map[string]gateway.GatewayServices, len(gateways))
	for i := range gateways {
		gwName := gateways[i].GetName()
		if _, ok := svcByGateway[gwName]; !ok {
			svcByGateway[gwName] = gateway.SelectGatewayServices(services, gwName)
		}
	}

	result := make([]types.TenantInfo, 0, len(tenants))
	for i := range tenants {
		t := &tenants[i]
		name := t.GetName()
		gwName := resolveGatewayName(t)

		info := types.TenantInfo{
			Name: name,
			Gateway: types.GatewayMetadata{
				Name:      gwName,
				Namespace: gatewayNamespace,
			},
		}

		gw, found := gwByName[gwName]
		if !found {
			log.Warn("gateway not found for tenant",
				"tenant", name, "gateway", gwName, "gatewayNamespace", gatewayNamespace)
			result = append(result, info)
			continue
		}

		meta, err := gateway.ExtractMetadata(gw.Object, gwName, gatewayNamespace, routeHosts, svcByGateway[gwName])
		if err != nil {
			log.Warn("gateway metadata extraction failed, returning partial data",
				"tenant", name, "gateway", gwName, "error", err)
			result = append(result, info)
			continue
		}

		info.Gateway = *meta
		result = append(result, info)
	}
	return result
}

// resolveGatewayName returns the gateway name for an AITenant.
// Uses spec.gateway.name if set, otherwise falls back to the AITenant name.
func resolveGatewayName(tenant *unstructured.Unstructured) string {
	spec, ok := tenant.Object["spec"].(map[string]any)
	if !ok {
		return tenant.GetName()
	}
	gw, ok := spec["gateway"].(map[string]any)
	if !ok {
		return tenant.GetName()
	}
	name, ok := gw["name"].(string)
	if !ok || name == "" {
		return tenant.GetName()
	}
	return name
}

// routeAPIAvailable checks whether the route.openshift.io/v1 routes resource is
// registered on the cluster. Returns (false, nil) when the API is absent.
// Returns an error when discovery fails for other reasons.
func routeAPIAvailable(cfg *rest.Config) (bool, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return false, err
	}
	rl, err := dc.ServerResourcesForGroupVersion(routeGroupVersion)
	if err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	for _, r := range rl.APIResources {
		if r.Name == routeResourceName {
			return true, nil
		}
	}
	return false, nil
}
