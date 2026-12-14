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
	"strings"

	"github.com/go-logr/logr"
	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// reconcileRLPForModel builds or updates the aggregated RateLimitPolicy for a specific model.
// It finds all active subscriptions for the model and creates a single RLP covering all of them
// with request-count rate limits.
//
// tolerateTenantState skips subscriptions whose tenant gateway cannot be resolved from its own
// state (onboarding, teardown) instead of failing the build.
func (r *MaaSSubscriptionReconciler) reconcileRLPForModel(ctx context.Context, log logr.Logger, modelNamespace, modelName string, tolerateTenantState bool) error {
	// Find all subscriptions for this model
	allSubs, err := findAllSubscriptionsForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		return fmt.Errorf("failed to list subscriptions for model %s/%s: %w", modelNamespace, modelName, err)
	}
	allSubs = filterSubscriptionsByTenantNamespace(ctx, r.Client, allSubs, r.DefaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)

	// Resolve HTTPRoute early to check if model/route exist
	httpRouteName, httpRouteNS, err := findHTTPRouteForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		// During cleanup (model not found or no subscriptions), treat missing HTTPRoute as non-fatal
		if errors.Is(err, ErrModelNotFound) || len(allSubs) == 0 {
			log.Info("model/route not found during cleanup, deleting RateLimitPolicy via labels", "model", modelNamespace+"/"+modelName, "error", err.Error())
			if delErr := r.deleteModelRLP(ctx, log, modelNamespace, modelName); delErr != nil {
				return fmt.Errorf("failed to clean up RateLimitPolicy for missing model %s/%s: %w", modelNamespace, modelName, delErr)
			}
			return nil
		}
		if errors.Is(err, ErrHTTPRouteNotFound) {
			// HTTPRoute doesn't exist yet - skip for now
			log.Info("HTTPRoute not found for model, skipping RateLimitPolicy creation", "model", modelNamespace+"/"+modelName)
			return nil
		}
		return fmt.Errorf("failed to resolve HTTPRoute for model %s/%s: %w", modelNamespace, modelName, err)
	}

	// Filter subscriptions with request limits only (skip those without requestRateLimits)
	var subsWithRequestLimits []maasv1alpha1.MaaSSubscription
	for _, sub := range allSubs {
		for _, mRef := range sub.Spec.ModelRefs {
			if mRef.Namespace == modelNamespace && mRef.Name == modelName && len(mRef.RequestRateLimits) > 0 {
				subsWithRequestLimits = append(subsWithRequestLimits, sub)
				break
			}
		}
	}

	// If no subscriptions with request limits, delete the RLP
	if len(subsWithRequestLimits) == 0 {
		log.Info("no active subscriptions with request limits for model, deleting RateLimitPolicy", "model", modelNamespace+"/"+modelName)
		if delErr := r.deleteModelRLP(ctx, log, modelNamespace, modelName); delErr != nil {
			return fmt.Errorf("failed to delete RateLimitPolicy for model %s/%s: %w", modelNamespace, modelName, delErr)
		}
		return nil
	}

	// Extract request limit info for grouping
	infos := requestSubInfosForModelRef(log, subsWithRequestLimits, modelNamespace, modelName)

	// If all subscriptions had invalid limits, delete the RLP
	if len(infos) == 0 && len(subsWithRequestLimits) > 0 {
		log.Info("All subscriptions for model have invalid request limits — deleting RLP",
			"model", modelNamespace+"/"+modelName, "invalidCount", len(subsWithRequestLimits))
		return r.deleteModelRLP(ctx, log, modelNamespace, modelName)
	}

	// Build grouped limits map
	limitsMap, subNames := buildGroupedLimitsForRequests(infos)

	// Don't create empty RLP (Kuadrant rejects it)
	if len(limitsMap) == 0 {
		log.Info("No valid request limits to place in RLP, deleting RateLimitPolicy", "model", modelNamespace+"/"+modelName)
		return r.deleteModelRLP(ctx, log, modelNamespace, modelName)
	}

	// Fetch HTTPRoute for owner reference
	route := &gatewayapiv1.HTTPRoute{}
	if err := r.Get(ctx, types.NamespacedName{Name: httpRouteName, Namespace: httpRouteNS}, route); err != nil {
		return fmt.Errorf("failed to fetch HTTPRoute %s/%s: %w", httpRouteNS, httpRouteName, err)
	}

	// Build the RateLimitPolicy
	policyName := fmt.Sprintf("maas-rlp-%s", modelName)
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "RateLimitPolicy"})
	policy.SetName(policyName)
	policy.SetNamespace(httpRouteNS)

	// Set labels
	labels := map[string]string{
		rlpLabelModel:                  modelName,
		rlpLabelModelNamespace:         modelNamespace,
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-subscription",
		"app.kubernetes.io/component":  "rate-limit-policy",
	}
	policy.SetLabels(labels)

	// Set annotations for tracking subscriptions
	annotations := map[string]string{
		"maas.opendatahub.io/subscriptions": strings.Join(subNames, ","),
	}
	policy.SetAnnotations(annotations)

	// Set HTTPRoute as owner for garbage collection
	if err := setHTTPRouteControllerOwner(route, policy, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner reference on RateLimitPolicy %s/%s: %w", policy.GetNamespace(), policy.GetName(), err)
	}

	// Set spec
	spec := map[string]any{
		"targetRef": map[string]any{
			"group": "gateway.networking.k8s.io",
			"kind":  "HTTPRoute",
			"name":  httpRouteName,
		},
		"limits": limitsMap,
	}
	if err := unstructured.SetNestedMap(policy.Object, spec, "spec"); err != nil {
		return fmt.Errorf("failed to set spec: %w", err)
	}

	// Create or update RateLimitPolicy
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(policy.GroupVersionKind())
	err = r.Get(ctx, types.NamespacedName{Name: policyName, Namespace: httpRouteNS}, existing)
	if err == nil {
		// Policy exists, update it
		if err := r.Update(ctx, policy); err != nil {
			return fmt.Errorf("failed to update RateLimitPolicy for model %s: %w", modelName, err)
		}
		log.Info("RateLimitPolicy updated", "name", policyName, "model", modelName, "subscriptionCount", len(subNames), "subscriptions", subNames)
	} else if apierrors.IsNotFound(err) {
		// Policy doesn't exist, create it
		if err := r.Create(ctx, policy); err != nil {
			return fmt.Errorf("failed to create RateLimitPolicy for model %s: %w", modelName, err)
		}
		log.Info("RateLimitPolicy created", "name", policyName, "model", modelName, "subscriptionCount", len(subNames), "subscriptions", subNames)
	} else {
		return fmt.Errorf("failed to get existing RateLimitPolicy: %w", err)
	}

	return nil
}

