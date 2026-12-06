package tenantreconcile

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// RunResult is returned from Run for reconcile pacing.
type RunResult struct {
	DeploymentPending bool
	Detail            string
	// Warnings contains non-fatal issues discovered during reconciliation
	// (e.g. invalid replica-count annotations) that should be surfaced as status conditions.
	Warnings []string
	// KuadrantDetectionWarning reports that Kuadrant auth on the gateway could not be verified.
	KuadrantDetectionWarning string
	// IPPEnvoyFilter is the tenant's payload-processing EnvoyFilter as the apply left it. Only
	// results returned after ApplyRendered carry it; nil leaves the IPPResponseModesApplied
	// condition as it is.
	IPPEnvoyFilter *IPPEnvoyFilterState
}

// CheckDependencies verifies required CRDs (AuthConfig) are registered on the cluster.
func CheckDependencies(ctx context.Context, c client.Client) error {
	if ok, err := IsGVKAvailable(c, GVKAuthConfig); err != nil {
		return fmt.Errorf("dependencies: %w", err)
	} else if !ok {
		return errors.New("dependency missing: AuthConfig CRD (authorino.kuadrant.io/v1beta3) not available on cluster")
	}
	return nil
}

// RunPlatform runs kustomize render, apply, and deployment readiness after dependencies and prerequisites
// have succeeded and gateway ref is valid (caller validates gateway existence).
func RunPlatform(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	scheme *runtime.Scheme,
	tenant client.Object,
	platformContext PlatformContext,
	manifestPath string,
	appNs string,
	controllerNs string,
	clusterAudience string,
	monitoringNamespace string,
	mcfg *maasv1alpha1.Config,
) (*RunResult, error) {
	return RunPlatformWithReader(ctx, log, c, c, scheme, tenant, platformContext, manifestPath,
		appNs, controllerNs, clusterAudience, monitoringNamespace, mcfg)
}

// RunPlatformWithReader is RunPlatform with an uncached API reader for safety-
// critical migration decisions. The controller's cached client can lag an
// ExternalModel or IPP ConfigMap update when the one-shot cleanup reconcile is
// triggered. A stale read must never authorize deletion of legacy translation
// state.
func RunPlatformWithReader(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	apiReader client.Reader,
	scheme *runtime.Scheme,
	tenant client.Object,
	platformContext PlatformContext,
	manifestPath string,
	appNs string,
	controllerNs string,
	clusterAudience string,
	monitoringNamespace string,
	mcfg *maasv1alpha1.Config,
) (*RunResult, error) {
	if apiReader == nil {
		apiReader = c
	}
	manifestPath, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("manifest path: %w", err)
	}

	if errs := validation.IsDNS1123Subdomain(appNs); len(errs) > 0 {
		return nil, fmt.Errorf("invalid application namespace %q: %v", appNs, errs)
	}

	if platformContext.GatewayRef.Namespace == "" || platformContext.GatewayRef.Name == "" {
		return nil, errors.New("gateway ref must be set before calling RunPlatform")
	}
	gw := &gwapiv1.Gateway{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: platformContext.GatewayRef.Namespace, Name: platformContext.GatewayRef.Name}, gw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("gateway %s/%s not found", platformContext.GatewayRef.Namespace, platformContext.GatewayRef.Name)
		}
		return nil, fmt.Errorf("gateway lookup: %w", err)
	}

	params, err := BuildPlatformParams(tenant, platformContext, appNs, controllerNs, clusterAudience, monitoringNamespace, log)
	if err != nil {
		return nil, fmt.Errorf("build params: %w", err)
	}
	bufferLimit, bufferWarning := ResolveGatewayBodyBufferLimitMB(gw)
	params.GatewayBodyBufferLimitMB = bufferLimit
	if bufferWarning != "" {
		params.Warnings = append(params.Warnings, bufferWarning)
		log.Info(bufferWarning)
	}
	applyMaaSAPIEgressConfig(&params, mcfg)
	if err := resolveLokiReadEndpoint(ctx, c, appNs, &params, log); err != nil {
		return nil, fmt.Errorf("resolve loki read endpoint: %w", err)
	}

	if !params.SkipIPP {
		if err := resolvePayloadProcessingAnchors(ctx, log, c, platformContext.GatewayRef, &params); err != nil {
			return nil, err
		}
	}

	rendered, err := RenderKustomize(manifestPath, appNs)
	if err != nil {
		return nil, fmt.Errorf("kustomize: %w", err)
	}
	if err := applyMaaSAPIPreserveEgressConfig(ctx, c, &params, mcfg, appNs, rendered); err != nil {
		return nil, fmt.Errorf("resolve maas-api egress preserve-on-upgrade: %w", err)
	}

	var (
		legacyEnvoyFilter *unstructured.Unstructured
		ippResponseOff    bool
		ippResponseReason string
	)
	if params.SkipIPP {
		// Kept for a blocked migration, where the legacy IPP still serves the tenant.
		legacyEnvoyFilter = renderedPayloadProcessingEnvoyFilter(rendered)
	} else {
		ippResponseOff, ippResponseReason, err = resolveIPPResponseOff(ctx, apiReader, rendered, params, configUID(mcfg), false)
		if err != nil {
			return nil, fmt.Errorf("resolve ipp response processing: %w", err)
		}
		params.IPPResponseOff = ippResponseOff
		log.V(1).Info("Resolved ipp response processing", "off", ippResponseOff, "reason", ippResponseReason)
	}

	resources, err := PostRender(ctx, log, tenant, rendered, params)
	if err != nil {
		return nil, fmt.Errorf("post-render: %w", err)
	}

	if params.MaaSAPIEgressNetworkPolicyDisabled && mcfg != nil {
		if err := cleanupMaaSAPIEgressNetworkPolicy(ctx, c, appNs, mcfg.UID, log); err != nil {
			return nil, fmt.Errorf("cleanup maas-api egress networkpolicy: %w", err)
		}
	}

	// SSA only creates/updates resources in the rendered set; it does NOT delete
	// absent resources. When SkipIPP is true (praxis), run a one-shot, ownership-
	// gated cleanup of existing MaaS-owned IPP operands, then stop touching
	// payload-processing names — ai-gateway-controller owns them for praxis tenants.
	// A blocked plugins ConfigMap gate skips only that cleanup; apply/sync/readiness
	// for non-IPP resources still run so the rest of the tenant stays current.
	switchOutcome, err := reconcilePayloadProcessingSwitch(ctx, c, apiReader, tenant, &params, mcfg, log)
	if err != nil {
		return nil, err
	}
	if switchOutcome.pendingDetail != "" {
		return &RunResult{
			DeploymentPending:        true,
			Detail:                   switchOutcome.pendingDetail,
			Warnings:                 params.Warnings,
			KuadrantDetectionWarning: params.KuadrantDetectionWarning,
		}, nil
	}
	if switchOutcome.blockedReason != "" && legacyEnvoyFilter != nil {
		ef, decision, err := renderEnvoyFilterWhileMigrationBlocked(ctx, log, c, apiReader, legacyEnvoyFilter, &params,
			platformContext.GatewayRef, configUID(mcfg))
		if err != nil {
			return nil, err
		}
		if ef != nil {
			ippResponseOff, ippResponseReason = decision.off, decision.reason
			resources = append(resources, *ef)
		}
	}

	ippEnvoyFilter := inspectIPPEnvoyFilter(ctx, log, apiReader, resources, params, ippResponseOff, ippResponseReason, configUID(mcfg))

	if err := ApplyRendered(ctx, c, scheme, tenant, appNs, mcfg, resources); err != nil {
		return nil, fmt.Errorf("apply: %w", err)
	}
	// applied builds the result of a reconcile that got past ApplyRendered.
	applied := func(res RunResult) *RunResult {
		res.Warnings = params.Warnings
		res.KuadrantDetectionWarning = params.KuadrantDetectionWarning
		res.IPPEnvoyFilter = ippEnvoyFilter
		return &res
	}

	if err := cleanupLegacyMaaSAPIGatewayNetworkPolicy(ctx, c, appNs, mcfg.UID, log); err != nil {
		return nil, fmt.Errorf("cleanup legacy maas-api gateway networkpolicy: %w", err)
	}

	if rendersMaaSAPIServiceMonitor(resources) {
		// Best effort: nothing the tenant serves depends on it.
		if err := cleanupLegacyMaaSAPIPodMonitor(ctx, c, appNs, mcfg.UID, log); err != nil {
			log.Error(err, "Cleanup of the legacy maas-api PodMonitor failed; retrying on the next reconcile")
		}
	}

	if err := syncMaaSParametersConfigMap(ctx, c, appNs, params, log); err != nil {
		return nil, fmt.Errorf("sync maas-parameters ConfigMap: %w", err)
	}
	// Bootstrap apply does not prune the old controller-namespace monitor. Retire
	// it only after the replacement and its token are present in the API server.
	if hasRenderedControllerMetricsMonitor(resources, appNs) {
		monitorPending, err := cleanupLegacyControllerMetricsMonitor(ctx, c, apiReader, mcfg.UID,
			appNs, controllerNs, params.TenantIdentifier, log)
		if err != nil {
			return nil, fmt.Errorf("cleanup legacy controller metrics ServiceMonitor: %w", err)
		}
		if monitorPending != "" {
			return &RunResult{DeploymentPending: true, Detail: monitorPending, Warnings: params.Warnings,
				KuadrantDetectionWarning: params.KuadrantDetectionWarning}, nil
		}
	}

	tenantID, err := TenantIdentifierFor(tenant)
	if err != nil {
		return nil, fmt.Errorf("resolve tenant identifier: %w", err)
	}
	ready, detail, err := MaasAPIDeploymentReady(ctx, c, appNs, tenantID)
	if err != nil {
		return nil, fmt.Errorf("deployment status: %w", err)
	}
	if !ready {
		return applied(RunResult{DeploymentPending: true, Detail: withMigrationBlockedDetail(detail, switchOutcome.blockedReason)}), nil
	}
	// Previous releases bound the scraper token to a cluster-wide /metrics
	// ClusterRole. Retire this tenant's binding after its API rollout, and stale
	// bindings for tenants that no longer exist. Apply does not prune them.
	metricsRolloutPending, err := cleanupLegacyMetricsScraperRBAC(ctx, c, apiReader, mcfg.UID, appNs, tenantID, log)
	if err != nil {
		return nil, fmt.Errorf("cleanup legacy metrics scraper RBAC: %w", err)
	}
	if metricsRolloutPending != "" {
		return &RunResult{DeploymentPending: true, Detail: metricsRolloutPending, Warnings: params.Warnings,
			KuadrantDetectionWarning: params.KuadrantDetectionWarning}, nil
	}
	// Shared EnvoyFilter shape check for both legacy IPP and praxis (AGC).
	// Praxis tenants skip *applying* IPP resources (SkipIPP) but still wait on
	// the same gateway-namespace EnvoyFilter AGC owns — do not gate this on
	// SkipIPP or Ready deadlocks with AGC's former Active requirement.
	ready, detail, err = PayloadProcessingEnvoyFilterReady(ctx, c, params.GatewayNamespace, params.GatewayName, tenantID)
	if err != nil {
		return nil, fmt.Errorf("payload-processing EnvoyFilter status: %w", err)
	}
	if !ready {
		return applied(RunResult{DeploymentPending: true, Detail: withMigrationBlockedDetail(detail, switchOutcome.blockedReason)}), nil
	}
	if switchOutcome.blockedReason != "" {
		return applied(RunResult{DeploymentPending: true, Detail: switchOutcome.blockedReason}), nil
	}
	return applied(RunResult{}), nil
}

