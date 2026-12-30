# AITenant

Bootstraps a MaaS tenant from an infrastructure namespace. `AITenant` creates or labels the derived tenant namespace, validates an existing tenant Gateway, owns tenant platform context such as Gateway and OIDC configuration, creates the `MaasTenantConfig/default-tenant` MaaS config object, and creates tenant-admin Roles.

`AITenant` resources must be created in the controller-configured infrastructure namespace, which defaults to `ai-tenants`. The controller creates this namespace if it does not already exist. Set the controller `--aitenant-namespace` flag to use a different infrastructure namespace.

Creates outside the configured infrastructure namespace are rejected by the validating admission webhook before the object is persisted.

The controller automatically creates `AITenant/models-as-a-service` for the default tenant once per `Config/default` lifecycle. That AITenant targets the existing default Gateway and creates or adopts `MaasTenantConfig/default-tenant` in the MaaS subscription namespace. For migration compatibility, the default tenant keeps legacy resource names such as `maas-api`, `maas-api-route`, and `maas-api-auth-policy`; non-default tenants use suffixed names. If an administrator deletes the default AITenant after bootstrap, the controller does not recreate it until the `Config/default` anchor is recreated.

---

## Spec

### AITenantSpec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| gateway | AITenantGatewayRef | No | Existing Gateway to reference. If omitted, the Gateway name defaults to the `AITenant` name. |
| oidc | TenantExternalOIDCConfig | No | OIDC settings for this tenant's AI Gateway platform context. AITenant-managed tenants do not mirror this into `MaasTenantConfig`. |
| rbac | AITenantRBACConfig | No | Deprecated compatibility field. Accepted but ignored; create standard Kubernetes RoleBindings instead. |
| guardrails | []GuardrailAttachment | No | Reusable AIGuardrail policies attached as the platform-admin baseline for this tenant (at most 64). They resolve in `status.tenantNamespace` and apply to every authorized request; lower scopes add to this baseline and cannot remove it. |
| consumerPortal | AITenantConsumerPortalConfig | No | Consumer portal toggle: `enabled` (unset means enabled). ai-gateway-controller deploys the portal auth proxy, routes and AuthPolicies; only the default AITenant serves the portal today. Users sign in with `spec.oidc` when set, otherwise with OpenShift OAuth (see `status.consumerPortal`). |

