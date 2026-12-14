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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// Batch API creation limit.
//
// batch-gateway serves the Batch API (/v1/batches, /v1/files) through a tenant Gateway on
// an HTTPRoute of its own. The tenant reconcile attaches a RateLimitPolicy to every route
// the tenant Gateway accepted that has a path match for /v1/batches. The policy counts
// POST /v1/batches and POST /v1/files against one limit per user; listing, polling,
// downloads and POST /v1/batches/{id}/cancel are not counted.
//
// The policy targets the route, not the Gateway, for two reasons. A Gateway-level
// RateLimitPolicy is effective on every route without one of its own, so Kuadrant copies
// its action into the gateway config of every model route (see "Gateway Config Size" in
// docs/content/advanced-administration/subscription-cardinality.md). And it would count
// POST /v1/files on routes that are not batch-gateway's.

const (
	batchJobsPath = "/v1/batches"

	// celBatchCreationRequest matches the two Batch API requests that create a resource,
	// with or without a query string (request.path carries it). The policy counts the
	// requests it matches, and the gateway AuthPolicy publishes auth.identity on the same
	// ones through its batch-identity filter.
	celBatchCreationRequest = `(request.method == "POST" && (` +
		`request.path == "/v1/batches" || request.path.startsWith("/v1/batches?") || ` +
		`request.path == "/v1/files" || request.path.startsWith("/v1/files?")))`

	// celBatchCreationCounter is what the limit counts on. Kuadrant's rate-limit service
	// fails open by default: a request for which this does not resolve is not counted.
	celBatchCreationCounter = "auth.identity.userid"

	batchCreationLimitPolicyPrefix = "maas-batch-limit-"
	batchCreationLimitName         = "creation-per-user"
	batchCreationLimitComponent    = "batch-creation-limit"
	labelComponent                 = "app.kubernetes.io/component"

	// The default when MaasTenantConfig spec.batch.creationRateLimit is unset.
	defaultBatchCreationLimit  = 20
	defaultBatchCreationWindow = "1m"
)

// batchCreationRate returns the tenant's limit on batch job and file creation.
func batchCreationRate(tenant *maasv1alpha1.MaasTenantConfig) maasv1alpha1.BatchCreationRateLimit {
	if batch := tenant.Spec.Batch; batch != nil && batch.CreationRateLimit != nil {
		return *batch.CreationRateLimit
	}
	return maasv1alpha1.BatchCreationRateLimit{Limit: defaultBatchCreationLimit, Window: defaultBatchCreationWindow}
}

// sameBatchCreationRate reports whether two limits are the same rate. "60s" and "1m" are
// one window.
func sameBatchCreationRate(a, b maasv1alpha1.BatchCreationRateLimit) bool {
	aWindow, aErr := time.ParseDuration(a.Window)
	bWindow, bErr := time.ParseDuration(b.Window)
	if aErr != nil || bErr != nil {
		return a == b
	}
	return a.Limit == b.Limit && aWindow == bWindow
}

// isBatchRoute reports whether the route names /v1/batches in a path match, as an exact
// path or as a prefix. A match without a path does not count, nor does a wider prefix:
// every model route has a rule that matches on the X-Gateway-Model-Name header alone, and
// that rule takes any path. A route for /v1/files alone may be another Files API.
func isBatchRoute(route *gatewayapiv1.HTTPRoute) bool {
	for _, rule := range route.Spec.Rules {
		for _, match := range rule.Matches {
			if match.Path == nil || match.Path.Value == nil {
				continue
			}
			if match.Method != nil && *match.Method != gatewayapiv1.HTTPMethodPost {
				continue
			}
			path := *match.Path.Value
			// PathPrefix is the default match type, and it ignores a trailing slash.
			if match.Path.Type == nil || *match.Path.Type == gatewayapiv1.PathMatchPathPrefix {
				path = strings.TrimSuffix(path, "/")
			} else if *match.Path.Type != gatewayapiv1.PathMatchExact {
				continue
			}
			if path == batchJobsPath {
				return true
			}
		}
	}
	return false
}

// batchCreationLimitPolicyName names a tenant's policy for a route. The suffix is a hash of
// the tenant namespace and has a fixed length, so two names are equal only for the same
// route and the same tenant. A readable suffix does not give that: with "-<tenant name>",
// route "batch-redteam" of the default tenant and route "batch" of tenant "redteam" share
// a name, and each tenant overwrites the other's policy.
func batchCreationLimitPolicyName(tenantNamespace, routeName string) string {
	sum := sha256.Sum256([]byte(tenantNamespace))
	// A Kubernetes object name holds at most 253 characters.
	return tenantreconcile.BoundedName(batchCreationLimitPolicyPrefix, routeName, "-"+hex.EncodeToString(sum[:])[:8], 253)
}

// batchCreationLimitPolicy builds a tenant's RateLimitPolicy for one Batch API route. A
// route attached to the Gateways of two tenants gets a policy from each, and Kuadrant
// enforces one of them. ensureBatchCreationLimits warns when their limits differ.
func batchCreationLimitPolicy(route *gatewayapiv1.HTTPRoute, tenantNamespace string, rate maasv1alpha1.BatchCreationRateLimit) unstructured.Unstructured {
	policy := unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"targetRef": map[string]any{
				"group": gatewayapiv1.GroupName,
				"kind":  "HTTPRoute",
				"name":  route.Name,
			},
			"limits": map[string]any{
				batchCreationLimitName: map[string]any{
					"when":     []any{map[string]any{"predicate": celBatchCreationRequest}},
					"rates":    []any{map[string]any{"limit": int64(rate.Limit), "window": rate.Window}},
					"counters": []any{map[string]any{"expression": celBatchCreationCounter}},
				},
			},
		},
	}}
	policy.SetGroupVersionKind(tenantreconcile.GVKRateLimitPolicy)
	policy.SetNamespace(route.Namespace)
	policy.SetName(batchCreationLimitPolicyName(tenantNamespace, route.Name))
	policy.SetLabels(map[string]string{
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-controller",
		labelComponent:                 batchCreationLimitComponent,
	})
	return policy
}