// resolveLokiReadEndpoint sets params.LokiReadEndpoint (and the token
// secretKeyRef flag) from the usage-logs-loki Secret in the app namespace. When
// the Secret is absent the endpoint stays empty, which disables the maas-api
// Loki proxy: the rendered Deployment omits LOKI_READ_ENDPOINT and the SSA
// apply removes any previously applied value. A Secret that exists with a
// missing key or an invalid URL only disables the proxy and records a warning
// rather than failing the whole tenant reconcile.
//
// When the LOKI_READ_TOKEN key is present, the maas-api Deployment gets a
// LOKI_READ_TOKEN env var referencing the Secret via secretKeyRef (so the
// token value never lands in the Deployment spec, and rotations are picked up
// on pod restart without a reconcile). A missing token key keeps the proxy
// enabled without upstream authentication and records a warning, since the
// upstream may not require it. A missing LOKI_READ_CA key is not a warning:
// maas-api then trusts only the system pool, which is correct when the
// upstream certificate is publicly trusted.
func resolveLokiReadEndpoint(ctx context.Context, c client.Client, appNs string, params *PlatformParams, log logr.Logger) error {
	secret := &corev1.Secret{}
	err := c.Get(ctx, types.NamespacedName{Namespace: appNs, Name: LokiReadSecretName}, secret)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("usage-logs-loki Secret not found; maas-api Loki proxy disabled",
				"name", LokiReadSecretName, "namespace", appNs)
			return nil
		}
		return fmt.Errorf("get Secret %s/%s: %w", appNs, LokiReadSecretName, err)
	}

	endpoint := strings.TrimSpace(string(secret.Data[LokiReadSecretKey]))
	if endpoint == "" {
		params.Warnings = append(params.Warnings, fmt.Sprintf(
			"Secret '%s' in namespace '%s' is missing key '%s'; the maas-api Loki proxy stays disabled",
			LokiReadSecretName, appNs, LokiReadSecretKey))
		return nil
	}
	if u, parseErr := url.Parse(endpoint); parseErr != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		params.Warnings = append(params.Warnings, fmt.Sprintf(
			"Secret '%s' in namespace '%s' has an invalid '%s' value (must be a valid http(s) URL); the maas-api Loki proxy stays disabled",
			LokiReadSecretName, appNs, LokiReadSecretKey))
		return nil //nolint:nilerr // Invalid optional configuration disables the proxy without failing tenant reconciliation.
	}

	params.LokiReadEndpoint = endpoint
	if strings.TrimSpace(string(secret.Data[LokiReadTokenSecretKey])) != "" {
		params.LokiReadTokenFromSecret = true
	} else {
		params.Warnings = append(params.Warnings, fmt.Sprintf(
			"Secret '%s' in namespace '%s' is missing key '%s'; the maas-api Loki proxy sends no Authorization header upstream",
			LokiReadSecretName, appNs, LokiReadTokenSecretKey))
	}
	// A missing CA key is not a warning: maas-api then trusts only the system
	// pool, which is correct for fleets whose upstream certificate is publicly
	// trusted.
	if strings.TrimSpace(string(secret.Data[LokiReadCASecretKey])) != "" {
		params.LokiReadCAFromSecret = true
	} else {
		log.V(1).Info("usage-logs-loki Secret has no CA key; maas-api Loki proxy uses the system trust pool only",
			"name", LokiReadSecretName, "namespace", appNs, "key", LokiReadCASecretKey)
	}
	log.Info("maas-api Loki read proxy enabled", "endpoint", endpoint,
		"tokenInjected", params.LokiReadTokenFromSecret, "caInjected", params.LokiReadCAFromSecret)
	return nil
}

func cleanupLegacyMetricsScraperRBAC(ctx context.Context, c client.Client, reader client.Reader, configUID types.UID, appNamespace, currentTenantID string, log logr.Logger) (string, error) {
	var bindings rbacv1.ClusterRoleBindingList
	if err := reader.List(ctx, &bindings); err != nil {
		return "", fmt.Errorf("list legacy metrics ClusterRoleBindings: %w", err)
	}
	var currentPending string
	remainingOwnedBindings := false
	for i := range bindings.Items {
		binding := &bindings.Items[i]
		if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != "maas-metrics-scraper" {
			continue
		}
		if !isOwnedByConfigUID(binding, configUID) {
			continue
		}
		bindingTenantID, known := legacyMetricsBindingTenantID(binding.Name)
		if !known {
			log.V(1).Info("Skipping legacy metrics binding with unknown tenant name", "name", binding.Name)
			continue
		}
		ready, absent, detail, err := maasAPIMetricsRolloutComplete(ctx, reader, appNamespace, bindingTenantID)
		if err != nil {
			return "", fmt.Errorf("check API rollout for ClusterRoleBinding %s: %w", binding.Name, err)
		}
		retire := bindingTenantID == currentTenantID && ready
		if !retire && absent && bindingTenantID != currentTenantID {
			exists, err := legacyMetricsTenantExists(ctx, reader, bindingTenantID)
			if err != nil {
				return "", fmt.Errorf("check tenant for ClusterRoleBinding %s: %w", binding.Name, err)
			}
			retire = !exists
		}
		if !retire {
			remainingOwnedBindings = true
			if bindingTenantID == currentTenantID {
				currentPending = detail
			}
			continue
		}
		options, err := validatedDeleteOptions(binding)
		if err != nil {
			return "", fmt.Errorf("prepare ClusterRoleBinding %s deletion: %w", binding.Name, err)
		}
		if err := c.Delete(ctx, binding, options...); err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("delete ClusterRoleBinding %s: %w", binding.Name, err)
		}
	}
	// The role may have been removed independently. Bindings still need cleanup
	// so they cannot become active if another role with this name is created.
	role := &rbacv1.ClusterRole{}
	if err := reader.Get(ctx, client.ObjectKey{Name: "maas-metrics-scraper"}, role); err != nil {
		if apierrors.IsNotFound(err) {
			return currentPending, nil
		}
		return "", fmt.Errorf("get legacy metrics ClusterRole: %w", err)
	}
	if remainingOwnedBindings {
		return currentPending, nil
	}
	// A foreign binding cannot keep the obsolete Config-owned grant alive. Re-read
	// after deletes so a still-terminating MaaS binding keeps the role until gone.
	var remaining rbacv1.ClusterRoleBindingList
	if err := reader.List(ctx, &remaining); err != nil {
		return "", fmt.Errorf("verify legacy metrics ClusterRoleBindings retired: %w", err)
	}
	for i := range remaining.Items {
		binding := &remaining.Items[i]
		_, known := legacyMetricsBindingTenantID(binding.Name)
		if binding.RoleRef.Kind == "ClusterRole" && binding.RoleRef.Name == role.Name &&
			isOwnedByConfigUID(binding, configUID) && known {
			return currentPending, nil
		}
	}
	if !isOwnedByConfigUID(role, configUID) {
		log.V(1).Info("Skipping legacy metrics ClusterRole without Config ownership", "name", role.Name)
		return currentPending, nil
	}
	options, err := validatedDeleteOptions(role)
	if err != nil {
		return "", fmt.Errorf("prepare legacy metrics ClusterRole deletion: %w", err)
	}
	if err := c.Delete(ctx, role, options...); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("delete legacy metrics ClusterRole: %w", err)
	}
	return currentPending, nil
}

