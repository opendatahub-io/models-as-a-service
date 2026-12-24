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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

const (
	usageLogsEnvoyFilterManifestPath = "/deployment/components/observability/usage-logs/dsci-managed/envoy-otel-access-log.yaml"

	// usageLogsCollectorService is the collector used when Config.spec.usageLogging is true.
	usageLogsCollectorService = "usage-logs-collector"
	// dataScienceUsageLogsCollectorService is the headless collector service used when
	// usageLogging is false or omitted. The headless Service lets Envoy load-balance
	// OTLP/gRPC across collector pods; it serves TLS signed by the service CA.
	dataScienceUsageLogsCollectorService = "data-science-usage-logs-collector-headless"
)

// usageLogsCollectorServiceName returns the collector Service name for the EnvoyFilter endpoint.
// usageLogging true keeps the historical collector. false and omitted use the data-science collector.
func usageLogsCollectorServiceName(mcfg *maasv1alpha1.Config) string {
	if mcfg != nil && ptr.Deref(mcfg.Spec.UsageLogging, false) {
		return usageLogsCollectorService
	}
	return dataScienceUsageLogsCollectorService
}

// deleteUsageLogsEnvoyFilterIfTelemetryDisabled removes the per-tenant filter when
// MaasTenantConfig.spec.telemetry is not enabled. Called before reconcile gates so a
// blocked tenant still stops exporting usage logs.
func (r *TenantReconciler) deleteUsageLogsEnvoyFilterIfTelemetryDisabled(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
) error {
	if tenantreconcile.IsTelemetryEnabled(tenant.Spec.Telemetry) {
		return nil
	}
	tenantID, err := tenantreconcile.TenantIdentifierFor(tenant)
	if err != nil {
		return err
	}
	return r.deleteUsageLogsEnvoyFilterIfExists(ctx, log, tenantreconcile.UsageLogsEnvoyFilterName(tenantID))
}

// ensureUsageLogsEnvoyFilter deploys a per-tenant usage-logs EnvoyFilter in the gateway
// namespace when MaasTenantConfig.spec.telemetry is enabled, and deletes it otherwise.
// usageLogging selects the collector address and does not skip deployment.
//
// When the manifest or EnvoyFilter CRD is unavailable, a non-empty warning is returned
// so reconcile can surface Degraded on MaasTenantConfig.
// All other failures are returned as errors for the normal reconcile error path.
func (r *TenantReconciler) ensureUsageLogsEnvoyFilter(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
	platformContext tenantreconcile.PlatformContext,
	mcfg *maasv1alpha1.Config,
) (string, error) {
	tenantID, err := tenantreconcile.TenantIdentifierFor(tenant)
	if err != nil {
		setUsageLogsCondition(tenant, metav1.ConditionFalse, "UsageLogsReconcileFailed", err.Error())
		return "", err
	}
	efName := tenantreconcile.UsageLogsEnvoyFilterName(tenantID)
	gatewayName := platformContext.GatewayRef.Name

	if !tenantreconcile.IsTelemetryEnabled(tenant.Spec.Telemetry) {
		if err := r.deleteUsageLogsEnvoyFilterIfExists(ctx, log, efName); err != nil {
			setUsageLogsCondition(tenant, metav1.ConditionFalse, "UsageLogsCleanupFailed", err.Error())
			return "", err
		}
		setUsageLogsCondition(tenant, metav1.ConditionFalse, "TelemetryDisabled",
			"usage-logs EnvoyFilter is not deployed because tenant telemetry is disabled")
		return "", nil
	}

	if r.MonitoringNamespace == "" {
		log.V(1).Info("monitoring namespace not configured; skipping usage-logs EnvoyFilter")
		setUsageLogsCondition(tenant, metav1.ConditionFalse, "MonitoringNamespaceNotConfigured",
			"usage-logs EnvoyFilter is not deployed because the monitoring namespace is not configured")
		return "", nil
	}

	applied, err := r.applyUsageLogsEnvoyFilter(
		ctx, log, tenant, mcfg, efName, platformContext.GatewayRef.Namespace, gatewayName)
	if err != nil {
		setUsageLogsCondition(tenant, metav1.ConditionFalse, "UsageLogsReconcileFailed", err.Error())
		return "", err
	}
	if applied {
		setUsageLogsCondition(tenant, metav1.ConditionTrue, "Applied",
			"usage-logs EnvoyFilter is applied")
		return "", nil
	}
	setUsageLogsCondition(tenant, metav1.ConditionFalse, "UsageLogsNotDeployed",
		"Usage-logs EnvoyFilter not deployed: manifest or CRD not available")
	return "Usage-logs EnvoyFilter not deployed: manifest or CRD not available", nil
}

