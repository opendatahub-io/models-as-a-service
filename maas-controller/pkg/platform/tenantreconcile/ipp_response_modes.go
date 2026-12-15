package tenantreconcile

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

// ippFilterName is the ext_proc filter that runs the payload processor after auth.
const ippFilterName = "envoy.filters.http.ext_proc.ipp"

// HasIPPProcessingConfig reports whether cm carries the config the payload-processing
// Deployment loads. ai-gateway-controller writes praxis ConfigMaps under the same names
// without it.
func HasIPPProcessingConfig(cm *corev1.ConfigMap) bool {
	_, ok := cm.Data[ippProcessingConfigKey]
	return ok
}

// ippResponseProcessingNeeded reports whether the IPP config in raw needs ext_proc.ipp on
// the response path, and why. Only a config that parses strictly, has a profile and lists
// no response plugin in any profile answers false. Fields the parser does not model fail
// the parse and keep response processing on; postProcessing is one, and the IPP runs it on
// every response.
func ippResponseProcessingNeeded(raw string) (bool, string) {
	cfg, err := parseIPPProcessorConfig(raw)
	if err != nil {
		return true, fmt.Sprintf("cannot read the IPP config: %v", err)
	}
	if len(cfg.Profiles) == 0 {
		return true, "the IPP config has no profiles"
	}
	for _, profile := range cfg.Profiles {
		if len(profile.Plugins.Response) > 0 {
			return true, fmt.Sprintf("profile %q has response plugins", profile.Name)
		}
	}
	return false, "no profile has response plugins"
}

// resolveIPPResponseOff reports whether ext_proc.ipp leaves the response path for the
// tenant, and why. The answer comes from the plugins ConfigMap the IPP loads: the live one
// when ApplyRendered leaves it as it is, or when liveOnly is set for tenants whose IPP
// objects are not applied at all; otherwise the rendered one this reconcile applies. A read
// error is returned rather than read as "on", which would move a tenant back to the failing
// modes and rebuild its gateway listeners over a transient error.
func resolveIPPResponseOff(
	ctx context.Context,
	reader client.Reader,
	rendered []unstructured.Unstructured,
	params PlatformParams,
	configUID types.UID,
	liveOnly bool,
) (bool, string, error) {
	key := types.NamespacedName{
		Namespace: params.GatewayNamespace,
		Name:      PayloadProcessingPluginsConfigMapForTenant(params.TenantIdentifier),
	}
	live := &corev1.ConfigMap{}
	err := reader.Get(ctx, key, live)
	switch {
	case err == nil && (liveOnly || isUnmanaged(live) || isControlledByOther(live, configUID)):
		raw, ok := live.Data[ippProcessingConfigKey]
		if !ok {
			return false, fmt.Sprintf("ConfigMap %s has no %s", key, ippProcessingConfigKey), nil
		}
		needed, reason := ippResponseProcessingNeeded(raw)
		return !needed, fmt.Sprintf("ConfigMap %s: %s", key, reason), nil
	case err != nil && !apierrors.IsNotFound(err):
		return false, "", fmt.Errorf("get ConfigMap %s: %w", key, err)
	case liveOnly:
		return false, fmt.Sprintf("ConfigMap %s not found", key), nil
	}

	raw, found, err := renderedIPPProcessingConfig(rendered)
	if err != nil {
		return false, "", err
	}
	if !found {
		return false, fmt.Sprintf("rendered ConfigMap %s has no %s", PayloadProcessingPluginsConfigMapName, ippProcessingConfigKey), nil
	}
	needed, reason := ippResponseProcessingNeeded(raw)
	return !needed, "rendered ConfigMap: " + reason, nil
}

// configUID returns the UID ApplyRendered owns objects with; empty without a Config.
func configUID(mcfg *maasv1alpha1.Config) types.UID {
	if mcfg == nil {
		return ""
	}
	return mcfg.UID
}

// renderedIPPProcessingConfig returns the IPP config from the rendered plugins ConfigMap,
// which still has its base name: PostRender renames it per tenant.
func renderedIPPProcessingConfig(rendered []unstructured.Unstructured) (string, bool, error) {
	for i := range rendered {
		r := &rendered[i]
		if r.GroupVersionKind() != GVKConfigMap || r.GetName() != PayloadProcessingPluginsConfigMapName {
			continue
		}
		raw, found, err := unstructured.NestedString(r.Object, "data", ippProcessingConfigKey)
		if err != nil {
			return "", false, fmt.Errorf("read rendered ConfigMap %s: %w", PayloadProcessingPluginsConfigMapName, err)
		}
		return raw, found, nil
	}
	return "", false, nil
}

