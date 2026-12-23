package maas

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

const legacyDeleteProtection = "maas.opendatahub.io/legacy-policy-delete"

var errLegacyDeleteInProgress = errors.New("waiting for legacy policy deletion on the Gateway")

// AITenant publishes its new gatewayRef before it acquires the claim. Keep
// the last parent around to remove its legacy rule once that claim arrives.
// During teardown the tenant can no longer acquire a claim.
func waitingForLegacyCleanupClaim(ctx context.Context, reader client.Reader, policy *maasv1alpha1.MaaSAuthPolicy) (bool, error) {
	config := &maasv1alpha1.MaasTenantConfig{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: policy.Namespace, Name: maasv1alpha1.MaasTenantConfigInstanceName}, config); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return false, nil
	}
	owner := &maasv1alpha1.AITenant{}
	key := client.ObjectKey{Namespace: config.Annotations[aitenantNamespaceAnnotation], Name: config.Annotations[aitenantNameAnnotation]}
	if key.Namespace == "" || key.Name == "" {
		return false, nil
	}
	if err := reader.Get(ctx, key, owner); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !owner.DeletionTimestamp.IsZero() {
		return false, nil
	}
	legacyPolicies, err := legacyPoliciesOf(ctx, reader, policy)
	return len(legacyPolicies) > 0, err
}

// legacyPoliciesOf lists the same managed rules as normal deletion, including
// model references removed shortly before the parent was deleted.
func legacyPoliciesOf(ctx context.Context, reader client.Reader, policy *maasv1alpha1.MaaSAuthPolicy) ([]*unstructured.Unstructured, error) {
	policies, err := listManagedAuthPolicies(ctx, reader)
	if err != nil {
		return nil, err
	}
	var result []*unstructured.Unstructured
	for i := range policies.Items {
		legacy := &policies.Items[i]
		if !legacy.GetDeletionTimestamp().IsZero() || !managedLegacyModelPolicy(legacy) {
			continue
		}
		model := maasv1alpha1.ModelRef{Namespace: legacy.GetNamespace(), Name: legacy.GetLabels()["maas.opendatahub.io/model"]}
		if referencesAuthPolicy(legacy, policy) || slices.Contains(policy.Spec.ModelRefs, model) {
			result = append(result, legacy)
		}
	}
	return result, nil
}

// finishUnclaimedDeletion handles a policy whose tenant, configuration or claim
// is gone. The next tenant on the Gateway can still rely on a legacy rule, so
// one that a live policy references stays until that policy removes it.
func (r *MaaSAuthPolicyReconciler) finishUnclaimedDeletion(ctx context.Context, policy *maasv1alpha1.MaaSAuthPolicy) (ctrl.Result, error) {
	reader := cmp.Or[client.Reader](r.apiReader, r.Client)
	legacyPolicies, err := legacyPoliciesOf(ctx, reader, policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, legacy := range legacyPolicies {
		live, err := findAllAuthPoliciesForModel(ctx, reader, legacy.GetNamespace(), legacy.GetLabels()["maas.opendatahub.io/model"])
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(live) > 0 {
			continue
		}
		if err := r.deleteLegacyPolicy(ctx, legacy, nil); err != nil {
			return ctrl.Result{}, fmt.Errorf("delete legacy AuthPolicy %s/%s: %w", legacy.GetNamespace(), legacy.GetName(), err)
		}
	}
	return r.finishPolicyDeletion(ctx, policy)
}

// A Gateway claim and a model AuthPolicy are different API objects. Keep the
// claim name occupied until this exact delete has completed or cannot succeed.
// Recording the target lets a new leader recover an interrupted request.
type legacyDeleteTarget struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
	Version   string    `json:"version"`
	Started   time.Time `json:"started"`
}

func (r *MaaSAuthPolicyReconciler) deleteLegacyPolicy(ctx context.Context, policy *unstructured.Unstructured, claim *corev1.ConfigMap) error {
	uid, version := policy.GetUID(), policy.GetResourceVersion()
	if claim != nil {
		if controllerutil.ContainsFinalizer(claim, legacyDeleteProtection) {
			return errLegacyDeleteInProgress
		}
		target := legacyDeleteTarget{Namespace: policy.GetNamespace(), Name: policy.GetName(), UID: uid, Version: version, Started: time.Now().UTC()}
		record, err := json.Marshal(target)
		if err != nil {
			return err
		}
		controllerutil.AddFinalizer(claim, legacyDeleteProtection)
		if claim.Annotations == nil {
			claim.Annotations = make(map[string]string)
		}
		claim.Annotations[legacyDeleteProtection] = string(record)
		// Update requires the UID and resourceVersion of the claim checked
		// for readiness. A release or transfer that won the race stops us.
		if err := r.Update(ctx, claim); err != nil {
			return fmt.Errorf("protect Gateway claim during legacy cleanup: %w", err)
		}
		if !r.protectedGatewayClaim(claim) || claim.Annotations[legacyDeleteProtection] != string(record) || !claim.DeletionTimestamp.IsZero() {
			return fmt.Errorf("gateway claim %s did not retain legacy cleanup protection", claim.Name)
		}
	}

	preconditions := client.Preconditions{UID: &uid, ResourceVersion: &version}
	if err := r.Delete(ctx, policy, preconditions); client.IgnoreNotFound(err) != nil {
		if claim != nil && apierrors.IsConflict(err) {
			return errors.Join(err, r.clearLegacyDelete(ctx, claim))
		}
		// A timeout can leave the request in flight. The record stays until
		// finishGatewayClaim invalidates the delete. It stays after a refusal
		// too: each claim update wakes every policy of the tenant, so clearing
		// it here would repeat the refused delete without a pause.
		return err
	}
	if claim != nil {
		return r.clearLegacyDelete(ctx, claim)
	}
	return nil
}