func legacyMetricsBindingTenantID(bindingName string) (string, bool) {
	const base = "maas-metrics-scraper"
	if bindingName == base {
		return "", true
	}
	if id, ok := strings.CutPrefix(bindingName, base+"-"); ok {
		return id, id != ""
	}
	return "", false
}

// maasAPIMetricsRolloutComplete is stricter than MaaSAPIDeploymentReady: the
// latter can count old pods as available while replacement pods are updating.
func maasAPIMetricsRolloutComplete(ctx context.Context, reader client.Reader, appNamespace, tenantID string) (bool, bool, string, error) {
	dep := &appsv1.Deployment{}
	name := MaaSAPIDeploymentName(tenantID)
	if err := reader.Get(ctx, types.NamespacedName{Namespace: appNamespace, Name: name}, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return false, true, fmt.Sprintf("waiting for deployment %s/%s", appNamespace, name), nil
		}
		return false, false, "", err
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	if dep.Status.ObservedGeneration < dep.Generation ||
		dep.Status.Replicas != desired || dep.Status.UpdatedReplicas != desired ||
		dep.Status.ReadyReplicas != desired || dep.Status.AvailableReplicas != desired {
		return false, false, fmt.Sprintf("waiting for %s/%s rollout to finish before retiring legacy metrics RBAC", appNamespace, name), nil
	}
	return true, false, "", nil
}

// legacyMetricsTenantExists guards deletion of an orphaned binding when its
// Deployment is absent. An active tenant can recreate that Deployment later.
func legacyMetricsTenantExists(ctx context.Context, reader client.Reader, tenantID string) (bool, error) {
	var aitenants maasv1alpha1.AITenantList
	if err := reader.List(ctx, &aitenants); err != nil {
		return false, fmt.Errorf("list AITenants: %w", err)
	}
	for i := range aitenants.Items {
		name := aitenants.Items[i].Name
		if name == tenantID || (tenantID == "" && name == DefaultAITenantName) {
			return true, nil
		}
	}
	var configs maasv1alpha1.MaasTenantConfigList
	if err := reader.List(ctx, &configs); err != nil {
		return false, fmt.Errorf("list MaasTenantConfigs: %w", err)
	}
	for i := range configs.Items {
		id, err := TenantIdentifierFor(&configs.Items[i])
		if err != nil {
			return false, fmt.Errorf("resolve MaasTenantConfig %s/%s: %w", configs.Items[i].Namespace, configs.Items[i].Name, err)
		}
		if id == tenantID {
			return true, nil
		}
	}
	if tenantID == "" {
		var tenants maasv1alpha1.TenantList
		if err := reader.List(ctx, &tenants); err != nil {
			return false, fmt.Errorf("list legacy Tenants: %w", err)
		}
		return len(tenants.Items) > 0, nil
	}
	return false, nil
}

func isOwnedByConfigUID(obj client.Object, configUID types.UID) bool {
	for _, owner := range obj.GetOwnerReferences() {
		if owner.Kind == "Config" && owner.UID == configUID {
			return true
		}
	}
	return false
}

type payloadProcessingSwitchOutcome struct {
	blockedReason string // plugins ConfigMap gate blocked; caller continues non-IPP apply
	pendingDetail string // peer handshake wait; caller returns DeploymentPending immediately
}

func withMigrationBlockedDetail(detail, blockedReason string) string {
	if blockedReason == "" {
		return detail
	}
	if detail == "" {
		return blockedReason
	}
	return fmt.Sprintf("%s; migration blocked: %s", detail, blockedReason)
}

// reconcilePayloadProcessingSwitch runs the one-shot IPP↔Praxis cleanup handshake.
// When the plugins ConfigMap gate blocks migration it records the annotation and
// returns blockedReason without cleaning up, so the caller can still apply non-IPP
// resources. A non-empty pendingDetail means the caller should return pending now.
func reconcilePayloadProcessingSwitch(
	ctx context.Context,
	c client.Client,
	apiReader client.Reader,
	tenant client.Object,
	params *PlatformParams,
	mcfg *maasv1alpha1.Config,
	log logr.Logger,
) (payloadProcessingSwitchOutcome, error) {
	if params.SkipIPP {
		switch payloadProcessingStatus(tenant) {
		case PayloadProcessingStatusCleanupComplete:
			// Steady-state praxis tenants already have cleanup-complete and no
			// migration annotation. Skip the clear patch unless a sticky
			// blocked marker remains (self-heal); otherwise every reconcile
			// would Get+Patch MaasTenantConfig for a no-op.
			if ann := tenant.GetAnnotations(); ann != nil && ann[AnnotationPayloadProcessingMigration] != "" {
				if err := setPayloadProcessingMigrationAnnotation(ctx, c, tenant, ""); err != nil {
					return payloadProcessingSwitchOutcome{}, fmt.Errorf("clear payload-processing migration annotation: %w", err)
				}
			}
			if err := appendAcceptedAPITranslationMigrationRiskWarning(ctx, apiReader, tenant, params); err != nil {
				return payloadProcessingSwitchOutcome{}, err
			}
		case PayloadProcessingStatusSteady:
			if err := appendAcceptedAPITranslationMigrationRiskWarning(ctx, apiReader, tenant, params); err != nil {
				return payloadProcessingSwitchOutcome{}, err
			}
		case "":
			gate, gateErr := evaluatePluginsConfigMapMigration(ctx, apiReader, *params, tenant)
			if gateErr != nil {
				return payloadProcessingSwitchOutcome{}, fmt.Errorf("evaluate plugins ConfigMap migration: %w", gateErr)
			}
			if gate.Decision == pluginsMigrationBlock {
				log.Info("blocking IPP→Praxis migration for non-standard plugins ConfigMap",
					"reason", gate.Reason,
					"forceAnnotation", AnnotationForcePayloadProcessingMigration+"=true")
				if err := setPayloadProcessingMigrationAnnotation(ctx, c, tenant, PayloadProcessingMigrationBlocked); err != nil {
					return payloadProcessingSwitchOutcome{}, fmt.Errorf("mark payload-processing migration blocked: %w", err)
				}
				params.Warnings = append(params.Warnings, gate.Reason)
				return payloadProcessingSwitchOutcome{blockedReason: gate.Reason}, nil
			}
			log.Info("plugins ConfigMap migration gate allow", "baseline", gate.Baseline, "reason", gate.Reason)
			intent, err := persistAPITranslationMigrationIntent(
				ctx, c, apiReader, tenant, ippBaselineTranslatesRequests(gate.Baseline),
			)
			if err != nil {
				return payloadProcessingSwitchOutcome{}, fmt.Errorf("prepare API translation migration intent before IPP cleanup: %w", err)
			}
			// The intent, not the possibly stale tenant spec, decides whether
			// Praxis translates Anthropic Messages bindings after cleanup.
			affectedModels, err := legacyIPPTranslationModels(ctx, apiReader, *params, tenant, intent.Enabled)
			if err != nil {
				blockedReason := fmt.Sprintf("cannot assess legacy IPP translation compatibility (%v); keeping the IPP ConfigMap and resources", err)
				if err := setPayloadProcessingMigrationAnnotation(ctx, c, tenant, PayloadProcessingMigrationBlocked); err != nil {
					return payloadProcessingSwitchOutcome{}, fmt.Errorf("mark API translation compatibility migration blocked: %w", err)
				}
				params.Warnings = append(params.Warnings, blockedReason)
				return payloadProcessingSwitchOutcome{blockedReason: blockedReason}, nil
			}
			if len(affectedModels) > 0 {
				compatibilityRisk := apiTranslationCompatibilityRisk(affectedModels)
				switch {
				case gate.Forced:
					params.Warnings = append(params.Warnings, forcedMigrationReason(compatibilityRisk, true))
				case intent.Explicit && !intent.Enabled:
					params.Warnings = append(params.Warnings, compatibilityRisk+explicitFalseAcceptsRisk)
				default:
					forceOutcome := "the listed bindings lose IPP parity"
					if intent.Enabled {
						forceOutcome = "API translation stays on, so only " + forceOutcome
					}
					blockedReason := fmt.Sprintf(
						"%s; keeping the IPP ConfigMap and resources. To migrate, set %s=true after reviewing the risk: %s. "+
							"Setting spec.apiTranslation.enabled=false instead also turns off targetModel and path rewriting for every ExternalModel, "+
							"so models named differently from their targetModel or using a non-default provider path stop working too. Neither establishes parity.",
						compatibilityRisk,
						AnnotationForcePayloadProcessingMigration,
						forceOutcome,
					)
					log.Info("blocking IPP→Praxis migration because provider translation is not available", "reason", blockedReason)
					if err := setPayloadProcessingMigrationAnnotation(ctx, c, tenant, PayloadProcessingMigrationBlocked); err != nil {
						return payloadProcessingSwitchOutcome{}, fmt.Errorf("mark API translation compatibility migration blocked: %w", err)
					}
					params.Warnings = append(params.Warnings, blockedReason)
					return payloadProcessingSwitchOutcome{blockedReason: blockedReason}, nil
				}
			}
			acceptedRisk := ""
			if len(affectedModels) > 0 {
				switch {
				case gate.Forced:
					acceptedRisk = APITranslationMigrationRiskForced
				case intent.Explicit && !intent.Enabled:
					acceptedRisk = APITranslationMigrationRiskExplicitFalse
				}
			} else if gate.Baseline == "force" {
				// A force migration of a customized IPP ConfigMap is a durable
				// compatibility choice even when no current ExternalModel needs
				// provider-format translation.
				acceptedRisk = APITranslationMigrationRiskForced
			}
			if acceptedRisk != "" {
				if err := persistAPITranslationMigrationRisk(ctx, c, tenant, acceptedRisk); err != nil {
					return payloadProcessingSwitchOutcome{}, fmt.Errorf("persist accepted API translation migration risk before IPP cleanup: %w", err)
				}
			}
			if gate.Forced {
				params.Warnings = append(params.Warnings, gate.Reason)
			}
			if err := cleanupIPPResources(ctx, c, *params, mcfg.UID, log); err != nil {
				return payloadProcessingSwitchOutcome{}, fmt.Errorf("cleanup IPP resources: %w", err)
			}
			if err := setPayloadProcessingMigrationAnnotation(ctx, c, tenant, ""); err != nil {
				return payloadProcessingSwitchOutcome{}, fmt.Errorf("clear payload-processing migration annotation: %w", err)
			}
			if err := markPayloadProcessingCleanupComplete(ctx, c, tenant); err != nil {
				return payloadProcessingSwitchOutcome{}, fmt.Errorf("mark payload-processing cleanup complete: %w", err)
			}
		default:
			// Any other value is a peer claim; do not overwrite it.
		}
		return payloadProcessingSwitchOutcome{}, nil
	}

	// Legacy IPP is selected. Status drives the handshake (no bundleExists gate):
	//   absent            → apply
	//   cleanup-complete  → CAS-claim to absent, then apply
	//   any other value   → wait for peer switch-off
	ready, err := ensureLegacyMayDeploy(ctx, c, tenant)
	if err != nil {
		return payloadProcessingSwitchOutcome{}, fmt.Errorf("ensure legacy may deploy: %w", err)
	}
	if !ready {
		return payloadProcessingSwitchOutcome{
			pendingDetail: "waiting for the praxis payload-processing cleanup to finish before redeploying legacy IPP",
		}, nil
	}
	if err := cleanupPayloadProcessingHPA(ctx, c, *params, log); err != nil {
		return payloadProcessingSwitchOutcome{}, fmt.Errorf("cleanup payload-processing HPA: %w", err)
	}
	if err := cleanupPayloadPreProcessingHPA(ctx, c, *params, log); err != nil {
		return payloadProcessingSwitchOutcome{}, fmt.Errorf("cleanup payload-pre-processing HPA: %w", err)
	}
	return payloadProcessingSwitchOutcome{}, nil
}

