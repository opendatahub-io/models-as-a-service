package tenantreconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/oteljson"
)

const ssaFieldOwner = "maas-controller"

// ApplyRendered server-side-applies rendered objects with Config as controller owner.
//
// The cluster-scoped Config is a valid owner for namespaced resources in any namespace
// and for cluster-scoped operands. Tenant tracking labels are applied so the reconciler
// can correlate resources with the namespace-local config object for status and debugging,
// except on tenant-neutral operands (see isTenantNeutralOperand).
//
// Objects matched by skipConfigControllerOwnerRef (see configOwnerRefSkips) do not receive a
// Config controller ownerReference; they still receive tenant tracking labels. Add predicates
// there for future exceptions (e.g. shared config that must outlive Config GC).
func ApplyRendered(ctx context.Context, c client.Client, scheme *runtime.Scheme, tenant client.Object, appNs string, mcfg *maasv1alpha1.Config, objs []unstructured.Unstructured) error {
	if mcfg == nil || mcfg.UID == "" {
		return errors.New("config with UID is required for platform apply")
	}

	for i := range objs {
		u := objs[i].DeepCopy()

		// Skip resources whose live cluster copy has opendatahub.io/managed=false,
		// allowing operators to opt specific resources out of reconciliation.
		// The payload-processing-plugins ConfigMap is stamped with managed=false on
		// bootstrap/migrate (see preparePayloadProcessingPluginsConfigMapApply) so
		// subsequent reconciles leave user plugin edits alone unless they set
		// opendatahub.io/managed=true to opt back into continuous management.
		if isLiveResourceUnmanaged(ctx, c, u) {
			oteljson.FromContext(ctx).V(1).Info("Skipping SSA for resource with opendatahub.io/managed=false on cluster",
				"kind", u.GetKind(), "name", u.GetName(), "namespace", u.GetNamespace())
			continue
		}

		// Skip resources whose live cluster copy is already owned by a different
		// controller (e.g. ODH operator's ModelsAsService component). SSA-applying
		// over them would fail on immutable fields like spec.selector and produce
		// conflicting controller:true ownerReferences.
		if isOwnedByExternalController(ctx, c, u, mcfg.UID) {
			oteljson.FromContext(ctx).Info("Skipping SSA: resource owned by external controller",
				"kind", u.GetKind(), "namespace", u.GetNamespace(), "name", u.GetName())
			continue
		}

		// JSON-patch legacy labels first: SSA omission cannot remove fields still
		// owned by an observability installer.
		if err := removeStaleTelemetryLabels(ctx, c, u); err != nil {
			return fmt.Errorf("remove stale telemetry labels from %s %s/%s: %w", u.GetKind(), u.GetNamespace(), u.GetName(), err)
		}

		if !skipConfigControllerOwnerRef(u, appNs) {
			if err := controllerutil.SetControllerReference(mcfg, u, scheme); err != nil {
				var already *controllerutil.AlreadyOwnedError
				if errors.As(err, &already) {
					oteljson.FromContext(ctx).Info("skipping Config controller reference: object already owned by another controller",
						"kind", u.GetKind(), "namespace", u.GetNamespace(), "name", u.GetName(),
						"existingOwner", already)
				} else {
					return fmt.Errorf("set controller reference (Config) on %s %s/%s: %w", u.GetKind(), u.GetNamespace(), u.GetName(), err)
				}
			}
		}
		// Leaving the labels out also removes them from objects an earlier release
		// labeled: maas-controller owns them, so the next apply drops them.
		if !isTenantNeutralOperand(u) {
			setTenantTrackingLabels(u, tenant)
		}
		preparePayloadProcessingPluginsConfigMapApply(ctx, c, u)
		unstructured.RemoveNestedField(u.Object, "metadata", "managedFields")
		unstructured.RemoveNestedField(u.Object, "metadata", "resourceVersion")
		unstructured.RemoveNestedField(u.Object, "status")
		// ForceOwnership is intentional: maas-controller is the sole manager for
		// Tenant platform resources, ensuring a clean field-manager handoff.
		if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(ssaFieldOwner), client.ForceOwnership); err != nil {
			return fmt.Errorf("apply %s %s/%s: %w", u.GetKind(), u.GetNamespace(), u.GetName(), err)
		}
	}
	return nil
}

var legacyTelemetryLabels = []string{"user", "subscription", "organization_id", "cost_center"}