func (r *MaaSAuthPolicyReconciler) clearLegacyDelete(ctx context.Context, claim *corev1.ConfigMap) error {
	controllerutil.RemoveFinalizer(claim, legacyDeleteProtection)
	delete(claim.Annotations, legacyDeleteProtection)
	return client.IgnoreNotFound(r.Update(ctx, claim))
}

// finishGatewayClaim also handles owner garbage collection after forced tenant
// deletion, when there may no longer be a tenant or policy to reconcile.
func (r *MaaSAuthPolicyReconciler) finishGatewayClaim(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	claim := &corev1.ConfigMap{}
	if err := r.apiReader.Get(ctx, req.NamespacedName, claim); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !r.protectedGatewayClaim(claim) {
		return ctrl.Result{}, nil
	}
	var target legacyDeleteTarget
	if err := json.Unmarshal([]byte(claim.Annotations[legacyDeleteProtection]), &target); err != nil {
		return ctrl.Result{}, fmt.Errorf("read legacy policy deletion on claim %s: %w", claim.Name, err)
	}
	// Give an active worker a chance to finish. Safety comes from the
	// target preconditions, even if the worker is still running at expiry.
	if claim.DeletionTimestamp.IsZero() {
		if wait := time.Until(target.Started.Add(pendingPollInterval)); wait > 0 {
			return ctrl.Result{RequeueAfter: min(wait, pendingPollInterval)}, nil
		}
	}
	if err := r.invalidateLegacyDelete(ctx, target); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.clearLegacyDelete(ctx, claim)
}

func (r *MaaSAuthPolicyReconciler) protectedGatewayClaim(obj client.Object) bool {
	claim, ok := obj.(*corev1.ConfigMap)
	if !ok || claim.Namespace != cmp.Or(r.AITenantNamespace, tenantreconcile.DefaultAITenantNamespace) || !controllerutil.ContainsFinalizer(claim, legacyDeleteProtection) {
		return false
	}
	ref := maasv1alpha1.TenantGatewayRef{Namespace: claim.Data["gatewayNamespace"], Name: claim.Data["gatewayName"]}
	return ref.Name != "" && ref.Namespace != "" && claim.Name == gatewayClaimName(ref)
}

// If the recorded version is still live, change only its metadata. Either the
// delete wins first, or its resourceVersion precondition can no longer match.
// Never issue a new delete on behalf of a former holder.
func (r *MaaSAuthPolicyReconciler) invalidateLegacyDelete(ctx context.Context, target legacyDeleteTarget) error {
	if len(validation.IsDNS1123Label(target.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(target.Name)) != 0 || target.Version == "" || target.UID == "" {
		return errors.New("invalid legacy policy deletion target")
	}
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(tenantreconcile.GVKAuthPolicy)
	reader := cmp.Or[client.Reader](r.apiReader, r.Client)
	if err := reader.Get(ctx, client.ObjectKey{Namespace: target.Namespace, Name: target.Name}, policy); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if policy.GetUID() != target.UID || policy.GetResourceVersion() != target.Version {
		return nil
	}

	if !managedLegacyModelPolicy(policy) {
		return errors.New("refusing to change a policy outside legacy cleanup")
	}
	patch := client.MergeFromWithOptions(policy.DeepCopy(), client.MergeFromWithOptimisticLock{})
	annotations := policy.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	if _, found := annotations[legacyDeleteProtection]; found {
		delete(annotations, legacyDeleteProtection)
	} else {
		annotations[legacyDeleteProtection] = target.Version
	}
	policy.SetAnnotations(annotations)
	if err := r.Patch(ctx, policy, patch); err != nil {
		return client.IgnoreNotFound(err)
	}
	if policy.GetResourceVersion() == target.Version {
		return fmt.Errorf("failed to invalidate legacy policy deletion for %s/%s", target.Namespace, target.Name)
	}
	return nil
}

func managedLegacyModelPolicy(policy *unstructured.Unstructured) bool {
	labels := policy.GetLabels()
	return isManaged(policy) && labels["app.kubernetes.io/managed-by"] == "maas-controller" &&
		labels["app.kubernetes.io/part-of"] == "maas-auth-policy" && labels["maas.opendatahub.io/model"] != "" &&
		cmp.Or(labels["maas.opendatahub.io/model-namespace"], policy.GetNamespace()) == policy.GetNamespace()
}

func referencesAuthPolicy(legacy *unstructured.Unstructured, policy *maasv1alpha1.MaaSAuthPolicy) bool {
	owners := legacy.GetAnnotations()["maas.opendatahub.io/auth-policies"]
	return annotationListContains(owners, qualifiedName(policy.Namespace, policy.Name)) || annotationListContains(owners, policy.Name)
}
