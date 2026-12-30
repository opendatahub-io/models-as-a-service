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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	aigatewayv1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/aigateway/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/groupname"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// MaaSAuthPolicyReconciler reconciles a MaaSAuthPolicy object
type MaaSAuthPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// apiReader checks live Gateway claims and legacy policy metadata.
	apiReader client.Reader

	// InfraNamespace is the infrastructure namespace where maas-api service is deployed.
	// Used to construct the subscription selector endpoint URL.
	InfraNamespace string

	// TenantNamespace is the namespace where the default MaasTenantConfig CR lives (configurable via flags).
	// Defaults to "models-as-a-service".
	TenantNamespace string

	// GatewayName is the name of the Gateway used for model HTTPRoutes (configurable via flags).
	GatewayName string
	// GatewayNamespace is the namespace of the Gateway used for model HTTPRoutes.
	GatewayNamespace string

	// AITenantNamespace is the infrastructure namespace where AITenant CRs live.
	AITenantNamespace string

	// TenantNamespaceDiscoveryEnabled enables AITenant-labeled tenant namespaces.
	TenantNamespaceDiscoveryEnabled bool

	// ClusterAudience is the OIDC audience of the cluster (configurable via flags).
	// Standard clusters use "https://kubernetes.default.svc"; HyperShift/ROSA use a custom OIDC provider URL.
	ClusterAudience string

	// MetadataCacheTTL is the TTL in seconds for Authorino metadata HTTP caching.
	// Applies to apiKeyValidation and subscription-info metadata evaluators.
	MetadataCacheTTL int64

	// AuthzCacheTTL is deprecated and has no effect. Authorization results are
	// recomputed from metadata on every request.
	AuthzCacheTTL int64

	// SubscriptionIdentityMode mirrors the maas-api rollout phase. Migrate and
	// strict phases disable metadata caches because identity validation results
	// are revocation-sensitive and are not represented in the cached request key.
	SubscriptionIdentityMode string

	// Recorder emits Kubernetes events for conflict detection warnings.
	Recorder events.EventRecorder
	// MaxConcurrentReconciles is the maximum number of concurrent Reconciles which can be run.
	// Defaults to 1 if not set.
	MaxConcurrentReconciles int

	// ippGatewaySyncQueue retries default-gateway x-api-key sync when an IPP ExternalModel
	// event cannot be applied inline (transient API errors or empty MaaSAuthPolicy list).
	ippGatewaySyncQueue workqueue.TypedRateLimitingInterface[struct{}]

	// enqueueGuardrailPolicy is connected before controller workers start.
	enqueueGuardrailPolicy func(reconcile.Request)

	// accessEnforced is the source of AccessEnforced, so that a data plane without a gateway
	// AuthPolicy can bring its own. Nil reads the gateway AuthPolicy.
	accessEnforced func(context.Context, maasv1alpha1.TenantGatewayRef) (enforcement, error)

	// clock measures the enforcement confirmation window. Nil uses wall time.
	clock clock.PassiveClock
}

// oidcConfig holds resolved OIDC configuration from AITenant or a legacy Tenant CR.
type oidcConfig struct {
	IssuerURL               string
	ClientID                string
	Audience                string
	AccessTokenPurposeClaim string
	AccessTokenPurpose      string
	TTL                     int
	// UseOIDCSub identifies users by the subject claim instead of the login name.
	UseOIDCSub bool
}

// tokenUsername returns the CEL expression for the user name of a token
// identity. A Kubernetes token has the same name with either claim.
func (c *oidcConfig) tokenUsername() string {
	if c != nil && c.UseOIDCSub {
		return celTokenSubject
	}
	return celTokenLoginName
}

func (r *MaaSAuthPolicyReconciler) identityValidationEnabled() bool {
	mode := subscriptionIdentityMode(r.SubscriptionIdentityMode)
	return mode == subscriptionIdentityModeMigrate || mode == subscriptionIdentityModeStrict
}

func (r *MaaSAuthPolicyReconciler) metadataCacheTTLForIdentity(identityValidation bool) int64 {
	if identityValidation {
		return 0
	}
	return max(r.MetadataCacheTTL, 0)
}

// fetchTenantIdentifier fetches the tenant identifier from the tenant config in the given namespace.
// The missing-config fallback preserves legacy default-tenant behavior; malformed
// AITenant-managed metadata returns an error so callers do not collide with
// the legacy/default resource names.
func (r *MaaSAuthPolicyReconciler) fetchTenantIdentifier(ctx context.Context, log logr.Logger, policyNamespace string) (string, error) {
	tenant, err := fetchTenantForNamespace(ctx, r.Client, policyNamespace)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("tenant config not found, assuming default tenant (empty identifier)",
				"tenantConfigName", maasv1alpha1.MaasTenantConfigInstanceName,
				"tenantNamespace", policyNamespace)
			// Fallback to default tenant identifier (empty string)
			return "", nil
		}
		log.Error(err, "failed to get tenant config resource",
			"tenantConfigName", maasv1alpha1.MaasTenantConfigInstanceName,
			"tenantNamespace", policyNamespace)
		return "", err
	}

	// Use TenantIdentifierFor semantics for resource naming (maas-api service name construction).
	// Returns "" for default tenant, tenantID for others.
	tenantIdentifier, err := tenant.identifier()
	if err != nil {
		log.Error(err, "failed to determine tenant identifier")
		return "", err
	}

	log.V(1).Info("Tenant identifier resolved", "tenantIdentifier", tenantIdentifier, "namespace", policyNamespace)
	return tenantIdentifier, nil
}

func (r *MaaSAuthPolicyReconciler) fetchTenantPlatformContext(ctx context.Context, log logr.Logger, tenantNamespace string) (*tenantreconcile.PlatformContext, error) {
	defaultTenantNamespace := r.TenantNamespace
	if defaultTenantNamespace == "" {
		defaultTenantNamespace = tenantreconcile.DefaultAITenantName
	}
	tenant, err := fetchTenantForNamespace(ctx, r.Client, tenantNamespace)
	if err != nil {
		if apimeta.IsNoMatchError(err) {
			log.V(1).Info("tenant config CRD not installed, using default platform context",
				"tenantConfigName", maasv1alpha1.MaasTenantConfigInstanceName,
				"tenantNamespace", tenantNamespace)
			platformContext := tenantreconcile.PlatformContext{
				GatewayRef: fallbackTenantGatewayRef(r.GatewayName, r.GatewayNamespace),
				Source:     "default",
			}
			return &platformContext, nil
		}
		if apierrors.IsNotFound(err) {
			if !r.TenantNamespaceDiscoveryEnabled || tenantNamespace == defaultTenantNamespace {
				log.V(1).Info("tenant config not found in default namespace, using default platform context",
					"tenantConfigName", maasv1alpha1.MaasTenantConfigInstanceName,
					"tenantNamespace", tenantNamespace)
				platformContext := tenantreconcile.PlatformContext{
					GatewayRef: fallbackTenantGatewayRef(r.GatewayName, r.GatewayNamespace),
					Source:     "default",
				}
				return &platformContext, nil
			}
			allowed, allowErr := tenantNamespaceAllowed(ctx, r.Client, tenantNamespace, defaultTenantNamespace, r.TenantNamespaceDiscoveryEnabled)
			if allowErr != nil {
				return nil, allowErr
			}
			if allowed {
				return nil, fmt.Errorf("MaasTenantConfig %s/%s not found; refusing to use default platform context for discovered tenant namespace: %w", tenantNamespace, maasv1alpha1.MaasTenantConfigInstanceName, err)
			}
			platformContext := tenantreconcile.PlatformContext{
				GatewayRef: fallbackTenantGatewayRef(r.GatewayName, r.GatewayNamespace),
				Source:     "default",
			}
			return &platformContext, nil
		}
		return nil, fmt.Errorf("failed to get tenant config CR: %w", err)
	}

	platformContext, err := tenant.platformContext(
		ctx,
		r.Client,
		fallbackTenantGatewayRef(r.GatewayName, r.GatewayNamespace),
	)
	if err != nil {
		return nil, err
	}
	return &platformContext, nil
}

// fetchOIDCConfig fetches OIDC configuration for the tenant namespace. AITenant-
// managed tenants read this from AITenant.spec.oidc; legacy tenants continue to
// use Tenant.spec.externalOIDC.
func (r *MaaSAuthPolicyReconciler) fetchOIDCConfig(ctx context.Context, log logr.Logger, policyNamespace string) *oidcConfig {
	platformContext, err := r.fetchTenantPlatformContext(ctx, log, policyNamespace)
	if err != nil {
		log.Error(err, "failed to resolve tenant platform context for OIDC",
			"tenantNamespace", policyNamespace)
		return nil
	}
	oidc := platformContext.ExternalOIDC
	if oidc == nil {
		log.V(1).Info("Tenant platform context has no external OIDC configuration",
			"tenantNamespace", policyNamespace,
			"source", platformContext.Source)
		return nil
	}

	if oidc.IssuerURL == "" {
		log.V(1).Info("Tenant external OIDC has no issuerUrl")
		return nil
	}

	if oidc.ClientID == "" {
		log.Error(nil, "Tenant external OIDC has no clientId - audience validation is required for security")
		return nil
	}

	if (oidc.AccessTokenPurposeClaim == "") != (oidc.AccessTokenPurpose == "") {
		log.Error(nil, "Tenant external OIDC access-token purpose claim and value must be configured together")
		return nil
	}

	const (
		defaultOIDCJWKSTTL = 300
		minOIDCJWKSTTL     = 30
	)

	ttl := oidc.TTL
	switch {
	case ttl == 0:
		ttl = defaultOIDCJWKSTTL
	case ttl < minOIDCJWKSTTL:
		log.Error(nil, "Tenant external OIDC ttl below minimum, rejecting OIDC config",
			"ttl", ttl,
			"minimum", minOIDCJWKSTTL,
			"source", platformContext.Source)
		return nil
	}

	log.Info("OIDC configuration loaded from tenant platform context",
		"issuerUrl", oidc.IssuerURL,
		"clientId", oidc.ClientID,
		"audience", oidc.Audience,
		"accessTokenPurposeClaim", oidc.AccessTokenPurposeClaim,
		"ttl", ttl,
		"source", platformContext.Source)

	return &oidcConfig{
		IssuerURL:               oidc.IssuerURL,
		ClientID:                oidc.ClientID,
		Audience:                oidc.Audience,
		AccessTokenPurposeClaim: oidc.AccessTokenPurposeClaim,
		AccessTokenPurpose:      oidc.AccessTokenPurpose,
		TTL:                     ttl,
		UseOIDCSub:              platformContext.UseOIDCSub,
	}
}

// fetchGatewayInfo fetches gateway namespace and name from tenant platform context.
// Returns (gatewayNamespace, gatewayName, error).
func (r *MaaSAuthPolicyReconciler) fetchGatewayInfo(ctx context.Context, log logr.Logger, tenantNamespace string) (string, string, error) {
	platformContext, err := r.fetchTenantPlatformContext(ctx, log, tenantNamespace)
	if err != nil {
		return "", "", err
	}
	ref := platformContext.GatewayRef
	log.V(1).Info("Using tenant platform gateway",
		"gatewayNamespace", ref.Namespace,
		"gatewayName", ref.Name,
		"source", platformContext.Source)
	return ref.Namespace, ref.Name, nil
}

// targetMaaSAPIReady reports whether the callback Service has at least one ready
// EndpointSlice endpoint on its TLS port. During a 3.4-to-3.5 upgrade, the
// legacy route-level AuthPolicy must remain in place until this is true;
// otherwise switching the gateway-wide callbacks bypasses the working source
// API before the replacement API can serve validation requests.
func (r *MaaSAuthPolicyReconciler) targetMaaSAPIReady(ctx context.Context, tenantID string) (bool, error) {
	serviceName := tenantreconcile.MaaSAPIServiceName(tenantID)
	endpointSlices := &discv1.EndpointSliceList{}
	if err := r.List(
		ctx,
		endpointSlices,
		client.InNamespace(r.InfraNamespace),
		client.MatchingLabels{discv1.LabelServiceName: serviceName},
	); err != nil {
		return false, fmt.Errorf("list target maas-api EndpointSlices for %s/%s: %w", r.InfraNamespace, serviceName, err)
	}

	for i := range endpointSlices.Items {
		endpointSlice := &endpointSlices.Items[i]
		tlsPort := false
		for _, port := range endpointSlice.Ports {
			if port.Port != nil && *port.Port == 8443 {
				tlsPort = true
				break
			}
		}
		if !tlsPort {
			continue
		}
		for _, endpoint := range endpointSlice.Endpoints {
			if endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready {
				return true, nil
			}
		}
	}
	return false, nil
}

// maasAPISubscriptionIdentityCallbackStatus reports whether the target
// maas-api Deployment advertises the identity callback contract, whether its
// rollout has replaced every legacy pod, and whether replicas are available.
func (r *MaaSAuthPolicyReconciler) maasAPISubscriptionIdentityCallbackStatus(ctx context.Context, tenantID string) (subscriptionIdentityCallbackStatus, error) {
	return maasAPISubscriptionIdentityCallbackStatus(ctx, r, r.InfraNamespace, tenantID)
}

// canEmitSubscriptionIdentityCallback reports whether the gateway policy may send the
// subscription identity to the target maas-api. Only strict mode sends it.
func (r *MaaSAuthPolicyReconciler) canEmitSubscriptionIdentityCallback(ctx context.Context, log logr.Logger, tenantID string) (bool, error) {
	if subscriptionIdentityMode(r.SubscriptionIdentityMode) != subscriptionIdentityModeStrict {
		return false, nil
	}
	callbackStatus, err := r.maasAPISubscriptionIdentityCallbackStatus(ctx, tenantID)
	if err != nil {
		return false, err
	}
	if !callbackStatus.CanEmitIdentityCallback() {
		log.Info("Waiting for maas-api subscription identity callback rollout",
			"tenantID", tenantID,
			"maasAPINamespace", r.InfraNamespace)
		return false, nil
	}
	return true, nil
}

type subscriptionIdentityCallbackStatus struct {
	contractAdvertised bool
	rolloutComplete    bool
	available          bool
}

func (status subscriptionIdentityCallbackStatus) Ready() bool {
	return status.CanEmitIdentityCallback() && status.available
}

func (status subscriptionIdentityCallbackStatus) CanEmitIdentityCallback() bool {
	return status.contractAdvertised && status.rolloutComplete
}

func maasAPISubscriptionIdentityCallbackStatus(ctx context.Context, reader client.Reader, namespace, tenantID string) (subscriptionIdentityCallbackStatus, error) {
	deployment := &appsv1.Deployment{}
	key := types.NamespacedName{
		Namespace: namespace,
		Name:      tenantreconcile.MaaSAPIDeploymentName(tenantID),
	}
	if err := reader.Get(ctx, key, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return subscriptionIdentityCallbackStatus{}, nil
		}
		return subscriptionIdentityCallbackStatus{}, fmt.Errorf("get target maas-api Deployment for %s/%s: %w", namespace, key.Name, err)
	}

	status := subscriptionIdentityCallbackStatus{
		contractAdvertised: deployment.Spec.Template.Annotations[tenantreconcile.AnnotationMaaSAPISubscriptionIdentityContract] ==
			tenantreconcile.MaaSAPISubscriptionIdentityContractV1,
	}

	desiredReplicas := int32(1)
	if deployment.Spec.Replicas != nil {
		desiredReplicas = *deployment.Spec.Replicas
	}
	status.rolloutComplete = deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.UpdatedReplicas > 0 &&
		deployment.Status.Replicas == deployment.Status.UpdatedReplicas
	status.available = deployment.Status.AvailableReplicas == desiredReplicas &&
		deployment.Status.ReadyReplicas == desiredReplicas
	return status, nil
}

