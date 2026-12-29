# API Key Administration

This guide covers administrative operations for managing API keys across the MaaS platform.

## Lifecycle Cleanup

Deleting an `AITenant` invalidates all of its API keys. Deleting a `MaaSSubscription` invalidates only keys bound to that subscription. These operations are performed through internal maas-api endpoints and are gated by Kubernetes finalizers, so a transient maas-api outage causes deletion to retry instead of leaving credentials usable.

Lifecycle-invalidated rows, including regular and ephemeral keys, are soft-deleted with a 90-day retention period by default, matching the tenancy architecture decision record. Set `spec.apiKeys.deletionRetentionDays` on `MaasTenantConfig` for an operator-managed tenant, or set `API_KEY_DELETION_RETENTION_DAYS` on a standalone maas-api deployment. The regular internal cleanup CronJob still removes expired ephemeral keys after its 30-minute grace period, but never removes lifecycle-invalidated rows; those rows are physically removed only after the configured retention period. Active regular keys remain until manually revoked. Each lifecycle cleanup emits a structured audit log containing the tenant, scope, deleted-key count, timestamp, and controller initiator.

## Bulk Key Revocation

Platform administrators can bulk revoke API keys by **user**, by **subscription**, or both. A verified SSO organization administrator can revoke another user's keys only within MaaS Subscriptions associated with an organization they administer; a username-only request is automatically constrained to that administered subscription set. A **dry-run** mode is available to preview how many keys would be revoked before committing.

## Organization Association and Subscription Names

API keys remain bound to the user who created them and to the `(MaaS Tenant, subscription name)` pair. MaaS does not add a runtime registry that distinguishes multiple incarnations of the same subscription name.

`MaaSSubscription.spec.organization.id` is an optional, non-empty string and a stable association for delegated administration. A legacy subscription can gain the field once, only after an administrator or provisioning process has verified that the existing keys and history really belong to that organization. After the field is set, it cannot be changed or removed. Omitting it preserves legacy behavior and grants no organization-administration permission. Organization administration does not grant inference access, API-key creation, or model access; owners and MaaSAuthPolicy subjects continue to control those paths independently. When set, the stable organization ID is the authoritative source for subscription-scoped `organization_id` telemetry; `tokenMetadata.organizationId` remains the legacy fallback.

Subscription names must be unique and must not be reused or reassigned within a MaaS Tenant, especially when subscriptions from multiple organizations share that Tenant. Reusing a name can expose the previous subscription's remaining key metadata and revocation scope to the new organization administrators, and historical usage may remain associated with that name. MaaS documents this limitation but does not automatically detect or prevent name reuse. Before assigning an organization to a legacy subscription, verify its key and history association, revoke or migrate any unrelated keys, and retain an audit record of the adoption decision.

### Upgrade and rollback

Install the updated `MaaSSubscription` CRD before deploying a controller or API version that reads `spec.organization.id`. The optional field leaves existing unmarked subscriptions valid and does not change owner checks, model access, inference grants, or key bindings.

For a supported rollback, roll back the controller or API workload while retaining the updated CRD. Older workloads ignore the organization field, and the association remains available if the deployment is rolled forward again. Do not replace the CRD with an older schema while association data must be preserved: an older schema can prune the field on later writes.

### Revoking All Keys for a User

Send a `POST` request to `/v1/api-keys/bulk-revoke` with the target username:

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/bulk-revoke" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{"username": "alice"}'
```

This updates the status of all API keys belonging to the specified user to `revoked` in the writable database. Validation rejects them after PostgreSQL replication lag when a read replica is configured, plus any brief Authorino cache delay. Without a read replica, the next validation request rejects them directly from the primary.

### Revoking All Keys for a Subscription

Revoke every active API key bound to a specific MaaSSubscription. This is useful when decommissioning a subscription or rotating all credentials for a particular access tier:

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/bulk-revoke" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{"subscription": "premium-simulator-subscription"}'
```

### Combined Scope (User + Subscription)

Revoke only a specific user's keys that are bound to a particular subscription:

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/bulk-revoke" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{"username": "alice", "subscription": "simulator-subscription"}'
```

### Dry-Run Mode

Preview how many keys would be revoked without actually revoking them. The response returns only the count — no key IDs are exposed. Set `dryRun: true` with any scope (username, subscription, or both).

**Dry-run by subscription:**

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/bulk-revoke" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{"subscription": "simulator-subscription", "dryRun": true}'
```

**Dry-run by username:**

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/bulk-revoke" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{"username": "alice", "dryRun": true}'
```

**Dry-run with combined scope:**

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/bulk-revoke" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{"username": "alice", "subscription": "simulator-subscription", "dryRun": true}'
```

**Response (same structure for all dry-run scopes):**