`spec.rbac` remains in the served schema only for upgrade compatibility with existing manifests. New manifests should omit it. The controller does not create, update, or delete user-managed RoleBindings from this field.
For `spec.oidc` field semantics, including audience and access-token-purpose checks, see [External OIDC Configuration](../../advanced-administration/external-oidc.md#configure-oidc).

---

## Tenant Namespace

For non-default tenants, the controller derives the tenant namespace from the `AITenant` name as `ai-tenant-<aitenant-name>`. `AITenant` names are limited to 41 characters so per-tenant platform resources stay within Kubernetes 63-character name limits. The default `AITenant/models-as-a-service` keeps the configured MaaS tenant namespace, usually `models-as-a-service`, for migration compatibility.

Deleting an `AITenant` performs a cleanup of the tenant's MaaS state. The controller synchronously waits for a tenant cleanup Job to call the tenant maas-api internal endpoint, which soft-deletes and invalidates every API key for that tenant. Soft-deleted keys are retained for 90 days by default (configurable through `spec.apiKeys.deletionRetentionDays` on `MaasTenantConfig`, or `API_KEY_DELETION_RETENTION_DAYS` for a standalone maas-api) for audit and can never validate. The controller then deletes the bridge `MaasTenantConfig/default-tenant`, deletes tenant-scoped MaaS resources such as `MaaSSubscription` and `MaaSAuthPolicy`, removes per-tenant maas-api platform resources and AITenant-owned RBAC, and releases ownership metadata from the tenant namespace. The tenant namespace itself is not deleted, so non-MaaS user objects in that namespace remain. The shared Gateway object is never deleted or modified by `AITenant` reconciliation; tenant-scoped gateway AuthPolicy and claim resources are cleaned up during deletion.

The `AITenant` stays in `Terminating` phase while MaaS resource finalizers run. If API-key revocation cannot run (for example the revocation Job fails), it reports `Ready=False` with reason `DeletionBlocked`. When revocation prerequisites (`maas-api`, `maas-api-cleanup` ServiceAccount) are missing but `Config/default` still exists, the controller requests `MaasTenantConfig` reconciliation so the tenant controller can restore operands before creating the Job. When prerequisites are permanently gone (for example `Config/default` was removed during platform teardown), the controller emits `APIKeyCleanupSkipped`, sets `APIKeysRevoked` with reason `RevocationOperandsUnavailable`, and continues deletion. That skip path does not call maas-api; keys may remain in the database until separately purged. A tenant namespace that is already terminating does not block AITenant cleanup.

Set `maas.opendatahub.io/retain-api-keys-on-delete: "true"` to skip tenant-wide API-key revocation for an `AITenant` copy managed by an external system that performs revocation for the authoritative deletion. The controller emits `APIKeyCleanupSkipped`, sets `APIKeysRevoked` with reason `APIKeysRetainedByExternalOwner`, and completes the remaining AITenant cleanup. During AITenant deletion, the annotation also skips API-key cleanup for child `MaaSSubscription` objects owned by that `AITenant`; it does not change cleanup for a subscription deleted while its owning AITenant remains active. The subscription-level annotation remains available for narrower retention. The annotation must be present before deletion and revocation begin. Adding it after a revocation Job has started or completed is unsupported and may not prevent keys from being revoked. Use this only for externally projected copies, such as an AI Grid tenant projected to multiple clusters. If every projected copy is deleted with retention enabled, the tenant's keys remain active; if the tenant and a subscription with the same name are recreated, retained keys match them again and can validate. There is no hub-side revocation path yet, so revoke retained keys through the authoritative tenant API before removing the final projected copy.

---

## Namespace Discovery

`AITenant` labels tenant namespaces with `ai-gateway.opendatahub.io/tenant=<aitenant-name>` and `maas.opendatahub.io/managed-by-aitenant=true`. When `maas-controller` runs with `--enable-tenant-namespace-discovery=true`, `MaaSAuthPolicy` and `MaaSSubscription` resources in those namespaces are reconciled against the owning `AITenant` platform context (`status.gatewayRef` and `spec.oidc`).

---

## Ownership Semantics

`AITenant` owns derived platform context for AITenant-managed tenants:

- Gateway requested in `spec.gateway`, reported in `status.gatewayRef`
- External OIDC context: `spec.oidc`
- Tenant namespace metadata and tenant-admin Roles

The `MaasTenantConfig/default-tenant` object in each tenant namespace owns MaaS-specific user configuration, such as API key and telemetry settings. During an upgrade, AITenant-managed reconciliation migrates or ignores old `Tenant.spec.gatewayRef` and `Tenant.spec.externalOIDC` values, then safely removes the legacy object after migration is verified. See the [`MaasTenantConfig` migration notes](tenant.md#migration-notes).

---

## AITenantGatewayRef

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| name | string | No | `metadata.name` | Name of the Gateway in the controller-configured Gateway namespace. |

The Gateway namespace is controller configuration, not an `AITenant` spec field. The Gateway must already exist, normally after network or cluster administrator approval. The controller only reads the Gateway and reports the resolved reference in `status.gatewayRef`; it does not create, label, annotate, reconcile, adopt, or delete Gateway resources.

When you change `spec.gateway.name`, the tenant keeps its claim on the previous Gateway until it has claimed the new one and its maas-api HTTPRoute has left the previous one. Until then, the webhook rejects attempts to assign the previous Gateway to another tenant. Create a missing Gateway, or fix what [keeps the route](#gatewayclaimed) in place, then retry the assignment after the controller releases the previous claim. The first tenant can also switch back to its previous Gateway, unless another tenant already names it in its spec.

### Experimental large-response buffer

For large inference responses such as batched embeddings, MaaS applies a default `64 MB` Envoy listener buffer to the tenant Gateway. Platform administrators may override the experimental value with a Gateway annotation:

```yaml
metadata:
  annotations:
    maas.opendatahub.io/experimental-body-buffer-limit-mb: "64"
```

The value is an integer number of megabytes. Values from `1` through `64` are accepted; invalid or out-of-range values use the `64 MB` default. This annotation is experimental and may later move into the supported tenant configuration API.

---

## Tenant Administration

The controller creates tenant-admin Roles but does not create RoleBindings from `spec.rbac` or any other `AITenant` field. Platform administrators grant tenant access by creating standard Kubernetes `RoleBinding` resources that reference those Roles. See [Tenant RBAC](../../configuration-and-management/tenant-rbac.md) for Role names, permissions, lifecycle cleanup notes, and examples for users, groups, and ServiceAccounts.

---

## Status

### AITenantStatus

| Field | Type | Description |
|-------|------|-------------|
| phase | string | High-level lifecycle phase. One of `Pending`, `Active`, `Failed`, or `Terminating`. |
| tenantNamespace | string | Reconciled tenant namespace. |
| gatewayRef | TenantGatewayRef | The requested Gateway. It may be missing or held by another tenant. |
| conditions | []Condition | Latest observations. See [GatewayClaimed](#gatewayclaimed) for the claim on the tenant Gateway, and [User identity](../../advanced-administration/external-oidc.md#user-identity) for `OIDCIdentityModeDefaulted` and the `maas.opendatahub.io/use-oidc-sub` annotation. Do not remove `OIDCIdentityModeDefaulted`: the controller would treat the tenant as one from before the upgrade. |
| consumerPortal | AITenantConsumerPortalStatus | Where the tenant's consumer portal is served and how users sign in. Written by ai-gateway-controller while the portal is served; absent otherwise. Data only: the portal's readiness and the reason it is not served are on the `ConsumerPortalProxyReady` condition. |
| dataPlane | AITenantDataPlaneStatus | Which data plane routes the tenant's inference requests. Reserved for ai-gateway-controller, and absent until it reports a mode. |

### GatewayClaimed

The controller sets `status.gatewayRef` before it claims the Gateway. Check `GatewayClaimed` to see whether this tenant holds the exclusive claim. Treat a missing condition or an `observedGeneration` that differs from `metadata.generation` as `Unknown`.

Even at the current generation, `GatewayClaimed` reflects the controller's last observation. The controller only notices when a claim ConfigMap is deleted, so manual edits may go unnoticed until the next reconciliation. Downgrading to a controller that predates this condition leaves its last value in place.

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `Claimed` | This tenant holds the claim. The message names a previous Gateway that it still keeps. |
| `False` | `ClaimedByAnotherTenant` | Another tenant holds the claim. The message names it. The controller tries again when the claim is released, and every 30 seconds. |
| `Unknown` | `ClaimPending` | `gatewayRef` has changed and the new Gateway is not claimed yet, for example because it does not exist. |
| `Unknown` | `GetFailed` | The controller could not read or write the claim, the claim on the requested Gateway is still being released, or the record does not reliably identify the Gateway and its holder. |
| `Unknown` | `Unknown` | The last reconciliation ended before the claim was checked. `Ready` has the cause. |

Admission can reject a second tenant before it gets a status. If both tenants already exist, for example after concurrent requests or an upgrade, the one that loses the claim reports `False`.

When a tenant moves from `gw-a` to a missing `gw-b`, it keeps its claim on `gw-a` and reports `Unknown` with reason `ClaimPending` for `gw-b`. Wait for the controller to release `gw-a` before assigning it to another tenant. If the new claim succeeds but releasing the old one fails, `GatewayClaimed` is `True` for `gw-b` while `Ready` is `False` with reason `GatewayClaimFailed`.

When `gw-b` exists, the tenant holds both claims until its maas-api HTTPRoute is attached to `gw-b`. Normally that takes seconds. The route stays on `gw-a` while `MaasTenantConfig` can't be applied, is `Unmanaged`, or the route itself has the annotation `opendatahub.io/managed: "false"`. A second tenant that already asks for `gw-a` then reports `ClaimedByAnotherTenant` with the name of the route. Fix the cause of the `MaasTenantConfig` condition `Ready`, or edit the route if it opted out. The controller then releases `gw-a` and the second tenant continues without further action.

### AITenantConsumerPortalStatus

| Field | Type | Description |
|-------|------|-------------|
| url | string | Required. Public consumer portal URL (`https://`, at most 2048 characters), for example `https://maas.apps.example.com/maas-portal/`. |
| authMode | string | Required. `OIDC` when users sign in with the tenant's `spec.oidc` provider; `OpenShift` when the tenant has no `spec.oidc` and users sign in with the cluster's OpenShift OAuth server. |

### AITenantDataPlaneStatus

| Field | Type | Description |
|-------|------|-------------|
| mode | string | Required. `EnvoyExtProc` or `Praxis`, see below. |
| observedGeneration | int64 | Required. The `AITenant` generation the mode was decided for. |
| observedGateway | AITenantObservedGateway | Required. The `namespace`, `name` and `uid` of the tenant Gateway the mode was decided for. It is not the address of the Praxis proxy. |

| Mode | Meaning |
|------|---------|
| `EnvoyExtProc` | The tenant is not delegated. The Gateway's Envoy routes each request through the HTTPRoute of its model and calls external processors for the payload (`praxis-extproc` or the legacy payload processor). Route owners manage their inference routes on the Gateway. This is informational: it does not confirm that an upgrade to standalone Praxis has not started, and is no reason to attach a route again that was detached for `Praxis`. |
| `Praxis` | The tenant's standalone Praxis proxy routes requests. Route owners detach their managed inference routes from the Gateway. Gateway replicas can still be serving the detached routes for a while. The mode is final: the API server rejects a status that changes or removes it. |

Act on `mode` only while `observedGeneration` matches `metadata.generation`, `observedGateway` matches the live Gateway, and `GatewayClaimed` is `True` for the same generation. Otherwise leave the tenant's routes as they are.

- `observedGeneration` is part of `dataPlane` because `maas-controller` and `ai-gateway-controller` write this status independently. One generation for the whole status would not say which of them has seen a change.
- `observedGateway` is needed because the generation does not show every change. The Gateway namespace is controller configuration, and replacing a Gateway does not change the `AITenant`.
- `uid` shows that a Gateway was deleted and created again under the same name, possibly with other listeners. `GatewayClaimed` can stay `True` in that case because the claim goes by namespace and name, and `Praxis` cannot be withdrawn. The `uid` does not change when a Gateway is edited.

Once a tenant reports `Praxis`, do not roll `maas-controller` back to a version without `status.dataPlane`. That version writes the whole status. If the `AITenant` CRD is rolled back with it, the mode is no longer reported and the next status update removes it, without an error. If the CRD stays, the API server rejects those status updates: the status stops changing, and the deletion of a tenant stops before its API keys are revoked.

An absent `dataPlane` is unknown, it does not default to `EnvoyExtProc`. No mode was reported yet, or the status was lost, for example in a restore. Neither detach a route nor restore a detached one because it is absent.

---

## Example

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: AITenant
metadata:
  name: red-team
  namespace: ai-tenants
spec:
  gateway:
    name: red-team
  oidc:
    issuerUrl: "https://keycloak.example.com/realms/red-team"
    clientId: red-team-maas
    audience: red-team-maas
    accessTokenPurposeClaim: token_use
    accessTokenPurpose: access
```

---

## Related Documentation

- [MaasTenantConfig CRD](tenant.md) - MaaS runtime config object
- [Multi-Tenant Setup](../../install/multi-tenant-setup.md) - End-to-end guide for deploying additional tenants
- [Multi-Tenant Validation](../../install/multi-tenant-validation.md) - Validation steps for additional tenants
- [MaaSAuthPolicy CRD](maas-auth-policy.md) - Access control policies
- [MaaSSubscription CRD](maas-subscription.md) - Subscription and rate limiting
- [Tenant RBAC](../../configuration-and-management/tenant-rbac.md) - Granting tenant administration access with RoleBindings