// hasLegacyModelAuthPolicy detects any route-level policy used by the pre-3.5
// data path for this tenant. The check covers all MaaSAuthPolicies in the tenant
// namespace so one newly added policy cannot switch the shared gateway callbacks
// while another policy still depends on the working legacy path.
// current is the policy a pass has read live, or nil. The cached list can miss a
// model that was just added to it, and the pass would remove that model's rule.
func (r *MaaSAuthPolicyReconciler) hasLegacyModelAuthPolicy(ctx context.Context, policyNamespace string, current *maasv1alpha1.MaaSAuthPolicy) (bool, error) {
	policies := &maasv1alpha1.MaaSAuthPolicyList{}
	if err := r.List(ctx, policies, client.InNamespace(policyNamespace)); err != nil {
		return false, fmt.Errorf("list MaaSAuthPolicies for upgrade cutover: %w", err)
	}
	if current != nil {
		policies.Items = append(policies.Items, *current)
	}
	referenced := make(map[string]sets.Set[string])
	for i := range policies.Items {
		policy := &policies.Items[i]
		if !policy.GetDeletionTimestamp().IsZero() {
			continue
		}
		for _, ref := range policy.Spec.ModelRefs {
			key := modelAuthPolicyKey(ref.Namespace, ref.Name)
			// Model references are only length-checked. An invalid key cannot
			// match an existing policy and must not become an API request.
			if len(validation.IsDNS1123Label(key.Namespace)) > 0 || len(validation.IsDNS1123Subdomain(key.Name)) > 0 {
				continue
			}
			if referenced[key.Namespace] == nil {
				referenced[key.Namespace] = sets.New[string]()
			}
			referenced[key.Namespace].Insert(key.Name)
		}
	}

	// A legacy policy still gates cutover if its labels were removed.
	reader := cmp.Or[client.Reader](r.apiReader, r.Client)
	for namespace, names := range referenced {
		found, err := hasLegacyPolicyInNamespace(ctx, reader, namespace, names)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func hasLegacyPolicyInNamespace(ctx context.Context, reader client.Reader, namespace string, names sets.Set[string]) (bool, error) {
	// Batch lookups for models in the same namespace. If unrelated policies
	// fill as many pages as we have names, finish with exact reads.
	opts := &client.ListOptions{Namespace: namespace, Limit: 500}
	for page := 0; len(names) > 1 && page < len(names); page++ {
		existing := &metav1.PartialObjectMetadataList{}
		existing.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicyList"})
		if err := reader.List(ctx, existing, opts); err != nil {
			return false, fmt.Errorf("list AuthPolicies for upgrade cutover: %w", err)
		}
		for i := range existing.Items {
			if names.Has(existing.Items[i].Name) {
				return true, nil
			}
		}
		opts.Continue = existing.GetContinue()
		if opts.Continue == "" {
			return false, nil
		}
	}
	for name := range names {
		policy := &metav1.PartialObjectMetadata{}
		policy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
		key := client.ObjectKey{Namespace: namespace, Name: name}
		if err := reader.Get(ctx, key, policy); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, fmt.Errorf("get AuthPolicy %s for upgrade cutover: %w", key, err)
		}
		return true, nil
	}
	return false, nil
}

// CEL sub-expressions reused across Authorino cache-key expressions.
// These handle API keys, OIDC tokens, and Kubernetes tokens.
const (
	// celTokenLoginName is the user name of a token identity in a tenant that
	// identifies external OIDC users by their login name.
	// OIDC: uses preferred_username, or sub when it is empty or not text
	// K8s: uses user.username (from TokenReview)
	// Like the groups, the source is selected by identity type.
	celTokenLoginName = `(has(auth.identity.iss) ? (has(auth.identity.preferred_username) && ` +
		`type(auth.identity.preferred_username) == string && auth.identity.preferred_username != "" ` +
		`? auth.identity.preferred_username : ` + celOIDCSubject + `) : auth.identity.user.username)`

	// celTokenSubject is the user name of a token identity in a tenant that
	// identifies external OIDC users by the subject. A JWT without sub has no
	// name.
	celTokenSubject = `(has(auth.identity.iss) ? ` + celOIDCSubject + ` : auth.identity.user.username)`

	// celOIDCSubject is the sub claim of a JWT, or no name when the claim is not
	// text. A plain header would carry the Go form of another value.
	celOIDCSubject = `(type(auth.identity.sub) == string ? auth.identity.sub : "")`

	// displayNamePattern skips control characters. A header must not carry them,
	// and many identity providers let users edit their name.
	displayNamePattern = `^[^[:cntrl:]]+$`

	// celDisplayName is the name shown next to an API key: the name claim, else
	// the login name. It never decides access. The expression cannot fail,
	// because a failing header drops others in the same priority group.
	celDisplayName = `(has(auth.identity.name) && type(auth.identity.name) == string && ` +
		`auth.identity.name.matches('` + displayNamePattern + `')) ? auth.identity.name : ` +
		`((has(auth.identity.preferred_username) && type(auth.identity.preferred_username) == string && ` +
		`auth.identity.preferred_username.matches('` + displayNamePattern + `')) ? auth.identity.preferred_username : "")`

	// celGroups extracts the group list used for subscription selection,
	// cache keys, and metrics labels.
	// API key: uses apiKeyValidation.groups (snapshot at key creation).
	// The source for token identities is selected by identity type, never by
	// claim presence: JWT identities (auth.identity.iss set) use only the
	// groups claim, TokenReview identities use only user.groups. Authorino
	// overlays the decoded JWT payload into auth.identity, so a JWT could
	// otherwise craft a "user" claim and impersonate TokenReview groups.
	// Both sources are gated on the canonical pattern and yield an empty
	// list on failure, keeping subscription selection, the cache key, and
	// the X-MaaS-Group header consistent with the oidc-groups-safe denial:
	// a TokenReview group that fails the pattern must never authorize a
	// subscription the forwarded identity header omits.
	celOIDCTransportGroups = `("org_id" in auth.identity ? ` +
		`(` + celOIDCOrganizationIDSafe + ` && (!` + celOIDCHasGroups + ` || ` + celOIDCFlatGroupsSafe + `) ` +
		`? (` + celOIDCHasGroups + ` ? auth.identity.groups.map(g, auth.identity["org_id"] + "/" + g) : []) : []) ` +
		`: (` + celOIDCHasGroups + ` && ` + celOIDCLegacyGroupsSafe + ` ? auth.identity.groups : []))`
	// celOIDCHasGroups treats a null groups claim as an absent one.
	celOIDCHasGroups     = `(has(auth.identity.groups) && auth.identity.groups != null)`
	celTokenReviewGroups = `(has(auth.identity.user.groups) && ` +
		celTokenReviewGroupsSafe + ` ? auth.identity.user.groups : [])`
	celNonAPIKeyGroups = `(has(auth.identity.iss) ? ` + celOIDCTransportGroups + ` : ` + celTokenReviewGroups + `)`
	// maas-api omits an empty groups list, so the API-key branch defaults it.
	celGroups = `(has(auth.metadata) && has(auth.metadata.apiKeyValidation)) ` +
		`? (has(auth.metadata.apiKeyValidation.groups) ? auth.metadata.apiKeyValidation.groups : []) : ` +
		celNonAPIKeyGroups
	celAPIKeyGroupsHeaderJSON = `(has(auth.metadata.apiKeyValidation.groupsJSON) ` +
		`? auth.metadata.apiKeyValidation.groupsJSON ` +
		`: (has(auth.metadata.apiKeyValidation.groups) ` +
		`? (size(auth.metadata.apiKeyValidation.groups) > 0 ` +
		`? '["' + auth.metadata.apiKeyValidation.groups.join('","') + '"]' : '[]') ` +
		`: '[]'))`

	safeGroupNamePattern              = groupname.Pattern
	safeRequestIDPattern              = `^[A-Za-z0-9._-]{1,128}$`
	celOIDCGroupsSafe                 = `auth.identity.groups.all(g, type(g) == string && g.matches('` + safeGroupNamePattern + `'))`
	celCanonicalOrganizationID        = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`
	celCanonicalOrganizationIDPattern = celCanonicalOrganizationID + `$`
	celOrganizationQualifiedGroup     = celCanonicalOrganizationID + `/`
	// celIsOrganizationQualifiedGroup tests a string group g against
	// celOrganizationQualifiedGroup. Authorino compiles a matches() pattern on
	// every evaluation, and this one is the costliest per group. A '/' at code
	// point 36 is necessary for the pattern to match, so the guard skips the
	// regex for nearly every group without changing the result. A list or map
	// g with more than 36 entries still errors, so every use must follow a
	// type(g) == string check.
	celIsOrganizationQualifiedGroup = `(size(g) > 36 && g.charAt(36) == "/" && ` +
		`g.matches('` + celOrganizationQualifiedGroup + `'))`
	celOIDCOrganizationIDSafe = `type(auth.identity["org_id"]) == string && ` +
		`auth.identity["org_id"].matches('` + celCanonicalOrganizationIDPattern + `')`
	celOIDCLegacyGroupsSafe = celOIDCGroupsSafe + ` && ` +
		`auth.identity.groups.all(g, !` + celIsOrganizationQualifiedGroup + `)`
	celTokenReviewGroupsSafe = `auth.identity.user.groups.all(g, ` +
		`type(g) == string && g.matches('` + safeGroupNamePattern + `') && ` +
		`!` + celIsOrganizationQualifiedGroup + `)`
	celOIDCFlatGroupsSafe = `size(auth.identity.groups) <= 128 && auth.identity.groups.all(g, ` +
		`type(g) == string && g.matches('` + safeGroupNamePattern + `') && ` +
		`!` + celIsOrganizationQualifiedGroup + `)`
	celIdentityOrganizationID = `(has(auth.metadata) && has(auth.metadata.apiKeyValidation)) ? "" : ` +
		`("org_id" in auth.identity && ` + celOIDCOrganizationIDSafe + ` ? auth.identity["org_id"] : "")`

	// celTokenGroupsHeaderJSON renders the X-MaaS-Group header for non-organization,
	// non-API-key identities. The group source is selected by identity type, never by
	// claim presence: JWT identities (auth.identity.iss set) use only the
	// groups claim, TokenReview identities use only user.groups — Authorino
	// overlays the decoded JWT payload into auth.identity, so a JWT could
	// otherwise craft a "user" claim and reach the TokenReview branch. Both
	// sources use celNonAPIKeyGroups so the header matches subscription
	// selection exactly. Identities with no usable groups still get
	// system:authenticated. Flat identities use their verified envelope instead.
	celTokenGroupsHeaderJSON = `size(` + celNonAPIKeyGroups + `) > 0 ? ` +
		`'["system:authenticated","' + ` + celNonAPIKeyGroups + `.join('","') + '"]' : ` +
		`'["system:authenticated"]'`

	celSubscription = `(has(auth.metadata) && has(auth.metadata.apiKeyValidation)) ` +
		`? auth.metadata.apiKeyValidation.subscription : ` +
		`("x-maas-subscription" in request.headers ? request.headers["x-maas-subscription"] : "")`
	// Envoy can merge repeated request-ID headers into one comma-joined string.
	// Forward the first bounded, safe value to maas-api; Envoy generates and
	// normalizes the request ID before Authorino evaluates the expression.
	celRequestIDValid = `("x-request-id" in request.headers && request.headers["x-request-id"].split(",")[0].matches('` +
		safeRequestIDPattern + `'))`
	celRequestID = `(` + celRequestIDValid + ` ? request.headers["x-request-id"].split(",")[0] : "")`

	celSubscriptionIdentity = `(has(auth.metadata) && has(auth.metadata.apiKeyValidation) ` +
		`&& has(auth.metadata.apiKeyValidation.subscriptionIdentityId)) ` +
		`? auth.metadata.apiKeyValidation.subscriptionIdentityId : ""`

	// celSubscriptionInfoPresent is true when the subscription-info metadata call ran and
	// returned JSON. The call is skipped off model routes and for rejected API keys, and
	// fails when maas-api cannot be reached.
	celSubscriptionInfoPresent = `(has(auth.metadata) && "subscription-info" in auth.metadata)`

	// celAPIKeyIdentity is true when an API-key method authenticated the request: their
	// plain identity is the credential string, while token methods produce a claims map.
	// Unlike the header predicates it does not depend on which header carried the key.
	celAPIKeyIdentity = `type(auth.identity) == string` //nolint:gosec // CEL expression, not a credential

	// celAPIKeyValid is true when maas-api accepted the API key. Authorino stores any JSON
	// response, including a non-2xx error without "valid", so every step is guarded.
	celAPIKeyValid = `(has(auth.metadata) && "apiKeyValidation" in auth.metadata && ` +
		`has(auth.metadata.apiKeyValidation.valid) && auth.metadata.apiKeyValidation.valid == true)`
)

// celModelIdentity extracts model identity from the request at gateway level.
// For path-routed inference (/<model-namespace>/<model-name>/...), extract from URL.
// For body-routed endpoints (/v1/*), use X-Gateway-Model-Name header (set by ext_proc)
// which may be a publisher ID (publishers/{ns}/models/{served-id}).
// For listing endpoints like /v1/models where no model target exists, returns empty string
// so requestedModel is omitted and the subscription selector returns all accessible subscriptions.
//
// Note: TokenRateLimitPolicy matching must NOT use this raw value for body-based
// routing. selected_subscription_key prefers subscription-info.resolvedModel
// (MaaSModelRef namespace/name from /subscriptions/select) when present.
const (
	celPathParts                  = `request.path.split("/").filter(x, x != "")`
	celPathModelIdentityAvailable = `size(` + celPathParts + `) >= 2 && ` +
		celPathParts + `[0] != "v1" && ` +
		celPathParts + `[0] != "maas-api"`
	celModelIdentityAvailable = `(` + celPathModelIdentityAvailable + ` || "x-gateway-model-name" in request.headers)`
	celModelIdentity          = `(` + celPathModelIdentityAvailable +
		` ? ` + celPathParts + `[0] + "/" + ` + celPathParts + `[1]` +
		` : ("x-gateway-model-name" in request.headers` +
		`   ? request.headers["x-gateway-model-name"]` +
		`   : ""))`
	// ExternalModel requests are routed after auth by X-Gateway-Model-Name
	// (the body model), not by the path, so a path-routed request must carry
	// the subscription-info.bodyRoutedModel maas-api reports for the path
	// model. celBodyRoutedModelMatches indexes the header, so it is evaluated
	// only once celPathRoutedBodyModel holds. An absent field (LLMInferenceService,
	// or an older maas-api during a rollout) passes; an empty one matches no
	// header, not even an empty one.
	celPathRoutedBodyModel    = `(` + celPathModelIdentityAvailable + ` && "x-gateway-model-name" in request.headers)`
	celBodyRoutedModelPresent = `(has(auth.metadata) && "subscription-info" in auth.metadata && ` +
		`has(auth.metadata["subscription-info"].bodyRoutedModel))`
	celBodyRoutedModelMatches = `(!` + celBodyRoutedModelPresent + ` || ` +
		`(auth.metadata["subscription-info"].bodyRoutedModel != "" && ` +
		`auth.metadata["subscription-info"].bodyRoutedModel == request.headers["x-gateway-model-name"]))`
	celBodyRoutedModelMismatch = `(` + celPathRoutedBodyModel + ` && !` + celBodyRoutedModelMatches + `)`
	// Prefer MaaSModelRef identity resolved by subscription select (handles BBR
	// publisher IDs). Fall back to path/header identity for path-based routing.
	celResolvedModelIdentity = `(` + celSubscriptionInfoPresent + ` && ` +
		`has(auth.metadata["subscription-info"].resolvedModel) && ` +
		`auth.metadata["subscription-info"].resolvedModel != "" ` +
		`? auth.metadata["subscription-info"].resolvedModel ` +
		`: ` + celModelIdentity + `)`
)

// celUserID extracts user ID from API key, OIDC, or K8s token.
// Used for cache keys (UUID for API keys, username for others).
// API key: uses apiKeyValidation.userId (database UUID).
func celUserID(tokenUsername string) string {
	return `(has(auth.metadata) && has(auth.metadata.apiKeyValidation)) ` +
		`? auth.metadata.apiKeyValidation.userId : ` + tokenUsername
}

// celUsername extracts username for subscription ownership checks.
// Unlike celUserID (which uses UUID for API key cache keys), this always uses the actual username.
// API key: uses apiKeyValidation.username (snapshot at key creation).
func celUsername(tokenUsername string) string {
	return `(has(auth.metadata) && has(auth.metadata.apiKeyValidation)) ` +
		`? auth.metadata.apiKeyValidation.username : ` + tokenUsername
}

// maasGatewayAuthPolicyName is the singleton AuthPolicy that targets the Gateway.
// All MaaSAuthPolicy CRs share this one policy; model identity is resolved dynamically.
const maasGatewayAuthPolicyName = "maas-gateway-auth"

// tenantAuthPolicySuffix ends the name of the AuthPolicy on a tenant's own Gateway.
const tenantAuthPolicySuffix = "-maas-auth"

// legacyGatewayDefaultAuthPolicyName is the pre-#912 static deny AuthPolicy removed in
// favor of maas-gateway-auth. Kept only for upgrade cleanup of stale cluster resources.
const legacyGatewayDefaultAuthPolicyName = "gateway-default-auth"

// subscriptionGatewayCacheKeyExpression builds a collision-safe key for gateway-level selection.
// It length-prefixes every value so opaque group names cannot collide with separators.
//
// The key must cover every input of the subscription-info request body. For an API key,
// maas-api returns groups, username and subscription from the stored key row, which never
// changes. The API-key key still carries the username and subscription, which are cheap,
// and leaves out only the group list, which is what grows. Other identities, and API keys
// without a key ID, use the full key.
func subscriptionGatewayCacheKeyExpression(tokenUsername string) string {
	//nolint:gosec // CEL expression, not a credential
	apiKey := `(has(auth.metadata) && has(auth.metadata.apiKeyValidation))`
	hasAPIKeyID := `(` + apiKey + ` && "keyId" in auth.metadata.apiKeyValidation && auth.metadata.apiKeyValidation.keyId != "")`
	identitySource := `(` + apiKey + ` ? "api-key" : (has(auth.identity.iss) ? "oidc" : "token-review"))`
	issuer := `(!` + apiKey + ` && has(auth.identity.iss) ? auth.identity.iss : "")`
	subject := `(!` + apiKey + ` && has(auth.identity.sub) ? auth.identity.sub : "")`
	requestedSubscription := `("x-maas-subscription" in request.headers ? request.headers["x-maas-subscription"] : "")`
	groupList := `(` + celGroups + `)`
	groups := `string(size(` + groupList + `)) + ":" + ` +
		groupList + `.map(g, string(size(g)) + ":" + g).join("")`
	model := `(` + celModelIdentity + `)`
	apiKeyCacheKey := lengthPrefixedCacheKey(
		`"api-key-id"`,
		`auth.metadata.apiKeyValidation.keyId`,
		`auth.metadata.apiKeyValidation.username`,
		`auth.metadata.apiKeyValidation.subscription`,
		model,
	)
	fullCacheKey := lengthPrefixedCacheKey(
		identitySource,
		celUserID(tokenUsername),
		celUsername(tokenUsername),
		issuer,
		subject,
		celIdentityOrganizationID,
		groups,
		celSubscription,
		requestedSubscription,
		model,
	)
	return `(` + hasAPIKeyID + ` ? ` + apiKeyCacheKey + ` : ` + fullCacheKey + `)`
}

// lengthPrefixedCacheKey joins CEL string expressions as "<length>:<value>". Each value must
// evaluate to a string; the length prefixes then make the encoding unambiguous, so keys built
// from different values stay distinct.
func lengthPrefixedCacheKey(values ...string) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = `string(size(` + value + `)) + ":" + (` + value + `)`
	}
	return strings.Join(parts, ` + `)
}

// withMetadataCache adds a cache block when caching is enabled. Authorino
// replaces a TTL of zero with its default TTL, so zero must omit the block.
//
// The key is wrapped in a one-element list. Authorino's cache stores a string
// key as it is but any other key as its MD5 (gocache v1.2.0 getCacheKey), so a
// key that grows with the user's groups no longer counts against Authorino's
// per-entry size limit, and raw API keys are never stored. Once Authorino hashes
// keys itself (Kuadrant/authorino#706) the list is still hashed exactly once, so
// drop the wrap when every supported RHCL ships that.
func (r *MaaSAuthPolicyReconciler) withMetadataCache(rule map[string]any, expression string, identityValidation bool) map[string]any {
	ttl := r.metadataCacheTTLForIdentity(identityValidation)
	if ttl > 0 {
		rule["cache"] = map[string]any{
			"key": map[string]any{"expression": "[" + expression + "]"},
			"ttl": ttl,
		}
	}
	return rule
}

//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasauthpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasauthpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasauthpolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maasmodelrefs,verbs=get;list;watch
//+kubebuilder:rbac:groups=kuadrant.io,resources=authpolicies,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
//+kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=list;watch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=maastenantconfigs,verbs=get;list;watch
//+kubebuilder:rbac:groups=maas.opendatahub.io,resources=tenants,verbs=get;list;watch
//+kubebuilder:rbac:groups=aigateway.opendatahub.io,resources=aiguardrails,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels,verbs=list;watch

// Reconcile is part of the main kubernetes reconciliation loop
const maasAuthPolicyFinalizer = "maas.opendatahub.io/authpolicy-cleanup"

const (
	pendingPollInterval = 10 * time.Second

	// The engine has reported a policy state. Poll only as a safety net for missed events.
	settledPollInterval = 5 * time.Minute

	// Match the reason used by AITenant's GatewayClaimed condition.
	reasonClaimedByAnotherTenant = "ClaimedByAnotherTenant"
)

func (r *MaaSAuthPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req == guardrailPropagationRequest {
		return ctrl.Result{}, r.propagateGuardrailChange(ctx)
	}
	log := logr.FromContextOrDiscard(ctx).WithValues("MaaSAuthPolicy", req.NamespacedName)

	// The cache can lag behind the last status write. A pass that compares with an old status
	// finds nothing to change and ends without a poll, which leaves the wrong status in place.
	reader := cmp.Or[client.Reader](r.apiReader, r.Client)
	policy := &maasv1alpha1.MaaSAuthPolicy{}
	if err := reader.Get(ctx, req.NamespacedName, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		log.Error(err, "unable to fetch MaaSAuthPolicy")
		return ctrl.Result{}, err
	}

	// Handle deletion before tenant namespace gating. A namespace may lose its
	// discovery label while a CR is terminating; finalizer cleanup must still run.
	if !policy.GetDeletionTimestamp().IsZero() {
		return r.handleDeletion(ctx, log, policy)
	}

	isTenantNS, err := tenantNamespaceAllowed(ctx, r.Client, req.Namespace, r.TenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	if err != nil {
		log.Error(err, "failed to check tenant namespace")
		return ctrl.Result{}, err
	}
	if !isTenantNS {
		log.V(1).Info("ignoring MaaSAuthPolicy in non-tenant namespace", "namespace", req.Namespace)
		if apimeta.RemoveStatusCondition(&policy.Status.Conditions, maasv1alpha1.ConditionAccessEnforced) {
			if err := r.Status().Update(ctx, policy); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to update MaaSAuthPolicy status: %w", err)
			}
		}
		return ctrl.Result{}, nil
	}

	// Handle no spec (e.g. legacy resources created before spec was required).
	// No finalizer needed — there are no AuthPolicies to clean up.
	if reflect.DeepEqual(policy.Spec, maasv1alpha1.MaaSAuthPolicySpec{}) {
		statusSnapshot := policy.Status.DeepCopy()
		return r.updateStatus(ctx, policy, maasv1alpha1.PhaseInvalid, "spec is required", statusSnapshot)
	}

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(policy, maasAuthPolicyFinalizer) {
		controllerutil.AddFinalizer(policy, maasAuthPolicyFinalizer)
		if err := r.Update(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
	}

	return r.reconcileAccess(ctx, log, policy)
}

// reconcileAccess brings the gateway policy, the legacy policies and the status of a live policy up to date.
func (r *MaaSAuthPolicyReconciler) reconcileAccess(ctx context.Context, log logr.Logger, policy *maasv1alpha1.MaaSAuthPolicy) (ctrl.Result, error) {
	reader := cmp.Or[client.Reader](r.apiReader, r.Client)
	statusSnapshot := policy.Status.DeepCopy()

	// Track missing models to include in status even when reconciliation skips them
	missingModels := r.findMissingModelRefs(ctx, policy)

	oidc := r.fetchOIDCConfig(ctx, log, policy.Namespace)
	tenantID, err := r.fetchTenantIdentifier(ctx, log, policy.Namespace)
	if err != nil {
		return r.reconcileFailed(ctx, log, policy, fmt.Sprintf("Failed to resolve tenant identifier: %v", err), statusSnapshot, err)
	}
	xAPIKeyEnabled := r.discoverXAPIKeyNeeded(ctx, log)

	platform, err := r.fetchTenantPlatformContext(ctx, log, policy.Namespace)
	if err != nil {
		log.Error(err, "failed to fetch gateway info")
		return r.reconcileFailed(ctx, log, policy, fmt.Sprintf("Failed to fetch gateway info: %v", err), statusSnapshot, err)
	}

	gateway := platform.GatewayRef
	gatewayNs, gatewayName := gateway.Namespace, gateway.Name
	// Reconcile the gateway-level AuthPolicy for this tenant's gateway.
	// In single-tenant mode: creates AuthPolicy for the default gateway.
	// In multi-tenant mode: creates AuthPolicy for each tenant's gateway.
	//
	// Skip reconciling if this is a non-default tenant using the default gateway.
	// This should not overwrite the default gateway's AuthPolicy with
	// tenant-specific configuration.
	isDefaultGateway := gatewayNs == r.GatewayNamespace && gatewayName == r.GatewayName
	isNonDefaultTenant := tenantID != ""
	if isNonDefaultTenant && isDefaultGateway {
		log.Info("skipping gateway AuthPolicy reconciliation: non-default tenant falling back to default gateway",
			"tenantID", tenantID,
			"tenantNamespace", policy.Namespace,
			"gatewayNamespace", gatewayNs,
			"gatewayName", gatewayName)
		// Still mark the policy as Active since the model-level auth rules are aggregated correctly,
		// even though we're not updating the gateway policy
		return r.updateStatus(ctx, policy, maasv1alpha1.PhaseActive, "", statusSnapshot)
	}

	// A foreign policy's readiness cannot tell us whether this tenant is
	// ready. The claim watch will wake both tenants on a transfer.
	initialClaim, claimedByOther, claimErr := r.readGatewayClaim(ctx, reader, policy.Namespace, gateway)
	if claimedByOther || claimErr != nil {
		return r.waitForGatewayClaim(ctx, policy, statusSnapshot, gateway, claimedByOther, claimErr)
	}
	if err := r.checkGatewayUncontested(ctx, policy.Namespace, gateway, initialClaim); errors.Is(err, errGatewayContested) {
		return r.waitUnconfirmed(ctx, policy, err.Error(), statusSnapshot)
	} else if err != nil {
		return r.reconcileFailed(ctx, log, policy, err.Error(), statusSnapshot, err)
	}

	legacyPolicyExists, err := r.hasLegacyModelAuthPolicy(ctx, policy.Namespace, policy)
	if err != nil {
		log.Error(err, "failed to check for legacy model AuthPolicy")
		return r.reconcileFailed(ctx, log, policy, fmt.Sprintf("Failed to check upgrade cutover safety: %v", err), statusSnapshot, err)
	}
	if legacyPolicyExists {
		targetReady, readyErr := r.targetMaaSAPIReady(ctx, tenantID)
		if readyErr != nil {
			log.Error(readyErr, "failed to check target maas-api readiness")
			return r.reconcileFailed(ctx, log, policy, fmt.Sprintf("Failed to check target maas-api readiness: %v", readyErr), statusSnapshot, readyErr)
		}
		if !targetReady {
			message := fmt.Sprintf(
				"Waiting for target maas-api Service %s/%s to have a ready endpoint before replacing the working legacy AuthPolicy",
				r.InfraNamespace,
				tenantreconcile.MaaSAPIServiceName(tenantID),
			)
			log.Info(message)
			return r.reconcilePending(ctx, policy, message, statusSnapshot)
		}
	}

	writeRefused, reconcileErr := r.reconcileGatewayAuthPolicy(ctx, log, oidc, xAPIKeyEnabled, policy.Namespace, tenantID, gatewayNs, gatewayName)
	if apierrors.IsAlreadyExists(reconcileErr) || apierrors.IsConflict(reconcileErr) {
		// An event of the gateway policy starts a pass for every policy of the tenant, and only
		// one of them can write it.
		message := fmt.Sprintf("Waiting for gateway AuthPolicy %s/%s: it was changed in the meantime",
			gatewayNs, r.gatewayAuthPolicyName(gatewayNs, gatewayName))
		log.Info(message)
		return r.reconcilePending(ctx, policy, message, statusSnapshot)
	}
	if reconcileErr != nil {
		log.Error(reconcileErr, "failed to reconcile gateway AuthPolicy")
		return r.reconcileFailed(ctx, log, policy, fmt.Sprintf("Failed to reconcile gateway AuthPolicy: %v", reconcileErr), statusSnapshot, reconcileErr)
	}

	conflictsChecked := r.checkConflicts(ctx, log, policy)

	gatewayPolicy, gatewayPolicyReady, readinessMessage, readinessErr := r.gatewayAuthPolicyReady(ctx, gatewayNs, gatewayName)
	if readinessErr != nil {
		log.Error(readinessErr, "failed to check gateway AuthPolicy readiness")
		return r.reconcileFailed(ctx, log, policy, fmt.Sprintf("Failed to check gateway AuthPolicy readiness: %v", readinessErr), statusSnapshot, readinessErr)
	}
	// A handoff can happen between the write and this read. The new holder's
	// policy cannot confirm access or replace this tenant's legacy policies.
	claim, claimedByOther, claimErr := r.readGatewayClaim(ctx, reader, policy.Namespace, gateway)
	if claimedByOther || claimErr != nil {
		return r.waitForGatewayClaim(ctx, policy, statusSnapshot, gateway, claimedByOther, claimErr)
	}
	if writeRefused || !sameGatewayClaim(initialClaim, claim) {
		// We gained the claim after skipping the write. Reconcile our own
		// callbacks before trusting the previous holder's ready policy.
		return r.waitUnconfirmed(ctx, policy, "Waiting to reconcile the gateway AuthPolicy after a claim change", statusSnapshot)
	}
	access, accessErr := r.gatewayAccessForClaim(ctx, gateway, gatewayPolicy, claimedByOther, claimErr)
	// A policy limited to one listener leaves the others to the legacy rules. Check the policy
	// itself, because AccessEnforced can come from another source.
	coverage := r.gatewayPolicyCoverage(gateway, gatewayPolicy)
	coversGateway := coverage.Status == metav1.ConditionTrue
	if gatewayPolicyReady && legacyPolicyExists && !coversGateway {
		gatewayPolicyReady, readinessMessage = false, coverage.Message
	}
	if !gatewayPolicyReady {
		message := fmt.Sprintf(
			"Waiting for gateway AuthPolicy %s/%s to be accepted and enforced: %s",
			gatewayNs,
			r.gatewayAuthPolicyName(gatewayNs, gatewayName),
			readinessMessage,
		)
		log.Info(message)
		result, err := r.writeStatus(ctx, policy, maasv1alpha1.PhasePending, message, statusSnapshot, access, accessErr)
		if err != nil {
			return ctrl.Result{}, err
		}
		if conflictsChecked && gatewayPolicy != nil && access.Reason != maasv1alpha1.ReasonEnforcementUnconfirmed {
			return pollBy(result, settledPollInterval), nil
		}
		return pollBy(result, pendingPollInterval), nil
	}

	// A stale AITenant pass can see no claim twice during a handoff. Only a
	// legacy tenant or the default Gateway may cut over without one.
	var refs []authPolicyRef
	if coversGateway && r.canCleanUpLegacyPolicies(platform, claim) {
		refs, err = r.reconcileModelAuthPolicies(ctx, log, policy, claim)
		if err != nil {
			if legacyCleanupConflict(err) {
				return r.reconcilePending(ctx, policy, "Waiting to retry legacy policy cleanup", statusSnapshot)
			}
			log.Error(err, "failed to reconcile model group AuthPolicies")
			return r.reconcileFailed(ctx, log, policy, fmt.Sprintf("Failed to reconcile: %v", err), statusSnapshot, err)
		}
	} else if legacyPolicyExists {
		return r.reconcilePending(ctx, policy, "Waiting for a Gateway claim before removing legacy policies", statusSnapshot)
	}
	r.updateAuthPolicyRefStatus(ctx, log, policy, refs)

	// Derive final phase based on model and AuthPolicy health
	phase, message := r.deriveAuthPolicyPhase(policy, missingModels)
	result, err := r.writeStatus(ctx, policy, phase, message, statusSnapshot, access, accessErr)
	if err == nil && !conflictsChecked {
		result = pollBy(result, pendingPollInterval)
	}
	return result, err
}

func (r *MaaSAuthPolicyReconciler) canCleanUpLegacyPolicies(platform *tenantreconcile.PlatformContext, claim *corev1.ConfigMap) bool {
	ref := platform.GatewayRef
	return claim != nil || platform.Source != "aitenant" || (ref.Namespace == r.GatewayNamespace && ref.Name == r.GatewayName)
}

func legacyCleanupConflict(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsNotFound(err) || errors.Is(err, errLegacyDeleteInProgress)
}

// sameGatewayClaim ignores the resource version, which changes when another pass of this tenant
// records a legacy delete. A handoff replaces the claim object.
func sameGatewayClaim(before, after *corev1.ConfigMap) bool {
	if before == nil || after == nil {
		return before == after
	}
	return before.UID == after.UID
}

// checkGatewayUncontested returns errGatewayContested while several tenants request a Gateway that
// none of them has claimed. Every write wakes the policies of all of them, and each would answer
// with its own callbacks.
func (r *MaaSAuthPolicyReconciler) checkGatewayUncontested(ctx context.Context, tenantNamespace string, gateway maasv1alpha1.TenantGatewayRef, claim *corev1.ConfigMap) error {
	if claim != nil || (gateway.Namespace == r.GatewayNamespace && gateway.Name == r.GatewayName) {
		return nil
	}
	tenants := &maasv1alpha1.AITenantList{}
	if err := r.List(ctx, tenants, client.InNamespace(cmp.Or(r.AITenantNamespace, tenantreconcile.DefaultAITenantNamespace))); err != nil {
		return fmt.Errorf("list AITenants for Gateway %s/%s: %w", gateway.Namespace, gateway.Name, err)
	}
	for _, tenant := range tenants.Items {
		namespace := cmp.Or(tenant.Status.TenantNamespace, tenantreconcile.TenantNamespaceForAITenant(tenant.Name, r.TenantNamespace))
		if tenant.Status.GatewayRef == gateway && namespace != tenantNamespace {
			return fmt.Errorf("waiting for a claim on Gateway %s/%s: %w", gateway.Namespace, gateway.Name, errGatewayContested)
		}
	}
	return nil
}

// waitUnconfirmed ends a pass that cannot judge the gateway policy yet.
func (r *MaaSAuthPolicyReconciler) waitUnconfirmed(ctx context.Context, policy *maasv1alpha1.MaaSAuthPolicy, message string, snapshot *maasv1alpha1.MaaSAuthPolicyStatus) (ctrl.Result, error) {
	access := enforcement{Status: metav1.ConditionUnknown, Reason: maasv1alpha1.ReasonEnforcementUnconfirmed, Message: message}
	result, err := r.writeStatus(ctx, policy, maasv1alpha1.PhasePending, message, snapshot, access, nil)
	if err != nil {
		return ctrl.Result{}, err
	}
	return pollBy(result, pendingPollInterval), nil
}

func (r *MaaSAuthPolicyReconciler) waitForGatewayClaim(ctx context.Context, policy *maasv1alpha1.MaaSAuthPolicy,
	snapshot *maasv1alpha1.MaaSAuthPolicyStatus, gateway maasv1alpha1.TenantGatewayRef, other bool, claimErr error,
) (ctrl.Result, error) {
	access, err := r.gatewayAccessForClaim(ctx, gateway, nil, other, claimErr)
	return r.writeStatus(ctx, policy, maasv1alpha1.PhasePending, access.Message, snapshot, access, err)
}

// checkConflicts detects conflicting (non-MaaS) AuthPolicies on MaaS-managed HTTPRoutes.
// It returns false when the check failed and has to run again.
func (r *MaaSAuthPolicyReconciler) checkConflicts(ctx context.Context, log logr.Logger, policy *maasv1alpha1.MaaSAuthPolicy) bool {
	prevConflict := apimeta.FindStatusCondition(policy.Status.Conditions, ConditionConflictingAuthPolicy)
	conflicts, detectErr := r.detectConflictingAuthPolicies(ctx, log, policy)
	if detectErr != nil {
		apimeta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               ConditionConflictingAuthPolicy,
			Status:             metav1.ConditionUnknown,
			Reason:             "ConflictCheckFailed",
			Message:            detectErr.Error(),
			ObservedGeneration: policy.GetGeneration(),
		})
	} else {
		setConflictingAuthPolicyCondition(policy, conflicts)
	}
	currConflict := apimeta.FindStatusCondition(policy.Status.Conditions, ConditionConflictingAuthPolicy)
	shouldEmitConflictEvent := currConflict != nil &&
		currConflict.Status == metav1.ConditionTrue &&
		(prevConflict == nil ||
			prevConflict.Status != currConflict.Status ||
			prevConflict.Message != currConflict.Message)
	if shouldEmitConflictEvent && r.Recorder != nil {
		var names []string
		for _, c := range conflicts {
			names = append(names, c.String())
		}
		r.Recorder.Eventf(policy, nil, "Warning", "ConflictingAuthPolicy", "DetectConflictingAuthPolicies",
			"Detected %d non-MaaS AuthPolic%s on MaaS auth surfaces: %s",
			len(conflicts), pluralY(len(conflicts)), strings.Join(names, "; "))
	}
	shouldEmitResolvedEvent := currConflict != nil &&
		currConflict.Status == metav1.ConditionFalse &&
		prevConflict != nil &&
		prevConflict.Status == metav1.ConditionTrue
	if shouldEmitResolvedEvent && r.Recorder != nil {
		r.Recorder.Eventf(policy, nil, "Normal", "ConflictingAuthPolicyResolved", "DetectConflictingAuthPolicies",
			"All conflicting AuthPolicies on MaaS auth surfaces have been resolved")
	}
	return detectErr == nil
}