// deleteModelRLP deletes the RateLimitPolicy for a model using label selectors.
func (r *MaaSSubscriptionReconciler) deleteModelRLP(ctx context.Context, log logr.Logger, modelNamespace, modelName string) error {
	policyName := fmt.Sprintf("maas-rlp-%s", modelName)
	// We need to find the HTTPRoute namespace to know where the RLP lives
	_, httpRouteNS, err := findHTTPRouteForModel(ctx, r.Client, modelNamespace, modelName)
	if err == nil {
		// HTTPRoute found, delete RLP in that namespace
		rlp := &unstructured.Unstructured{}
		rlp.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1alpha1", Kind: "RateLimitPolicy"})
		rlp.SetName(policyName)
		rlp.SetNamespace(httpRouteNS)
		if delErr := r.Delete(ctx, rlp); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("failed to delete RateLimitPolicy %s/%s: %w", httpRouteNS, policyName, delErr)
		}
		log.Info("RateLimitPolicy deleted", "name", policyName, "namespace", httpRouteNS, "model", modelName)
		return nil
	}

	// If we can't find HTTPRoute, skip delete (policy likely already cleaned up)
	log.Info("Could not find HTTPRoute for cleanup of RateLimitPolicy, skipping delete", "model", modelNamespace+"/"+modelName)
	return nil
}