// disableIPPResponseProcessing sets response SKIP/NONE/SKIP on every patch that inserts
// ext_proc.ipp. The three modes change together: the IPP answers response headers only with
// its first body chunk, so header SEND with body NONE hangs every request, and header SKIP
// with a streamed body turns that answer into one Envoy rejects.
func disableIPPResponseProcessing(configPatches []any) error {
	disabled := 0
	for i := range configPatches {
		patch, ok := configPatches[i].(map[string]any)
		if !ok {
			return fmt.Errorf("EnvoyFilter configPatches[%d] is not an object", i)
		}
		if name, _, _ := unstructured.NestedString(patch, "patch", "value", "name"); name != ippFilterName {
			continue
		}
		modePath := []string{"patch", "value", "typed_config", "processing_mode"}
		mode, _, err := unstructured.NestedMap(patch, modePath...)
		if err != nil {
			return fmt.Errorf("read configPatches[%d] processing_mode: %w", i, err)
		}
		if mode == nil {
			mode = map[string]any{}
		}
		mode["response_header_mode"] = "SKIP"
		mode["response_body_mode"] = "NONE"
		mode["response_trailer_mode"] = "SKIP"
		if err := unstructured.SetNestedMap(patch, mode, modePath...); err != nil {
			return fmt.Errorf("write configPatches[%d] processing_mode: %w", i, err)
		}
		disabled++
	}
	if disabled == 0 {
		return errors.New("EnvoyFilter configPatches: no " + ippFilterName + " insert")
	}
	return nil
}

// resolvePayloadProcessingAnchors picks the filter the ipp patches anchor on: Kuadrant's
// wasm auth filter when the gateway has it, the router otherwise.
func resolvePayloadProcessingAnchors(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	gatewayRef maasv1alpha1.TenantGatewayRef,
	params *PlatformParams,
) error {
	gateway := gatewayRef.Namespace + "/" + gatewayRef.Name
	wasmPresent, warning, err := gatewayHasKuadrantWasmAuth(ctx, c, gatewayRef.Namespace, gatewayRef.Name)
	if err != nil {
		return fmt.Errorf("detect gateway kuadrant wasm: %w", err)
	}
	if warning != "" {
		log.Info(warning, "gateway", gateway)
		params.KuadrantDetectionWarning = warning
	}
	params.PayloadProcessingRouterExtProcFallback = !wasmPresent
	if params.PayloadProcessingRouterExtProcFallback {
		log.Info("Kuadrant WASM auth not found on gateway; enabling ext_proc router fallback patches", "gateway", gateway)
	}
	return nil
}

// renderedPayloadProcessingEnvoyFilter returns a copy of the rendered payload-processing
// EnvoyFilter, or nil when the render has none.
func renderedPayloadProcessingEnvoyFilter(rendered []unstructured.Unstructured) *unstructured.Unstructured {
	for i := range rendered {
		if rendered[i].GroupVersionKind() == GVKEnvoyFilter && rendered[i].GetName() == PayloadProcessingName {
			return rendered[i].DeepCopy()
		}
	}
	return nil
}

// renderedPayloadProcessingReaderBinding returns a copy of the rendered IPP reader
// ClusterRoleBinding, or nil when the manifests have none.
func renderedPayloadProcessingReaderBinding(rendered []unstructured.Unstructured) *unstructured.Unstructured {
	for i := range rendered {
		if rendered[i].GroupVersionKind() == GVKClusterRoleBinding && rendered[i].GetName() == PayloadProcessingReaderClusterRoleBindingName {
			return rendered[i].DeepCopy()
		}
	}
	return nil
}

// legacyIPPServes reports whether the legacy IPP still serves a tenant whose migration is
// blocked: maas-controller's IPP Deployment exists and is not being deleted, and the live
// payload-processing EnvoyFilter, if there is one, is maas-controller's too. After a partial
// cleanup, or over an EnvoyFilter ai-gateway-controller wrote under the same name, the legacy
// EnvoyFilter would send requests to a missing IPP, and ext_proc.ipp fails closed.
func legacyIPPServes(ctx context.Context, reader client.Reader, params PlatformParams, cfgUID types.UID) (bool, error) {
	deployment, err := liveIPPObject(ctx, reader, GVKDeployment, params.GatewayNamespace, PayloadProcessingDeploymentName(params.TenantIdentifier))
	if err != nil || deployment == nil || deployment.GetDeletionTimestamp() != nil || !isMaaSOwnedIPPResource(deployment, cfgUID) {
		return false, err
	}
	ef, err := liveIPPObject(ctx, reader, GVKEnvoyFilter, params.GatewayNamespace, PayloadProcessingEnvoyFilterName(params.TenantIdentifier))
	if err != nil {
		return false, err
	}
	return ef == nil || isMaaSOwnedIPPResource(ef, cfgUID), nil
}

// liveIPPObject returns the live object, or nil when it does not exist.
func liveIPPObject(ctx context.Context, reader client.Reader, gvk schema.GroupVersionKind, namespace, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get %s %s/%s: %w", gvk.Kind, namespace, name, err)
	}
	return obj, nil
}