// findMissingModelRefs returns a list of model refs that don't exist or couldn't be fetched.
// Treats both NotFound and transient errors as "missing" to fail-safe (avoid falsely reporting Active).
func (r *MaaSAuthPolicyReconciler) findMissingModelRefs(ctx context.Context, policy *maasv1alpha1.MaaSAuthPolicy) []maasv1alpha1.ModelRef {
	log := logr.FromContextOrDiscard(ctx)
	var missing []maasv1alpha1.ModelRef
	for _, ref := range policy.Spec.ModelRefs {
		model := &maasv1alpha1.MaaSModelRef{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, model); err != nil {
			// Treat both NotFound and transient errors as missing to fail-safe
			if !apierrors.IsNotFound(err) {
				log.Error(err, "transient error fetching MaaSModelRef, treating as missing", "model", ref.Namespace+"/"+ref.Name)
			}
			missing = append(missing, ref)
		}
	}
	return missing
}

// deriveAuthPolicyPhase determines the MaaSAuthPolicy phase based on model and AuthPolicy health.
func (r *MaaSAuthPolicyReconciler) deriveAuthPolicyPhase(policy *maasv1alpha1.MaaSAuthPolicy, missingModels []maasv1alpha1.ModelRef) (phase maasv1alpha1.Phase, message string) {
	totalModels := len(policy.Spec.ModelRefs)
	missingCount := len(missingModels)
	validModels := totalModels - missingCount

	// All models missing -> Failed
	if validModels == 0 {
		return maasv1alpha1.PhaseFailed, fmt.Sprintf("all %d model references are invalid or missing", totalModels)
	}

	// Check AuthPolicy health for valid models
	var healthyPolicies, unhealthyPolicies int
	for _, ap := range policy.Status.AuthPolicies {
		if ap.Ready {
			healthyPolicies++
		} else {
			unhealthyPolicies++
		}
	}

	// Some models missing -> Degraded
	if missingCount > 0 {
		return maasv1alpha1.PhaseDegraded, fmt.Sprintf("%d of %d model references are missing", missingCount, totalModels)
	}

	// All models valid but some group AuthPolicies unhealthy -> Degraded
	if unhealthyPolicies > 0 {
		return maasv1alpha1.PhaseDegraded, fmt.Sprintf("%d of %d group AuthPolicies not accepted/enforced", unhealthyPolicies, len(policy.Status.AuthPolicies))
	}

	// healthyPolicies == 0 is acceptable: models without subjects are protected solely by the
	// singleton gateway-level AuthPolicy, so no per-model group policy is needed.

	return maasv1alpha1.PhaseActive, "successfully reconciled"
}

type authPolicyRef struct {
	Name           string
	Namespace      string
	Model          string
	ModelNamespace string
}

// clientIdentityHeaders are set by Authorino after authentication, so a client copy is
// never legitimate. Names are lowercase: Envoy normalizes header names before Authorino
// evaluates CEL.
var clientIdentityHeaders = []string{
	"x-maas-username",
	"x-maas-group",
	"x-maas-exact-groups",
	"x-maas-keyname",
	"x-maas-display-name",
	"x-maas-issuer",
	"x-maas-subscription-rate-limit-id",
	"x-maas-organization-id",
	"x-maas-cost-center",
	"x-maas-identity",
	"x-maas-admin-scope",
}

// clientIdentityHeadersDenyPredicate is true when the request carries none of
// clientIdentityHeaders, no x-aigateway-guardrail-* header and no x-grid-* header other than
// the configured subscriptionHeaders. It is a single predicate because Authorino re-parses
// the authorization JSON for every CEL pattern it evaluates.
func clientIdentityHeadersDenyPredicate(subscriptionHeaders []string) string {
	gridHeader := `!name.startsWith("` + subscriptionHeaderPrefix + `")`
	if len(subscriptionHeaders) > 0 {
		gridHeader = `(` + gridHeader + ` || name in ` + celStringList(subscriptionHeaders) + `)`
	}
	return `request.headers.all(name, !(name in ` + celStringList(clientIdentityHeaders) + `) && ` +
		`!name.startsWith("x-aigateway-guardrail-") && ` + gridHeader + `)`
}

// celStringList renders names as a CEL list literal. The names are HTTP header tokens, which
// JSON quotes the same way CEL does.
func celStringList(names []string) string {
	encoded, err := json.Marshal(names)
	if err != nil {
		panic(fmt.Sprintf("marshal header names: %v", err))
	}
	return string(encoded)
}

// subscriptionInfoStringHeader injects a non-empty field from the resolved
// MaaSSubscription (Authorino subscription-info metadata) as an X-MaaS-* header.
func subscriptionInfoStringHeader(jsonField string) map[string]any {
	return map[string]any{
		"when": nonEmptyWhen("auth.metadata.subscription-info." + jsonField),
		"plain": map[string]any{
			"expression": fmt.Sprintf(`auth.metadata["subscription-info"].%s`, jsonField),
		},
		"metrics":  false,
		"priority": int64(0),
	}
}

// buildGatewayAuthPolicySpec returns the Authorino AuthPolicy spec for a singleton
// Gateway-level policy. Model identity is resolved dynamically via CEL on every request.
// Guardrail response headers are the tenant catalog's selectable checks.
func (r *MaaSAuthPolicyReconciler) buildGatewayAuthPolicySpec(oidc *oidcConfig, xAPIKeyEnabled bool, tenantID, tenantName, gatewayNamespace, gatewayName string, guardrailHeaders []guardrailHeader) map[string]any {
	return r.buildGatewayAuthPolicySpecForIdentity(
		oidc, xAPIKeyEnabled, tenantID, tenantName, gatewayNamespace, gatewayName, guardrailHeaders,
		r.identityValidationEnabled(), subscriptionIdentityMode(r.SubscriptionIdentityMode) == subscriptionIdentityModeStrict,
	)
}

