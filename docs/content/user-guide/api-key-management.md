# API Key Management

This guide explains how to create and manage API keys for accessing models through the MaaS platform.

!!! tip "API keys for model access"
    The platform uses **API keys** (`sk-oai-*`) stored in PostgreSQL for programmatic access. Create keys via `POST /v1/api-keys` (authenticate with your OpenShift token) and use them with the `Authorization: Bearer` header. Each key is bound to one MaaSSubscription at creation time.

!!! note "Prerequisites"
    This document assumes your administrator has configured subscriptions (MaaSAuthPolicy, MaaSSubscription) that grant you access to models.

---

## Creating API Keys

### Get Your OpenShift Token

First, obtain your OpenShift authentication token:

```bash
OC_TOKEN=$(oc whoami -t)
```

### Set Platform URL

Get the MaaS API URL for your cluster:

```bash
CLUSTER_DOMAIN=$(kubectl get ingresses.config.openshift.io cluster -o jsonpath='{.spec.domain}')
MAAS_API_URL="https://maas.${CLUSTER_DOMAIN}"
```

### Create an API Key

Create a new API key with a name, description, expiration and labels:

```bash
API_KEY_RESPONSE=$(curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys" \
  -H "Authorization: Bearer ${OC_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "my-api-key", 
    "description": "Key for model access",
    "expiresIn": "90d",
    "labels": {
      "cmdb_id": "AST123456",
      "cost_center": "CC-DATA-001",
      "environment": "production",
      "acme.inc/project_code": "PROJ-ML-2024",
      "owner_email": "ml-team@acme.inc",
      "owner": "alice"
    }
    }' \
  )

API_KEY=$(echo $API_KEY_RESPONSE | jq -r .key)
echo "API Key: ${API_KEY}"
```

!!! warning "API key shown only once"
    The plaintext API key is returned **only at creation time**. Store it securely when displayed. If you lose it, you must create a new key.