func removeStaleTelemetryLabels(ctx context.Context, c client.Client, rendered *unstructured.Unstructured) error {
	if rendered.GroupVersionKind() != GVKTelemetryPolicy {
		return nil
	}

	desiredLabels, _, err := unstructured.NestedMap(rendered.Object, "spec", "metrics", "default", "labels")
	if err != nil {
		return err
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(rendered.GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKeyFromObject(rendered), live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	liveLabels, _, err := unstructured.NestedMap(live.Object, "spec", "metrics", "default", "labels")
	if err != nil {
		return err
	}

	patch := make([]map[string]string, 0, len(legacyTelemetryLabels))
	for _, label := range legacyTelemetryLabels {
		if _, desired := desiredLabels[label]; desired {
			continue
		}
		if _, present := liveLabels[label]; present {
			patch = append(patch, map[string]string{
				"op":   "remove",
				"path": "/spec/metrics/default/labels/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(label),
			})
		}
	}
	if len(patch) == 0 {
		return nil
	}

	payload, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return c.Patch(ctx, live, client.RawPatch(types.JSONPatchType, payload))
}

// configOwnerRefSkip matches rendered objects that must not get Config as controller owner
// (invalid self-reference, or operands that should not cascade-delete with Config).
type configOwnerRefSkip func(u *unstructured.Unstructured, appNs string) bool

// configOwnerRefSkips is evaluated in order; add new predicates here for additional exceptions.
var configOwnerRefSkips = []configOwnerRefSkip{
	isMaaSControllerDeployment,
}

func skipConfigControllerOwnerRef(u *unstructured.Unstructured, appNs string) bool {
	for _, fn := range configOwnerRefSkips {
		if fn(u, appNs) {
			return true
		}
	}
	return false
}

func isMaaSControllerDeployment(u *unstructured.Unstructured, appNs string) bool {
	if appNs == "" || u.GetNamespace() != appNs {
		return false
	}
	return strings.EqualFold(u.GetKind(), "Deployment") && u.GetName() == MaaSControllerDeploymentName
}

func isLiveResourceUnmanaged(ctx context.Context, c client.Client, rendered *unstructured.Unstructured) bool {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(rendered.GroupVersionKind())
	key := client.ObjectKeyFromObject(rendered)
	if key.Name == "" {
		return false
	}
	if err := c.Get(ctx, key, live); err != nil {
		return false
	}
	return isUnmanaged(live)
}

// isUnmanaged reports whether obj opted out of reconciliation with opendatahub.io/managed=false.
func isUnmanaged(obj metav1.Object) bool {
	return obj.GetAnnotations()[AnnotationManaged] == "false"
}

// isPayloadProcessingPluginsConfigMap reports whether u is the IPP plugins ConfigMap
// (default name or per-tenant suffix).
func isPayloadProcessingPluginsConfigMap(u *unstructured.Unstructured) bool {
	if u == nil || u.GetKind() != "ConfigMap" {
		return false
	}
	return IsPayloadProcessingPluginsConfigMapName(u.GetName())
}

// IsPayloadProcessingPluginsConfigMapName reports whether name is an IPP plugins ConfigMap
// name: the default one or a per-tenant suffix.
func IsPayloadProcessingPluginsConfigMapName(name string) bool {
	return name == PayloadProcessingPluginsConfigMapName ||
		strings.HasPrefix(name, PayloadProcessingPluginsConfigMapName+"-")
}

// preparePayloadProcessingPluginsConfigMapApply stamps opendatahub.io/managed on the
// plugins ConfigMap about to be SSA'd:
//   - managed=false (default): next reconcile skips via isLiveResourceUnmanaged so
//     operators can edit response plugins (e.g. re-enable api-translation) without
//     the controller overwriting the ConfigMap.
//   - managed=true preserved when the live object already opted into continuous
//     reconciler management.
//
// Do not put managed=false in the source YAML: PostRender drops resources that
// already carry that annotation, which would prevent first-time creation.
func preparePayloadProcessingPluginsConfigMapApply(ctx context.Context, c client.Client, u *unstructured.Unstructured) {
	if !isPayloadProcessingPluginsConfigMap(u) {
		return
	}
	managedValue := "false"
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(u.GroupVersionKind())
	key := client.ObjectKeyFromObject(u)
	if key.Name != "" {
		if err := c.Get(ctx, key, live); err == nil {
			if ann := live.GetAnnotations(); ann != nil && ann[AnnotationManaged] == "true" {
				managedValue = "true"
			}
		}
	}
	ann := u.GetAnnotations()
	if ann == nil {
		ann = make(map[string]string)
	}
	ann[AnnotationManaged] = managedValue
	u.SetAnnotations(ann)
}

// isOwnedByExternalController returns true when the live cluster copy of the
// rendered resource has a controller:true ownerReference whose UID differs from
// the given Config UID. This prevents the tenant config reconciler from SSA-applying
// over resources the ODH operator's ModelsAsService component already owns,
// which would fail on immutable fields (spec.selector) and produce conflicting
// controller ownerReferences.
func isOwnedByExternalController(ctx context.Context, c client.Client, rendered *unstructured.Unstructured, configUID types.UID) bool {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(rendered.GroupVersionKind())
	key := client.ObjectKeyFromObject(rendered)
	if key.Name == "" {
		return false
	}
	if err := c.Get(ctx, key, live); err != nil {
		return false
	}
	return isControlledByOther(live, configUID)
}

// isControlledByOther reports whether obj has a controller owner other than the Config.
func isControlledByOther(obj metav1.Object, configUID types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.UID != configUID {
			return true
		}
	}
	return false
}

// isTenantNeutralOperand reports whether every tenant renders u identically under one
// name. It then carries no tenant tracking labels: each tenant's apply would relabel it,
// and istiod pushes to every gateway whenever a Service changes. Tenant deletion
// (cleanupTenantResources) and watches do not rely on these labels; Config garbage
// collection removes it.
func isTenantNeutralOperand(u *unstructured.Unstructured) bool {
	gvk := u.GroupVersionKind()
	return (gvk == GVKService || gvk == GVKServiceMonitor) && u.GetName() == maasAPIMetricsServiceMonitorName
}

func setTenantTrackingLabels(obj *unstructured.Unstructured, tenant client.Object) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[LabelTenantName] = tenantTrackingName(tenant)
	labels[LabelTenantNamespace] = tenant.GetNamespace()
	obj.SetLabels(labels)
}

func tenantTrackingName(tenant client.Object) string {
	tenantLabels := tenant.GetLabels()
	if tenantLabels != nil && tenantLabels[LabelTenantName] != "" {
		return tenantLabels[LabelTenantName]
	}
	return tenant.GetName()
}