func (r *MaaSAuthPolicyReconciler) buildGatewayAuthPolicySpecForIdentity(
	oidc *oidcConfig,
	xAPIKeyEnabled bool,
	tenantID, tenantName, gatewayNamespace, gatewayName string,
	guardrailHeaders []guardrailHeader,
	identityValidation bool,
	emitSubscriptionIdentityCallback bool,
) map[string]any {
	// Construct tenant-specific maas-api service name using TenantIdentifier
	// Default tenant (tenantID="") uses "maas-api", others use "maas-api-{tenantID}"
	maasAPIServiceName := "maas-api"
	if tenantID != "" {
		maasAPIServiceName = fmt.Sprintf("maas-api-%s", tenantID)
	}

	apiKeyValidationURL := fmt.Sprintf("https://%s.%s.svc.cluster.local:8443/internal/v1/api-keys/validate", maasAPIServiceName, r.InfraNamespace)
	subscriptionSelectorURL := fmt.Sprintf("https://%s.%s.svc.cluster.local:8443/internal/v1/subscriptions/select", maasAPIServiceName, r.InfraNamespace)

	tokenUsername := oidc.tokenUsername()

	subscriptionIdentityField := ""
	if emitSubscriptionIdentityCallback {
		subscriptionIdentityField = `  "requestedSubscriptionIdentityId": ` + celSubscriptionIdentity + `,
`
	}

	// subscription-info body: same fields as per-model, but requestedModel uses dynamic CEL.
	// Keep the rest of this schema unchanged for older maas-api callbacks, which
	// reject unknown fields. The identity field is introduced only after the
	// target API rollout advertises the contract.
	subscriptionInfoBody := fmt.Sprintf(`{
  "groups": %s,
  "username": %s,
  "requestedSubscription": `+celSubscription+`,
%s  "requestedModel": %s
}`, celGroups, celUsername(tokenUsername), subscriptionIdentityField, celModelIdentity)

	celIsAPIKey, celIsNotAPIKey, _ := apiKeyCELPredicates(xAPIKeyEnabled)

	authenticationRules := map[string]any{
		"api-keys": map[string]any{
			"plain": map[string]any{
				"selector": "request.headers.authorization",
			},
			"when": []any{
				map[string]any{
					"selector": "request.headers.authorization",
					"operator": "matches",
					"value":    "^Bearer sk-oai-.*",
				},
			},
			"metrics":  false,
			"priority": int64(0),
		},
		// openshift-identities has no `when` guard — it always applies when
		// higher-priority methods fail.  For Bearer sk-oai- requests, api-keys
		// (priority 0) succeeds first (OR semantics) so openshift-identities is
		// never reached.  For x-api-key requests, api-keys-x-api-key (priority 1)
		// succeeds first.  For OC/OIDC tokens, this is the only matching method.
		// Avoiding a CEL predicate here is intentional: in Authorino's proto-map
		// CEL context, accessing request.headers.authorization when the header is
		// absent throws an error that silently skips the method.
		"openshift-identities": map[string]any{
			"kubernetesTokenReview": map[string]any{
				"audiences": []any{r.ClusterAudience},
			},
			"metrics":  false,
			"priority": int64(2),
		},
	}

	if xAPIKeyEnabled {
		authenticationRules["api-keys-x-api-key"] = map[string]any{
			"plain": map[string]any{
				// Use CEL expression (not deprecated selector): Authorino's plain selector
				// engine cannot retrieve hyphenated headers via bracket notation and
				// returns null even when x-api-key is present. Expression works; the
				// structured when clause below ensures this method only runs for sk-oai keys.
				"expression": `request.headers["x-api-key"]`,
			},
			// Structured `when` (not a CEL predicate) — Authorino's selector engine
			// returns null for absent headers (→ no match → false) rather than
			// throwing an error as CEL bracket access does.
			"when": []any{
				map[string]any{
					"selector": "request.headers.x-api-key",
					"operator": "matches",
					"value":    "^sk-oai-.*",
				},
			},
			"metrics":  false,
			"priority": int64(1),
		}
	}

	if oidc != nil {
		authenticationRules["oidc-identities"] = map[string]any{
			"jwt": map[string]any{
				"issuerUrl": oidc.IssuerURL,
				"ttl":       int64(oidc.TTL),
			},
			"when": []any{
				// The JWT match reads the Authorization header unguarded, and so does
				// celIsNotAPIKey when x-api-key is off. Authorino skips the method on an
				// error as on false, so the guard only removes the error.
				map[string]any{
					"predicate": `"authorization" in request.headers && ` + celIsNotAPIKey + ` && ` + authpolicy.ExternalJWTShape,
				},
			},
			"metrics":  false,
			"priority": int64(1),
		}
	}
	requireGroupMembershipRego := `allow {
  object.get(input.auth.metadata["subscription-info"], "accessAllowed", false) == true
}`

	authorizationRules := map[string]any{
		// API keys are inference credentials, not management credentials. Block the
		// MaaS API key-management surface at the gateway before proxying the request.
		"deny-api-key-management": map[string]any{
			"when": []any{
				map[string]any{
					// Parenthesize celIsAPIKey: it contains || when x-api-key is enabled; without
					// parens CEL binds && tighter than || and Bearer API keys match every path.
					"predicate": `(` + celIsAPIKey + `) && (request.path == "/maas-api/v1/api-keys" || request.path.startsWith("/maas-api/v1/api-keys/"))`,
				},
			},
			"metrics":  false,
			"priority": int64(0),
			"patternMatching": map[string]any{
				"patterns": []any{
					map[string]any{"predicate": "false"},
				},
			},
		},
		// Reject client-supplied identity headers; Authorino injects these after auth.
		// applySubscriptionHeaders replaces the pattern once the allowed x-grid-* names are known.
		"deny-client-identity-headers": map[string]any{
			"metrics":  false,
			"priority": int64(0),
			"patternMatching": map[string]any{
				"patterns": []any{
					map[string]any{"predicate": clientIdentityHeadersDenyPredicate(nil)},
				},
			},
		},
		// A token identity is an object and an API key identity is a string, so a key whose
		// validation call failed matches neither allow.
		"auth-valid": map[string]any{
			"metrics":  false,
			"priority": int64(0),
			"opa": map[string]any{
				"rego": `allow {
  object.get(input.auth.metadata, "apiKeyValidation", {})
  input.auth.metadata.apiKeyValidation.valid == true
  unexpired
}
allow {
  not input.auth.metadata.apiKeyValidation
  is_object(input.auth.identity)
}
unexpired {
  not input.auth.metadata.apiKeyValidation.expiresAt
}
unexpired {
  time.now_ns() < time.parse_rfc3339_ns(input.auth.metadata.apiKeyValidation.expiresAt)
}`,
			},
		},
		"subscription-valid": map[string]any{
			"when": []any{
				map[string]any{
					"predicate": celModelIdentityAvailable,
				},
			},
			"metrics":  false,
			"priority": int64(0),
			"opa": map[string]any{
				"rego": `allow {
	object.get(input.auth.metadata["subscription-info"], "name", "") != ""
	object.get(input.auth.metadata["subscription-info"], "error", "") == ""
	phase := object.get(input.auth.metadata["subscription-info"], "phase", "")
	any([phase == "Active", phase == "Degraded"])
	object.get(input.auth.metadata["subscription-info"], "deletionTimestamp", "") == ""
}`,
			},
		},
		"require-group-membership": map[string]any{
			"when": []any{
				map[string]any{
					"predicate": celModelIdentityAvailable,
				},
			},
			"metrics":  false,
			"priority": int64(0),
			"opa": map[string]any{
				"rego": requireGroupMembershipRego,
			},
		},
		// Not cached: the header is not part of any cache key.
		"body-routed-model-matches": map[string]any{
			"when": []any{
				map[string]any{
					"predicate": celPathRoutedBodyModel,
				},
			},
			"metrics":  false,
			"priority": int64(0),
			"patternMatching": map[string]any{
				"patterns": []any{
					map[string]any{"predicate": celBodyRoutedModelMatches},
				},
			},
		},
	}
	// A non-nil catalog is validated even when it has no checks. An empty
	// catalog permits only an empty selectedGuardrailChecks map. Nil is used by
	// the base default-deny policy, which does not consume subscription selection.
	if guardrailHeaders != nil {
		authorizationRules["guardrail-checks-known"] = map[string]any{
			"when": []any{
				map[string]any{"predicate": celModelIdentityAvailable},
			},
			"metrics":  false,
			"priority": int64(0),
			"opa": map[string]any{
				"rego": selectedGuardrailChecksRego(guardrailHeaders),
			},
		}
	}
	if oidc != nil {
		authorizationRules["oidc-groups-safe"] = map[string]any{
			"when": []any{
				map[string]any{
					"predicate": celIsNotAPIKey + ` && has(auth.identity.iss) && ` +
						`("org_id" in auth.identity || (` + celOIDCHasGroups + ` && size(auth.identity.groups) > 0))`,
				},
			},
			"metrics":  false,
			"priority": int64(0),
			"opa": map[string]any{
				"rego": `unsafe_group["invalid_type"] {
	g := input.auth.identity.groups[_]
	not is_string(g)
}

unsafe_group[g] {
	org_id := input.auth.identity.org_id
	is_string(org_id)
	g := input.auth.identity.groups[_]
	is_string(g)
	g == ""
}

unsafe_group[g] {
	org_id := input.auth.identity.org_id
	is_string(org_id)
	g := input.auth.identity.groups[_]
	is_string(g)
	encoded := base64.encode(g)
	count(encoded) > 344
}

unsafe_group[g] {
	org_id := input.auth.identity.org_id
	is_string(org_id)
	g := input.auth.identity.groups[_]
	is_string(g)
	encoded := base64.encode(g)
	count(encoded) == 344
	not regex.match("==$", encoded)
}

unsafe_group[g] {
	org_id := input.auth.identity.org_id
	is_string(org_id)
	g := input.auth.identity.groups[_]
	is_string(g)
	not regex.match("` + safeGroupNamePattern + `", g)
}

unsafe_group[g] {
	org_id := input.auth.identity.org_id
	is_string(org_id)
	g := input.auth.identity.groups[_]
	is_string(g)
	regex.match("` + celOrganizationQualifiedGroup + `", g)
}

unsafe_group[g] {
	g := input.auth.identity.groups[_]
	is_string(g)
	not input.auth.identity.org_id
	not regex.match("` + safeGroupNamePattern + `", g)
}

unsafe_group[g] {
	g := input.auth.identity.groups[_]
	is_string(g)
	not input.auth.identity.org_id
	regex.match("` + celOrganizationQualifiedGroup + `", g)
}

invalid_org_id {
	org_id := input.auth.identity.org_id
	not is_string(org_id)
}

invalid_org_id {
	org_id := input.auth.identity.org_id
	is_string(org_id)
	not regex.match("` + celCanonicalOrganizationIDPattern + `", org_id)
}

invalid_group_list {
	object.keys(input.auth.identity)[_] == "groups"
	not is_null(input.auth.identity.groups)
	not is_array(input.auth.identity.groups)
}

invalid_group_list {
	groups := input.auth.identity.groups
	is_array(groups)
	count(groups) > 128
}

duplicate_group {
	org_id := input.auth.identity.org_id
	is_string(org_id)
	groups := input.auth.identity.groups
	is_array(groups)
	count(groups) <= 128
	count({g | g := groups[_]}) != count(groups)
}

allow {
	count(unsafe_group) == 0
	not invalid_org_id
	not invalid_group_list
	not duplicate_group
}`,
			},
		}
		// oidc-client-bound enforces the external-JWT issuer and OAuth client.
		// TokenReview identities have a user object rather than a top-level iss
		// claim and therefore remain on their existing authorization path.
		authorizationRules["oidc-client-bound"] = map[string]any{
			"when":     authpolicy.OIDCTokenBoundWhen(celIsNotAPIKey),
			"metrics":  false,
			"priority": int64(1),
			"patternMatching": map[string]any{
				"patterns": authpolicy.OIDCTokenBoundPatterns(
					oidc.IssuerURL,
					oidc.ClientID,
					oidc.Audience,
					oidc.AccessTokenPurposeClaim,
					oidc.AccessTokenPurpose,
				),
			},
		}
	}

	defaultsRules := map[string]any{
		"metadata": map[string]any{
			"apiKeyValidation": r.withMetadataCache(map[string]any{
				// Use auth.identity (set by the winning auth method) rather than a
				// header-based CEL expression.  In Authorino's proto-map CEL context,
				// accessing an absent header via bracket notation throws an error that
				// silently suppresses the metadata call.
				// api-keys sets identity = "Bearer sk-oai-…", api-keys-x-api-key sets
				// identity = "sk-oai-…" — both start with "sk-oai-" after stripping.
				// Token identities are objects, which the selector reads as JSON text
				// starting with "{", so they never match.
				"when": []any{
					map[string]any{
						"selector": "auth.identity",
						"operator": "matches",
						"value":    "^(Bearer )?sk-oai-.*",
					},
				},
				"http": map[string]any{
					"url":         apiKeyValidationURL,
					"contentType": "application/json",
					"method":      "POST",
					"body": map[string]any{
						"expression": `{"key": auth.identity.replace("Bearer ", "")}`,
					},
					"headers": map[string]any{
						"X-Request-ID": map[string]any{
							"expression": celRequestID,
						},
					},
				},
				"metrics":  false,
				"priority": int64(0),
			}, `auth.identity.replace("Bearer ", "")`, identityValidation),
			"subscription-info": r.withMetadataCache(map[string]any{
				// Rejected API keys carry no groups or username, so selection is skipped
				// for them rather than left to a failing request body.
				"when": []any{
					map[string]any{
						"predicate": celModelIdentityAvailable + ` && (!(` + celAPIKeyIdentity + `) || ` + celAPIKeyValid + `)`,
					},
				},
				"http": map[string]any{
					"url":         subscriptionSelectorURL,
					"contentType": "application/json",
					"method":      "POST",
					"body": map[string]any{
						"expression": subscriptionInfoBody,
					},
					"headers": map[string]any{
						"X-Request-ID": map[string]any{
							"expression": celRequestID,
						},
					},
				},
				"metrics":  false,
				"priority": int64(1),
			}, subscriptionGatewayCacheKeyExpression(tokenUsername), identityValidation),
		},
		"authentication": authenticationRules,
		"authorization":  authorizationRules,
		"response": map[string]any{
			"success": map[string]any{
				"headers": map[string]any{
					"X-MaaS-Username": map[string]any{
						"when": apiKeyWhen(xAPIKeyEnabled),
						"plain": map[string]any{
							"selector": "auth.metadata.apiKeyValidation.username",
						},
						"metrics":  false,
						"priority": int64(0),
					},
					"X-MaaS-Username-Token": map[string]any{
						"when": []any{
							map[string]any{
								"predicate": celIsNotAPIKey,
							},
						},
						"plain": map[string]any{
							"expression": tokenUsername,
						},
						"key":      "X-MaaS-Username",
						"metrics":  false,
						"priority": keyOwnerPriority,
					},
					"X-MaaS-Display-Name": keyCreationHeader(celIsNotAPIKey, celDisplayName),
					"X-MaaS-Group": map[string]any{
						"when": apiKeyWhen(xAPIKeyEnabled),
						"plain": map[string]any{
							"expression": celAPIKeyGroupsHeaderJSON,
						},
						"metrics":  false,
						"priority": int64(0),
					},
					"X-MaaS-Group-Token": map[string]any{
						"when": []any{
							map[string]any{
								"predicate": celIsNotAPIKey + ` && !("org_id" in auth.identity)`,
							},
						},
						"plain": map[string]any{
							"expression": celTokenGroupsHeaderJSON,
						},
						"key":      "X-MaaS-Group",
						"metrics":  false,
						"priority": int64(1),
					},
					// Inject only for API keys with a subscription. Token requests keep the
					// client header, which subscription-info uses to select a subscription.
					// Re-injecting that header produces duplicate values in usage logs.
					"X-MaaS-Subscription": map[string]any{
						"when": nonEmptyWhen("auth.metadata.apiKeyValidation.subscription"),
						"plain": map[string]any{
							"expression": celSubscription,
						},
						"metrics":  false,
						"priority": int64(0),
					},
					// Short rate-limit identity for TokenRateLimitPolicy (does not replace
					// X-MaaS-Subscription). Populated from maas-api subscription select.
					"X-MaaS-Subscription-Rate-Limit-Id": map[string]any{
						"when": nonEmptyWhen("auth.metadata.subscription-info.rateLimitId"),
						"plain": map[string]any{
							"expression": `auth.metadata["subscription-info"].rateLimitId`,
						},
						"metrics":  false,
						"priority": int64(0),
					},
					"X-MaaS-KeyName": map[string]any{
						"when": apiKeyWhen(xAPIKeyEnabled),
						"plain": map[string]any{
							"expression": `auth.metadata.apiKeyValidation.keyName`,
						},
						"key":      "x-maas-keyname",
						"metrics":  false,
						"priority": int64(0),
					},
					// llm-d flow-control headers, canonical and legacy, from the subscription selected
					// by maas-api. They are always set, empty when unknown, so client-supplied values
					// never reach the scheduler. Keys are lowercase so they replace every client copy.
					// Fairness and class use explicit unattributed/critical fallbacks for allowlisted
					// routes that intentionally do not resolve a subscription.
					"x-llm-d-inference-objective":     subscriptionInfoHeader("objective"),
					"x-gateway-inference-objective":   subscriptionInfoHeader("objective"),
					"x-llm-d-inference-fairness-id":   subscriptionInfoHeaderWithFallback("fairnessId", "unattributed"),
					"x-gateway-inference-fairness-id": subscriptionInfoHeaderWithFallback("fairnessId", "unattributed"),
					"x-llm-d-inference-priority-class": map[string]any{
						"plain": map[string]any{
							"expression": subscriptionInfoPriorityClassExpr(),
						},
						"metrics":  false,
						"priority": int64(0),
					},
					"x-maas-identity-resolution-outcome": map[string]any{
						"plain": map[string]any{
							"expression": subscriptionInfoIdentityResolutionOutcomeExpr(),
						},
						"metrics":  false,
						"priority": int64(0),
					},
					// Repeated X-Request-ID headers are normalized to the first safe value so
					// maas-api, usage logs, and the EPP use one correlation key.
					"x-request-id": map[string]any{
						"when": []any{
							map[string]any{
								"predicate": celRequestIDValid,
							},
						},
						"plain": map[string]any{
							"expression": celRequestID,
						},
						"metrics":  false,
						"priority": int64(0),
					},
					// Organization and cost center come from the resolved MaaSSubscription
					// (subscription-info), not the client. Organization is always set, empty
					// when unresolved, so a client-supplied value can never survive as
					// telemetry attribution. The lowercase key replaces every client copy.
					"x-maas-organization-id": subscriptionInfoHeader("organizationId"),
					"X-MaaS-Cost-Center":     subscriptionInfoStringHeader("costCenter"),
					"X-MaaS-Identity":        verifiedIdentityHeader(oidc, celIsNotAPIKey),
				},
				"filters": map[string]any{
					"identity": map[string]any{
						// Same guard as subscription-info. Without it the filter fails on
						// /maas-api requests, and Authorino cancels the other priority-0
						// response configs, dropping X-MaaS-* headers at random.
						"when": []any{
							map[string]any{
								"predicate": celModelIdentityAvailable,
							},
						},
						"json": map[string]any{
							"properties": map[string]any{
								"groups":     map[string]any{"expression": celGroups},
								"groups_str": map[string]any{"expression": fmt.Sprintf(`(%s).join(",")`, celGroups)},
								"userid": map[string]any{
									"expression": celUsername(tokenUsername),
								},
								"keyId": map[string]any{
									"expression": `(has(auth.metadata) && has(auth.metadata.apiKeyValidation)) ? auth.metadata.apiKeyValidation.keyId : ""`,
								},
								"keyName": map[string]any{
									"expression": `(has(auth.metadata) && has(auth.metadata.apiKeyValidation)) ? auth.metadata.apiKeyValidation.keyName : ""`,
								},
								"selected_subscription": map[string]any{
									"expression": subscriptionInfoFieldExpr("name"),
								},
								// Model-scoped subscription key: namespace/name@modelIdentity
								// Prefer resolvedModel from subscription-info (MaaSModelRef
								// namespace/name after BBR alias resolution). Always set for
								// telemetry/debugging. Legacy (pre-upgrade) TRLP limits also
								// match this field when maas-api omits rateLimitId.
								"selected_subscription_key": map[string]any{
									"expression": fmt.Sprintf(
										`(%s && %s) `+
											`? auth.metadata["subscription-info"].namespace + "/" `+
											`+ auth.metadata["subscription-info"].name + "@" + %s : ""`,
										subscriptionInfoHas("namespace"), subscriptionInfoHas("name"), celResolvedModelIdentity,
									),
								},
								// Short hash from maas-api (subscription-info.rateLimitId) for
								// new subscriptions. Empty when rateLimitId is omitted (legacy
								// identity). New TRLP limits match this field; legacy limits
								// match selected_subscription_key instead.
								"selected_subscription_id": map[string]any{
									"expression": subscriptionInfoFieldExpr("rateLimitId"),
								},
								"subscription_info": map[string]any{
									"expression": subscriptionInfoHas("name") + ` ? auth.metadata["subscription-info"] : {}`,
								},
								"fairness_id": map[string]any{
									"expression": subscriptionInfoFieldOrFallbackExpr("fairnessId", "unattributed"),
								},
								"priority_class": map[string]any{
									"expression": subscriptionInfoPriorityClassExpr(),
								},
								"identity_resolution_outcome": map[string]any{
									"expression": subscriptionInfoIdentityResolutionOutcomeExpr(),
								},
								"subscription_error": map[string]any{
									"expression": subscriptionInfoFieldExpr("error"),
								},
								"subscription_error_message": map[string]any{
									"expression": subscriptionInfoFieldExpr("message"),
								},
							},
						},
						"metrics": true, "priority": int64(0),
					},
				},
			},
			"unauthenticated": map[string]any{
				"code": int64(401),
				"message": map[string]any{
					"value": "Authentication required",
				},
				"body": map[string]any{
					"value": `{"error":{"message":"Authentication required","type":"authentication_error","code":401}}`,
				},
				"headers": map[string]any{
					"content-type": map[string]any{
						"value": "application/json",
					},
				},
			},
			"unauthorized": map[string]any{
				"code": int64(403),
				"body": map[string]any{
					// subscription-info is absent for rejected API keys and when maas-api cannot be
					// reached. Authorino sends an empty value for an expression that fails.
					"expression": `'{"error":{"message":"' + (` + subscriptionInfoHas("message") +
						` ? auth.metadata["subscription-info"].message` +
						`.replace('\\', '\\\\').replace('"', '\\"')` +
						`.replace('\n', '\\n').replace('\r', '\\r').replace('\t', '\\t')` +
						` : (` + celBodyRoutedModelMismatch +
						` ? "Access denied: model in the request body does not match model in the request path"` +
						` : "Access denied")) + '","type":"authorization_error","code":403}}'`,
				},
				"headers": map[string]any{
					"x-ext-auth-reason": map[string]any{
						"expression": subscriptionInfoHas("error") + ` ? auth.metadata["subscription-info"].error : ` +
							`(` + celBodyRoutedModelMismatch + ` ? "model_mismatch" : "unauthorized")`,
					},
					"content-type": map[string]any{
						"value": "application/json",
					},
				},
			},
		},
	}

	successHeaders := requiredMap(defaultsRules, "response", "success", "headers")
	if oidc != nil && oidc.UseOIDCSub {
		// maas-api stores the issuer with a new key, and takes user name and issuer
		// together for the owner of a key. That is how keys owned by a subject are
		// told from keys owned by a login name.
		issuer := keyCreationHeader(celIsNotAPIKey, `has(auth.identity.iss) ? auth.identity.iss : ""`)
		issuer["priority"] = keyOwnerPriority
		successHeaders["X-MaaS-Issuer"] = issuer
	}
	for _, header := range guardrailHeaders {
		successHeaders[header.Name] = selectedGuardrailHeader(header.ID)
	}

	return map[string]any{
		"targetRef": map[string]any{
			"group": "gateway.networking.k8s.io",
			"kind":  "Gateway",
			"name":  gatewayName,
		},
		// "when" must live inside "defaults" (not at spec level) because Kuadrant treats
		// top-level "when" as implicit defaults, which conflicts with explicit "defaults".
		"defaults": map[string]any{
			// Skip auth for the health readiness probe so unauthenticated GET /maas-api/health
			// returns 200 without triggering Authorino. Previously handled by maas-api-auth-policy;
			// now that the route-level policy is removed this condition lives at the gateway level.
			"when": []any{
				map[string]any{
					"predicate": `request.path != "/maas-api/health" || request.method != "GET"`,
				},
			},
			"rules": defaultsRules,
		},
	}
}