!!! tip "TLS certificate errors"
    If `curl` returns `curl: (60) SSL certificate problem`, see [Troubleshooting - TLS Certificate Validation](../install/troubleshooting.md#tls-certificate-validation).

**Request body fields:**

| Field | Required | Description |
|-------|----------|-------------|
| `name` | Yes | Human-friendly name for the key (e.g., "production-bot") |
| `description` | No | Optional description |
| `expiresIn` | No | Key expiration duration. See [Expiration Format](#expiration-format) below. Omit to use configured maximum (typically 90 days). |
| `subscription` | No | MaaSSubscription name to bind. Omit to auto-select highest priority. |
| `ephemeral` | No | Set to `true` for short-lived keys (max 1 hour). See [Ephemeral Keys](#ephemeral-keys). |
| `labels` | No | A JSON-formatted key/value pair for attaching labels to API keys that assist in API-key management. See below for formatting rules. |

**Full Request/Response Example:**

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys"   -H "Authorization: Bearer ${OC_TOKEN}"   -H "Content-Type: application/json"   -d '{
    "name": "my-api-key", 
    "description": "Key for model access",
    "expiresIn": "90d",
    "labels": {
      "cmdb_id": "AST123456",
      "cost_center": "CC-DATA-001",
      "environment": "production",
      "acme.inc/project_code": "PROJ-ML-2024",
      "owner_email": "ml-team@acme.inc",
      "owner": "alice"
    }
    }' | jq
```

```json
{
  "key": "<REDACTED_API_KEY>",
  "keyPrefix": "<REDACTED_KEY_PREFIX>",
  "id": "c2011e55-bd97-41e6-aab7-1b8ff6713d95",
  "name": "my-api-key",
  "subscription": "simulator-subscription",
  "createdAt": "2026-07-12T00:18:52Z",
  "expiresAt": "2026-10-10T00:18:52Z",
  "ephemeral": false,
  "labels": {
    "acme.inc/project_code": "PROJ-ML-2024",
    "cmdb_id": "AST123456",
    "cost_center": "CC-DATA-001",
    "environment": "production",
    "owner": "alice",
    "owner_email": "ml-team@acme.inc"
  }
}
```

**Label constraints**

- **Key format:** Label keys follow Kubernetes label syntax: optional DNS subdomain prefix (a-zA-Z0-9?/) plus a name of alphanumerics, dots, underscores, and hyphens (must start/end alphanumeric). Examples: environment, app.kubernetes.io/name.
- **Label creation:** Labels are ephemeral and can only be defined during API-key creation. This ensures strong auditability.
- **Maximum entries:** The maximum number of labels is 50.
- **Key length:** Maximum label key length is 128 characters.
- **Value length:** Maximum label value length is 1024 characters.

### Subscription Binding

Each API key binds to one MaaSSubscription at creation, determining which models you can access and what rate limits apply.

- **Automatic** (omit `subscription`): Platform selects your highest-priority subscription
- **Explicit** (set `subscription`): Bind to a specific subscription by name

The response includes the bound `subscription` name.

!!! info "Learn more"
    For technical details, see [API Key Authentication](../concepts/api-key-authentication.md#subscription-binding-and-priority).

---

## Managing Your API Keys

### Listing Your Keys

Search for your API keys with options payload:

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/search" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{
    "filters": {
      "status": ["active"],
      "labelsContain": {
        "owner": "alice"
      }
    },
    "sort": {
      "by": "created_at",
      "order": "desc"
    },
    "pagination": {
      "limit": 10,
      "offset": 0
    }
  }' | jq .
```

Search by multiple label fields (AND logic):

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/search" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{
    "filters": {
      "labelsContain": {
        "environment": "production",
        "acme.inc/project_code": "PROJ-ML-2024"
      }
    }
  }' | jq
```

A verified SSO organization administrator can search other users' keys in a subscription they administer. Supplying `filters.subscription` limits the search to that subscription; omitting it returns the union of all subscriptions the administrator administers.

**Request options:**

| Field | Description |
|-------|-------------|
| `filters.username` | Filter by username. Admin-only; non-admin users can search only their own keys. For users of an external OIDC provider this can be the `sub` claim of their token, see [User identity](../advanced-administration/external-oidc.md#user-identity). |
| `filters.identityFormat` | Filter by what the username of a key is: `sub` for the `sub` claim of an external OIDC user, `name` for a login name or an OpenShift user name |
| `filters.subscription` | Filter by MaaS Subscription name or `namespace/name` alias. When omitted, delegated subscription administrators search all subscriptions they administer. |
| `filters.status` | Filter by one or more statuses: `active`, `revoked`, `expired` |
| `filters.includeEphemeral` | Include ephemeral keys (default: false) |
| `filters.labelsContain` | Filter by one or more key/value pairs. Multiple labels are treated as an AND in the filter. |
| `sort.by` | Sort field: `created_at` (default), `expires_at`, `last_used_at`, or `name` |
| `sort.order` | Sort order: `desc` (default) or `asc` |
| `pagination.limit` | Number of results per page (default: 50, max: 100) |
| `pagination.offset` | Offset for pagination (default: 0) |

### Get Key Details

Get metadata for a specific key by ID:

```bash
KEY_ID="550e8400-e29b-41d4-a716-446655440000"
curl -sS "${MAAS_API_URL}/maas-api/v1/api-keys/${KEY_ID}" \
  -H "Authorization: Bearer $(oc whoami -t)" | jq .
```

**Response:**

```json
{
  "id": "550e8400-e29b-41d4-a716-446655440000",
  "name": "my-api-key",
  "description": "Key for model access",
  "username": "admin",
  "subscription": "simulator-subscription",
  "tenant": "models-as-a-service",
  "creationDate": "2026-07-12T01:27:45Z",
  "expirationDate": "2026-10-10T01:27:45Z",
  "status": "active",
  "ephemeral": false,
  "labels": {
    "acme.inc/project_code": "PROJ-ML-2024",
    "cmdb_id": "AST123456",
    "cost_center": "CC-DATA-001",
    "environment": "production",
    "owner": "alice",
    "owner_email": "ml-team@acme.inc"
  }
}
```

Keys of external OIDC users also have a `displayName`, because their `username` can be a `sub` claim, and in that case the `issuer` of the token.

---

## Key Expiration

When a key expires, validation requests return `valid: false` and the key's status changes to `"expired"`. You must create a new key to continue access.

**Best practices:**

- **Stable integrations**: Long TTL (90d or platform maximum)
- **Security-conscious environments**: Short TTL (30d or less) with regular rotation
- **Temporary access**: Ephemeral keys (≤1h) for demos, testing, or playground sessions

### Expiration Format

The `expiresIn` field accepts duration strings in multiple formats:

**String format with units:**

| Unit | Examples | Description |
|------|----------|-------------|
| `d` | `"1d"`, `"30d"`, `"90d"`, `"1.5d"` | Days (24 hours each) |
| `h` | `"1h"`, `"6h"`, `"24h"`, `"2.5h"` | Hours |
| `m` | `"30m"`, `"90m"`, `"120m"` | Minutes |
| `s` | `"60s"`, `"3600s"` | Seconds |
| Combined | `"2h30m"`, `"1h45m30s"` | Multiple units (no spaces) |

**Numeric format (seconds):**

When passed as a JSON number (not a string), the value is interpreted as **seconds**. E.g. the following `expiresIn: 86400` is one day (24 * 60 * 60):

```json
{
  "expiresIn": 86400
}
```

**Validation rules:**

- **Minimum**: Any positive duration (e.g., `"1s"` is valid, though not practical)
- **Maximum for regular keys**: Configured platform maximum
- **Maximum for ephemeral keys**: 1 hour
- **Omitted** (i.e. `expiresIn` not sent): Keys still expire; there is no indefinite default.
  - **Ephemeral keys**: **1 hour**.
  - **Regular keys**: Omitting `expiresIn` will default to the maximum expiration days value. The maximum expiration value is set by either:
    - Setting the value in [`MaasTenantConfig.spec.apiKeys.maxExpirationDays`](../install/maas-setup.md#maastenantconfig-cr), or 
    - When deploying a standalone maas-api instance you can also set this maximum allowed lifetime via the `API_KEY_MAX_EXPIRATION_DAYS` environment variable.

### Examples:
```bash
# 6 hours
curl ... -d '{"name": "key-6h", "expiresIn": "6h"}' ...

# 90 minutes
curl ... -d '{"name": "key-90m", "expiresIn": "90m"}' ...

# 1.5 days (36 hours)
curl ... -d '{"name": "key-1.5d", "expiresIn": "1.5d"}' ...

# Use platform maximum (omit expiresIn)
curl ... -d '{"name": "key-max"}' ...

# Numeric format: 7 days as seconds
curl ... -d '{"name": "key-7d", "expiresIn": 604800}' ...
```

!!! warning: "There are no permanent keys."  
    All API keys must have an expiration. There is no option to create a permanent, never-expiring key. Use the maximum allowed duration for long-lived integrations.

---

## Revoking Keys

### Revoke a Single Key

```bash
KEY_ID="550e8400-e29b-41d4-a716-446655440000"
curl -sS -X DELETE "${MAAS_API_URL}/maas-api/v1/api-keys/${KEY_ID}" \
  -H "Authorization: Bearer $(oc whoami -t)"
```

Revocation takes effect immediately on the writable database. If a cluster-local read
replica is configured, validation observes it after PostgreSQL replication lag plus any
brief Authorino cache delay.

### Revoke All Your Keys

Revoke all active keys for your user:

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys/bulk-revoke" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{
    "username": "'"$(oc whoami)"'"
  }' | jq .
```

**Response:**

```json
{
  "revokedCount": 5,
  "message": "Successfully revoked 5 active API key(s) for user alice"
}
```

**When to revoke all keys:**
- Security incident (compromised credentials)
- Your groups changed and you need fresh group membership
- Rotating all credentials as part of security policy

!!! note "Administrator bulk revocation"
    Administrators can revoke keys for any user or for an entire subscription. See [API Key Administration](../configuration-and-management/api-key-administration.md#bulk-key-revocation) for organization-scoped user revocation, subscription-scoped revocation, dry-run mode, and combined user+subscription scope.

---

## Ephemeral Keys

Ephemeral keys are short-lived credentials for temporary access (e.g., playground sessions, demos).

**Differences from regular keys:**

| Property | Regular Key | Ephemeral Key |
|----------|-------------|---------------|
| Default expiration | Configured maximum (e.g., 90 days) | 1 hour |
| Maximum expiration | Configured maximum | 1 hour |
| Name required | Yes | No (auto-generated if omitted) |
| Visible in default search | Yes | No (`includeEphemeral: true` required) |
| Auto-cleanup | No | Yes (30-minute grace after expiry) |

**Create an ephemeral key:**

```bash
curl -sS -X POST "${MAAS_API_URL}/maas-api/v1/api-keys" \
  -H "Authorization: Bearer $(oc whoami -t)" \
  -H "Content-Type: application/json" \
  -d '{"ephemeral": true, "expiresIn": "30m"}' | jq .
```

Expired ephemeral keys are automatically cleaned up by a CronJob. See [API Key Administration](../configuration-and-management/api-key-administration.md#ephemeral-key-cleanup) for details.

---

## Frequently Asked Questions

**Q: My subscription access is wrong. How do I fix it?**

A: Your access is determined by your group membership at the time the API key was created. Those groups are stored with the key. If your groups have changed, create a new API key to pick up the new membership.

---

**Q: What happens if my group membership changes after I create an API key?**

A: API keys store your groups and bound subscription name at creation time. If your group membership changes, the key retains the **old** groups until it is revoked. To pick up new groups or a different subscription, revoke the old key and create a new one.

For technical details, see [Group Membership Snapshots](../concepts/api-key-authentication.md#group-membership-snapshots).

---

**Q: What if two MaaSSubscriptions use the same `spec.priority`?**

A: API key mint and subscription selection use a deterministic order when priorities tie (e.g. token limit, then name). Operators should still assign distinct priorities when possible. The MaaSSubscription controller sets status condition `SpecPriorityDuplicate` and logs when another subscription shares the same priority—use that to clean up configuration.

---

**Q: What's the difference between my OpenShift/OIDC token and an API key?**

A: Your **OpenShift/OIDC token** is your identity token from authentication. An **API key** is a long-lived credential created via `POST /v1/api-keys` and stored as a hash in PostgreSQL. The API passes your `Authorization` header as-is to each model endpoint, so use whichever credential type the model route accepts. In the current interim OIDC rollout, use the OIDC token to mint an API key first, then use that key for `/v1/models` and inference.

---

**Q: How long should my API keys be valid for?**

A: For interactive use or long-running integrations, keys with long TTL (e.g., 90d) or the default maximum are common. For higher security, use shorter TTLs (e.g., 30d) and rotate keys periodically.

---

**Q: Can I have multiple active API keys at once?**

A: Yes. Each call to `POST /v1/api-keys` creates a new, independent key. You can list and manage them via `POST /v1/api-keys/search` or `GET /v1/api-keys/{id}`.

---

**Q: What happens if the maas-api service is down?**

A: You will not be able to create or validate API keys. Inference requests that use API keys will fail until the service is back.

---

**Q: Can I use one API key to access multiple different models?**

A: Yes. Your API key is bound to a subscription at creation time. If that subscription provides access to multiple models, a single key works for all of them. To access models from a different subscription, create a new API key bound to that subscription.

---

**Q: Where is my API key stored?**

A: Only the SHA-256 hash of your key is stored in PostgreSQL. The plaintext key is returned once at creation and is never stored. If you lose it, you must create a new key.

---

## Next Steps

- **[Model Discovery](model-discovery.md)** - List available models

## Related Documentation

- **[Inference](inference.md)** - Make inference requests with your API key
- **[API Key Authentication](../concepts/api-key-authentication.md)** - Technical deep dive into how authentication works
- **[API Key Administration](../configuration-and-management/api-key-administration.md)** - For administrators: bulk revocation and cleanup operations
- **[Access and Quota Overview](../concepts/subscription-overview.md)** - How policies and subscriptions work together
