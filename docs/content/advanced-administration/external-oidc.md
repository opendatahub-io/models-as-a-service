# External OIDC Configuration

Configure an external OIDC identity provider (e.g., Keycloak, Entra ID) for token-based authentication alongside OpenShift TokenReview and API keys.

!!! info "Tech Preview"
    OIDC JWT validation is optional alongside `kubernetesTokenReview`. Model routes rely on API-key auth; the typical flow is authenticate at `maas-api`, mint an API key, then use that key for discovery and inference.

!!! note "Dashboard limitation"
    External OIDC users create API keys through the MaaS API (`curl` or other HTTP clients), not through the RHOAI Dashboard. The Dashboard path uses OpenShift OAuth (see [Authentication Modes](../concepts/auth-modes.md)).

## Configure OIDC

For **AITenant-managed tenants** (including the default tenant), set OIDC on the `AITenant` CR in the infrastructure namespace (`ai-tenants` by default):

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: AITenant
metadata:
  name: models-as-a-service   # or your tenant name for additional tenants
  namespace: ai-tenants
spec:
  oidc:
    issuerUrl: "https://keycloak.example.com/realms/maas"
    clientId: maas-api
    audience: maas-api
    accessTokenPurposeClaim: token_use
    accessTokenPurpose: access
    ttl: 300  # optional: JWKS cache TTL in seconds (default 300, minimum 30)
```

| Field | Required | Description |
|-------|----------|-------------|
| `issuerUrl` | Yes | OIDC issuer URL (must be HTTPS). Must serve `/.well-known/openid-configuration`. |
| `clientId` | Yes | OAuth2 client ID. Incoming tokens must carry an `azp` claim matching this value. |
| `audience` | No | Exact value required as the token `aud` string or as one element of its `aud` array. Required for delegated Grid administration. |
| `accessTokenPurposeClaim` | No | Simple claim name carrying the access-token purpose, such as `token_use`. Must be set with `accessTokenPurpose`; required for delegated Grid administration. |
| `accessTokenPurpose` | No | Exact value required in `accessTokenPurposeClaim`. Must be set with `accessTokenPurposeClaim`; required for delegated Grid administration. |
| `ttl` | No | JWKS cache duration in seconds (default `300`, minimum `30`). |
| `clientSecretRef` | No | `name` and `key` of a Secret in the tenant namespace holding the OIDC client secret for the consumer portal auth proxy. The tenant creates the Secret; ai-gateway-controller copies it next to the proxy and keeps the copy in sync. Register `https://<MaaS gateway hostname>/oauth2/callback` as the client's redirect URI. |
| `refreshInterval` | No | How often the consumer portal auth proxy refreshes the session access token, for example `4m` (the default). Must be shorter than the identity provider's access token lifetime. |

The controller propagates this configuration to the tenant's gateway-level `maas-gateway-auth` AuthPolicy in the gateway namespace. OIDC is **not** configured by patching route-level auth policies.

For **legacy unmanaged tenants** (not backed by an `AITenant`), configure `Tenant.spec.externalOIDC` with the same field semantics. During upgrade, existing `Tenant/default-tenant.spec.externalOIDC` values are migrated to `AITenant/models-as-a-service.spec.oidc` automatically.

### Audience and token purpose

`audience` and the access-token-purpose fields provide different, complementary
guarantees:

- `audience` requires MaaS to be an intended recipient of the token. It rejects
  otherwise valid tokens issued for another API or resource.
- `accessTokenPurposeClaim` and `accessTokenPurpose` require the JWT to be an
  access token rather than an ID token or another purpose-specific JWT. This
  protects against token-type confusion when a provider, shared audience, or
  misconfiguration allows more than one token type to carry the MaaS audience.
- `clientId` (`azp`) binds the token to the configured OAuth client, while
  `issuerUrl` (`iss`) binds it to the configured identity authority.

In a standard OIDC deployment, an ID token normally has the OAuth client as its
audience and an access token has the resource API as its audience. The purpose
check is therefore defense in depth and an explicit provider contract: it fails
closed if the configured purpose claim is missing or has the wrong value.

The purpose fields have these limits:

- They check a **JWT payload claim**, not the JOSE header. If a provider only
  expresses token type in the header, such as a header-only `typ` value, MaaS
  cannot enforce it with these fields; the provider must emit an equivalent
  mapper-controlled payload claim.