// keyOwnerPriority is the priority group of the user name and of the issuer, which
// together are the owner of an API key. A header that fails makes Authorino drop
// others of its group at random. Nothing else is in this group and the issuer
// cannot fail, so a user name arrives with its issuer, and a request without a user
// name is refused.
const keyOwnerPriority = int64(2)

// keyCreationHeader sends maas-api a value that it stores with a new API key.
// maas-api also needs the issuer to list and revoke the keys of a user, so the
// header goes out with every request for keys. The values say who a person is
// and where they sign in, so they stay off model routes, and an API key cannot
// create keys.
func keyCreationHeader(notAPIKeyPredicate, expression string) map[string]any {
	return map[string]any{
		"when": []any{
			map[string]any{
				"predicate": "(" + managementIdentityRoutePredicate + ") && (" + notAPIKeyPredicate + ")",
			},
		},
		"plain":    map[string]any{"expression": expression},
		"metrics":  false,
		"priority": int64(1),
	}
}

func requiredMap(value map[string]any, fields ...string) map[string]any {
	current := value
	for _, field := range fields {
		next, ok := current[field].(map[string]any)
		if !ok {
			panic(fmt.Sprintf("AuthPolicy template field %q is not a map", field))
		}
		current = next
	}
	return current
}

// subscriptionInfoHeader is a success response header set from a subscription-info field, or
// to an empty value when the field is absent. The expression never fails: subscription-info is
// not fetched for every request, and a failing header drops the others in its priority group.
func subscriptionInfoHeader(field string) map[string]any {
	return map[string]any{
		"plain":    map[string]any{"expression": subscriptionInfoFieldExpr(field)},
		"metrics":  false,
		"priority": int64(0),
	}
}

// subscriptionInfoHeaderWithFallback is subscriptionInfoHeader for contract
// fields that have a defined value even when subscription selection did not
// run (for example, an explicitly allowlisted unmapped route).
func subscriptionInfoHeaderWithFallback(field, fallback string) map[string]any {
	return map[string]any{
		"plain": map[string]any{
			"expression": subscriptionInfoFieldOrFallbackExpr(field, fallback),
		},
		"metrics":  false,
		"priority": int64(0),
	}
}

// selectedGuardrailHeader is set on model requests only. An allowed request that targets a
// model has subscription-info: it runs under celModelIdentityAvailable, and
// guardrail-checks-known, under the same guard and never cached, denies a request without a
// selection. Testing for subscription-info avoids a CEL evaluation per guardrail header.
func selectedGuardrailHeader(checkID string) map[string]any {
	selected := `auth.metadata["subscription-info"].selectedGuardrailChecks`
	return map[string]any{
		"when": nonEmptyWhen("auth.metadata.subscription-info"),
		"plain": map[string]any{
			"expression": fmt.Sprintf(`(%s && %q in %s && %s[%q] == true) ? "true" : "false"`, subscriptionInfoHas("selectedGuardrailChecks"), checkID, selected, selected, checkID),
		},
		"metrics":  false,
		"priority": int64(0),
	}
}

// selectedGuardrailChecksRego rejects selection results with unknown checks.
func selectedGuardrailChecksRego(headers []guardrailHeader) string {
	ids := make([]string, 0, len(headers))
	for _, header := range headers {
		ids = append(ids, header.ID)
	}
	encodedIDs, err := json.Marshal(ids)
	if err != nil {
		panic(fmt.Sprintf("marshal guardrail check IDs: %v", err))
	}
	return fmt.Sprintf(`import future.keywords.every

allow {
  selected := object.get(input.auth.metadata["subscription-info"], "selectedGuardrailChecks", null)
  selected != null
  every id, value in selected {
    id in %s
    value == true
  }
}`+"\n", encodedIDs)
}

// subscriptionInfoFieldExpr is a CEL expression for a subscription-info field, or "" when absent.
func subscriptionInfoFieldExpr(field string) string {
	return fmt.Sprintf(`%s ? auth.metadata["subscription-info"].%s : ""`, subscriptionInfoHas(field), field)
}

func subscriptionInfoFieldOrFallbackExpr(field, fallback string) string {
	return fmt.Sprintf(
		`%s ? auth.metadata["subscription-info"].%s : %q`,
		subscriptionInfoHas(field), field, fallback,
	)
}

// subscriptionInfoPriorityClassExpr keeps mixed-version rollout safe. An old
// maas-api callback can select a subscription but omit priorityClass; emitting
// the critical fallback then would promote a subscription that is explicitly
// sheddable. A selected subscription without the field therefore gets no class
// header, while an absent selection remains the documented unattributed case.
func subscriptionInfoPriorityClassExpr() string {
	return fmt.Sprintf(
		`%s ? auth.metadata["subscription-info"].priorityClass : (%s ? "" : "critical")`,
		subscriptionInfoHas("priorityClass"), subscriptionInfoHas("name"),
	)
}

// subscriptionInfoIdentityResolutionOutcomeExpr preserves rollout compatibility:
// an older maas-api response omits the new field but still proves a selected
// subscription through its name. Only an absent selection is unattributed.
func subscriptionInfoIdentityResolutionOutcomeExpr() string {
	return fmt.Sprintf(
		`%s ? auth.metadata["subscription-info"].identityResolutionOutcome : (%s ? "subscription" : "unattributed")`,
		subscriptionInfoHas("identityResolutionOutcome"), subscriptionInfoHas("name"),
	)
}

// subscriptionInfoHas is a CEL presence check for a subscription-info field. has() guards only
// the last field, so has(auth.metadata["subscription-info"].x) fails with "no such key" whenever
// subscription-info was not fetched. Authorino then drops the expression's value.
func subscriptionInfoHas(field string) string {
	return fmt.Sprintf(`(%s && has(auth.metadata["subscription-info"].%s))`, celSubscriptionInfoPresent, field)
}

func (r *MaaSAuthPolicyReconciler) gatewayAuthPolicyName(gatewayNamespace, gatewayName string) string {
	// Use legacy name for default gateway (backward compatibility), dynamic name for tenant gateways
	authPolicyName := maasGatewayAuthPolicyName
	isTenantGateway := gatewayNamespace != r.GatewayNamespace || gatewayName != r.GatewayName
	if isTenantGateway {
		// This is a tenant-specific gateway, use dynamic naming
		authPolicyName = gatewayName + tenantAuthPolicySuffix
	}
	return authPolicyName
}

// gatewayAuthPolicyReady returns the policy it has read too, nil when there is none.
func (r *MaaSAuthPolicyReconciler) gatewayAuthPolicyReady(ctx context.Context, gatewayNamespace, gatewayName string) (*unstructured.Unstructured, bool, string, error) {
	authPolicy := &unstructured.Unstructured{}
	authPolicy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	key := client.ObjectKey{
		Name:      r.gatewayAuthPolicyName(gatewayNamespace, gatewayName),
		Namespace: gatewayNamespace,
	}
	if err := r.Get(ctx, key, authPolicy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, "AuthPolicy has not been created", nil
		}
		return nil, false, "", fmt.Errorf("get gateway AuthPolicy %s: %w", key, err)
	}
	if !isManaged(authPolicy) {
		return authPolicy, false, "AuthPolicy is opted out of controller management", nil
	}

	observedGeneration, found, err := unstructured.NestedInt64(authPolicy.Object, "status", "observedGeneration")
	if err != nil {
		return nil, false, "", fmt.Errorf("read gateway AuthPolicy %s observed generation: %w", key, err)
	}
	if !found {
		return authPolicy, false, "AuthPolicy status has not reported an observed generation", nil
	}
	if observedGeneration != authPolicy.GetGeneration() {
		return authPolicy, false, fmt.Sprintf(
			"AuthPolicy status observed generation %d, current generation is %d",
			observedGeneration,
			authPolicy.GetGeneration(),
		), nil
	}

	ready, _, message := getAuthPolicyReadyState(authPolicy)
	if message == "" && !ready {
		message = "Accepted and Enforced conditions are not both True"
	}
	return authPolicy, ready, message, nil
}

// cachesRulesNotDesired reports whether a live policy retains a cache block
// that the desired spec no longer emits. This is needed because
// specMatchesDesired intentionally ignores current-only fields.
func cachesRulesNotDesired(desired, current map[string]any) bool {
	for _, section := range []string{"metadata", "authorization"} {
		currentRules, _, _ := unstructured.NestedMap(current, "defaults", "rules", section)
		for name := range currentRules {
			if _, cached, _ := unstructured.NestedFieldNoCopy(currentRules, name, "cache"); !cached {
				continue
			}
			if _, wanted, _ := unstructured.NestedFieldNoCopy(desired, "defaults", "rules", section, name, "cache"); !wanted {
				return true
			}
		}
	}
	return false
}

// specMatchesDesired reports whether the current spec (from the API server)
// contains all fields present in the desired spec with equal values. Fields
// added by the API server or its controllers (e.g. Kuadrant defaults like
// "allValues", "strategy") are ignored — only the fields we explicitly set
// are compared. Both sides are JSON-round-tripped first so Go type
// differences (int64 vs float64) are normalised. Empty collections in
// desired that are absent from current are treated as equivalent (the API
// server and Kuadrant may strip empty maps/slices).
func specMatchesDesired(desired, current map[string]any) bool {
	desiredJSON, err := json.Marshal(desired)
	if err != nil {
		return false
	}
	currentJSON, err := json.Marshal(current)
	if err != nil {
		return false
	}
	var desiredNorm, currentNorm map[string]any
	if err := json.Unmarshal(desiredJSON, &desiredNorm); err != nil {
		return false
	}
	if err := json.Unmarshal(currentJSON, &currentNorm); err != nil {
		return false
	}
	stripExtraFields(currentNorm, desiredNorm)
	stripEmptyDesiredFields(desiredNorm, currentNorm)
	return reflect.DeepEqual(desiredNorm, currentNorm)
}

// basePolicyHasStaleGuardrailFields reports whether a base policy would leave
// controller-owned guardrail fields behind. specMatchesDesired intentionally
// ignores current-only fields so Kuadrant defaults do not cause update loops,
// but that behaviour must not retain a removed guardrail catalog.
func basePolicyHasStaleGuardrailFields(current map[string]any) bool {
	authorization, found, err := unstructured.NestedMap(current, "defaults", "rules", "authorization")
	if err == nil && found {
		if _, exists := authorization["guardrail-checks-known"]; exists {
			return true
		}
	}

	headers, found, err := unstructured.NestedMap(current, "defaults", "rules", "response", "success", "headers")
	if err != nil || !found {
		return false
	}
	for name := range headers {
		if strings.HasPrefix(strings.ToLower(name), "x-aigateway-guardrail-") {
			return true
		}
	}
	return false
}

// stripExtraFields recursively removes keys from current that do not exist
// in desired, so that server-added defaults do not cause false mismatches.
func stripExtraFields(current, desired map[string]any) {
	for k, cv := range current {
		dv, exists := desired[k]
		if !exists {
			delete(current, k)
			continue
		}
		if dMap, ok := dv.(map[string]any); ok {
			if cMap, ok := cv.(map[string]any); ok {
				stripExtraFields(cMap, dMap)
			}
		}
		if dSlice, ok := dv.([]any); ok {
			if cSlice, ok := cv.([]any); ok {
				stripExtraFieldsSlice(cSlice, dSlice)
			}
		}
	}
}

func stripExtraFieldsSlice(current, desired []any) {
	for i := 0; i < len(current) && i < len(desired); i++ {
		if dMap, ok := desired[i].(map[string]any); ok {
			if cMap, ok := current[i].(map[string]any); ok {
				stripExtraFields(cMap, dMap)
			}
		}
		if dSlice, ok := desired[i].([]any); ok {
			if cSlice, ok := current[i].([]any); ok {
				stripExtraFieldsSlice(cSlice, dSlice)
			}
		}
	}
}

// stripEmptyDesiredFields removes keys from desired whose value is an empty
// map or empty slice when the same key does not exist in current. The API
// server and Kuadrant may omit empty collections entirely; treating them as
// equivalent to absent prevents unnecessary Update() calls.
func stripEmptyDesiredFields(desired, current map[string]any) {
	for k, dv := range desired {
		if dMap, ok := dv.(map[string]any); ok {
			cMap, _ := current[k].(map[string]any)
			stripEmptyDesiredFields(dMap, cMap)
		}
		if _, exists := current[k]; !exists && isEmptyCollection(dv) {
			delete(desired, k)
		}
	}
}

func isEmptyCollection(v any) bool {
	switch val := v.(type) {
	case map[string]any:
		return len(val) == 0
	case []any:
		return len(val) == 0
	default:
		return false
	}
}

var errGatewayClaimedByOther = errors.New("another tenant has claimed the Gateway")

var errGatewayContested = errors.New("another tenant requests it too")

// reconcileGatewayAuthPolicy creates or updates the singleton Gateway-level AuthPolicy in
// the gateway namespace. All MaaSAuthPolicy reconciliations converge on this one resource.
// It writes nothing and returns true when another tenant has claimed the Gateway.
func (r *MaaSAuthPolicyReconciler) reconcileGatewayAuthPolicy(
	ctx context.Context, log logr.Logger,
	oidc *oidcConfig, xAPIKeyEnabled bool, tenantNamespace, tenantID, gatewayNamespace, gatewayName string,
) (claimedByOther bool, err error) {
	headers, err := r.guardrailHeaders(ctx, tenantNamespace)
	if err != nil {
		return false, err
	}
	return r.reconcileGatewayAuthPolicyWithHeaders(
		ctx, log, oidc, xAPIKeyEnabled, tenantNamespace, tenantID, gatewayNamespace, gatewayName, headers,
	)
}

// reconcileGatewayAuthPolicyWithHeaders creates or updates the singleton Gateway-level
// AuthPolicy using an already resolved guardrail catalog. Callers that establish the base
// default-deny policy pass no headers and do not depend on guardrail resolution.
func (r *MaaSAuthPolicyReconciler) reconcileGatewayAuthPolicyWithHeaders(
	ctx context.Context, log logr.Logger,
	oidc *oidcConfig, xAPIKeyEnabled bool,
	tenantNamespace, tenantID, gatewayNamespace, gatewayName string, guardrailHeaders []guardrailHeader,
) (claimedByOther bool, err error) {
	log.Info("reconcileGatewayAuthPolicy entered", "gatewayNamespace", gatewayNamespace, "gatewayName", gatewayName, "tenantID", tenantID, "xAPIKeyEnabled", xAPIKeyEnabled)

	// tenantID is the resource-naming identifier; subscriptions live in the tenant namespace.
	tenantName := "models-as-a-service"
	if tenantID != "" {
		tenantName = tenantID
	}
	subscriptionNamespace := tenantNamespace
	if subscriptionNamespace == "" {
		subscriptionNamespace = r.TenantNamespace
	}
	if subscriptionNamespace == "" {
		subscriptionNamespace = "models-as-a-service"
	}

	emitSubscriptionIdentityCallback, err := r.canEmitSubscriptionIdentityCallback(ctx, log, tenantID)
	if err != nil {
		return false, err
	}
	spec := r.buildGatewayAuthPolicySpecForIdentity(
		oidc, xAPIKeyEnabled, tenantID, tenantName, gatewayNamespace, gatewayName, guardrailHeaders,
		r.identityValidationEnabled(), emitSubscriptionIdentityCallback,
	)
	subscriptionHeaders, headerErr := r.subscriptionHeaderNames(ctx, subscriptionNamespace)
	if headerErr != nil {
		return false, headerErr
	}
	if applyErr := applySubscriptionHeaders(spec, subscriptionHeaders); applyErr != nil {
		return false, applyErr
	}
	authPolicyName := r.gatewayAuthPolicyName(gatewayNamespace, gatewayName)
	isTenantGateway := gatewayNamespace != r.GatewayNamespace || gatewayName != r.GatewayName

	gwPolicy := &unstructured.Unstructured{}
	gwPolicy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	gwPolicy.SetName(authPolicyName)
	gwPolicy.SetNamespace(gatewayNamespace)
	gwPolicy.SetLabels(map[string]string{
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-gateway-auth",
		"app.kubernetes.io/component":  "gateway-auth",
	})

	// Load the existing AuthPolicy first, before fetching the Gateway.
	// This ordering is important: if a pre-upgrade tenant AuthPolicy exists
	// without OwnerReferences and the Gateway has already been deleted, we
	// must be able to clean up the stale AuthPolicy rather than failing on
	// the Gateway lookup.
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(gwPolicy.GroupVersionKind())
	err = r.Get(ctx, client.ObjectKeyFromObject(gwPolicy), existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("failed to get gateway AuthPolicy: %w", err)
	}
	existingFound := err == nil

	// Read the live claim after the target. Otherwise a former holder can
	// overwrite the new holder's callbacks using its fresh resource version.
	checkClaim := func() (bool, error) {
		ref := maasv1alpha1.TenantGatewayRef{Namespace: gatewayNamespace, Name: gatewayName}
		return r.gatewayClaimedByOther(ctx, tenantNamespace, ref)
	}

	// Fetch the Gateway so we can set an OwnerReference and delete stale managed
	// AuthPolicies when the Gateway no longer exists. Tenant gateways must exist
	// before creating an AuthPolicy; the default gateway may be reconciled before
	// the Gateway CR is created (OwnerReference is added once it appears).
	var gateway *gatewayapiv1.Gateway
	gateway = &gatewayapiv1.Gateway{}
	gwKey := client.ObjectKey{Namespace: gatewayNamespace, Name: gatewayName}
	if gwErr := r.Get(ctx, gwKey, gateway); gwErr != nil {
		if apierrors.IsNotFound(gwErr) {
			if existingFound && isManaged(existing) {
				// Tenant gateways: always clean up orphaned AuthPolicies when the Gateway is gone.
				// Default gateway: only clean up if the AuthPolicy was previously linked to a
				// Gateway via OwnerReference (orphan from a deleted Gateway). During initial
				// install the Gateway CR may not exist yet; in that case we must not delete the
				// AuthPolicy we are about to create or update.
				if isTenantGateway || hasGatewayOwnerReference(existing) {
					if other, err := checkClaim(); other || err != nil {
						return other, err
					}
					uid, version := existing.GetUID(), existing.GetResourceVersion()
					if delErr := r.Delete(ctx, existing, client.Preconditions{UID: &uid, ResourceVersion: &version}); client.IgnoreNotFound(delErr) != nil {
						return false, fmt.Errorf("failed to delete stale gateway AuthPolicy %s/%s: %w", gatewayNamespace, authPolicyName, delErr)
					}
					log.Info("deleted stale gateway AuthPolicy (Gateway no longer exists)", "name", authPolicyName, "namespace", gatewayNamespace)
					existingFound = false
				}
			}
			if isTenantGateway {
				return false, nil
			}
			gateway = nil
		} else {
			return false, fmt.Errorf("failed to get Gateway %s/%s for OwnerReference: %w", gatewayNamespace, gatewayName, gwErr)
		}
	}

	if !existingFound {
		if gateway != nil {
			setGatewayOwnerReference(gateway, gwPolicy)
		}
		if err := unstructured.SetNestedMap(gwPolicy.Object, spec, "spec"); err != nil {
			return false, fmt.Errorf("failed to set gateway AuthPolicy spec: %w", err)
		}
		if other, err := checkClaim(); other || err != nil {
			return other, err
		}
		if err := r.Create(ctx, gwPolicy); err != nil {
			return false, fmt.Errorf("failed to create gateway AuthPolicy: %w", err)
		}
		log.Info("gateway AuthPolicy created", "name", authPolicyName, "namespace", gatewayNamespace)
		return false, nil
	}

	if !isManaged(existing) {
		log.Info("gateway AuthPolicy opted out of management, skipping", "name", authPolicyName)
		return false, nil
	}

	currentSpec, _, _ := unstructured.NestedMap(existing.Object, "spec")
	if specMatchesDesired(spec, currentSpec) && !cachesRulesNotDesired(spec, currentSpec) &&
		(guardrailHeaders != nil || !basePolicyHasStaleGuardrailFields(currentSpec)) &&
		!basePolicyHasStaleSubscriptionHeaderFields(currentSpec, subscriptionHeaders) {
		// specMatchesDesired ignores extra fields. Remove only the obsolete batch
		// filter when the rest matches so Kuadrant's defaults stay intact.
		path := []string{"spec", "defaults", "rules", "response", "success", "filters", "batch-identity"}
		if _, found, _ := unstructured.NestedFieldNoCopy(existing.Object, path...); !found {
			log.Info("gateway AuthPolicy unchanged, skipping update", "name", authPolicyName)
			return false, nil
		}
		unstructured.RemoveNestedField(existing.Object, path...)
	} else if err := unstructured.SetNestedMap(existing.Object, spec, "spec"); err != nil {
		return false, fmt.Errorf("failed to set gateway AuthPolicy spec for update: %w", err)
	}
	// Ensure OwnerReferences are set on existing gateway AuthPolicies when the
	// Gateway exists (handles upgrade from pre-ownerref versions).
	if gateway != nil {
		setGatewayOwnerReference(gateway, existing)
	}
	if other, err := checkClaim(); other || err != nil {
		return other, err
	}
	if err := r.Update(ctx, existing); err != nil {
		return false, fmt.Errorf("failed to update gateway AuthPolicy: %w", err)
	}
	log.Info("gateway AuthPolicy updated", "name", authPolicyName, "namespace", gatewayNamespace)
	return false, nil
}