// Run executes the Tenant platform pipeline (dependencies → prerequisites → render → apply → status).
// The application namespace is derived from the tenant config namespace.
func Run(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	scheme *runtime.Scheme,
	tenant client.Object,
	fallbackGatewayRef maasv1alpha1.TenantGatewayRef,
	manifestPath string,
	controllerNs string,
	clusterAudience string,
	monitoringNamespace string,
	mcfg *maasv1alpha1.Config,
) (*RunResult, error) {
	manifestPath, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("manifest path: %w", err)
	}

	if err := CheckDependencies(ctx, c); err != nil {
		return nil, err
	}

	appNs := tenant.GetNamespace()
	if errs := validation.IsDNS1123Subdomain(appNs); len(errs) > 0 {
		return nil, fmt.Errorf("invalid application namespace %q: %v", appNs, errs)
	}

	usageMetricsDashboard := false
	usageLogging := false
	if mcfg != nil {
		usageMetricsDashboard = ptr.Deref(mcfg.Spec.UsageMetricsDashboard, false)
		usageLogging = ptr.Deref(mcfg.Spec.UsageLogging, false)
	}
	if err := ValidatePrerequisites(ctx, c, appNs, usageMetricsDashboard, usageLogging, IsTelemetryEnabled(telemetryConfigFor(tenant))); err != nil {
		return nil, fmt.Errorf("prerequisites: %w", err)
	}

	platformContext, err := ResolvePlatformContext(ctx, c, tenant, fallbackGatewayRef)
	if err != nil {
		return nil, err
	}

	return RunPlatform(ctx, log, c, scheme, tenant, platformContext, manifestPath, appNs, controllerNs, clusterAudience, monitoringNamespace, mcfg)
}

const maasParametersConfigMapName = "maas-parameters"

// syncMaaSParametersConfigMap patches the maas-parameters ConfigMap with
// tenant-specific values. The RHOAI operator creates this ConfigMap with
// defaults from params.env; the maas-controller updates keys that the
// Tenant CR overrides (e.g., api-key-max-expiration-days).
func syncMaaSParametersConfigMap(ctx context.Context, c client.Client, namespace string, params PlatformParams, log logr.Logger) error {
	key := types.NamespacedName{Namespace: namespace, Name: maasParametersConfigMapName}

	// Quick check: skip if already correct (avoids unnecessary writes).
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(4).Info("maas-parameters ConfigMap not found, skipping sync")
			return nil
		}
		return fmt.Errorf("get maas-parameters ConfigMap: %w", err)
	}
	if cm.Data["api-key-max-expiration-days"] == params.APIKeyMaxExpirationDays {
		return nil
	}

	log.Info("Updating maas-parameters ConfigMap", "api-key-max-expiration-days", params.APIKeyMaxExpirationDays)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &corev1.ConfigMap{}
		if err := c.Get(ctx, key, latest); err != nil {
			return err
		}
		if latest.Data == nil {
			latest.Data = make(map[string]string)
		}
		latest.Data["api-key-max-expiration-days"] = params.APIKeyMaxExpirationDays
		return c.Update(ctx, latest)
	})
}

// MaasAPIDeploymentReady mirrors ODH deployments action for maas-api.
func MaasAPIDeploymentReady(ctx context.Context, c client.Client, appNamespace, tenantID string) (ready bool, detail string, err error) {
	dep := &appsv1.Deployment{}
	deploymentName := MaaSAPIDeploymentName(tenantID)
	key := types.NamespacedName{Namespace: appNamespace, Name: deploymentName}
	if err := c.Get(ctx, key, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("deployment %s/%s not found", appNamespace, deploymentName), nil
		}
		return false, "", err
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	if dep.Status.ObservedGeneration < dep.Generation {
		return false, "waiting for deployment spec to be observed", nil
	}
	if dep.Status.UpdatedReplicas < desired {
		return false, fmt.Sprintf("updated replicas %d/%d", dep.Status.UpdatedReplicas, desired), nil
	}
	if dep.Status.AvailableReplicas < desired {
		return false, fmt.Sprintf("available replicas %d/%d", dep.Status.AvailableReplicas, desired), nil
	}
	return true, "", nil
}

// PayloadProcessingEnvoyFilterReady verifies the per-tenant gateway EnvoyFilter that
// wires ext_proc is present with a priority high enough to run after Kuadrant's wasm
// insert. Without that, RHCL body-routed inference returns 404 NR on that gateway.
//
// This is a config-shape check (not a live config_dump). Use
// scripts/check-payload-ext-proc-filters.sh to confirm filters are in the proxy.
func PayloadProcessingEnvoyFilterReady(ctx context.Context, c client.Client, gatewayNamespace, gatewayName, tenantID string) (ready bool, detail string, err error) {
	efName := PayloadProcessingEnvoyFilterName(tenantID)
	ef := &unstructured.Unstructured{}
	ef.SetGroupVersionKind(GVKEnvoyFilter)
	key := types.NamespacedName{Namespace: gatewayNamespace, Name: efName}
	if err := c.Get(ctx, key, ef); err != nil {
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf(
				"EnvoyFilter %s/%s not found — ext_proc will not run; body-routed /v1/* returns 404 NR",
				gatewayNamespace, efName), nil
		}
		return false, "", err
	}

	priority, found, err := unstructured.NestedInt64(ef.Object, "spec", "priority")
	if err != nil {
		return false, "", fmt.Errorf("read EnvoyFilter priority: %w", err)
	}
	if !found || priority < PayloadProcessingEnvoyFilterPriority {
		shown := "missing"
		if found {
			shown = strconv.FormatInt(priority, 10)
		}
		return false, fmt.Sprintf(
			"EnvoyFilter %s/%s spec.priority=%s; need >= %d so HTTP_FILTER inserts apply after Kuadrant wasm (otherwise body-routed /v1/* returns 404 NR)",
			gatewayNamespace, efName, shown, PayloadProcessingEnvoyFilterPriority), nil
	}

	// Istio 1.26+: targetRefs and workloadSelector are mutually exclusive. MaaS
	// EnvoyFilters use workloadSelector keyed by gateway-name (see params patch).
	wsLabels, found, err := unstructured.NestedStringMap(ef.Object, "spec", "workloadSelector", "labels")
	if err != nil {
		return false, "", fmt.Errorf("read EnvoyFilter workloadSelector: %w", err)
	}
	const gatewayNameLabel = "gateway.networking.k8s.io/gateway-name"
	if !found || wsLabels[gatewayNameLabel] == "" {
		return false, fmt.Sprintf(
			"EnvoyFilter %s/%s has no workloadSelector.labels[%q]",
			gatewayNamespace, efName, gatewayNameLabel), nil
	}
	if got := wsLabels[gatewayNameLabel]; got != gatewayName {
		return false, fmt.Sprintf(
			"EnvoyFilter %s/%s workloadSelector.labels[%q]=%q; expected gateway %q",
			gatewayNamespace, efName, gatewayNameLabel, got, gatewayName), nil
	}
	return true, "", nil
}