```json
{
  "revokedCount": 12,
  "message": "Dry run: 12 active key(s) would be revoked for subscription simulator-subscription",
  "dryRun": true
}
```

### Request Fields

| Field | Required | Description |
|-------|----------|-------------|
| `username` | Optional (at least one of `username` or `subscription` must be provided) | Target user whose keys should be revoked, as in the `username` field of the keys. For external OIDC users this can be the `sub` claim, see [User identity](../advanced-administration/external-oidc.md#user-identity). Regular users can only specify their own username; specifying another user requires platform-admin or organization-admin authorization. |
| `subscription` | Optional (at least one of `username` or `subscription` must be provided) | MaaSSubscription name or `namespace/name` alias whose bound keys should be revoked. Requires platform-admin authorization, or delegated authorization for that subscription. |
| `dryRun` | Optional | When `true`, returns the count of keys that would be revoked without performing any mutation. Default: `false`. |

### Authorization

!!! warning "Administrative privilege required"
    Subscription-scoped revocation requires platform-admin authorization or delegated subscription-admin authorization. Cross-user revocation requires platform-admin authorization, or delegated organization-admin authorization. A username-only delegated request is constrained to subscriptions in the administrator's organization and cannot affect another organization. Regular users can only revoke their own keys via `DELETE /v1/api-keys/{id}` or bulk revoke with their own username.

### Use Cases

- **Security incident response**: Immediately cut off access for a compromised account
- **User offboarding**: Revoke all keys when a user leaves the organization
- **Subscription decommission**: Revoke all keys bound to a subscription before removing it
- **Access tier migration**: Revoke keys for an old subscription after migrating users to a new one
- **Impact assessment**: Use dry-run to preview the blast radius before executing a bulk revoke
- **Policy enforcement**: Revoke keys that violate usage policies

---

## Group Membership Changes

API keys store the user's group membership at creation time. When a user's groups change (role changes, offboarding, etc.), their existing API keys retain the old group membership and permissions until revoked.

### When to Revoke Keys

Revoke all keys for a user immediately when:

- **User leaves the organization** - Offboarding requires immediate revocation
- **Role or group changes** - User moves to a different team or loses access to certain models
- **Security incident** - Compromised credentials or unauthorized access detected

Use the bulk revoke endpoint to revoke all keys for the affected user, then notify them to create new keys with updated permissions.

---

## Ephemeral Key Cleanup

Expired ephemeral keys are automatically deleted from the database by a **CronJob** (`maas-api-key-cleanup`) that runs every 15 minutes. This prevents unbounded accumulation of expired short-lived credentials.

### How It Works

1. The CronJob reads its projected `maas-api-cleanup` ServiceAccount token and sends an authenticated `POST /internal/v1/api-keys/cleanup` request to the maas-api Service
2. The endpoint deletes ephemeral keys that expired **more than 30 minutes ago** (grace period)
3. Regular (non-ephemeral) keys are **never** deleted by cleanup — they remain until manually revoked

### Grace Period

A 30-minute grace period after expiration ensures that recently-expired keys are not deleted while in-flight requests may still reference them. Only keys expired for longer than 30 minutes are removed.

### Security

The cleanup endpoint is cluster-internal only:

- It is registered under `/internal/v1/` and is **not exposed** on the external Service or Route
- Requests must present a bearer token for the `maas-api-cleanup` ServiceAccount; maas-api validates it with a Kubernetes `TokenReview` and rejects any other caller, so authentication is required at the endpoint itself
- A `NetworkPolicy` (`maas-api-cleanup-restrict`) further restricts cleanup pods to communicate only with `maas-api` and DNS, as defense in depth — it is not the sole access control

### Troubleshooting Cleanup

**Check CronJob status:**

```bash
oc get cronjob maas-api-key-cleanup -n <namespace>
oc get jobs -n <namespace> -l app=maas-api-cleanup --sort-by=.metadata.creationTimestamp
```

**View cleanup logs:**

```bash
# Latest CronJob run
oc logs job/$(oc get jobs -n <namespace> -l app=maas-api-cleanup \
  --sort-by=.metadata.creationTimestamp -o jsonpath='{.items[-1].metadata.name}') \
  -n <namespace>
```

**Manually trigger cleanup** (from an allowed pod or via oc exec):

```bash
oc exec deploy/maas-api -n <namespace> -- \
  curl -sf -X POST http://localhost:8080/internal/v1/api-keys/cleanup
```

Response: `{"deletedCount": N, "message": "Successfully deleted N expired ephemeral key(s)"}`

---

## Related Documentation

- **[API Key Management](../user-guide/api-key-management.md)**: User guide for creating and managing API keys
- **[Quota and Access Configuration](quota-and-access-configuration.md)**: Subscription setup and access control