// During upgrade, remove the legacy model rules only after confirming the
// Gateway policy. The claim protects each delete against concurrent release.
func (r *MaaSAuthPolicyReconciler) reconcileModelAuthPolicies(ctx context.Context, log logr.Logger, policy *maasv1alpha1.MaaSAuthPolicy, claim *corev1.ConfigMap) ([]authPolicyRef, error) {
	var refs []authPolicyRef
	for _, ref := range policy.Spec.ModelRefs {
		httpRouteName, httpRouteNS, err := findHTTPRouteForModel(ctx, r.Client, ref.Namespace, ref.Name)
		if err != nil {
			if errors.Is(err, ErrModelNotFound) {
				log.Info("model not found, cleaning up generated AuthPolicy", "model", ref.Namespace+"/"+ref.Name)
				if delErr := r.deleteModelAuthPolicy(ctx, log, ref.Namespace, ref.Name, claim); delErr != nil {
					return nil, fmt.Errorf("failed to clean up AuthPolicy for missing model %s/%s: %w", ref.Namespace, ref.Name, delErr)
				}
				continue
			}
			if errors.Is(err, ErrHTTPRouteNotFound) {
				log.Info("HTTPRoute not found for model, skipping AuthPolicy creation", "model", ref.Namespace+"/"+ref.Name)
				continue
			}
			return nil, fmt.Errorf("failed to resolve HTTPRoute for model %s/%s: %w", ref.Namespace, ref.Name, err)
		}

		// Gateway-level AuthPolicy is the only enforced policy. Remove any legacy per-model
		// group policy to avoid route-level AuthPolicy composition issues on model HTTPRoutes.
		exists, err := r.modelAuthPolicyExists(ctx, httpRouteNS, ref.Name)
		if err != nil {
			return nil, fmt.Errorf("failed to check legacy group policy for model %s/%s: %w", ref.Namespace, ref.Name, err)
		}
		if exists {
			if err := r.deleteModelAuthPolicy(ctx, log, httpRouteNS, ref.Name, claim); err != nil {
				return nil, fmt.Errorf("failed to delete legacy group policy for model %s/%s: %w", ref.Namespace, ref.Name, err)
			}
			log.Info("deleted legacy per-model AuthPolicy", "model", ref.Namespace+"/"+ref.Name, "route", httpRouteName)
		} else {
			log.V(1).Info("no legacy per-model AuthPolicy found", "model", ref.Namespace+"/"+ref.Name, "route", httpRouteName)
		}
		log.V(1).Info("gateway policy-only mode: skipping per-model AuthPolicy generation", "model", ref.Namespace+"/"+ref.Name, "route", httpRouteName)
		continue
	}
	if err := r.cleanupStaleAuthPolicies(ctx, log, policy, claim); err != nil {
		return nil, err
	}

	return refs, nil
}

func modelAuthPolicyKey(modelNamespace, modelName string) client.ObjectKey {
	return client.ObjectKey{Namespace: modelNamespace, Name: "maas-auth-" + modelName}
}

func (r *MaaSAuthPolicyReconciler) modelAuthPolicyExists(ctx context.Context, modelNamespace, modelName string) (bool, error) {
	authPolicy := &unstructured.Unstructured{}
	authPolicy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})

	err := r.Get(ctx, modelAuthPolicyKey(modelNamespace, modelName), authPolicy)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func listManagedAuthPolicies(ctx context.Context, reader client.Reader) (*unstructured.UnstructuredList, error) {
	allManaged := &unstructured.UnstructuredList{}
	allManaged.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicyList"})
	if err := reader.List(ctx, allManaged, client.MatchingLabels{
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-auth-policy",
	}); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return allManaged, nil
		}
		return nil, fmt.Errorf("failed to list managed AuthPolicies for stale cleanup: %w", err)
	}
	return allManaged, nil
}

// cleanupStaleAuthPolicies deletes aggregated AuthPolicies for models that this
// policy previously contributed to but no longer references in spec.modelRefs.
// Generated AuthPolicies track contributing policies in the
// "maas.opendatahub.io/auth-policies" annotation (namespace-qualified: "ns/name").
func (r *MaaSAuthPolicyReconciler) cleanupStaleAuthPolicies(ctx context.Context, log logr.Logger, policy *maasv1alpha1.MaaSAuthPolicy, claim *corev1.ConfigMap) error {
	currentModels := make(map[string]bool, len(policy.Spec.ModelRefs))
	for _, ref := range policy.Spec.ModelRefs {
		currentModels[ref.Namespace+"/"+ref.Name] = true
	}

	allManaged, err := listManagedAuthPolicies(ctx, r.Client)
	if err != nil {
		return err
	}

	for i := range allManaged.Items {
		ap := &allManaged.Items[i]
		modelName := ap.GetLabels()["maas.opendatahub.io/model"]
		if modelName == "" {
			continue
		}
		modelNamespace := ap.GetLabels()["maas.opendatahub.io/model-namespace"]
		if modelNamespace == "" {
			modelNamespace = ap.GetNamespace()
		}
		modelKey := modelNamespace + "/" + modelName
		if currentModels[modelKey] {
			continue
		}
		if !referencesAuthPolicy(ap, policy) {
			continue
		}
		log.Info("Cleaning up stale AuthPolicy for removed modelRef", "model", modelKey, "authPolicy", ap.GetName())
		if err := r.deleteModelAuthPolicy(ctx, log, modelNamespace, modelName, claim); err != nil {
			return fmt.Errorf("failed to clean up stale AuthPolicy for removed model %s: %w", modelKey, err)
		}
	}
	return nil
}

// deleteModelAuthPolicy deletes the aggregated AuthPolicy for a model in the given namespace.
func (r *MaaSAuthPolicyReconciler) deleteModelAuthPolicy(ctx context.Context, log logr.Logger, modelNamespace, modelName string, claim *corev1.ConfigMap) error {
	// Always delete the aggregated AuthPolicy so remaining MaaSAuthPolicies rebuild it
	// without the subjects from the deleted policy. If we skip deletion, the aggregated
	// AuthPolicy will contain stale subjects from the deleted MaaSAuthPolicy.
	policyList := &unstructured.UnstructuredList{}
	policyList.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicyList"})
	labelSelector := client.MatchingLabels{
		"maas.opendatahub.io/model":    modelName,
		"app.kubernetes.io/managed-by": "maas-controller",
		"app.kubernetes.io/part-of":    "maas-auth-policy",
	}
	if err := r.List(ctx, policyList, client.InNamespace(modelNamespace), labelSelector); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("failed to list AuthPolicies for cleanup: %w", err)
	}
	for i := range policyList.Items {
		p := &policyList.Items[i]
		if !p.GetDeletionTimestamp().IsZero() {
			continue
		}
		if labeledModelNamespace := p.GetLabels()["maas.opendatahub.io/model-namespace"]; labeledModelNamespace != "" && labeledModelNamespace != modelNamespace {
			continue
		}
		if !isManaged(p) {
			log.Info("AuthPolicy opted out, skipping deletion", "name", p.GetName(), "namespace", p.GetNamespace(), "model", modelNamespace+"/"+modelName)
			continue
		}
		log.Info("Deleting AuthPolicy (no remaining parent policies)", "name", p.GetName(), "namespace", p.GetNamespace(), "model", modelNamespace+"/"+modelName)
		if err := r.deleteLegacyPolicy(ctx, p, claim); err != nil {
			return fmt.Errorf("failed to delete AuthPolicy %s/%s: %w", p.GetNamespace(), p.GetName(), err)
		}
	}
	return nil
}

func (r *MaaSAuthPolicyReconciler) handleDeletion(ctx context.Context, log logr.Logger, policy *maasv1alpha1.MaaSAuthPolicy) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(policy, maasAuthPolicyFinalizer) {
		return ctrl.Result{}, nil
	}

	// A forced release can leave a terminating policy behind. Finalize it
	// without touching the successor's rules if the tenant or claim is gone.
	platform, err := r.fetchTenantPlatformContext(ctx, log, policy.Namespace)
	if apierrors.IsNotFound(err) {
		return r.finishUnclaimedDeletion(ctx, policy)
	}
	if errors.Is(err, tenantreconcile.ErrAITenantGatewayNotReady) {
		return r.finishDeletionWithoutClaim(ctx, policy, "Waiting for the tenant's Gateway before removing legacy policies")
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if platform.Source == "default" && r.TenantNamespace != "" && policy.Namespace != r.TenantNamespace {
		return r.finishUnclaimedDeletion(ctx, policy)
	}
	reader := cmp.Or[client.Reader](r.apiReader, r.Client)
	claim, foreign, err := r.readGatewayClaim(ctx, reader, policy.Namespace, platform.GatewayRef)
	if err != nil {
		return ctrl.Result{}, err
	}
	if foreign {
		return r.finishUnclaimedDeletion(ctx, policy)
	}
	if !r.canCleanUpLegacyPolicies(platform, claim) {
		return r.finishDeletionWithoutClaim(ctx, policy, fmt.Sprintf("Waiting for a claim on Gateway %s/%s before removing legacy policies",
			platform.GatewayRef.Namespace, platform.GatewayRef.Name))
	}

	for _, ref := range policy.Spec.ModelRefs {
		log.Info("Deleting model group AuthPolicy so remaining policies can rebuild it", "model", ref.Namespace+"/"+ref.Name)
		if err := r.deleteModelAuthPolicy(ctx, log, ref.Namespace, ref.Name, claim); err != nil {
			if legacyCleanupConflict(err) {
				return ctrl.Result{RequeueAfter: pendingPollInterval}, nil
			}
			log.Error(err, "failed to clean up group AuthPolicy, will retry", "model", ref.Namespace+"/"+ref.Name)
			return ctrl.Result{}, err
		}
	}
	// Also clean up stale group AuthPolicies from modelRefs that were removed
	// before the CR was deleted (edge case: edit + delete before reconcile).
	if err := r.cleanupStaleAuthPolicies(ctx, log, policy, claim); err != nil {
		if legacyCleanupConflict(err) {
			return ctrl.Result{RequeueAfter: pendingPollInterval}, nil
		}
		return ctrl.Result{}, err
	}

	// If this is the last MaaSAuthPolicy, reset the singleton gateway-level AuthPolicy
	// to its default-deny base version.
	// Read them live. When the last two are deleted together, the cache can still show each
	// of them the other one as live, and neither would reset it.
	remaining := &maasv1alpha1.MaaSAuthPolicyList{}
	if err := reader.List(ctx, remaining, client.InNamespace(policy.Namespace)); err != nil {
		log.Error(err, "failed to list remaining MaaSAuthPolicies for gateway cleanup check")
		return ctrl.Result{}, err
	}
	// Count policies not being deleted and not the current one
	liveCount := 0
	for _, p := range remaining.Items {
		if p.Name == policy.Name && p.Namespace == policy.Namespace {
			continue
		}
		if p.GetDeletionTimestamp().IsZero() {
			liveCount++
		}
	}
	if liveCount == 0 {
		tenantID, err := r.fetchTenantIdentifier(ctx, log, policy.Namespace)
		if err != nil {
			return ctrl.Result{}, err
		}
		gatewayNs, gatewayName := platform.GatewayRef.Namespace, platform.GatewayRef.Name

		// Guard: when MaasTenantConfig is already gone (AITenant cascade cleanup),
		// fetchTenantIdentifier returns "" and fetchGatewayInfo falls back to the
		// default gateway. Without this check, the controller misidentifies the
		// deleted non-default tenant as the default tenant and resets the default
		// gateway's maas-gateway-auth to empty model access.
		isDefaultTenantNamespace := r.TenantNamespace == "" || policy.Namespace == r.TenantNamespace
		isDefaultGateway := gatewayNs == r.GatewayNamespace && gatewayName == r.GatewayName
		isNonDefaultTenant := tenantID != ""

		if isNonDefaultTenant && isDefaultGateway {
			log.Info("skipping gateway AuthPolicy reset: non-default tenant using shared default gateway",
				"tenantID", tenantID,
				"tenantNamespace", policy.Namespace,
				"gatewayNamespace", gatewayNs,
				"gatewayName", gatewayName)
		} else if !isDefaultTenantNamespace && !isNonDefaultTenant && isDefaultGateway {
			log.Info("skipping gateway AuthPolicy reset: policy namespace differs from default tenant namespace (MaasTenantConfig likely already deleted)",
				"policyNamespace", policy.Namespace,
				"defaultTenantNamespace", r.TenantNamespace,
				"gatewayNamespace", gatewayNs,
				"gatewayName", gatewayName)
		} else {
			oidc := r.fetchOIDCConfig(ctx, log, policy.Namespace)
			xAPIKeyEnabled := r.discoverXAPIKeyNeeded(ctx, log)
			if _, err := r.reconcileGatewayAuthPolicyWithHeaders(
				ctx, log, oidc, xAPIKeyEnabled, policy.Namespace, tenantID, gatewayNs, gatewayName, nil,
			); err != nil && !nothingToReset(err) {
				log.Error(err, "failed to reset gateway auth to base version")
				return ctrl.Result{}, err
			}
			log.Info("reset maas-gateway-auth to base version",
				"gatewayNamespace", gatewayNs, "gatewayName", gatewayName)
		}
	}

	return r.finishPolicyDeletion(ctx, policy)
}

// nothingToReset is true when the AuthPolicy, its CRD or the Gateway's namespace is gone.
// The gateway policy can still hold old rules when anything else is missing.
func nothingToReset(err error) bool {
	if noKind, ok := errors.AsType[*apimeta.NoKindMatchError](err); ok {
		return noKind.GroupKind == schema.GroupKind{Group: "kuadrant.io", Kind: "AuthPolicy"}
	}
	status, ok := errors.AsType[*apierrors.StatusError](err)
	if !ok || !apierrors.IsNotFound(status) || status.ErrStatus.Details == nil {
		return false
	}
	missing := schema.GroupResource{Group: status.ErrStatus.Details.Group, Resource: status.ErrStatus.Details.Kind}
	return missing == schema.GroupResource{Group: "kuadrant.io", Resource: "authpolicies"} ||
		missing == schema.GroupResource{Resource: "namespaces"}
}

// finishDeletionWithoutClaim keeps the policy while a live tenant still has legacy rules to
// remove for it, and reports what the deletion waits for.
func (r *MaaSAuthPolicyReconciler) finishDeletionWithoutClaim(ctx context.Context, policy *maasv1alpha1.MaaSAuthPolicy, waitMessage string) (ctrl.Result, error) {
	wait, err := waitingForLegacyCleanupClaim(ctx, cmp.Or[client.Reader](r.apiReader, r.Client), policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait {
		return r.waitUnconfirmed(ctx, policy, waitMessage, policy.Status.DeepCopy())
	}
	return r.finishUnclaimedDeletion(ctx, policy)
}

func (r *MaaSAuthPolicyReconciler) finishPolicyDeletion(ctx context.Context, policy *maasv1alpha1.MaaSAuthPolicy) (ctrl.Result, error) {
	controllerutil.RemoveFinalizer(policy, maasAuthPolicyFinalizer)
	return ctrl.Result{}, r.Update(ctx, policy)
}

// ensureGatewayAuthPolicy creates the gateway-level AuthPolicy when missing
// (bootstrap) and reconciles it when present, so platform context learned after
// bootstrap — notably AITenant spec.oidc changes — propagates without requiring
// a MaaSAuthPolicy CR to exist (RHAI-27142). On the shared default gateway it
// also removes legacy gateway-default-auth left over from pre-#912 clusters.
//
// Bootstrap does not depend on guardrail resolution: a cluster whose guardrail
// catalog cannot be resolved yet must still receive the empty default-deny
// policy. Updates go through the full reconcile path (guardrail and
// subscription headers included) so this ensure computes the same desired state
// as MaaSAuthPolicy-driven reconciliations and cannot strip fields they wrote.
// When the policy exists and guardrail resolution fails closed, the error is
// returned so the caller requeues instead of updating with partial inputs.
func (r *MaaSAuthPolicyReconciler) ensureGatewayAuthPolicy(
	ctx context.Context, log logr.Logger,
	oidc *oidcConfig, xAPIKeyEnabled bool, tenantNamespace, tenantID, gatewayNamespace, gatewayName string,
) error {
	// A matching or opted-out policy needs no write, but its holder still
	// matters to the tenant's management endpoints.
	ref := maasv1alpha1.TenantGatewayRef{Namespace: gatewayNamespace, Name: gatewayName}
	claim, other, err := r.readGatewayClaim(ctx, cmp.Or[client.Reader](r.apiReader, r.Client), tenantNamespace, ref)
	if err != nil {
		return err
	}
	if other {
		return errGatewayClaimedByOther
	}
	if err := r.checkGatewayUncontested(ctx, tenantNamespace, ref, claim); err != nil {
		return err
	}
	authPolicyName := r.gatewayAuthPolicyName(gatewayNamespace, gatewayName)
	if gatewayNamespace == r.GatewayNamespace && gatewayName == r.GatewayName {
		r.deleteLegacyGatewayDefaultAuthPolicy(ctx, log)
	}

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	err = r.Get(ctx, client.ObjectKey{Name: authPolicyName, Namespace: gatewayNamespace}, existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check gateway AuthPolicy %s/%s: %w", gatewayNamespace, authPolicyName, err)
	}
	var claimedByOther bool
	if err == nil {
		// Mirror the MaaSAuthPolicy reconcile's upgrade cutover gate: while a
		// legacy route-level policy is still the working auth path, defer
		// rewriting the gateway-wide callbacks until the replacement maas-api
		// Service has a ready endpoint. Returning an error requeues the caller.
		legacyPolicyExists, legacyErr := r.hasLegacyModelAuthPolicy(ctx, tenantNamespace, nil)
		if legacyErr != nil {
			return fmt.Errorf("failed to check for legacy model AuthPolicy: %w", legacyErr)
		}
		if legacyPolicyExists {
			targetReady, readyErr := r.targetMaaSAPIReady(ctx, tenantID)
			if readyErr != nil {
				return fmt.Errorf("failed to check target maas-api readiness: %w", readyErr)
			}
			if !targetReady {
				return fmt.Errorf(
					"deferring gateway AuthPolicy update: legacy model AuthPolicy present and target maas-api Service %s/%s has no ready endpoint",
					r.InfraNamespace, tenantreconcile.MaaSAPIServiceName(tenantID),
				)
			}
		}
		claimedByOther, err = r.reconcileGatewayAuthPolicy(ctx, log, oidc, xAPIKeyEnabled, tenantNamespace, tenantID, gatewayNamespace, gatewayName)
	} else {
		claimedByOther, err = r.reconcileGatewayAuthPolicyWithHeaders(
			ctx, log, oidc, xAPIKeyEnabled, tenantNamespace, tenantID, gatewayNamespace, gatewayName, nil,
		)
	}
	if claimedByOther {
		return errGatewayClaimedByOther
	}
	return err
}

func (r *MaaSAuthPolicyReconciler) deleteLegacyGatewayDefaultAuthPolicy(ctx context.Context, log logr.Logger) {
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
	policy.SetName(legacyGatewayDefaultAuthPolicyName)
	policy.SetNamespace(r.GatewayNamespace)

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(policy.GroupVersionKind())
	if err := r.Get(ctx, client.ObjectKeyFromObject(policy), existing); err != nil {
		if apierrors.IsNotFound(err) {
			return
		}
		log.Error(err, "failed to get legacy gateway-default-auth for cleanup (non-fatal)")
		return
	}
	if !isManaged(existing) {
		return
	}
	if err := r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "failed to delete legacy gateway-default-auth (non-fatal)")
		return
	}
	log.Info("deleted legacy gateway-default-auth (superseded by maas-gateway-auth)",
		"name", legacyGatewayDefaultAuthPolicyName, "namespace", r.GatewayNamespace)
}

// discoverXAPIKeyNeeded lists ExternalModel CRs from inference.opendatahub.io/v1alpha1
// and returns true if any externalProviderRef uses apiFormat "messages" (Anthropic SDK),
// which requires accepting API keys from the x-api-key header. Returns false if the
// CRD is not installed or no "messages" format is found.
func (r *MaaSAuthPolicyReconciler) discoverXAPIKeyNeeded(ctx context.Context, log logr.Logger) bool {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "inference.opendatahub.io",
		Version: "v1alpha1",
		Kind:    "ExternalModelList",
	})
	if err := r.List(ctx, list); err != nil {
		if apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			log.V(1).Info("inference.opendatahub.io ExternalModel CRD not found, skipping x-api-key discovery")
			return false
		}
		log.Error(err, "failed to list inference ExternalModels for x-api-key discovery (non-fatal)")
		return false
	}

	for i := range list.Items {
		refs, found, err := unstructured.NestedSlice(list.Items[i].Object, "spec", "externalProviderRefs")
		if err != nil || !found {
			continue
		}
		for _, ref := range refs {
			refMap, ok := ref.(map[string]any)
			if !ok {
				continue
			}
			if fmt.Sprintf("%v", refMap["apiFormat"]) == "messages" {
				log.V(1).Info("found ExternalModel with apiFormat=messages, enabling x-api-key identity source",
					"externalModel", list.Items[i].GetName(), "namespace", list.Items[i].GetNamespace())
				return true
			}
		}
	}
	return false
}