const aiGatewayControllerFieldOwner = "ai-gateway-controller"

const ippExternalModelManagedBy = "ipp-external-model-reconciler"

// The IPP ExternalProvider reconciler labels the transport it creates for a
// provider with these values.
const (
	ippExternalProviderManagedBy = "ipp-external-provider-reconciler"
	ippExternalProviderLabel     = "inference.opendatahub.io/external-provider"
)

var inferenceExternalProviderOwnerGVK = schema.GroupVersionKind{Group: "inference.opendatahub.io", Version: "v1alpha1", Kind: "ExternalProvider"}

const ippExternalModelLabel = "inference.opendatahub.io/external-model"

var inferenceExternalModelRouteOwnerGVK = schema.GroupVersionKind{Group: "inference.opendatahub.io", Version: "v1alpha1", Kind: "ExternalModel"}

func payloadProcessingStatus(tenant client.Object) string {
	annotations := tenant.GetAnnotations()
	if annotations == nil {
		return ""
	}
	return annotations[AnnotationPayloadProcessingStatus]
}

func isPayloadProcessingCleanupComplete(tenant client.Object) bool {
	return payloadProcessingStatus(tenant) == PayloadProcessingStatusCleanupComplete
}

func markPayloadProcessingCleanupComplete(ctx context.Context, c client.Client, tenant client.Object) error {
	return patchTenantAnnotations(ctx, c, tenant, func(annotations map[string]string) {
		annotations[AnnotationPayloadProcessingStatus] = PayloadProcessingStatusCleanupComplete
	})
}

// ensureLegacyMayDeploy decides whether legacy IPP may apply for tenant.
//
//	absent           → ready
//	cleanup-complete → CAS-claim to absent, then ready
//	any other value  → wait (peer owns the dataplane)
func ensureLegacyMayDeploy(ctx context.Context, c client.Client, tenant client.Object) (ready bool, err error) {
	switch payloadProcessingStatus(tenant) {
	case "":
		return true, nil
	case PayloadProcessingStatusCleanupComplete:
		return claimLegacySteady(ctx, c, tenant)
	default:
		return false, nil
	}
}

// legacyIPPBundleExists reports whether this tenant's legacy IPP Deployment is
// already present. Kept for tests / diagnostics; the deploy gate no longer
// uses it (status is the durable claim).
func legacyIPPBundleExists(ctx context.Context, c client.Client, params PlatformParams) (bool, error) {
	dep := &appsv1.Deployment{}
	key := types.NamespacedName{Namespace: params.GatewayNamespace, Name: PayloadProcessingDeploymentName(params.TenantIdentifier)}
	if err := c.Get(ctx, key, dep); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get legacy IPP deployment %s/%s: %w", key.Namespace, key.Name, err)
	}
	return true, nil
}

// claimLegacySteady atomically consumes cleanup-complete by deleting the
// status annotation (legacy steady = absent) via optimistic-concurrency Update.
func claimLegacySteady(ctx context.Context, c client.Client, tenant client.Object) (claimed bool, err error) {
	latest, ok := tenant.DeepCopyObject().(client.Object)
	if !ok {
		return false, fmt.Errorf("expected client.Object copy, got %T", tenant.DeepCopyObject())
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(tenant), latest); err != nil {
		return false, fmt.Errorf("get tenant config for payload-processing status claim: %w", err)
	}
	if payloadProcessingStatus(latest) != PayloadProcessingStatusCleanupComplete {
		return false, nil
	}
	annotations := latest.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	delete(annotations, AnnotationPayloadProcessingStatus)
	latest.SetAnnotations(annotations)
	if err := c.Update(ctx, latest); err != nil {
		if apierrors.IsConflict(err) {
			return false, nil
		}
		return false, fmt.Errorf("claim payload-processing status to legacy steady: %w", err)
	}
	return true, nil
}

func patchTenantAnnotations(ctx context.Context, c client.Client, tenant client.Object, mutate func(map[string]string)) error {
	key := client.ObjectKeyFromObject(tenant)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, ok := tenant.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("expected client.Object copy, got %T", tenant.DeepCopyObject())
		}
		if err := c.Get(ctx, key, latest); err != nil {
			return err
		}
		base, ok := latest.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("expected client.Object copy, got %T", latest.DeepCopyObject())
		}
		annotations := latest.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		mutate(annotations)
		latest.SetAnnotations(annotations)
		return c.Patch(ctx, latest, client.MergeFrom(base))
	})
}

func hasSSAFieldManager(obj *unstructured.Unstructured, manager string) bool {
	managedFields, found, err := unstructured.NestedSlice(obj.Object, "metadata", "managedFields")
	if err != nil || !found {
		return false
	}
	for _, entry := range managedFields {
		field, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if mgr, _ := field["manager"].(string); mgr == manager {
			return true
		}
	}
	return false
}

func hasConfigControllerOwner(obj *unstructured.Unstructured, configUID types.UID) bool {
	if configUID == "" {
		return false
	}
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind != "Config" || ref.UID != configUID {
			continue
		}
		if ref.Controller != nil && *ref.Controller {
			return true
		}
	}
	return false
}

// isMaaSOwnedIPPResource reports whether obj is safe to delete during the one-shot
// Praxis enablement cleanup. Resources owned by ai-gateway-controller are excluded.
//
// opendatahub.io/managed=false does NOT block cleanup: that annotation only opts a
// resource out of steady-state SSA (see ApplyRendered). Backend switch-off must
// still remove the whole IPP name set — including the plugins ConfigMap maas
// stamps managed=false on — so the other controller can recreate it in its own
// schema. Unmanaged leftovers (and MaaS-owned operands) are therefore deleted;
// only cross-controller praxis ownership is preserved as a race guard.
func isMaaSOwnedIPPResource(obj *unstructured.Unstructured, configUID types.UID) bool {
	if hasSSAFieldManager(obj, aiGatewayControllerFieldOwner) {
		return false
	}
	if ann := obj.GetAnnotations(); ann != nil && ann[AnnotationManaged] == "false" {
		return true
	}
	if hasConfigControllerOwner(obj, configUID) {
		return true
	}
	if hasSSAFieldManager(obj, ssaFieldOwner) {
		return true
	}
	labels := obj.GetLabels()
	if labels != nil && labels[LabelTenantName] != "" {
		return true
	}
	return false
}

func setConfigControllerOwnerRef(obj *unstructured.Unstructured, configUID types.UID) {
	if configUID == "" {
		return
	}
	controller := true
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: "maas.opendatahub.io/v1alpha1",
		Kind:       "Config",
		Name:       maasv1alpha1.ConfigInstanceName,
		UID:        configUID,
		Controller: &controller,
	}})
}

type ippResourceRef struct {
	gvk       schema.GroupVersionKind
	namespace string
	name      string
}

// ippResourcesForTenant lists IPP operands maas-controller may have created for a tenant.
// When SkipIPP is true these are omitted from the rendered set; explicit deletion is
// required because SSA apply does not remove absent resources (see cleanupPayloadProcessingHPA).
func ippResourcesForTenant(params PlatformParams) []ippResourceRef {
	tenantID := params.TenantIdentifier
	gatewayNamespace := params.GatewayNamespace
	return []ippResourceRef{
		{gvk: GVKHPA, namespace: gatewayNamespace, name: PayloadProcessingHPAName(tenantID)},
		{gvk: GVKHPA, namespace: gatewayNamespace, name: PayloadPreProcessingHPAName(tenantID)},
		{gvk: GVKDeployment, namespace: gatewayNamespace, name: PayloadProcessingDeploymentName(tenantID)},
		{gvk: GVKDeployment, namespace: gatewayNamespace, name: PayloadPreProcessingDeploymentName(tenantID)},
		{gvk: GVKService, namespace: gatewayNamespace, name: PayloadProcessingServiceName(tenantID)},
		{gvk: GVKService, namespace: gatewayNamespace, name: PayloadPreProcessingServiceName(tenantID)},
		{gvk: GVKEnvoyFilter, namespace: gatewayNamespace, name: PayloadProcessingEnvoyFilterName(tenantID)},
		{gvk: GVKNetworkPolicy, namespace: gatewayNamespace, name: PayloadProcessingNetworkPolicyName(tenantID)},
		{gvk: GVKDestinationRule, namespace: gatewayNamespace, name: PayloadProcessingDeploymentName(tenantID)},
		{gvk: GVKDestinationRule, namespace: gatewayNamespace, name: PayloadPreProcessingDeploymentName(tenantID)},
		{gvk: GVKServiceAccount, namespace: gatewayNamespace, name: PayloadProcessingServiceAccountName(tenantID)},
		{gvk: GVKConfigMap, namespace: gatewayNamespace, name: PayloadProcessingPluginsConfigMapForTenant(tenantID)},
		{gvk: GVKClusterRoleBinding, name: PayloadProcessingReaderClusterRoleBindingNameForTenant(tenantID)},
	}
}