func (r *TenantReconciler) deleteUsageLogsEnvoyFilterIfExists(ctx context.Context, log logr.Logger, efName string) error {
	filters := &unstructured.UnstructuredList{}
	filters.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter.GroupVersion().WithKind("EnvoyFilterList"))
	if err := r.List(ctx, filters); err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("failed to list usage-logs EnvoyFilters for %s: %w", efName, err)
	}

	deleted := false
	for i := range filters.Items {
		ef := &filters.Items[i]
		if ef.GetName() != efName {
			continue
		}
		if err := r.Delete(ctx, ef); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to delete usage-logs EnvoyFilter %s/%s: %w", ef.GetNamespace(), efName, err)
		}
		deleted = true
		log.Info("deleted usage-logs EnvoyFilter", "name", efName, "namespace", ef.GetNamespace())
	}
	if !deleted {
		log.V(1).Info("no usage-logs EnvoyFilter found", "name", efName)
	}
	return nil
}

func (r *TenantReconciler) deleteUsageLogsEnvoyFilterInNamespace(
	ctx context.Context,
	log logr.Logger,
	efName, namespace string,
) error {
	stale := &unstructured.Unstructured{}
	stale.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	stale.SetName(efName)
	stale.SetNamespace(namespace)
	if err := r.Delete(ctx, stale); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to delete usage-logs EnvoyFilter %s/%s: %w", namespace, efName, err)
	}
	log.Info("deleted stale usage-logs EnvoyFilter", "name", efName, "namespace", namespace)
	return nil
}

func (r *TenantReconciler) applyUsageLogsEnvoyFilter(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
	mcfg *maasv1alpha1.Config,
	efName, gatewayNamespace, gatewayName string,
) (bool, error) {
	manifestPath := usageLogsEnvoyFilterManifestPath
	if r.UsageLogsManifestPath != "" {
		manifestPath = filepath.Join(r.UsageLogsManifestPath, usageLogsDsciManagedKustomizeDir, "envoy-otel-access-log.yaml")
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			log.Info("EnvoyFilter manifest not found, skipping", "path", manifestPath)
			return false, nil
		}
		return false, fmt.Errorf("read EnvoyFilter manifest %s: %w", manifestPath, err)
	}

	ef := &unstructured.Unstructured{}
	dec := yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme)
	if _, _, err := dec.Decode(raw, nil, ef); err != nil {
		return false, fmt.Errorf("decode EnvoyFilter manifest: %w", err)
	}

	captureUser := tenant.Spec.Telemetry != nil &&
		tenant.Spec.Telemetry.Logs != nil &&
		ptr.Deref(tenant.Spec.Telemetry.Logs.CaptureUser, false)
	if captureUser {
		log.Info("WARNING: User identity usage logs enabled - ensure GDPR/privacy compliance", "field", "logs.captureUser", "value", true)
		if err := tenantreconcile.PatchUsageLogsUserID(ef); err != nil {
			return false, fmt.Errorf("patch user_id into EnvoyFilter: %w", err)
		}
	}

	captureOrganization := true
	if tenant.Spec.Telemetry != nil &&
		tenant.Spec.Telemetry.Logs != nil &&
		tenant.Spec.Telemetry.Logs.CaptureOrganization != nil {
		captureOrganization = *tenant.Spec.Telemetry.Logs.CaptureOrganization
	}
	if captureOrganization {
		if err := tenantreconcile.PatchUsageLogsOrganizationID(ef); err != nil {
			return false, fmt.Errorf("patch organization_id into EnvoyFilter: %w", err)
		}
	}

	collectorService := usageLogsCollectorServiceName(mcfg)
	collectorAddress := fmt.Sprintf("%s.%s.svc.cluster.local", collectorService, r.MonitoringNamespace)
	if err := tenantreconcile.PatchUsageLogsClusterAddress(ef, collectorAddress); err != nil {
		return false, fmt.Errorf("patch collector address in EnvoyFilter: %w", err)
	}
	if collectorService == usageLogsCollectorService {
		// The self-hosted collector serves plaintext OTLP. The data-science
		// collector keeps the manifest's TLS transport socket, which trusts
		// the service CA and verifies the headless-service SNI.
		if err := tenantreconcile.DisableUsageLogsClusterTLS(ef); err != nil {
			return false, fmt.Errorf("disable collector TLS in EnvoyFilter: %w", err)
		}
	}

	if err := tenantreconcile.PatchUsageLogsEnvoyFilterWorkloadSelector(ef, gatewayName); err != nil {
		return false, fmt.Errorf("patch workloadSelector gateway in EnvoyFilter: %w", err)
	}
	if err := tenantreconcile.PatchUsageLogsWasmPluginAnchor(ef, gatewayNamespace, gatewayName); err != nil {
		return false, fmt.Errorf("patch WasmPlugin gateway anchor in EnvoyFilter: %w", err)
	}

	// Attribute usage records to the per-tenant workload namespace, not the gateway
	// namespace the EnvoyFilter itself lives in.
	if err := tenantreconcile.PatchUsageLogsServiceNamespace(ef, tenant.GetNamespace()); err != nil {
		return false, fmt.Errorf("patch service.namespace in EnvoyFilter: %w", err)
	}
	tenantName, err := tenantreconcile.TenantNameFor(tenant)
	if err != nil {
		return false, fmt.Errorf("resolve tenant name for usage logs: %w", err)
	}
	if err := tenantreconcile.PatchUsageLogsProducerScope(ef, tenantName); err != nil {
		return false, fmt.Errorf("patch producer scope in EnvoyFilter: %w", err)
	}

	ef.SetName(efName)
	ef.SetNamespace(gatewayNamespace)
	applyUsageLogsEnvoyFilterMetadata(ef, tenant)
	// Config is the controller owner, same as gateway TelemetryPolicy via ApplyRendered,
	// so deleting Config garbage-collects the per-tenant usage-logs filter.
	if err := setUsageLogsEnvoyFilterConfigOwner(mcfg, ef, r.Scheme); err != nil {
		var already *controllerutil.AlreadyOwnedError
		if !errors.As(err, &already) {
			return false, fmt.Errorf("set controller reference (Config) on EnvoyFilter %s/%s: %w", gatewayNamespace, efName, err)
		}
		log.Info("skipping Config controller reference: EnvoyFilter already owned by another controller",
			"name", efName, "namespace", gatewayNamespace, "existingOwner", already)
	}

	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(ef), client.ForceOwnership, client.FieldOwner("maas-controller")); err != nil {
		if apimeta.IsNoMatchError(err) {
			log.Info("EnvoyFilter CRD not available, skipping usage-logs EnvoyFilter")
			return false, nil
		}
		return false, fmt.Errorf("apply usage-logs EnvoyFilter %s: %w", efName, err)
	}
	if r.GatewayNamespace != "" && r.GatewayNamespace != gatewayNamespace {
		if err := r.deleteUsageLogsEnvoyFilterInNamespace(ctx, log, efName, r.GatewayNamespace); err != nil {
			return false, fmt.Errorf("remove stale usage-logs EnvoyFilter: %w", err)
		}
	}

	log.V(1).Info("applied usage-logs EnvoyFilter",
		"name", efName, "namespace", gatewayNamespace,
		"gateway", gatewayName, "collector", collectorAddress,
		"serviceNamespace", tenant.GetNamespace())
	return true, nil
}