// apiKeyCELPredicates returns CEL expressions for API key detection, negation, and
// raw key extraction. When xAPIKeyEnabled is true, the expressions also accept
// keys from the x-api-key header (Anthropic SDK format).
func apiKeyCELPredicates(xAPIKeyEnabled bool) (isAPIKey, isNotAPIKey, extractRawKey string) {
	if !xAPIKeyEnabled {
		return `request.headers.authorization.startsWith("Bearer sk-oai-")`,
			`!request.headers.authorization.startsWith("Bearer sk-oai-")`,
			`request.headers.authorization.replace("Bearer ", "")`
	}
	authorizationAPIKey := `("authorization" in request.headers && request.headers["authorization"].startsWith("Bearer sk-oai-"))`
	//nolint:gosec // sk-oai- is the API key prefix, not a credential
	xAPIKey := `("x-api-key" in request.headers && request.headers["x-api-key"].startsWith("sk-oai-"))`
	isAPIKey = authorizationAPIKey + ` || ` + xAPIKey
	isNotAPIKey = `!(` + isAPIKey + `)`
	extractRawKey = `(` +
		authorizationAPIKey + ` ? request.headers["authorization"].replace("Bearer ", "") : ` +
		xAPIKey + ` ? request.headers["x-api-key"] : "")`
	return isAPIKey, isNotAPIKey, extractRawKey
}

// apiKeyWhen is the `when` of rules that apply to API-key requests only. It matches the
// same requests as isAPIKey from apiKeyCELPredicates, but as selector conditions: Authorino
// reads them with gjson instead of re-parsing the authorization JSON for CEL. An absent
// header reads as "" and doesn't match, which skips the rule like the CEL error did.
func apiKeyWhen(xAPIKeyEnabled bool) []any {
	authorization := map[string]any{
		"selector": "request.headers.authorization",
		"operator": "matches",
		"value":    "^Bearer sk-oai-.*",
	}
	if !xAPIKeyEnabled {
		return []any{authorization}
	}
	xAPIKey := map[string]any{
		"selector": "request.headers.x-api-key",
		"operator": "matches",
		"value":    "^sk-oai-.*",
	}
	return []any{map[string]any{"any": []any{authorization, xAPIKey}}}
}

// nonEmptyWhen is the `when` of a rule that needs a non-empty value at selector, a gjson
// path into the authorization JSON. A missing field and JSON null read as "", so no CEL
// evaluation is needed to guard against them.
func nonEmptyWhen(selector string) []any {
	return []any{map[string]any{"selector": selector, "operator": "neq", "value": ""}}
}

func (r *MaaSAuthPolicyReconciler) updateAuthPolicyRefStatus(ctx context.Context, log logr.Logger, policy *maasv1alpha1.MaaSAuthPolicy, refs []authPolicyRef) {
	policy.Status.AuthPolicies = make([]maasv1alpha1.AuthPolicyRefStatus, 0, len(refs))
	for _, ref := range refs {
		ap := &unstructured.Unstructured{}
		ap.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
		ap.SetNamespace(ref.Namespace)
		ap.SetName(ref.Name)

		status := maasv1alpha1.AuthPolicyRefStatus{
			ResourceRefStatus: maasv1alpha1.ResourceRefStatus{
				Name:      ref.Name,
				Namespace: ref.Namespace,
			},
			Model:          ref.Model,
			ModelNamespace: ref.ModelNamespace,
		}

		if err := r.Get(ctx, client.ObjectKeyFromObject(ap), ap); err != nil {
			log.Info("could not get AuthPolicy for status", "name", ref.Name, "namespace", ref.Namespace, "error", err)
			status.Ready = false
			if apierrors.IsNotFound(err) {
				status.Reason = maasv1alpha1.ReasonNotFound
				status.Message = "AuthPolicy not created yet"
			} else {
				status.Reason = maasv1alpha1.ReasonGetFailed
				status.Message = fmt.Sprintf("failed to get AuthPolicy: %v", err)
			}
			policy.Status.AuthPolicies = append(policy.Status.AuthPolicies, status)
			continue
		}

		ready, reason, message := getAuthPolicyReadyState(ap)
		status.Ready = ready
		status.Reason = reason
		status.Message = message
		policy.Status.AuthPolicies = append(policy.Status.AuthPolicies, status)
	}
}

// getAuthPolicyReadyState checks if an AuthPolicy is accepted and enforced.
// Returns ready=true only if both Accepted and Enforced conditions are True.
func getAuthPolicyReadyState(ap *unstructured.Unstructured) (ready bool, reason maasv1alpha1.ConditionReason, message string) {
	conditions, found, err := unstructured.NestedSlice(ap.Object, "status", "conditions")
	if err != nil || !found || len(conditions) == 0 {
		return false, maasv1alpha1.ReasonConditionsNotFound, "status conditions not available"
	}

	var accepted, enforced bool
	var acceptedMsg, enforcedMsg string

	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := cond["type"].(string)
		status, _ := cond["status"].(string)
		msg, _ := cond["message"].(string)

		switch typ {
		case "Accepted":
			accepted = status == "True"
			if !accepted {
				acceptedMsg = msg
			}
		case "Enforced":
			enforced = status == "True"
			if !enforced {
				enforcedMsg = msg
			}
		}
	}

	if accepted && enforced {
		return true, maasv1alpha1.ReasonAcceptedEnforced, ""
	}
	if !accepted {
		return false, maasv1alpha1.ReasonNotAccepted, acceptedMsg
	}
	return false, maasv1alpha1.ReasonNotEnforced, enforcedMsg
}

// reconcileFailed normally returns cause for an error-driven retry. Backoff can
// exceed the enforcement deadline, and controller-runtime ignores a delay on error.
func (r *MaaSAuthPolicyReconciler) reconcileFailed(
	ctx context.Context,
	log logr.Logger,
	policy *maasv1alpha1.MaaSAuthPolicy,
	message string,
	statusSnapshot *maasv1alpha1.MaaSAuthPolicyStatus,
	cause error,
) (ctrl.Result, error) {
	result, statusErr := r.updateStatus(ctx, policy, maasv1alpha1.PhaseFailed, message, statusSnapshot)
	if statusErr != nil {
		log.Error(statusErr, "failed to update status after reconcile failure")
	} else if result.RequeueAfter > 0 {
		return pollBy(result, pendingPollInterval), nil
	}
	return ctrl.Result{}, cause
}

// reconcilePending records PhasePending and polls again after 10s. A status write error
// replaces the poll so the write is retried through the error-driven requeue.
func (r *MaaSAuthPolicyReconciler) reconcilePending(ctx context.Context, policy *maasv1alpha1.MaaSAuthPolicy, message string, statusSnapshot *maasv1alpha1.MaaSAuthPolicyStatus) (ctrl.Result, error) {
	result, err := r.updateStatus(ctx, policy, maasv1alpha1.PhasePending, message, statusSnapshot)
	if err != nil {
		return ctrl.Result{}, err
	}
	return pollBy(result, pendingPollInterval), nil
}

// pollBy keeps an earlier enforcement deadline even when the pass also needs a poll.
func pollBy(result ctrl.Result, interval time.Duration) ctrl.Result {
	if result.RequeueAfter == 0 || result.RequeueAfter > interval {
		result.RequeueAfter = interval
	}
	return result
}

// updateStatus writes the status of a pass that ends before it has read the gateway policy.
func (r *MaaSAuthPolicyReconciler) updateStatus(
	ctx context.Context,
	policy *maasv1alpha1.MaaSAuthPolicy,
	phase maasv1alpha1.Phase,
	message string,
	statusSnapshot *maasv1alpha1.MaaSAuthPolicyStatus,
) (ctrl.Result, error) {
	access, accessErr := r.checkAccessEnforced(ctx, policy.Namespace)
	return r.writeStatus(ctx, policy, phase, message, statusSnapshot, access, accessErr)
}

// writeStatus returns the status write error so Reconcile can hand it to controller-runtime.
// A failed write causes no event, so it is only retried through that error-driven requeue.
// The requeue of access and accessErr are returned as well.
func (r *MaaSAuthPolicyReconciler) writeStatus(
	ctx context.Context,
	policy *maasv1alpha1.MaaSAuthPolicy,
	phase maasv1alpha1.Phase,
	message string,
	statusSnapshot *maasv1alpha1.MaaSAuthPolicyStatus,
	access enforcement,
	accessErr error,
) (ctrl.Result, error) {
	policy.Status.Phase = phase

	var status metav1.ConditionStatus
	var reason maasv1alpha1.ConditionReason
	switch phase {
	case maasv1alpha1.PhaseActive:
		status = metav1.ConditionTrue
		reason = maasv1alpha1.ReasonReconciled
	case maasv1alpha1.PhaseDegraded:
		status = metav1.ConditionFalse
		reason = maasv1alpha1.ReasonPartialFailure
	case maasv1alpha1.PhaseFailed:
		status = metav1.ConditionFalse
		reason = maasv1alpha1.ReasonReconcileFailed
	case maasv1alpha1.PhaseInvalid:
		status = metav1.ConditionFalse
		reason = maasv1alpha1.ReasonInvalidSpec
	default:
		status = metav1.ConditionUnknown
		reason = maasv1alpha1.ReasonUnknown
	}

	apimeta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: policy.GetGeneration(),
	})

	apimeta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               maasv1alpha1.ConditionAccessEnforced,
		Status:             access.Status,
		Reason:             access.Reason,
		Message:            access.Message,
		ObservedGeneration: policy.GetGeneration(),
	})

	if !equality.Semantic.DeepEqual(*statusSnapshot, policy.Status) {
		if err := r.Status().Update(ctx, policy); err != nil {
			return ctrl.Result{}, errors.Join(fmt.Errorf("failed to update MaaSAuthPolicy status: %w", err), accessErr)
		}
	}
	return ctrl.Result{RequeueAfter: access.RetryAfter}, accessErr
}

// checkAccessEnforced reads the enforcement state for the Gateway of the tenant in tenantNamespace.
func (r *MaaSAuthPolicyReconciler) checkAccessEnforced(ctx context.Context, tenantNamespace string) (enforcement, error) {
	gatewayNamespace, gatewayName, err := r.fetchGatewayInfo(ctx, logr.FromContextOrDiscard(ctx), tenantNamespace)
	if err != nil {
		return enforcement{
			Status:  metav1.ConditionUnknown,
			Reason:  string(maasv1alpha1.ReasonGetFailed),
			Message: fmt.Sprintf("resolve the tenant Gateway: %v", err),
		}, err
	}
	gateway := maasv1alpha1.TenantGatewayRef{Namespace: gatewayNamespace, Name: gatewayName}
	return r.gatewayAccess(ctx, tenantNamespace, gateway, nil)
}

// gatewayAccess checks the tenant's claim before using the gateway policy.
func (r *MaaSAuthPolicyReconciler) gatewayAccess(ctx context.Context, tenantNamespace string, gateway maasv1alpha1.TenantGatewayRef, gatewayPolicy *unstructured.Unstructured) (enforcement, error) {
	claimedByOther, claimErr := r.gatewayClaimedByOther(ctx, tenantNamespace, gateway)
	return r.gatewayAccessForClaim(ctx, gateway, gatewayPolicy, claimedByOther, claimErr)
}

// gatewayAccessForClaim reuses the claim checked for cutover and the policy read for Ready.
// A different holder's policy cannot confirm access.
func (r *MaaSAuthPolicyReconciler) gatewayAccessForClaim(ctx context.Context, gateway maasv1alpha1.TenantGatewayRef, gatewayPolicy *unstructured.Unstructured, claimedByOther bool, claimErr error) (enforcement, error) {
	switch {
	case claimErr != nil:
		return enforcement{Status: metav1.ConditionUnknown, Reason: string(maasv1alpha1.ReasonGetFailed), Message: claimErr.Error()}, claimErr
	case claimedByOther:
		return enforcement{
			Status:  metav1.ConditionUnknown,
			Reason:  reasonClaimedByAnotherTenant,
			Message: fmt.Sprintf("another tenant has claimed Gateway %s/%s", gateway.Namespace, gateway.Name),
		}, nil
	case r.accessEnforced != nil:
		return r.accessEnforced(ctx, gateway)
	case gatewayPolicy != nil:
		return r.gatewayPolicyCoverage(gateway, gatewayPolicy), nil
	}
	return r.gatewayAccessEnforced(ctx, gateway)
}

// gatewayPolicyCoverage is True when the policy engine enforces the policy and no listener is
// left out. A policy on a route can still override it there.
func (r *MaaSAuthPolicyReconciler) gatewayPolicyCoverage(gateway maasv1alpha1.TenantGatewayRef, gatewayPolicy *unstructured.Unstructured) enforcement {
	if gatewayPolicy == nil {
		return enforcement{Status: metav1.ConditionFalse, Reason: string(maasv1alpha1.ReasonNotFound)}
	}
	return policyEnforcement(gatewayPolicy, gatewayTarget(gateway), r.enforcementNow())
}

// gatewayAccessEnforced counts a policy that is opted out of controller management too: its
// rules decide who gets access, whoever wrote them.
func (r *MaaSAuthPolicyReconciler) gatewayAccessEnforced(ctx context.Context, gateway maasv1alpha1.TenantGatewayRef) (enforcement, error) {
	gvk := schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"}
	key := client.ObjectKey{Namespace: gateway.Namespace, Name: r.gatewayAuthPolicyName(gateway.Namespace, gateway.Name)}
	return fetchPolicyEnforcement(ctx, r.Client, gvk, key, gatewayTarget(gateway), r.enforcementNow())
}

func (r *MaaSAuthPolicyReconciler) enforcementNow() time.Time {
	return cmp.Or[clock.PassiveClock](r.clock, clock.RealClock{}).Now()
}

func gatewayTarget(gateway maasv1alpha1.TenantGatewayRef) gatewayapiv1.LocalPolicyTargetReference {
	return gatewayapiv1.LocalPolicyTargetReference{Group: gatewayapiv1.GroupName, Kind: "Gateway", Name: gatewayapiv1.ObjectName(gateway.Name)}
}

// ValidateCacheTTLs validates that cache TTL configuration is valid.
// Returns an error if the metadata TTL is negative (fail-closed validation).
func (r *MaaSAuthPolicyReconciler) ValidateCacheTTLs() error {
	if r.MetadataCacheTTL < 0 {
		return fmt.Errorf("metadata cache TTL must be non-negative, got %d", r.MetadataCacheTTL)
	}
	return nil
}

// maasAuthPolicyChanged ignores the controller's own status writes.
func maasAuthPolicyChanged(e event.UpdateEvent) bool {
	return uidChanged(e) || deletionTimestampSet(e) || e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
}

func (r *MaaSAuthPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.apiReader = mgr.GetAPIReader()

	// Validate cache TTL configuration
	log := ctrl.Log.WithName("maas-authpolicy-controller")

	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorder("maas-authpolicy-controller")
	}

	// Reject negative TTL values
	if err := r.ValidateCacheTTLs(); err != nil {
		return err
	}

	// A terminating claim must be recoverable even after the tenant and
	// all its policies have disappeared, including on controller restart.
	if err := ctrl.NewControllerManagedBy(mgr).Named("gateway-claim-cleanup").
		For(&corev1.ConfigMap{}, builder.WithPredicates(predicate.NewPredicateFuncs(r.protectedGatewayClaim))).
		Complete(reconcile.Func(r.finishGatewayClaim)); err != nil {
		return err
	}

	// Watch Tenant so we re-reconcile when OIDC configuration changes.
	tenant := &unstructured.Unstructured{}
	tenant.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "maas.opendatahub.io",
		Version: "v1alpha1",
		Kind:    "Tenant",
	})

	b := ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: max(1, r.MaxConcurrentReconciles)}).
		For(&maasv1alpha1.MaaSAuthPolicy{}, builder.WithPredicates(predicate.Funcs{UpdateFunc: maasAuthPolicyChanged})).
		// Watch HTTPRoutes so we re-reconcile when KServe creates/updates a route
		// (fixes race condition where MaaSAuthPolicy is created before HTTPRoute exists).
		Watches(&gatewayapiv1.HTTPRoute{}, handler.EnqueueRequestsFromMapFunc(
			r.mapHTTPRouteToMaaSAuthPolicies,
		)).
		// Watch MaaSModelRefs so we re-reconcile when a model is created or deleted.
		Watches(&maasv1alpha1.MaaSModelRef{}, handler.EnqueueRequestsFromMapFunc(
			r.mapMaaSModelRefToMaaSAuthPolicies,
		)).

		// Watch Tenant so OIDC configuration changes trigger reconciles.
		Watches(tenant, handler.EnqueueRequestsFromMapFunc(
			r.mapTenantToMaaSAuthPolicies,
		)).
		// Watch AITenant so gateway/OIDC platform context changes trigger
		// reconciles for policies in the affected tenant namespace.
		Watches(&maasv1alpha1.AITenant{}, handler.EnqueueRequestsFromMapFunc(
			r.mapAITenantToMaaSAuthPolicies,
		)).
		// A change of claim holder need not change the AITenant or AuthPolicy.
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.mapGatewayClaimToMaaSAuthPolicies)).
		// Guardrail attachments can be configured on AITenant, MaasTenantConfig,
		// MaaSSubscription, its model entry, and MaaSModelRef. Re-render the
		// gateway policy when any catalog input changes.
		Watches(&maasv1alpha1.MaasTenantConfig{}, handler.EnqueueRequestsFromMapFunc(
			r.mapObjectNamespaceToMaaSAuthPolicies,
		), builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.AnnotationChangedPredicate{},
			predicate.Funcs{UpdateFunc: deletionTimestampSet},
		))).
		Watches(&maasv1alpha1.MaaSSubscription{}, handler.EnqueueRequestsFromMapFunc(
			r.mapObjectNamespaceToMaaSAuthPolicies,
		), builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.AnnotationChangedPredicate{},
			predicate.Funcs{UpdateFunc: deletionTimestampSet},
		))).
		// A maas-api Deployment rollout completes the subscription identity
		// callback capability handshake. Re-render the affected policies when
		// that rollout changes.
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(
			r.mapMaaSAPIDeploymentToMaaSAuthPolicies,
		), builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.Funcs{UpdateFunc: maasAPIDeploymentRolloutChanged},
		)))

	// AIGuardrail is provided by the AI Gateway component. Keep standalone MaaS
	// deployments working when that optional CRD is not installed.
	const aiguardrailCRD = "aiguardrails.aigateway.opendatahub.io"
	if crdExists(context.Background(), mgr.GetAPIReader(), aiguardrailCRD) {
		b = b.WatchesRawSource(&guardrailPropagationSource{
			SyncingSource: source.Kind[client.Object](mgr.GetCache(), &aigatewayv1alpha1.AIGuardrail{},
				handler.EnqueueRequestsFromMapFunc(mapAIGuardrailToPropagation), aiGatewayResolutionChangedPredicate{}),
			reconciler: r,
		})
	} else {
		log.Info("AIGuardrail CRD not registered; skipping static watch")
	}

	// Watch generated AuthPolicies — Kuadrant CRD must be present for this watch to succeed.
	// If not yet registered at startup, the watch is added dynamically when the CRD appears.
	const authPolicyCRD = "authpolicies.kuadrant.io"
	authPolicyWatch := func() source.Source {
		authPolicy := &unstructured.Unstructured{}
		authPolicy.SetGroupVersionKind(schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"})
		return source.Kind[client.Object](mgr.GetCache(), authPolicy,
			handler.EnqueueRequestsFromMapFunc(r.mapAuthPolicyToMaaSAuthPolicies),
			// The annotations hold the opt-out of controller management.
			predicate.Or(policyEnforcementChangedPredicate{}, predicate.AnnotationChangedPredicate{}))
	}
	authPolicyExists := crdExists(context.Background(), mgr.GetAPIReader(), authPolicyCRD)
	if authPolicyExists {
		b = b.WatchesRawSource(authPolicyWatch())
	} else {
		ctrl.Log.Info("AuthPolicy CRD not yet registered; watch will be added dynamically when Kuadrant is ready")
	}

	if r.TenantNamespaceDiscoveryEnabled {
		// Watch Namespaces so that policies in newly labeled tenant
		// namespaces are discovered without a controller restart.
		b = b.Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(
			r.mapNamespaceToMaaSAuthPolicies,
		), builder.WithPredicates(predicate.LabelChangedPredicate{}))
	}

	// Watch IPP ExternalModel (inference.opendatahub.io) so that creating or
	// deleting a CR with apiFormat=messages re-runs discoverXAPIKeyNeeded and
	// adds/removes the x-api-key identity source from the gateway AuthPolicy.
	// The CRD may not be installed, so the watch is conditional.
	r.ippGatewaySyncQueue = workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[struct{}](),
		workqueue.TypedRateLimitingQueueConfig[struct{}]{Name: "ipp-gateway-x-api-key-sync"},
	)
	if err := mgr.Add(manager.RunnableFunc(r.runIPPGatewaySyncWorker)); err != nil {
		return fmt.Errorf("failed to register IPP gateway sync worker: %w", err)
	}

	const ippExternalModelCRD = "externalmodels.inference.opendatahub.io"
	if crdExists(context.Background(), mgr.GetAPIReader(), ippExternalModelCRD) {
		ippExternalModel := &unstructured.Unstructured{}
		ippExternalModel.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   "inference.opendatahub.io",
			Version: "v1alpha1",
			Kind:    "ExternalModel",
		})
		b = b.Watches(ippExternalModel, handler.EnqueueRequestsFromMapFunc(
			r.mapIPPExternalModelToMaaSAuthPolicies,
		))
	}

	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		startLog := ctrl.Log.WithName("maas-authpolicy-controller").WithValues("phase", "startup")
		if err := r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, startLog); err != nil {
			startLog.Error(err, "failed to sync default gateway AuthPolicy on startup (non-fatal)")
		}
		return nil
	})); err != nil {
		return err
	}

	c, err := b.Build(r)
	if err != nil {
		return err
	}

	if !authPolicyExists {
		if err := registerWatchWhenCRDAppears(c, mgr, authPolicyCRD, authPolicyWatch); err != nil {
			return fmt.Errorf("failed to register CRD watcher for AuthPolicy: %w", err)
		}
	}
	return nil
}