// cleanupIPPResources removes maas-controller IPP operands during one-shot Praxis
// enablement. Only MaaS-owned resources are deleted; ai-gateway-controller resources
// at the same names are left intact.
func cleanupIPPResources(ctx context.Context, c client.Client, params PlatformParams, configUID types.UID, log logr.Logger) error {
	for _, ref := range ippResourcesForTenant(params) {
		if err := deleteIPPResourceIfManaged(ctx, c, ref, configUID, log); err != nil {
			return err
		}
	}
	if err := ensureIPPWritersStopped(ctx, c, params, configUID); err != nil {
		return err
	}
	if err := cleanupIPPExternalModelRoutes(ctx, c, params, log); err != nil {
		return err
	}
	if err := cleanupIPPExternalProviderTransport(ctx, c, params, log); err != nil {
		return err
	}
	return nil
}

func ensureIPPWritersStopped(ctx context.Context, c client.Client, params PlatformParams, configUID types.UID) error {
	// The pinned IPP entrypoint enables its ExternalModel reconciler unless
	// DISABLE_EXTERNAL_MODEL_CONTROLLER=true. MaaS does not claim to observe
	// that flag; it proves the writer is stopped by observing its owned
	// Deployment and tenant-scoped pods disappear before route cleanup.
	var writerChecks []ippResourceRef
	for _, ref := range ippResourcesForTenant(params) {
		if ref.gvk != GVKDeployment {
			continue
		}
		writerChecks = append(writerChecks, ref)
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(ref.gvk)
		if err := c.Get(ctx, client.ObjectKey{Namespace: ref.namespace, Name: ref.name}, obj); err == nil {
			if isMaaSOwnedIPPResource(obj, configUID) {
				if obj.GetDeletionTimestamp() != nil {
					return fmt.Errorf("IPP writer %s/%s is terminating; defer IPP-owned HTTPRoute cleanup", ref.namespace, ref.name)
				}
				return fmt.Errorf("IPP writer %s/%s is still present; defer IPP-owned HTTPRoute cleanup", ref.namespace, ref.name)
			}
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check IPP writer %s/%s: %w", ref.namespace, ref.name, err)
		}
	}
	for _, ref := range writerChecks {
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, client.InNamespace(ref.namespace), client.MatchingLabels{LabelTenantInstance: ref.name}); err != nil {
			return fmt.Errorf("check IPP writer pods for %s/%s: %w", ref.namespace, ref.name, err)
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			labels := pod.GetLabels()
			if labels["app.kubernetes.io/managed-by"] == aiGatewayControllerFieldOwner {
				continue
			}
			app := labels["app"]
			if app == "" {
				return fmt.Errorf("IPP writer pod %s/%s has ambiguous identity; defer IPP-owned HTTPRoute cleanup", pod.Namespace, pod.Name)
			}
			if app == PayloadProcessingName || app == PayloadPreProcessingName {
				return fmt.Errorf("IPP writer pod %s/%s is still present; defer IPP-owned HTTPRoute cleanup", pod.Namespace, pod.Name)
			}
		}
	}
	return nil
}

// cleanupIPPExternalModelRoutes removes only routes created by the IPP ExternalModel
// reconciler. Route names alone do not prove ownership. ModelNamespace is the
// tenant namespace containing ExternalModels and their routes. The default
// tenant's IPP also served the namespaces of no tenant, whose models
// ai-gateway-controller now attaches to the default tenant's Gateway (see
// tenantNamespaces), so its cleanup searches those too. AppNamespace may be
// shared infrastructure and must not be searched by this cleanup. Foreground
// deletion of the IPP Deployments completes before this runs, ensuring their
// in-process route writer has stopped.
func cleanupIPPExternalModelRoutes(ctx context.Context, c client.Client, params PlatformParams, log logr.Logger) error {
	if params.ModelNamespace == "" {
		return errors.New("model namespace is required for IPP-owned HTTPRoute cleanup")
	}
	routes := &unstructured.UnstructuredList{}
	routes.SetGroupVersionKind(GVKHTTPRoute.GroupVersion().WithKind("HTTPRouteList"))
	listOpts, inScope, scope, err := ippModelNamespaceScope(ctx, c, params)
	if err != nil {
		return fmt.Errorf("clean up IPP-owned HTTPRoutes: %w", err)
	}
	// The tenant's IPP may also have routed models of other namespaces on the
	// tenant's Gateway: the default tenant's IPP serves every namespace,
	// including those of other tenants, and a 3.5 IPP kept by a blocked
	// migration still does (RHOAIENG-102557). Once the tenant leaves IPP its
	// routes on that Gateway are stale wherever they are, except in the shared
	// infrastructure namespace.
	if params.GatewayName != "" {
		listOpts, scope = nil, "cluster-wide"
	}
	listOpts = append(listOpts, client.MatchingLabels{"app.kubernetes.io/managed-by": ippExternalModelManagedBy})
	if err := c.List(ctx, routes, listOpts...); err != nil {
		return fmt.Errorf("list existing IPP HTTPRoutes %s: %w", scope, err)
	}
	for i := range routes.Items {
		route := &routes.Items[i]
		namespace := route.GetNamespace()
		if !inScope(namespace) && (namespace == params.AppNamespace || !routeOnGateway(route, params.GatewayNamespace, params.GatewayName)) {
			continue
		}
		modelName := route.GetLabels()[ippExternalModelLabel]
		if modelName == "" || hasSSAFieldManager(route, aiGatewayControllerFieldOwner) {
			continue
		}
		owner := controllerOwner(route, inferenceExternalModelRouteOwnerGVK, modelName)
		if owner == nil || owner.UID == "" {
			log.Info("Skipping ambiguous IPP HTTPRoute cleanup", "name", route.GetName(), "namespace", route.GetNamespace())
			continue
		}
		inference := &unstructured.Unstructured{}
		inference.SetGroupVersionKind(inferenceExternalModelRouteOwnerGVK)
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: modelName}, inference); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get inference ExternalModel %s/%s for IPP-owned route %s: %w", namespace, modelName, route.GetName(), err)
		}
		if inference.GetUID() != owner.UID {
			continue
		}
		log.Info("Deleting IPP-owned ExternalModel HTTPRoute while enabling Praxis", "name", route.GetName(), "namespace", route.GetNamespace(), "model", modelName)
		deleteOptions, err := validatedDeleteOptions(route)
		if err != nil {
			return fmt.Errorf("prepare IPP-owned HTTPRoute %s/%s deletion: %w", route.GetNamespace(), route.GetName(), err)
		}
		if err := c.Delete(ctx, route, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale IPP HTTPRoute %s/%s: %w", route.GetNamespace(), route.GetName(), err)
		}
	}
	return nil
}

// routeOnGateway reports whether the HTTPRoute names the Gateway as a parent.
func routeOnGateway(route *unstructured.Unstructured, gatewayNamespace, gatewayName string) bool {
	if gatewayName == "" {
		return false
	}
	parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
	for _, raw := range parents {
		parent, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if kind, _ := parent["kind"].(string); kind != "" && kind != "Gateway" {
			continue
		}
		name, _ := parent["name"].(string)
		namespace, _ := parent["namespace"].(string)
		if namespace == "" {
			namespace = route.GetNamespace()
		}
		if name == gatewayName && namespace == gatewayNamespace {
			return true
		}
	}
	return false
}

// ippModelNamespaceScope returns where IPP served the tenant's models: its
// model namespace or, for the default tenant, also every namespace of no
// tenant (see cleanupIPPExternalModelRoutes).
func ippModelNamespaceScope(ctx context.Context, c client.Client, params PlatformParams) (
	listOpts []client.ListOption, inScope func(namespace string) bool, scope string, err error) {
	if params.TenantIdentifier != "" {
		return []client.ListOption{client.InNamespace(params.ModelNamespace)},
			func(namespace string) bool { return namespace == params.ModelNamespace },
			"in " + params.ModelNamespace, nil
	}
	tenantNS, err := tenantNamespaces(ctx, c)
	if err != nil {
		return nil, nil, "", err
	}
	return nil, func(namespace string) bool {
		return namespace == params.ModelNamespace || namespace != params.AppNamespace && !tenantNS.Has(namespace)
	}, "cluster-wide", nil
}