// ippResponseDecision is whether ext_proc.ipp leaves the response path, and why.
type ippResponseDecision struct {
	off    bool
	reason string
}

// renderEnvoyFilterWhileMigrationBlocked renders the payload-processing EnvoyFilter for a
// praxis tenant whose IPP to praxis migration is blocked. ai-gateway-controller waits for the
// IPP cleanup, so the legacy IPP keeps serving the tenant, and its EnvoyFilter gets the same
// anchors and ipp response modes as an ipp tenant's. The other legacy IPP objects are left as
// they are. Nothing applies the rendered plugins ConfigMap for this tenant, so the live one
// decides the response modes. It returns nil when the legacy IPP no longer serves the tenant.
func renderEnvoyFilterWhileMigrationBlocked(
	ctx context.Context,
	log logr.Logger,
	c client.Client,
	reader client.Reader,
	ef *unstructured.Unstructured,
	params *PlatformParams,
	gatewayRef maasv1alpha1.TenantGatewayRef,
	cfgUID types.UID,
) (*unstructured.Unstructured, ippResponseDecision, error) {
	serves, err := legacyIPPServes(ctx, reader, *params, cfgUID)
	if err != nil {
		return nil, ippResponseDecision{}, err
	}
	if !serves {
		log.Info("Migration is blocked, but the legacy IPP is gone or its EnvoyFilter is not maas-controller's; leaving the payload-processing EnvoyFilter alone")
		return nil, ippResponseDecision{}, nil
	}
	ippParams := *params
	ippParams.SkipIPP = false
	if err := resolvePayloadProcessingAnchors(ctx, log, c, gatewayRef, &ippParams); err != nil {
		return nil, ippResponseDecision{}, err
	}
	var decision ippResponseDecision
	decision.off, decision.reason, err = resolveIPPResponseOff(ctx, reader, nil, ippParams, cfgUID, true)
	if err != nil {
		return nil, ippResponseDecision{}, fmt.Errorf("resolve ipp response processing: %w", err)
	}
	log.V(1).Info("Rendering the legacy payload-processing EnvoyFilter while migration is blocked",
		"ippResponseOff", decision.off, "reason", decision.reason)
	ippParams.IPPResponseOff = decision.off
	if err := patchResource(log, ef, ippParams); err != nil {
		return nil, ippResponseDecision{}, err
	}
	params.KuadrantDetectionWarning = ippParams.KuadrantDetectionWarning
	return ef, decision, nil
}

// IPPEnvoyFilterState is the tenant's payload-processing EnvoyFilter as a reconcile left it,
// for the IPPResponseModesApplied condition.
type IPPEnvoyFilterState struct {
	// Name is the EnvoyFilter; empty when the tenant has none that maas-controller applies.
	Name types.NamespacedName
	// Unmanaged reports opendatahub.io/managed=false on the live EnvoyFilter, which
	// ApplyRendered leaves as it is, ipp response modes and filter order included.
	Unmanaged bool
	// ResponseOff and Reason are the ipp response decision the reconcile rendered.
	ResponseOff bool
	Reason      string
}

// inspectIPPEnvoyFilter reports on the tenant's payload-processing EnvoyFilter in resources
// before they are applied. A praxis tenant has none, and one controlled by another owner is
// skipped by ApplyRendered as well; both report an empty Name. A failed read is logged and
// returns nil, which leaves the condition as it is rather than failing the reconcile.
func inspectIPPEnvoyFilter(
	ctx context.Context,
	log logr.Logger,
	reader client.Reader,
	resources []unstructured.Unstructured,
	params PlatformParams,
	responseOff bool,
	reason string,
	cfgUID types.UID,
) *IPPEnvoyFilterState {
	key := types.NamespacedName{
		Namespace: params.GatewayNamespace,
		Name:      PayloadProcessingEnvoyFilterName(params.TenantIdentifier),
	}
	if !slices.ContainsFunc(resources, func(r unstructured.Unstructured) bool {
		return r.GroupVersionKind() == GVKEnvoyFilter && r.GetNamespace() == key.Namespace && r.GetName() == key.Name
	}) {
		return &IPPEnvoyFilterState{}
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(GVKEnvoyFilter)
	err := reader.Get(ctx, key, live)
	switch {
	case err != nil && !apierrors.IsNotFound(err):
		log.Error(err, "Cannot read the payload-processing EnvoyFilter; keeping the IPPResponseModesApplied condition", "envoyFilter", key)
		return nil
	case err == nil && isControlledByOther(live, cfgUID):
		return &IPPEnvoyFilterState{}
	}
	return &IPPEnvoyFilterState{
		Name:        key,
		Unmanaged:   err == nil && isUnmanaged(live),
		ResponseOff: responseOff,
		Reason:      reason,
	}
}