func (r *MaaSAuthPolicyReconciler) mapAITenantToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	aitenant, ok := obj.(*maasv1alpha1.AITenant)
	if !ok {
		return nil
	}
	tenantNamespace := tenantreconcile.TenantNamespaceForAITenant(aitenant.Name, r.TenantNamespace)
	policyList := &maasv1alpha1.MaaSAuthPolicyList{}
	if err := r.List(ctx, policyList, client.InNamespace(tenantNamespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list MaaSAuthPolicy resources for AITenant change",
			"tenantNamespace", tenantNamespace,
			"aitenant", obj.GetNamespace()+"/"+obj.GetName())
		return nil
	}
	policyList.Items = filterAuthPoliciesByTenantNamespace(ctx, r.Client, policyList.Items, r.TenantNamespace, r.TenantNamespaceDiscoveryEnabled)

	requests := make([]reconcile.Request, len(policyList.Items))
	for i, policy := range policyList.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}}
	}
	return requests
}

// mapTenantToMaaSAuthPolicies enqueues MaaSAuthPolicy resources in the same
// namespace as the changed Tenant so that OIDC configuration changes propagate
// only to the affected tenant's policies.
func (r *MaaSAuthPolicyReconciler) mapTenantToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	policyList := &maasv1alpha1.MaaSAuthPolicyList{}
	if err := r.List(ctx, policyList, client.InNamespace(obj.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list MaaSAuthPolicy resources for Tenant change",
			"tenantNamespace", obj.GetNamespace())
		return nil
	}
	policyList.Items = filterAuthPoliciesByTenantNamespace(ctx, r.Client, policyList.Items, r.TenantNamespace, r.TenantNamespaceDiscoveryEnabled)

	requests := make([]reconcile.Request, len(policyList.Items))
	for i, policy := range policyList.Items {
		requests[i] = reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      policy.Name,
				Namespace: policy.Namespace,
			},
		}
	}
	return requests
}

// mapNamespaceToMaaSAuthPolicies enqueues all MaaSAuthPolicy resources in a
// namespace when that namespace's labels change (e.g. AITenant label added or removed).
func (r *MaaSAuthPolicyReconciler) mapNamespaceToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.mapMaaSAuthPoliciesInNamespace(ctx, obj.GetName())
}

// mapObjectNamespaceToMaaSAuthPolicies enqueues policies in the namespace of a
// catalog object such as MaasTenantConfig or MaaSSubscription.
func (r *MaaSAuthPolicyReconciler) mapObjectNamespaceToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.mapMaaSAuthPoliciesInNamespace(ctx, obj.GetNamespace())
}

func maasAPIDeploymentRolloutChanged(updateEvent event.UpdateEvent) bool {
	oldDeployment, oldOK := updateEvent.ObjectOld.(*appsv1.Deployment)
	newDeployment, newOK := updateEvent.ObjectNew.(*appsv1.Deployment)
	if !oldOK || !newOK {
		return false
	}
	return !equality.Semantic.DeepEqual(
		oldDeployment.Spec.Template.Annotations,
		newDeployment.Spec.Template.Annotations,
	) || !equality.Semantic.DeepEqual(oldDeployment.Status, newDeployment.Status)
}

func (r *MaaSAuthPolicyReconciler) mapMaaSAPIDeploymentToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	tenantNamespace := obj.GetLabels()[tenantreconcile.LabelTenantNamespace]
	if tenantNamespace == "" {
		return nil
	}
	return r.mapMaaSAuthPoliciesInNamespace(ctx, tenantNamespace)
}

func (r *MaaSAuthPolicyReconciler) mapMaaSAuthPoliciesInNamespace(ctx context.Context, ns string) []reconcile.Request {
	if ns != r.TenantNamespace && !r.TenantNamespaceDiscoveryEnabled {
		return nil
	}
	policyList := &maasv1alpha1.MaaSAuthPolicyList{}
	if err := r.List(ctx, policyList, client.InNamespace(ns)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list MaaSAuthPolicy for namespace label change", "namespace", ns)
		return nil
	}
	requests := make([]reconcile.Request, len(policyList.Items))
	for i, p := range policyList.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}
	}
	return requests
}

func isRetryableAPIError(err error) bool {
	return apierrors.IsTooManyRequests(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsConflict(err)
}

func (r *MaaSAuthPolicyReconciler) scheduleDefaultGatewayXAPIKeySync() {
	if r.ippGatewaySyncQueue != nil {
		r.ippGatewaySyncQueue.AddRateLimited(struct{}{})
	}
}

func (r *MaaSAuthPolicyReconciler) runIPPGatewaySyncWorker(ctx context.Context) error {
	log := ctrl.Log.WithName("maas-authpolicy-controller").WithValues("worker", "ipp-gateway-sync")
	go func() {
		<-ctx.Done()
		r.ippGatewaySyncQueue.ShutDown()
	}()
	for {
		item, shutdown := r.ippGatewaySyncQueue.Get()
		if shutdown {
			return nil
		}
		func() {
			defer r.ippGatewaySyncQueue.Done(item)
			if err := r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, log); err != nil {
				log.Error(err, "failed to sync default gateway AuthPolicy for IPP ExternalModel change")
				r.ippGatewaySyncQueue.AddRateLimited(item)
				return
			}
			r.ippGatewaySyncQueue.Forget(item)
		}()
	}
}

func (r *MaaSAuthPolicyReconciler) enqueueMaaSAuthPoliciesInNamespace(ctx context.Context, namespace string) []reconcile.Request {
	if namespace == "" {
		return nil
	}
	policyList := &maasv1alpha1.MaaSAuthPolicyList{}
	if err := r.List(ctx, policyList, client.InNamespace(namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list MaaSAuthPolicy resources for IPP ExternalModel fallback enqueue", "namespace", namespace)
		return nil
	}
	requests := make([]reconcile.Request, len(policyList.Items))
	for i, p := range policyList.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}
	}
	return requests
}

// syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery updates the default gateway AuthPolicy
// so authentication rules reflect current IPP ExternalModel-driven x-api-key discovery.
func (r *MaaSAuthPolicyReconciler) syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx context.Context, log logr.Logger) error {
	oidcNS := r.TenantNamespace
	if oidcNS == "" {
		oidcNS = "opendatahub"
	}
	oidc := r.fetchOIDCConfig(ctx, log, oidcNS)
	xAPIKeyEnabled := r.discoverXAPIKeyNeeded(ctx, log)
	// This fallback runs when no MaaSAuthPolicy exists, so there is no tenant
	// catalog to resolve. Update only the base Gateway AuthPolicy.
	_, err := r.reconcileGatewayAuthPolicyWithHeaders(
		ctx, log, oidc, xAPIKeyEnabled, r.TenantNamespace, "", r.GatewayNamespace, r.GatewayName, nil,
	)
	return err
}

// mapIPPExternalModelToMaaSAuthPolicies enqueues all MaaSAuthPolicies when an
// IPP ExternalModel (inference.opendatahub.io) is created, updated, or deleted.
// discoverXAPIKeyNeeded scans cluster-wide, so any ExternalModel change may
// affect whether the x-api-key identity source should be present.
// When no MaaSAuthPolicies exist yet, enqueuing would be a no-op; sync the default
// gateway AuthPolicy directly instead.
func (r *MaaSAuthPolicyReconciler) mapIPPExternalModelToMaaSAuthPolicies(ctx context.Context, _ client.Object) []reconcile.Request {
	log := ctrl.LoggerFrom(ctx)
	policyList := &maasv1alpha1.MaaSAuthPolicyList{}
	listErr := retry.OnError(retry.DefaultBackoff, isRetryableAPIError, func() error {
		policyList.Items = nil
		return r.List(ctx, policyList)
	})
	if listErr != nil {
		log.Error(listErr, "failed to list MaaSAuthPolicy resources for IPP ExternalModel change")
		r.scheduleDefaultGatewayXAPIKeySync()
		return r.enqueueMaaSAuthPoliciesInNamespace(ctx, r.TenantNamespace)
	}
	if len(policyList.Items) == 0 {
		syncErr := retry.OnError(retry.DefaultBackoff, func(err error) bool { return err != nil }, func() error {
			return r.syncDefaultGatewayAuthPolicyForXAPIKeyDiscovery(ctx, log)
		})
		if syncErr != nil {
			log.Error(syncErr, "failed to sync default gateway AuthPolicy for IPP ExternalModel change")
			r.scheduleDefaultGatewayXAPIKeySync()
		}
		return nil
	}
	requests := make([]reconcile.Request, len(policyList.Items))
	for i, p := range policyList.Items {
		requests[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}
	}
	return requests
}

func (r *MaaSAuthPolicyReconciler) findAnyAuthPolicyForModel(ctx context.Context, modelNamespace, modelName string) *maasv1alpha1.MaaSAuthPolicy {
	policies, err := findAllAuthPoliciesForModel(ctx, r.Client, modelNamespace, modelName)
	if err != nil {
		return nil
	}
	policies = filterAuthPoliciesByTenantNamespace(ctx, r.Client, policies, r.TenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	if len(policies) == 0 {
		return nil
	}
	return &policies[0]
}

func (r *MaaSAuthPolicyReconciler) mapAuthPolicyToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	return append(r.mapGeneratedAuthPolicyToParent(ctx, obj), r.mapGatewayAuthPolicyToMaaSAuthPolicies(ctx, obj)...)
}

// A claim transfer affects both tenants, even the one whose policy events are now filtered.
func (r *MaaSAuthPolicyReconciler) mapGatewayClaimToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != cmp.Or(r.AITenantNamespace, tenantreconcile.DefaultAITenantNamespace) ||
		!strings.HasPrefix(obj.GetName(), "gateway-claim-") {
		return nil
	}
	return r.policiesOnGateway(ctx, func(_ string, gateway maasv1alpha1.TenantGatewayRef) bool {
		return (gateway.Namespace != r.GatewayNamespace || gateway.Name != r.GatewayName) && obj.GetName() == gatewayClaimName(gateway)
	})
}

// Match by name because an opted-out policy may have lost its labels.
func (r *MaaSAuthPolicyReconciler) mapGatewayAuthPolicyToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	// Skip the policies of other owners before resolving every tenant's Gateway.
	if name := obj.GetName(); name != maasGatewayAuthPolicyName && !strings.HasSuffix(name, tenantAuthPolicySuffix) {
		return nil
	}
	return r.policiesOnGateway(ctx, func(ns string, gateway maasv1alpha1.TenantGatewayRef) bool {
		if obj.GetNamespace() != gateway.Namespace || obj.GetName() != r.gatewayAuthPolicyName(gateway.Namespace, gateway.Name) {
			return false
		}
		// On a read error let Reconcile report Unknown and retry.
		_, claimedByOther, err := r.readGatewayClaim(ctx, r.Client, ns, gateway)
		return err != nil || !claimedByOther
	})
}

func (r *MaaSAuthPolicyReconciler) policiesOnGateway(ctx context.Context, match func(string, maasv1alpha1.TenantGatewayRef) bool) []reconcile.Request {
	log := ctrl.LoggerFrom(ctx)
	var policies maasv1alpha1.MaaSAuthPolicyList
	if err := r.List(ctx, &policies); err != nil {
		log.Error(err, "failed to list MaaSAuthPolicy resources for gateway AuthPolicy change")
		return nil
	}

	var requests []reconcile.Request
	onGateway := map[string]bool{}
	for _, policy := range filterAuthPoliciesByTenantNamespace(ctx, r.Client, policies.Items, r.TenantNamespace, r.TenantNamespaceDiscoveryEnabled) {
		matches, known := onGateway[policy.Namespace]
		if !known {
			// Without a resolvable Gateway the tenant is reconciled again when its AITenant or
			// tenant config changes.
			gatewayNamespace, gatewayName, err := r.fetchGatewayInfo(ctx, log, policy.Namespace)
			matches = err == nil && match(policy.Namespace, maasv1alpha1.TenantGatewayRef{Namespace: gatewayNamespace, Name: gatewayName})
			onGateway[policy.Namespace] = matches
		}
		if matches {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&policy)})
		}
	}
	return requests
}

// Reconciliation verifies the live holder. Event mapping can use the cache
// because a claim change independently wakes both tenants.
func (r *MaaSAuthPolicyReconciler) gatewayClaimedByOther(ctx context.Context, tenantNamespace string, gateway maasv1alpha1.TenantGatewayRef) (bool, error) {
	_, other, err := r.readGatewayClaim(ctx, cmp.Or[client.Reader](r.apiReader, r.Client), tenantNamespace, gateway)
	return other, err
}

// The default Gateway can be shared. Legacy tenants can have no claim at all.
func (r *MaaSAuthPolicyReconciler) readGatewayClaim(ctx context.Context, reader client.Reader, tenantNamespace string, gateway maasv1alpha1.TenantGatewayRef) (*corev1.ConfigMap, bool, error) {
	if gateway.Namespace == r.GatewayNamespace && gateway.Name == r.GatewayName {
		return nil, false, nil
	}
	claim := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: cmp.Or(r.AITenantNamespace, tenantreconcile.DefaultAITenantNamespace), Name: gatewayClaimName(gateway)}
	if err := reader.Get(ctx, key, claim); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("get Gateway claim %s: %w", key, err)
	}

	if !claim.DeletionTimestamp.IsZero() {
		return nil, false, fmt.Errorf("gateway claim %s is being released", key)
	}

	// Check the controller UID as well as the name for a recreated AITenant.
	tenant := &maasv1alpha1.AITenant{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace}}
	if owner := metav1.GetControllerOf(claim); owner != nil {
		if err := reader.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: owner.Name}, tenant); err != nil {
			return nil, false, fmt.Errorf("get holder of Gateway claim %s: %w", key, err)
		}
	}
	holder := gatewayClaimHolder(claim, tenant, gateway)
	if holder == "" {
		return nil, false, fmt.Errorf("cannot verify the holder of Gateway claim %s", key)
	}
	return claim, tenantreconcile.TenantNamespaceForAITenant(holder, r.TenantNamespace) != tenantNamespace, nil
}

// mapGeneratedAuthPolicyToParent maps a generated AuthPolicy back to any
// MaaSAuthPolicy that references the same model. The AuthPolicy is per-model
// (aggregated), so we use the model label to find a policy to trigger reconciliation.
func (r *MaaSAuthPolicyReconciler) mapGeneratedAuthPolicyToParent(ctx context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels["app.kubernetes.io/managed-by"] != "maas-controller" {
		return nil
	}
	modelName := labels["maas.opendatahub.io/model"]
	if modelName == "" {
		return nil
	}
	modelNamespace := labels["maas.opendatahub.io/model-namespace"]
	if modelNamespace == "" {
		modelNamespace = obj.GetNamespace()
	}
	ap := r.findAnyAuthPolicyForModel(ctx, modelNamespace, modelName)
	if ap == nil {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Name: ap.Name, Namespace: ap.Namespace},
	}}
}

// mapMaaSModelRefToMaaSAuthPolicies returns reconcile requests for policies that
// reference the model directly or belong to a tenant whose subscription selects it.
func (r *MaaSAuthPolicyReconciler) mapMaaSModelRefToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	model, ok := obj.(*maasv1alpha1.MaaSModelRef)
	if !ok {
		return nil
	}
	var policies maasv1alpha1.MaaSAuthPolicyList
	if err := r.List(ctx, &policies); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list MaaSAuthPolicy resources for MaaSModelRef change")
		return nil
	}
	policies.Items = filterAuthPoliciesByTenantNamespace(ctx, r.Client, policies.Items, r.TenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	requests := make([]reconcile.Request, 0, len(policies.Items))
	seen := make(map[reconcile.Request]struct{}, len(policies.Items))
	add := func(policy maasv1alpha1.MaaSAuthPolicy) {
		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: policy.Name, Namespace: policy.Namespace}}
		if _, found := seen[req]; found {
			return
		}
		seen[req] = struct{}{}
		requests = append(requests, req)
	}
	for _, p := range policies.Items {
		for _, ref := range p.Spec.ModelRefs {
			if ref.Namespace == model.Namespace && ref.Name == model.Name {
				add(p)
				break
			}
		}
	}

	var subscriptions maasv1alpha1.MaaSSubscriptionList
	if err := r.List(ctx, &subscriptions); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list MaaSSubscription resources for MaaSModelRef change")
		return requests
	}
	subscriptionNamespaces := make(map[string]struct{})
	for _, subscription := range subscriptions.Items {
		for _, ref := range subscription.Spec.ModelRefs {
			if ref.Namespace == model.Namespace && ref.Name == model.Name {
				subscriptionNamespaces[subscription.Namespace] = struct{}{}
				break
			}
		}
	}
	for _, policy := range policies.Items {
		if _, found := subscriptionNamespaces[policy.Namespace]; found {
			add(policy)
		}
	}
	return requests
}

// mapHTTPRouteToMaaSAuthPolicies returns reconcile requests for all MaaSAuthPolicies
// that reference models in the HTTPRoute's namespace.
func (r *MaaSAuthPolicyReconciler) mapHTTPRouteToMaaSAuthPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayapiv1.HTTPRoute)
	if !ok {
		return nil
	}
	// Find MaaSModelRefs in this namespace
	var models maasv1alpha1.MaaSModelRefList
	if err := r.List(ctx, &models, client.InNamespace(route.Namespace)); err != nil {
		return nil
	}
	// Use namespace-qualified keys to prevent cross-namespace matches
	modelKeysInNS := map[string]bool{}
	for _, m := range models.Items {
		modelKeysInNS[m.Namespace+"/"+m.Name] = true
	}
	if len(modelKeysInNS) == 0 {
		return nil
	}
	// Find MaaSAuthPolicies that reference any of these models
	var policies maasv1alpha1.MaaSAuthPolicyList
	if err := r.List(ctx, &policies); err != nil {
		return nil
	}
	policies.Items = filterAuthPoliciesByTenantNamespace(ctx, r.Client, policies.Items, r.TenantNamespace, r.TenantNamespaceDiscoveryEnabled)
	var requests []reconcile.Request
	for _, p := range policies.Items {
		for _, ref := range p.Spec.ModelRefs {
			if modelKeysInNS[ref.Namespace+"/"+ref.Name] {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace},
				})
				break
			}
		}
	}
	return requests
}

func hasGatewayOwnerReference(obj metav1.Object) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "Gateway" && ref.APIVersion == gatewayapiv1.GroupVersion.String() {
			return true
		}
	}
	return false
}

// setGatewayOwnerReference sets an OwnerReference on the dependent object pointing to
// the given Gateway. Unlike controllerutil.SetControllerReference, this does NOT set
// blockOwnerDeletion, which would require the controller to have permissions to set
// finalizers on the Gateway resource. The controller only has get/list/watch on Gateways,
// so blockOwnerDeletion would cause a "forbidden: cannot set blockOwnerDeletion" error.
// The OwnerReference without blockOwnerDeletion still enables Kubernetes garbage
// collection (background deletion) of the AuthPolicy when the Gateway is deleted.
func setGatewayOwnerReference(gateway *gatewayapiv1.Gateway, dependent metav1.Object) {
	isController := true
	ref := metav1.OwnerReference{
		APIVersion: gatewayapiv1.GroupVersion.String(),
		Kind:       "Gateway",
		Name:       gateway.Name,
		UID:        gateway.UID,
		Controller: &isController,
	}
	owners := dependent.GetOwnerReferences()
	for i, existing := range owners {
		if existing.UID == ref.UID {
			owners[i] = ref
			dependent.SetOwnerReferences(owners)
			return
		}
	}
	owners = append(owners, ref)
	dependent.SetOwnerReferences(owners)
}