// cleanupIPPExternalProviderTransport removes the Service, ServiceEntry and
// DestinationRule the IPP ExternalProvider reconciler created next to each
// provider, in the namespaces cleanupIPPExternalModelRoutes searches.
// ai-gateway-controller applies its own transport under other names, so these
// would otherwise remain until their provider is deleted, with two
// ServiceEntries and DestinationRules for each provider host. Only an object
// whose controller is the ExternalProvider it names is deleted; the IPP
// writers have stopped before this runs.
func cleanupIPPExternalProviderTransport(ctx context.Context, c client.Client, params PlatformParams, log logr.Logger) error {
	if params.ModelNamespace == "" {
		return errors.New("model namespace is required for IPP-owned provider transport cleanup")
	}
	listOpts, inScope, scope, err := ippModelNamespaceScope(ctx, c, params)
	if err != nil {
		return fmt.Errorf("clean up IPP-owned provider transport: %w", err)
	}
	listOpts = append(listOpts, client.MatchingLabels{"app.kubernetes.io/managed-by": ippExternalProviderManagedBy})
	for _, gvk := range []schema.GroupVersionKind{GVKService, GVKServiceEntry, GVKDestinationRule} {
		objects := &unstructured.UnstructuredList{}
		objects.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := c.List(ctx, objects, listOpts...); err != nil {
			return fmt.Errorf("list IPP provider %ss %s: %w", gvk.Kind, scope, err)
		}
		for i := range objects.Items {
			obj := &objects.Items[i]
			namespace := obj.GetNamespace()
			providerName := obj.GetLabels()[ippExternalProviderLabel]
			if !inScope(namespace) || providerName == "" || hasSSAFieldManager(obj, aiGatewayControllerFieldOwner) {
				continue
			}
			owner := controllerOwner(obj, inferenceExternalProviderOwnerGVK, providerName)
			if owner == nil || owner.UID == "" {
				log.Info("Skipping ambiguous IPP provider transport cleanup", "kind", gvk.Kind, "name", obj.GetName(), "namespace", namespace)
				continue
			}
			provider := &unstructured.Unstructured{}
			provider.SetGroupVersionKind(inferenceExternalProviderOwnerGVK)
			if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: providerName}, provider); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return fmt.Errorf("get inference ExternalProvider %s/%s for IPP-owned %s %s: %w", namespace, providerName, gvk.Kind, obj.GetName(), err)
			}
			if provider.GetUID() != owner.UID {
				continue
			}
			log.Info("Deleting IPP-owned provider transport while enabling Praxis", "kind", gvk.Kind, "name", obj.GetName(), "namespace", namespace, "provider", providerName)
			deleteOptions, err := validatedDeleteOptions(obj)
			if err != nil {
				return fmt.Errorf("prepare IPP-owned %s %s/%s deletion: %w", gvk.Kind, namespace, obj.GetName(), err)
			}
			if err := c.Delete(ctx, obj, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete stale IPP %s %s/%s: %w", gvk.Kind, namespace, obj.GetName(), err)
			}
		}
	}
	return nil
}

func controllerOwner(obj *unstructured.Unstructured, gvk schema.GroupVersionKind, name string) *metav1.OwnerReference {
	var match *metav1.OwnerReference
	for _, owner := range obj.GetOwnerReferences() {
		if owner.Controller != nil && *owner.Controller && owner.APIVersion == gvk.GroupVersion().String() && owner.Kind == gvk.Kind && owner.Name == name {
			if match != nil {
				return nil
			}
			ownerRef := owner
			match = &ownerRef
		}
	}
	return match
}

func deleteIPPResourceIfManaged(ctx context.Context, c client.Client, ref ippResourceRef, configUID types.UID, log logr.Logger) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(ref.gvk)
	obj.SetName(ref.name)
	obj.SetNamespace(ref.namespace)

	key := client.ObjectKeyFromObject(obj)
	if err := c.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get %s %s/%s: %w", ref.gvk.Kind, ref.namespace, ref.name, err)
	}

	if !isMaaSOwnedIPPResource(obj, configUID) {
		log.V(1).Info("Skipping IPP cleanup for resource not owned by maas-controller",
			"kind", ref.gvk.Kind, "name", ref.name, "namespace", ref.namespace)
		return nil
	}

	log.Info("Deleting IPP resource while enabling Praxis",
		"kind", ref.gvk.Kind, "name", ref.name, "namespace", ref.namespace)
	deleteOptions, err := validatedDeleteOptions(obj)
	if err != nil {
		return fmt.Errorf("prepare %s %s/%s deletion: %w", ref.gvk.Kind, ref.namespace, ref.name, err)
	}
	if ref.gvk == GVKDeployment {
		deleteOptions = append(deleteOptions, client.PropagationPolicy(metav1.DeletePropagationForeground))
	}
	if err := c.Delete(ctx, obj, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s %s/%s: %w", ref.gvk.Kind, ref.namespace, ref.name, err)
	}
	return nil
}

func validatedDeleteOptions(obj client.Object) ([]client.DeleteOption, error) {
	uid := obj.GetUID()
	resourceVersion := obj.GetResourceVersion()
	if uid == "" || resourceVersion == "" {
		return nil, fmt.Errorf("validated object %s/%s is missing UID or resourceVersion", obj.GetNamespace(), obj.GetName())
	}
	return []client.DeleteOption{client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}}, nil
}

// cleanupPayloadProcessingHPA deletes the payload-processing HPA when autoscaling
// is disabled. This is necessary because SSA only creates/updates resources but never
// deletes resources that are no longer in the rendered set. Without explicit cleanup,
// an HPA created during an autoscaling-enabled reconcile would remain active after
// the autoscaling annotation is removed, continuing to scale pods.
func cleanupPayloadProcessingHPA(ctx context.Context, c client.Client, params PlatformParams, log logr.Logger) error {
	if params.PayloadProcessingAutoscaling {
		// Autoscaling is enabled; the HPA is (being) created, nothing to clean up.
		return nil
	}
	return deleteOrphanedHPA(ctx, c, params.GatewayNamespace, PayloadProcessingHPAName(params.TenantIdentifier), "payload-processing", log)
}

// cleanupPayloadPreProcessingHPA deletes the payload-pre-processing HPA when autoscaling is disabled.
func cleanupPayloadPreProcessingHPA(ctx context.Context, c client.Client, params PlatformParams, log logr.Logger) error {
	if params.PayloadPreProcessingAutoscaling {
		return nil
	}
	return deleteOrphanedHPA(ctx, c, params.GatewayNamespace, PayloadPreProcessingHPAName(params.TenantIdentifier), "payload-pre-processing", log)
}

func deleteOrphanedHPA(ctx context.Context, c client.Client, namespace, hpaName, logLabel string, log logr.Logger) error {
	hpa := &unstructured.Unstructured{}
	hpa.SetGroupVersionKind(GVKHPA)
	key := types.NamespacedName{Namespace: namespace, Name: hpaName}

	if err := c.Get(ctx, key, hpa); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // No HPA exists, nothing to clean up.
		}
		return fmt.Errorf("get HPA %s/%s: %w", namespace, hpaName, err)
	}

	log.Info("Deleting orphaned "+logLabel+" HPA (autoscaling disabled)",
		"hpa", hpaName, "namespace", namespace)
	if err := c.Delete(ctx, hpa); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete HPA %s/%s: %w", namespace, hpaName, err)
	}
	return nil
}

func maasAPIEgressNetworkPolicyDisabled(spec maasv1alpha1.ConfigSpec) bool {
	return spec.MaasAPIEgressNetworkPolicy == maasv1alpha1.MaaSAPIEgressNetworkPolicyDisabled
}

func applyMaaSAPIEgressConfig(params *PlatformParams, mcfg *maasv1alpha1.Config) {
	if params == nil || mcfg == nil {
		return
	}
	params.MaaSAPIEgressNetworkPolicyDisabled = maasAPIEgressNetworkPolicyDisabled(mcfg.Spec)
	if params.MaaSAPIEgressNetworkPolicyDisabled {
		params.MaaSAPIEgressRules = nil
		params.MaaSAPIAdditionalEgressRules = nil
		return
	}
	params.MaaSAPIEgressRules = mcfg.Spec.NetworkPolicyEgressRules
	params.MaaSAPIAdditionalEgressRules = mcfg.Spec.NetworkPolicyAdditionalEgressRules
}