// tenantsWithAnotherLimit returns the namespaces of the other tenants whose Gateway
// accepted the route and whose creation limit differs from rate. Each tenant attaches a
// policy of its own to the route and Kuadrant enforces one policy per route, so one of
// the limits is not in effect.
func (r *TenantReconciler) tenantsWithAnotherLimit(
	ctx context.Context,
	tenant *maasv1alpha1.MaasTenantConfig,
	route *gatewayapiv1.HTTPRoute,
	rate maasv1alpha1.BatchCreationRateLimit,
) []string {
	var namespaces []string
	for gateway := range acceptedRouteParents(route) {
		for _, request := range r.maasTenantConfigsForGateway(ctx, gateway) {
			if request.Namespace == tenant.Namespace || slices.Contains(namespaces, request.Namespace) {
				continue
			}
			// A tenant without a MaasTenantConfig attaches no policy.
			var other maasv1alpha1.MaasTenantConfig
			if err := r.Get(ctx, request.NamespacedName, &other); err != nil || sameBatchCreationRate(batchCreationRate(&other), rate) {
				continue
			}
			namespaces = append(namespaces, request.Namespace)
		}
	}
	slices.Sort(namespaces)
	return namespaces
}

// ensureBatchCreationLimits applies the tenant's creation limit to every Batch API route
// the tenant Gateway accepted, and removes it from routes that stopped being one. Config
// owns the policies, as it owns the rest of the tenant platform.
//
// The routes live in namespaces the tenant does not control, so a failure does not stop
// the tenant reconcile: it is logged and returned as a warning for the Degraded condition.
// One route's failure does not keep the others from their policy.
//
// A route shared with a tenant that sets another limit keeps its policy, so creation stays
// limited, and is reported in the same warning: only one of the two limits is enforced.
func (r *TenantReconciler) ensureBatchCreationLimits(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
	gateway maasv1alpha1.TenantGatewayRef,
	mcfg *maasv1alpha1.Config,
) string {
	var failures []error
	var messages []string
	var policies []unstructured.Unstructured
	var routes gatewayapiv1.HTTPRouteList
	if err := r.List(ctx, &routes); err != nil {
		// Without the routes nothing says which policies to keep.
		log.Error(err, "failed to reconcile batch creation limits")
		return "batch creation limit not applied: " + err.Error()
	}
	rate := batchCreationRate(tenant)
	tenantGateway := types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name}
	for i := range routes.Items {
		route := &routes.Items[i]
		if !route.DeletionTimestamp.IsZero() || !isBatchRoute(route) || !acceptedRouteParents(route).Has(tenantGateway) {
			continue
		}
		if others := r.tenantsWithAnotherLimit(ctx, tenant, route, rate); len(others) > 0 {
			messages = append(messages, fmt.Sprintf(
				"HTTPRoute %s/%s is shared with tenant %s, which sets another limit, and only one limit is enforced on a route: "+
					"give each tenant a batch route of its own or the same limit",
				route.Namespace, route.Name, strings.Join(others, ", ")))
		}
		policy := batchCreationLimitPolicy(route, tenant.Namespace, rate)
		// A policy that could not be applied is still wanted, so it is not deleted below.
		policies = append(policies, policy)
		if err := tenantreconcile.ApplyRendered(ctx, r.Client, r.Scheme, tenant, r.appNamespaceForTenant(), mcfg, []unstructured.Unstructured{policy}); err != nil {
			failures = append(failures, err)
		}
	}
	if err := r.deleteBatchCreationLimits(ctx, log, tenant, policies); err != nil {
		failures = append(failures, err)
	}
	if len(failures) > 0 {
		log.Error(errors.Join(failures...), "failed to reconcile batch creation limits")
	}
	for _, failure := range failures {
		messages = append(messages, failure.Error())
	}
	if len(messages) == 0 {
		return ""
	}
	return "batch creation limit not applied: " + strings.Join(messages, "; ")
}

// deleteBatchCreationLimits deletes the tenant's batch creation limit policies other than
// keep. ApplyRendered labels each policy with the tenant namespace.
func (r *TenantReconciler) deleteBatchCreationLimits(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
	keep []unstructured.Unstructured,
) error {
	policies := &unstructured.UnstructuredList{}
	policies.SetGroupVersionKind(tenantreconcile.GVKRateLimitPolicy.GroupVersion().WithKind("RateLimitPolicyList"))
	err := r.List(ctx, policies, client.MatchingLabels{
		labelComponent:                       batchCreationLimitComponent,
		tenantreconcile.LabelTenantNamespace: tenant.Namespace,
	})
	if apimeta.IsNoMatchError(err) {
		return nil // no RateLimitPolicy CRD, so no policy to delete
	}
	if err != nil {
		return fmt.Errorf("list batch creation limit policies: %w", err)
	}
	for i := range policies.Items {
		policy := &policies.Items[i]
		if slices.ContainsFunc(keep, func(kept unstructured.Unstructured) bool {
			return kept.GetNamespace() == policy.GetNamespace() && kept.GetName() == policy.GetName()
		}) {
			continue
		}
		if err := r.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete batch creation limit policy %s/%s: %w", policy.GetNamespace(), policy.GetName(), err)
		}
		log.Info("deleted batch creation limit policy", "name", policy.GetName(), "namespace", policy.GetNamespace())
	}
	return nil
}
