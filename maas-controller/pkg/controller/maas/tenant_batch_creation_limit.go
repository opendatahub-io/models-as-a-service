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
	"fmt"
	"regexp"
	"slices"
	"strings"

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
// that serves /v1/batches on the tenant Gateway. The policy counts POST /v1/batches and
// POST /v1/files against one limit per user; listing, polling, downloads and
// POST /v1/batches/{id}/cancel are not counted.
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
	rateLimitPolicyCRD             = "ratelimitpolicies.kuadrant.io"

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

// routeServesBatchJobs reports whether a POST /v1/batches can match one of the route's
// rules. Header and query conditions are ignored: they narrow a match, they do not move
// it to another path. A route that serves only /v1/files is not a Batch API route.
func routeServesBatchJobs(route *gatewayapiv1.HTTPRoute) bool {
	for _, rule := range route.Spec.Rules {
		if len(rule.Matches) == 0 {
			return true // a rule without matches takes every request
		}
		for _, match := range rule.Matches {
			if match.Method != nil && *match.Method != gatewayapiv1.HTTPMethodPost {
				continue
			}
			if pathMatchCovers(match.Path, batchJobsPath) {
				return true
			}
		}
	}
	return false
}

// pathMatchCovers reports whether a Gateway API path match accepts path.
func pathMatchCovers(match *gatewayapiv1.HTTPPathMatch, path string) bool {
	if match == nil || match.Value == nil {
		return true // the default is PathPrefix "/"
	}
	matchType := gatewayapiv1.PathMatchPathPrefix
	if match.Type != nil {
		matchType = *match.Type
	}
	switch matchType {
	case gatewayapiv1.PathMatchExact:
		return *match.Value == path
	case gatewayapiv1.PathMatchPathPrefix:
		prefix := strings.TrimSuffix(*match.Value, "/")
		return path == prefix || strings.HasPrefix(path, prefix+"/")
	default:
		// RegularExpression is implementation-specific. Istio matches the whole path
		// with RE2, the syntax Go implements.
		matched, err := regexp.MatchString("^(?:"+*match.Value+")$", path)
		return err == nil && matched
	}
}

// routeReferencesGateway reports whether the route has a parentRef to the Gateway.
func routeReferencesGateway(route *gatewayapiv1.HTTPRoute, gateway maasv1alpha1.TenantGatewayRef) bool {
	want := types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name}
	return slices.ContainsFunc(route.Spec.ParentRefs, func(parentRef gatewayapiv1.ParentReference) bool {
		return parentRefTargetsGateway(parentRef) && routeParentGateway(route, parentRef) == want
	})
}

// batchCreationLimitPolicy builds a tenant's RateLimitPolicy for one Batch API route. The
// name carries the tenant, like the tenant's other resources: a route attached to the
// Gateways of two tenants gets a policy from each, and Kuadrant enforces one of them.
func batchCreationLimitPolicy(route *gatewayapiv1.HTTPRoute, tenantID string, rate maasv1alpha1.BatchCreationRateLimit) unstructured.Unstructured {
	tenantSuffix := ""
	if tenantID != "" {
		tenantSuffix = "-" + tenantID
	}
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
	// A Kubernetes object name holds at most 253 characters.
	policy.SetName(tenantreconcile.BoundedName(batchCreationLimitPolicyPrefix, route.Name, tenantSuffix, 253))
	policy.SetLabels(map[string]string{
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-controller",
		labelComponent:                 batchCreationLimitComponent,
	})
	return policy
}

// ensureBatchCreationLimits applies the tenant's creation limit to every Batch API route
// on the tenant Gateway and removes it from routes that stopped being one. Config owns the
// policies, as it owns the rest of the tenant platform.
func (r *TenantReconciler) ensureBatchCreationLimits(
	ctx context.Context,
	log logr.Logger,
	tenant *maasv1alpha1.MaasTenantConfig,
	gateway maasv1alpha1.TenantGatewayRef,
	mcfg *maasv1alpha1.Config,
) error {
	var routes gatewayapiv1.HTTPRouteList
	if err := r.List(ctx, &routes); err != nil {
		return fmt.Errorf("list HTTPRoutes for the batch creation limit: %w", err)
	}
	tenantID, err := tenantreconcile.TenantIdentifierFor(tenant)
	if err != nil {
		return err
	}
	rate := batchCreationRate(tenant)
	var policies []unstructured.Unstructured
	for i := range routes.Items {
		route := &routes.Items[i]
		if route.DeletionTimestamp.IsZero() && routeReferencesGateway(route, gateway) && routeServesBatchJobs(route) {
			policies = append(policies, batchCreationLimitPolicy(route, tenantID, rate))
		}
	}
	if err := tenantreconcile.ApplyRendered(ctx, r.Client, r.Scheme, tenant, r.appNamespaceForTenant(), mcfg, policies); err != nil {
		return fmt.Errorf("apply the batch creation limit: %w", err)
	}
	return r.deleteBatchCreationLimits(ctx, log, tenant, policies)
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