// applyMaaSAPIPreserveEgressConfig copies the live restrictive egress block when
// networkPolicyEgressRules is unset so upgrades do not silently add allow-all.
func applyMaaSAPIPreserveEgressConfig(ctx context.Context, c client.Client, params *PlatformParams, mcfg *maasv1alpha1.Config, appNs string, rendered []unstructured.Unstructured) error {
	if params == nil || mcfg == nil {
		return nil
	}
	if params.MaaSAPIEgressNetworkPolicyDisabled || len(params.MaaSAPIEgressRules) > 0 {
		return nil
	}

	np := &unstructured.Unstructured{}
	np.SetGroupVersionKind(GVKNetworkPolicy)
	key := types.NamespacedName{Namespace: appNs, Name: baseMaaSAPIEgressRestrictNetworkPolicyName}
	if err := c.Get(ctx, key, np); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get NetworkPolicy %s/%s: %w", appNs, baseMaaSAPIEgressRestrictNetworkPolicyName, err)
	}
	if !isMaaSManagedObject(np, mcfg.UID) || !networkPolicyDeclaresEgress(np) {
		return nil
	}

	egress, found, err := unstructured.NestedSlice(np.Object, "spec", "egress")
	if err != nil {
		return fmt.Errorf("read live maas-api egress rules: %w", err)
	}
	liveEgress := egress
	if !found {
		liveEgress = []any{}
	}
	if hasAllowAllEgressRule(liveEgress) {
		return nil
	}

	liveEgress = removeAllowAllEgressRules(liveEgress)
	baseline, err := renderedMaaSAPIEgressBaseline(rendered)
	if err != nil {
		return fmt.Errorf("read rendered maas-api egress baseline: %w", err)
	}

	params.MaaSAPIPreserveEgressOnUpgrade = true
	if len(liveEgress) == 0 {
		params.MaaSAPIPreservedEgressRules = []any{}
		return nil
	}
	params.MaaSAPIPreservedEgressRules = composePreservedMaaSAPIEgressRules(liveEgress, baseline, params.MaaSAPIAdditionalEgressRules)
	return nil
}

// isMaaSManagedObject reports whether maas-controller may delete an object it
// rendered during cleanup. External controller ownership wins.
func isMaaSManagedObject(obj *unstructured.Unstructured, configUID types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.UID != configUID {
			return false
		}
	}
	if hasConfigControllerOwner(obj, configUID) {
		return true
	}
	return hasSSAFieldManager(obj, ssaFieldOwner)
}

// cleanupMaaSAPIEgressNetworkPolicy deletes maas-api-egress-restrict when
// maasApiEgressNetworkPolicy is Disabled. SSA only creates/updates resources in
// the rendered set; explicit cleanup is required when the policy is omitted.
func cleanupMaaSAPIEgressNetworkPolicy(ctx context.Context, c client.Client, appNs string, configUID types.UID, log logr.Logger) error {
	np := &unstructured.Unstructured{}
	np.SetGroupVersionKind(GVKNetworkPolicy)
	key := types.NamespacedName{Namespace: appNs, Name: baseMaaSAPIEgressRestrictNetworkPolicyName}

	if err := c.Get(ctx, key, np); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get NetworkPolicy %s/%s: %w", appNs, baseMaaSAPIEgressRestrictNetworkPolicyName, err)
	}

	if !isMaaSManagedObject(np, configUID) {
		log.V(1).Info("Skipping maas-api egress NetworkPolicy cleanup; not managed by maas-controller",
			"name", baseMaaSAPIEgressRestrictNetworkPolicyName, "namespace", appNs)
		return nil
	}

	log.Info("Deleting maas-api egress NetworkPolicy; maasApiEgressNetworkPolicy is Disabled",
		"name", baseMaaSAPIEgressRestrictNetworkPolicyName, "namespace", appNs)
	deleteOptions, err := validatedDeleteOptions(np)
	if err != nil {
		return fmt.Errorf("prepare NetworkPolicy %s/%s deletion: %w", appNs, baseMaaSAPIEgressRestrictNetworkPolicyName, err)
	}
	if err := c.Delete(ctx, np, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete NetworkPolicy %s/%s: %w", appNs, baseMaaSAPIEgressRestrictNetworkPolicyName, err)
	}
	return nil
}

func cleanupLegacyMaaSAPIGatewayNetworkPolicy(
	ctx context.Context,
	c client.Client,
	appNs string,
	configUID types.UID,
	log logr.Logger,
) error {
	np := &unstructured.Unstructured{}
	np.SetGroupVersionKind(GVKNetworkPolicy)
	key := types.NamespacedName{Namespace: appNs, Name: baseMaaSAPIGatewayNetworkPolicyName}

	if err := c.Get(ctx, key, np); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get NetworkPolicy %s/%s: %w", appNs, baseMaaSAPIGatewayNetworkPolicyName, err)
	}
	if !isMaaSManagedObject(np, configUID) {
		log.V(1).Info("Skipping legacy maas-api gateway NetworkPolicy cleanup; not managed by maas-controller",
			"name", baseMaaSAPIGatewayNetworkPolicyName, "namespace", appNs)
		return nil
	}

	tenantConfigs := &maasv1alpha1.MaasTenantConfigList{}
	if err := c.List(ctx, tenantConfigs); err != nil {
		return fmt.Errorf("list MaasTenantConfigs before gateway NetworkPolicy cleanup: %w", err)
	}
	for i := range tenantConfigs.Items {
		tenantConfig := &tenantConfigs.Items[i]
		if !tenantConfig.DeletionTimestamp.IsZero() {
			continue
		}
		tenantID, err := TenantIdentifierFor(tenantConfig)
		if err != nil {
			return fmt.Errorf("resolve tenant identifier for %s/%s before gateway NetworkPolicy cleanup: %w",
				tenantConfig.Namespace, tenantConfig.Name, err)
		}
		scopedName := MaaSAPIGatewayNetworkPolicyName(tenantID)
		scopedPolicy := &unstructured.Unstructured{}
		scopedPolicy.SetGroupVersionKind(GVKNetworkPolicy)
		if err := c.Get(ctx, types.NamespacedName{Namespace: appNs, Name: scopedName}, scopedPolicy); err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("Deferring legacy maas-api gateway NetworkPolicy cleanup; tenant scoped policy is missing",
					"sharedName", baseMaaSAPIGatewayNetworkPolicyName,
					"scopedName", scopedName,
					"namespace", appNs,
					"tenantNamespace", tenantConfig.Namespace,
					"tenantName", tenantConfig.Name)
				return nil
			}
			return fmt.Errorf("get tenant scoped NetworkPolicy %s/%s: %w", appNs, scopedName, err)
		}
		if !isMaaSManagedObject(scopedPolicy, configUID) {
			log.Info("Deferring legacy maas-api gateway NetworkPolicy cleanup; tenant scoped policy is not managed by maas-controller",
				"sharedName", baseMaaSAPIGatewayNetworkPolicyName,
				"scopedName", scopedName,
				"namespace", appNs,
				"tenantNamespace", tenantConfig.Namespace,
				"tenantName", tenantConfig.Name)
			return nil
		}
	}

	log.Info("Deleting legacy shared maas-api gateway NetworkPolicy",
		"name", baseMaaSAPIGatewayNetworkPolicyName, "namespace", appNs)
	deleteOptions, err := validatedDeleteOptions(np)
	if err != nil {
		return fmt.Errorf("prepare NetworkPolicy %s/%s deletion: %w", appNs, baseMaaSAPIGatewayNetworkPolicyName, err)
	}
	if err := c.Delete(ctx, np, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete NetworkPolicy %s/%s: %w", appNs, baseMaaSAPIGatewayNetworkPolicyName, err)
	}
	return nil
}

// rendersMaaSAPIServiceMonitor reports whether resources hold the maas-api-metrics
// ServiceMonitor that replaced the 3.5.x PodMonitor; overlays without it (xKS) never
// rendered the PodMonitor.
func rendersMaaSAPIServiceMonitor(resources []unstructured.Unstructured) bool {
	return slices.ContainsFunc(resources, func(r unstructured.Unstructured) bool {
		return r.GroupVersionKind() == GVKServiceMonitor && r.GetName() == maasAPIMetricsServiceMonitorName
	})
}

// cleanupLegacyMaaSAPIPodMonitor deletes the maas-api-metrics PodMonitor that 3.5.x
// rendered in the app namespace. Applying the render never deletes, so it would keep
// scraping over plain HTTP next to the ServiceMonitor that replaced it. No later
// release renders a PodMonitor of that name, so maas-controller ownership identifies it.
// One annotated opendatahub.io/managed=false is kept.
func cleanupLegacyMaaSAPIPodMonitor(ctx context.Context, c client.Client, appNs string, configUID types.UID, log logr.Logger) error {
	pm := &unstructured.Unstructured{}
	pm.SetGroupVersionKind(GVKPodMonitor)
	key := types.NamespacedName{Namespace: appNs, Name: maasAPIMetricsServiceMonitorName}
	if err := c.Get(ctx, key, pm); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("get PodMonitor %s: %w", key, err)
	}
	if !isMaaSManagedObject(pm, configUID) || pm.GetAnnotations()[AnnotationManaged] == "false" {
		log.V(1).Info("Skipping legacy maas-api PodMonitor cleanup; not managed by maas-controller",
			"name", maasAPIMetricsServiceMonitorName, "namespace", appNs)
		return nil
	}

	log.Info("Deleting legacy maas-api PodMonitor; the maas-api-metrics ServiceMonitor replaced it",
		"name", maasAPIMetricsServiceMonitorName, "namespace", appNs)
	deleteOptions, err := validatedDeleteOptions(pm)
	if err != nil {
		return fmt.Errorf("prepare PodMonitor %s deletion: %w", key, err)
	}
	if err := c.Delete(ctx, pm, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete PodMonitor %s: %w", key, err)
	}
	return nil
}