- The claim must be controlled by the IdP. A user-editable profile field or
  client-controlled value provides no security guarantee.
- The check does not replace signature, expiry, issuer, audience, or client
  validation, and it does not provide revocation, freshness, organization-role
  authorization, or theft protection.

Delegated Grid administration requires both an explicit audience and a purpose
claim/value pair. Legacy OIDC deployments may omit the optional fields during
migration, but those tokens do not satisfy the delegated-administration token
contract.

See [Authentication Modes](../concepts/auth-modes.md) for the full field alignment between `AITenant.spec.oidc` and `Tenant.spec.externalOIDC`, and [AITenant CRD](../reference/crds/ai-tenant.md) for the authoritative schema.

### Multi-tenant OIDC

Each `AITenant` can reference its own Gateway and OIDC provider. Tokens from one tenant's IdP are validated only against that tenant's gateway AuthPolicy — a token issued by tenant A's provider must not authenticate on tenant B's gateway.

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: AITenant
metadata:
  name: team-a
  namespace: ai-tenants
spec:
  gateway:
    name: team-a
  oidc:
    issuerUrl: "https://keycloak.example.com/realms/team-a"
    clientId: team-a-client
    ttl: 60  # team-a uses aggressive JWKS refresh
```

Subscription groups and model-policy groups for an organization must use qualified group values.

See [Multi-Tenant Setup](../install/multi-tenant-setup.md) and [Multi-Tenancy](../concepts/multi-tenancy.md).

### Group matching

A flat organization identity has an `org_id` claim beside its `groups` claim.
The gateway sends verified token claims in an identity envelope.
MaaS adds `<org_id>/` before each raw group for access checks.
For example, `users` becomes `42c3e46f-2477-44d7-a85b-d3b43f6b31fa/users`.
Use qualified group values in subscription and model policy rules.
MaaS keeps the original case, spaces, slashes, and punctuation.
MaaS reserves names that start with a canonical lowercase UUID and `/` for organization-qualified groups.
Raw token groups must not use that reserved prefix, including when the token has `org_id`; MaaS rejects such tokens.
The `/v1/me` endpoint returns the raw token groups.
Flat group values must not be empty, and each value must be unique.
The gateway accepts up to 128 groups. Each group can contain up to 256 bytes.
Flat groups use the allowlist `[A-Za-z0-9:#._/ -]`.
The gateway carries flat groups in the identity envelope.
MaaS stores the qualified groups with an API key created from a flat identity.
MaaS stores the qualified groups as PostgreSQL `TEXT[]` values.
MaaS reuses those saved values and does not add the organization prefix again.
The public API key response does not include the flag for exact matching.
OIDC groups without organization claims and OpenShift groups also keep the allowlist `[A-Za-z0-9:#._/ -]`.
MaaS still reserves names that start with a canonical lowercase UUID and `/`.
MaaS uses the same allowlist for every authenticated group, so every group that can authenticate can also mint an API key.

### User identity

MaaS identifies an external OIDC user by one claim of the token. API keys, `users` lists in `MaaSSubscription` and `MaaSAuthPolicy`, Kubernetes RBAC checks, per-user rate limits and usage data all use its value. Which claim it is depends on the tenant:

| Tenant | Claim |
|--------|-------|
| `AITenant` created on RHOAI 3.6.1 or later | `sub` |
| `AITenant` that existed before the upgrade to RHOAI 3.6.1, or replaces a legacy `Tenant` | `preferred_username`, or `sub` when the token has none. After RHOAI 3.5.7, the claim it used there |
| Legacy `Tenant` without an `AITenant` | `preferred_username`, or `sub` when the token has none |

Prefer `sub`. It is unique at the identity provider and does not change.

A tenant that uses `sub` needs the claim in the access token. MaaS refuses tokens without it. Keycloak 25 and later add it through the client scope `basic`, which must be assigned to the client.

On upgrade, the controller sets the annotation `maas.opendatahub.io/use-oidc-sub: "false"` on every existing `AITenant`, so nothing changes for its users. It does this once and records it in the `OIDCIdentityModeDefaulted` condition. If the annotation is refused, for example by an admission policy, the tenant keeps the login name and has an `OIDCIdentityModeNotRecorded` event.

- Tenants that have the condition from RHOAI 3.5.7 keep the claim they use there. RHOAI 3.6.0 starts on their database only after a manual repair. Keys created there, and until the rollout of the next release has finished, are owned by the login name.
- An `AITenant` that is deleted and created again counts as new. One whose `MaasTenantConfig` is created before it or together with it counts as existing.
- For a new tenant, the choice is only in the status, which backup tools such as Velero do not restore by default. Set the annotation to `"true"` on a tenant that uses `sub` before you back it up.

Before you switch a tenant to `sub`, check that its access tokens have the claim. This must not print `null`:

```bash
echo "$TOKEN" | jq -rR 'split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson | .sub'
```

Then remove the annotation:

```bash
kubectl annotate aitenant <name> -n ai-tenants maas.opendatahub.io/use-oidc-sub-
```

Set it to `"false"` to go back to the login name. If you keep the `AITenant` in Git, keep the annotation there too: a tool that replaces the object would remove it and switch the tenant.

Existing API keys are not changed by a switch:

- They keep working, and keep the owner they were created with.
- Their owners can no longer list or revoke them. A user owns the keys that were created with the same kind of identity: a login name, or a `sub` together with its issuer. They can create new keys. An administrator can still find the old keys with the `username` filter, or with `identityFormat` in `POST /v1/api-keys/search` (`name` for login names, `sub` for subjects), and revoke them.
- The same applies to keys that were created on RHOAI 3.6.0 in a tenant that uses `sub` on a later release.
- A change of `issuerUrl` has the same effect in a tenant that uses `sub`, because its keys belong to the `sub` of the old issuer.
- Add the `sub` values to `users` lists and RoleBindings before you switch. Keep the login names in `users` lists while old keys are in use. Entries for groups need no change.
- New keys start with new per-user rate-limit counters, and appear under the new name in usage data.

A key also stores the display name of its user and, when it is owned by a `sub`, the issuer of the token. They are returned as `displayName` and `issuer`. The display name is for information only. The issuer is part of the owner of the key: the same `sub` of another issuer does not own it.

## Authentication evaluation order

The gateway-level `maas-gateway-auth` AuthPolicy evaluates authenticators in priority order. A request succeeds when **any** matching authenticator validates the token:

| Priority | Authenticator | Token pattern |
|----------|---------------|---------------|
| 0 | API keys | `Bearer sk-oai-*` |
| 1 | OIDC JWT | `Bearer` JWT (when OIDC is configured) |
| 2 | OpenShift TokenReview | Other `Bearer` tokens |

OIDC is evaluated **before** OpenShift TokenReview so external IdP JWTs are validated against JWKS rather than being sent to the Kubernetes API server TokenReview endpoint (which would fail for Keycloak tokens).

## Verify configuration

1. Obtain a **user access token** from your IdP (authorization code, device, or password grant in lab environments). Do **not** use the OAuth2 client credentials grant — see [OAuth2 Client Credentials — out of scope](#oauth2-client-credentials-out-of-scope) below.

2. Call the MaaS management API:

```bash
curl -H "Authorization: Bearer <user-access-token>" \
  https://<maas-gateway-url>/maas-api/v1/models
```

If authentication succeeds, the API returns models available to the groups in your token. An empty list usually means the token is valid but the user has no matching subscription groups.

For Keycloak-specific IdP setup and token generation examples, see [Keycloak Configuration](https://github.com/opendatahub-io/models-as-a-service/blob/main/docs/samples/install/keycloak/README.md).

## JWKS Cache TTL

Authorino validates OIDC tokens by fetching the IdP's JWKS (JSON Web Key Set). The `ttl` field controls how long Authorino caches the key set before re-fetching.

| Field | Default | Minimum | Description |
|-------|---------|---------|-------------|
| `ttl` | 300 | 30 | JWKS cache duration in seconds. CRD validation enforces the minimum; the controller also rejects values below 30 at reconcile time. |

**Choosing a TTL value:**

- **Lower TTL** (30-60s): faster key rotation propagation, more frequent JWKS fetches.
- **Default TTL** (300s): balanced for most deployments.
- **Higher TTL** (600-3600s): reduced load on the IdP, but key rotations take longer to propagate.

### IdP Outage Behavior

When the IdP becomes unreachable:

- Authorino continues using the **last successfully cached JWKS** indefinitely. Existing tokens signed with cached keys keep working.
- The `ttl` controls refresh frequency, not cache expiration. Authorino does not evict cached keys on TTL expiry if the refresh fails.
- Tokens signed with keys that were **never cached** (e.g., a key added to the IdP after the last successful fetch) will fail validation until the IdP is reachable again.

In multi-tenant deployments, each tenant configures `ttl` independently on its owning `AITenant`. The controller applies the per-tenant TTL to that tenant's gateway-level AuthPolicy.

## Monitoring

Two PrometheusRule alerts monitor gateway authentication health. They cover all auth methods (OIDC/JWT, API key, TokenReview) because Authorino's `auth_server_authconfig_response_status` does not carry evaluator-level labels. They are deployed by `scripts/observability/install-observability.sh` (not by the kustomize base).

| Alert | Condition | Severity |
|-------|-----------|----------|
| `MaaSAuthorinoAuthenticationHighFailureRate` | >10% of auth attempts return `UNAUTHENTICATED` over 5m | warning |
| `MaaSAuthorinoAuthenticationHighLatency` | P95 auth latency >2s over 5m | warning |

**Common causes of high failure rate:**

- IdP (Keycloak/OIDC provider) is down or unreachable
- JWKS endpoint unreachable (network policy, DNS)
- Expired or revoked tokens in client applications
- Incorrect `clientId` in the `AITenant` CR
- Token `azp` claim does not match configured `clientId`

**Common causes of high latency:**

- Slow IdP response times
- Network latency to JWKS endpoint
- Consider increasing `ttl` if the IdP is slow but reliable

See [Metrics & Dashboards](../observability/metrics-and-dashboards.md) for all Authorino metrics.

## Troubleshooting: OIDCReady condition

The MaaS controller probes the issuer's discovery document and JWKS endpoint and reports the outcome as the `OIDCReady` condition on the `AITenant`. It is re-probed every 5 minutes while the condition is `False` (every 30 seconds while `Unknown`), so issuer recovery and trusted-CA fixes are picked up without editing the `AITenant`. A `True` condition is not re-probed on a timer: it is refreshed whenever the `AITenant` is reconciled (for example after a spec change or a `MaasTenantConfig` update). A transition to `False` also emits a warning event (visible in `oc describe`). `OIDCReady` is independent of `Ready`: API-key access keeps working during an OIDC outage, so an OIDC failure never marks the tenant degraded.

```sh
oc get aitenant <name> -n <ns> -o jsonpath='{.status.conditions[?(@.type=="OIDCReady")]}'
```

| Status | Reason | Meaning | Fix |
|--------|--------|---------|-----|
| True | `Available` | Discovery and JWKS are reachable, issuer matches | Nothing. |
| False | `ClientConfigIncomplete` | `clientId` empty, or the `clientSecretRef` Secret is missing or lacks the key | Set the client ID / fix the Secret. |
| False | `IssuerUnreachable` | DNS failure, connection refused, timeout — or blocked egress | Check DNS and the IdP; in restricted environments, allow maas-controller egress to the issuer (NetworkPolicy, as for Authorino's JWKS fetch). |
| False | `TLSUntrusted` | The TLS certificate of the issuer or of its `jwks_uri` endpoint failed verification: unknown CA, expired, or hostname mismatch | Check both certificates' expiry and hostnames (the controller log has the exact error). For an unknown CA, add it to the DSCInitialization `spec.trustedCABundle.customCABundle`; picked up within ~5 minutes. |
| False | `DiscoveryFailed` | Discovery endpoint returned non-200 or invalid JSON | Check the issuer URL and the IdP. |
| False | `IssuerMismatch` | Discovery `issuer` does not match `spec.oidc.issuerUrl` (trailing `/` ignored) | Correct `spec.oidc.issuerUrl`. |
| False | `JWKSUnavailable` | `jwks_uri` missing, non-200, or no keys | Check the IdP's JWKS endpoint. |
| Unknown | `ClientConfigCheckFailed` | The controller could not read the `clientSecretRef` Secret (API server or RBAC error, not a missing Secret) | Check the maas-controller log and its read access to Secrets in the tenant namespace. Retried every 30 seconds. |
| Unknown | `TrustedCABundleCheckFailed` | The controller could not read the `MaasTenantConfig` or the `odh-trusted-ca-bundle` ConfigMap, so it did not probe the issuer | Check the maas-controller log and its read access. Retried every 30 seconds. |

**Known limitations:** a wrong client **secret value** cannot be detected by probing (it only fails at token exchange), and the condition reports **issuer health, not the auth proxy's own health** — `OIDCReady=True` beside a crash-looping proxy is possible. Proxy health is reported separately by the AI Gateway controller's `ConsumerPortalProxyReady` condition.

## Security controls and responsibilities

This table covers the non-functional security requirements (NFRs) raised during GA refinement. Each row states who enforces the control and what an operator needs to know.

| NFR | Enforced by | Details |
|-----|-------------|---------|
| **JWKS cache policy** | MaaS controller + Authorino | `ttl` is propagated from the `AITenant` (or legacy `Tenant`) CR to Authorino's `jwt.ttl` field. Minimum 30 s enforced server-side in the controller (independent of CRD admission validation). See [JWKS Cache TTL](#jwks-cache-ttl) above. |
| **Client secret handling** | Not applicable | MaaS external OIDC uses **JWT bearer validation only**. Tokens are validated against the IdP's public JWKS. No `client_secret` is required or stored at runtime. The `clientId` field is configuration, not a credential. |
| **Issuer and OAuth client binding (`iss`/`azp` claims)** | MaaS controller (gateway AuthPolicy) | The generated `maas-gateway-auth` AuthPolicy requires `auth.identity.iss == issuerUrl` and `auth.identity.azp == clientId` for external JWTs. Tokens from another issuer or OAuth client are rejected with 403. OpenShift TokenReview identities use their existing user-object path and are not selected by this rule. |
| **Audience and token purpose (`aud`/purpose claim)** | MaaS controller (gateway AuthPolicy) | When configured, the same rule requires the intended `aud` value and configured access-token purpose. Delegated Grid administration requires both checks. Legacy OIDC deployments can omit these optional fields during migration. |
| **OIDC group claim handling** | MaaS controller (gateway AuthPolicy) + maas-api | The gateway sends flat organization groups in the verified identity envelope. MaaS compares the qualified values without changing them. MaaS maps each group to `<org_id>/<group>`. `/v1/me` returns the raw groups. The gateway rejects empty or duplicate flat groups and groups longer than 256 bytes. OIDC groups without organization claims and OpenShift groups keep the allowlist `[A-Za-z0-9:#._/ -]`. MaaS reserves names that start with a canonical lowercase UUID and `/` for organization-qualified groups. MaaS uses the same allowlist for every authenticated group, so every group that can authenticate can also mint an API key. The gateway rejects client copies of `X-MaaS-Exact-Groups`. |
| **SSRF on issuer URL** | CRD validation + Authorino HTTP client | The CRD enforces `^https://\S+$` on `issuerUrl`, blocking plain HTTP and empty URLs at admission time. Blocking of private IPs and loopback addresses in JWKS fetch is the responsibility of the Authorino HTTP client (outside MaaS). Operators in restricted environments should use network policies to constrain Authorino's egress. |
| **Rate limiting on auth paths** | Kuadrant TokenRateLimitPolicy (model inference only) | The `gateway-default-deny` TRLP enforces a 0-token default on model inference routes and **explicitly excludes** `/maas-api` management paths. Authorino's internal JWKS refresh is not exposed as an external endpoint and is not subject to per-request rate limiting. If high-volume IdP calls are a concern, increase `ttl` to reduce refresh frequency. |
| **Authentication audit trail** | Authorino metrics + PrometheusRule alerts | `auth_server_authconfig_response_status` provides aggregate counts by status (`OK`, `UNAUTHENTICATED`, `UNAUTHORIZED`). The `MaaSAuthorinoAuthenticationHighFailureRate` alert fires on sustained failure rates above 10%. Per-request auth decision logging requires capturing Authorino's structured log output at debug/info level outside MaaS. |

### OAuth2 Client Credentials — out of scope

The **OAuth2 Client Credentials** (`grant_type=client_credentials`) flow is **not supported** in this GA release. MaaS external OIDC targets interactive/bearer JWT flows where end users authenticate against their corporate IdP and present access tokens. Machine-to-machine use cases should use [API keys](../concepts/api-key-authentication.md) or a broker IdP that exchanges client credentials for bearer tokens compatible with the OIDC JWT path.

## See Also

- [Authentication Modes](../concepts/auth-modes.md) — Dashboard vs standalone OIDC paths
- [Keycloak Configuration](https://github.com/opendatahub-io/models-as-a-service/blob/main/docs/samples/install/keycloak/README.md) — IdP setup and token generation
- [AITenant CRD](../reference/crds/ai-tenant.md) — Platform context including OIDC
- [API Key Management](../user-guide/api-key-management.md) — Minting keys after OIDC authentication