// setUsageLogsEnvoyFilterConfigOwner sets Config as the controller owner of the EnvoyFilter.
// Cluster-scoped Config may own namespaced objects in the gateway namespace.
func setUsageLogsEnvoyFilterConfigOwner(mcfg *maasv1alpha1.Config, ef client.Object, scheme *runtime.Scheme) error {
	if mcfg == nil || mcfg.UID == "" {
		return errors.New("config with UID is required to own the usage-logs EnvoyFilter")
	}
	return controllerutil.SetControllerReference(mcfg, ef, scheme)
}

func applyUsageLogsEnvoyFilterMetadata(obj client.Object, tenant *maasv1alpha1.MaasTenantConfig) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	if tenantLabels := tenant.GetLabels(); tenantLabels != nil {
		for _, key := range []string{
			"app.kubernetes.io/managed-by",
			"app.kubernetes.io/part-of",
			tenantreconcile.LabelManagedByAITenant,
			tenantreconcile.LabelAIGatewayTenant,
			tenantreconcile.LabelTenantName,
			tenantreconcile.LabelTenantNamespace,
			tenantreconcile.LabelGatewayAccess,
		} {
			if v := tenantLabels[key]; v != "" {
				labels[key] = v
			}
		}
	}
	obj.SetLabels(labels)

	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if tenantAnnotations := tenant.GetAnnotations(); tenantAnnotations != nil {
		for _, key := range []string{
			tenantreconcile.AnnotationAITenantName,
			tenantreconcile.AnnotationAITenantNamespace,
		} {
			if v := tenantAnnotations[key]; v != "" {
				annotations[key] = v
			}
		}
	}
	obj.SetAnnotations(annotations)
}
