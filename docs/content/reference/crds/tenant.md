# MaasTenantConfig

Configures MaaS-specific tenant settings. `MaasTenantConfig` is a namespace-scoped singleton; the resource name must be `default-tenant` (enforced by CEL validation).

Platform context such as Gateway and external OIDC belongs to [`AITenant`](ai-tenant.md). `MaasTenantConfig` owns MaaS runtime configuration such as API key policy and telemetry settings. The legacy `Tenant` CRD remains installed during the migration window so existing `Tenant/default-tenant` objects can be copied into `MaasTenantConfig/default-tenant`; the migrated legacy objects themselves are temporary.

## Multi-Tenant Deployment

In multi-tenant deployments, each tenant has one `MaasTenantConfig` in its tenant namespace:

| Tenant Type | Config Namespace | Config Name | maas-api Deployment | Created By |
|-------------|------------------|-------------|---------------------|------------|
| Default | `models-as-a-service` | `default-tenant` | `maas-api` (infra namespace) | Default AITenant bootstrap |
| Additional | `ai-tenant-{tenantID}` | `default-tenant` | `maas-api-{tenantID}` (infra namespace) | AITenant reconciler |

Key points:

- All `MaasTenantConfig` resources are named `default-tenant` within their namespace.
- The default `MaasTenantConfig/default-tenant` is created or adopted by `AITenant/models-as-a-service`.
- Additional tenant configs are created by the AITenant reconciler, which provisions the tenant namespace and config object.
- maas-api Deployments are created in the infrastructure namespace (AUTO-derived by default: `odh-ai-gateway-infra` for ODH or `redhat-ai-gateway-infra` for RHOAI). See [Infrastructure Namespace Migration](../../configuration-and-management/infra-namespace-migration.md) for details.
- Each tenant has an isolated maas-api instance for API key and subscription management.
- `MaasTenantConfig` resources for additional tenants have the finalizer `maas.opendatahub.io/tenant-cleanup`.
- For AITenant-managed tenants, Gateway comes from `AITenant.status.gatewayRef`; OIDC comes from `AITenant.spec.oidc`.

See [AITenant CRD](ai-tenant.md) for creating additional tenants.

---

## Spec

### MaasTenantConfigSpec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| apiTranslation | TenantAPITranslationConfig | No | Permission for the API translation directions supported by the installed Praxis dataplane; default off |
| apiKeys | TenantAPIKeysConfig | No | Configuration for API key management |
| telemetry | TenantTelemetryConfig | No | Telemetry and metrics collection configuration |
| maasApi | MaasAPIConfig | No | Replica count and resource configuration for the maas-api Deployment |
| payloadProcessing | PayloadProcessingConfig | No | Replica count, autoscaling, and resource configuration for the payload-processing Deployment |
| payloadPreProcessing | PayloadProcessingConfig | No | Replica count, autoscaling, and resource configuration for the payload-pre-processing Deployment |
| batch | TenantBatchConfig | No | Settings for the Batch API paths served through the tenant Gateway; see [TenantBatchConfig](#tenantbatchconfig) |
| responses | TenantResponsesConfig | No | Responses tools for this tenant. Has no effect unless [`AITenant`](ai-tenant.md) `spec.responses.enabled` is true. `webSearch` enables the hosted `web_search` tool: `provider` (`Brave`, `Tavily` or `You`) and `credentialSecretRef` (`name` and `key` of a Secret in this namespace holding the provider API key). When `webSearch` is omitted, requests that select the tool are rejected. The tenant-admin Role does not grant access to Secrets. No controller acts on this field yet. |

---

## TenantAPITranslationConfig

`spec.apiTranslation.enabled` permits only translation flows explicitly
supported by the installed AI Gateway Controller and Praxis ExtProc image. It
defaults to off when omitted. An omitted `enabled`, explicit `false`, and
explicit `true` remain distinct inputs while maas-controller migrates a
recognized RHOAI 3.5 IPP ConfigMap.

This is a tenant permission for the translation flows supported by the
installed dataplane; it does not choose a translator. The shared post-auth
flow is **Anthropic Messages client → OpenAI Chat Completions backend**, scoped
to `/v1/messages`. The ExternalModel flow is **OpenAI Chat Completions client
→ selected Anthropic Messages provider**. For ExternalModels,
`intelligent_route` selects the provider first, and that provider's trusted
profile determines whether translation runs. An OpenAI-compatible provider
remains pass-through.

Anthropic `messages` bindings, Azure OpenAI bindings, and bindings whose
`targetModel` differs from the model's client-facing name require this
permission; without it ai-gateway-controller skips them with reason
`APITranslationDisabled`. A binding's `path` also takes effect only with it,
but is not flagged. See
[External Model Setup](../../install/external-model-setup.md#api-translation).

The shared translator stays strict for Anthropic-only fields that Chat
Completions cannot represent. Requests using `cache_control` prompt-caching
markers or extended-thinking fields are rejected with a client error; this
Phase 1 renderer does not opt into lossy feature removal. Claude Code may send
those fields, so enabling the setting alone does not establish Claude Code
compatibility.

```yaml
spec:
  apiTranslation:
    enabled: true
```

During an IPP → Praxis migration, an active Anthropic `messages` ExternalModel
binding does not block cleanup while this field is `true`, whether an operator
set it or maas-controller wrote it for a recognized RHOAI 3.5 IPP ConfigMap.
Setting it to `false` is an explicit decision to accept the compatibility loss
described in the [3.6 upgrade guide](../../migration/upgrade-to-3.6.md#ipp-praxis-api-translation-migration).
It does not mean that a legacy transform was preserved, and it also turns off
`targetModel` and provider `path` rewriting for every ExternalModel and the
Anthropic `messages` profile.

---

## MaasAPIConfig

`spec.maasApi` controls replica count and resource overrides for the tenant's maas-api Deployment.

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| replicas | int32 | No | 1 | Sets the Deployment `spec.replicas`. Spec-based replicas take precedence over the `maas.opendatahub.io/maas-api-replicas` annotation. When neither is set, the base manifest default applies. Valid range: 1–100. |
| resources | [ResourceRequirements](https://kubernetes.io/docs/reference/kubernetes-api/core/pod-v1/#resources) | No | requests: 128Mi/100m, limits: 256Mi/500m | Overrides the resource requests and limits for the maas-api container. When set, replaces the entire resource block (full replacement, not merge). Resource claims are not supported. |

### Resource Overrides

Use `resources` to override the default container resource requests and limits for the maas-api container. When set, the entire resource block is replaced (not merged with defaults). When not set, the base manifest defaults are used. Only `requests` and `limits` are accepted; resource claims are not supported.

```yaml
spec:
  maasApi:
    replicas: 2
    resources:
      requests:
        memory: "256Mi"
        cpu: "200m"
      limits:
        memory: "1Gi"
        cpu: "1"
```

---

## PayloadProcessingConfig

`spec.payloadProcessing` controls replica count, autoscaling, and resource limits for the tenant's payload-processing Deployment.

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| replicas | int32 | No | 1 | Sets the Deployment `spec.replicas`. When `autoscaling` is also configured, this value becomes the HPA `minReplicas` floor instead. Valid range: 1–100. |
| autoscaling | PayloadProcessingAutoscaling | No | - | Presence of this section enables HPA-based autoscaling for payload-processing pods. |
| resources | [ResourceRequirements](https://kubernetes.io/docs/reference/kubernetes-api/core/pod-v1/#resources) | No | requests: 128Mi/100m, limits: 512Mi/1 | Overrides the resource requests and limits for the payload-processing container. When set, replaces the entire resource block (full replacement, not merge). Resource claims are not supported. |

### PayloadProcessingAutoscaling

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| maxReplicas | int32 | No | 10 | HPA `maxReplicas`. Valid range: 1–100. |
| targetCPUUtilization | int32 | No | 70 | HPA target CPU utilization percentage. Valid range: 1–100. |
| targetMemoryUtilization | int32 | No | 80 | HPA target memory utilization percentage. Valid range: 1–100. |

When autoscaling is enabled:
- `spec.payloadProcessing.replicas` (if set) becomes the HPA `minReplicas` floor instead of directly setting `spec.replicas` on the Deployment.
- The HPA manages the Deployment's replica count based on CPU and memory utilization thresholds.
- Scale-down uses a 300s stabilization window and a 25%/60s policy to prevent flapping.
- Scale-up reacts immediately (0s stabilization) with up to 100%/15s or 4 pods/15s (whichever is higher).

Remove the `autoscaling` section to disable autoscaling. The HPA will be removed and the Deployment will revert to static replica management via `spec.payloadProcessing.replicas`.

### Resource Overrides

Use `resources` to override the default container resource requests and limits for the payload-processing container. When set, the entire resource block is replaced (not merged with defaults). When not set, the base manifest defaults are used. Only `requests` and `limits` are accepted; resource claims are not supported.

If autoscaling is enabled, `resources.requests.cpu` and `resources.requests.memory` must both be specified when overriding resources. Incomplete overrides are rejected and the manifest defaults are preserved. Because `resources` replaces the entire block, a limits-only override removes existing requests. That can cause `FailedGetResourceMetric` for the affected HPA metric; another valid metric may still drive scaling.

```yaml
spec:
  payloadProcessing:
    replicas: 2
    resources:
      requests:
        memory: "256Mi"
        cpu: "200m"
      limits:
        memory: "2Gi"
        cpu: "2"
```

---

## PayloadPreProcessingConfig

`spec.payloadPreProcessing` controls replica count, autoscaling, and resource limits for the tenant's payload-pre-processing Deployment. It uses the same shape as [`PayloadProcessingConfig`](#payloadprocessingconfig).

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| replicas | int32 | No | 1 | Sets the Deployment `spec.replicas`. When `autoscaling` is also configured, this value becomes the HPA `minReplicas` floor instead. Valid range: 1–100. |
| autoscaling | PayloadProcessingAutoscaling | No | - | Presence of this section enables HPA-based autoscaling for payload-pre-processing pods. |
| resources | [ResourceRequirements](https://kubernetes.io/docs/reference/kubernetes-api/core/pod-v1/#resources) | No | requests: 128Mi/100m, limits: 512Mi/1 | Overrides the resource requests and limits for the payload-pre-processing container. When set, replaces the entire resource block (full replacement, not merge). Resource claims are not supported. |

Autoscaling behavior, request requirements when HPA is enabled, and full-replacement resource semantics match `spec.payloadProcessing`.

```yaml
spec:
  payloadPreProcessing:
    replicas: 2
    autoscaling:
      maxReplicas: 10
      targetCPUUtilization: 70
      targetMemoryUtilization: 80
    resources:
      requests:
        memory: "256Mi"
        cpu: "200m"
      limits:
        memory: "1Gi"
        cpu: "1"
```

---

## TenantAPIKeysConfig

`spec.apiKeys` controls API key lifecycle policies.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| maxExpirationDays | int32 | No | Maximum number of days an API key can be valid. Must be at least 1. |
| deletionRetentionDays | int32 | No | Number of days lifecycle-invalidated API keys remain soft-deleted for audit before physical deletion. Defaults to 90; must be at least 1. |

---

## TenantBatchConfig

`spec.batch` holds settings for the Batch API paths, `/v1/batches` and `/v1/files`, that batch-gateway serves through the tenant Gateway.

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| creationRateLimit | BatchCreationRateLimit | No | 20 per `1m` | How many batch jobs and files one user may create within a time window |

### BatchCreationRateLimit

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| limit | int32 | Yes | Number of creation requests one user may send within the window. Valid range: 1–1000000. |
| window | string | Yes | Time window of the limit, as a number from 1 to 9999 and a unit: `s`, `m` or `h` (for example `1m`, `24h`). Days are not supported. |

The limit works as follows:

- `POST /v1/batches` and `POST /v1/files` count against one limit, so a user who uploads a file and creates a job has used two.
- Listing, polling, downloads, file deletion and `POST /v1/batches/{id}/cancel` are not counted.
- The limit is counted per user. One user reaching it does not limit another.
- A request over the limit gets `429 Too Many Requests`. The response does not name the limit or the window; this page does.
- Each tenant has its own limit, taken from the `MaasTenantConfig` in its namespace.

The controller attaches the limit to every HTTPRoute that the tenant Gateway accepted and that has a path match for `/v1/batches` (`PathPrefix` or `Exact`) with no method or with method `POST`. The route batch-gateway creates is one. The limit is a RateLimitPolicy named `maas-batch-limit-<route name>-<suffix>` in the route's namespace; the suffix is derived from the tenant namespace, so all policies of one tenant end with the same one. A Gateway without such a route gets no policy. A route that serves only `/v1/files`, or whose `/v1/batches` match is for another method such as `GET`, is not limited. If a policy cannot be applied, the `MaasTenantConfig` reports `Degraded` with reason `BatchCreationLimitNotApplied`, or `MultipleWarnings` when it has another warning at the same time. In both cases the condition message contains `batch creation limit not applied` and the cause. The condition reports a policy the controller could not apply. It does not report a policy that Kuadrant accepted but does not enforce: for that, check the `ENFORCED` column below.

To change the limit, set `spec.batch.creationRateLimit`. Do not edit the policy: the controller overwrites it.

```yaml
spec:
  batch:
    creationRateLimit:
      limit: 100
      window: 1h
```

Remove the block to return to the default. To list the policies with the route each one targets and whether it is enforced (the `ENFORCED` column, which only `-o wide` shows):

```bash
kubectl get ratelimitpolicy -A -l app.kubernetes.io/component=batch-creation-limit -o wide
```

Keep no other RateLimitPolicy on the batch route: with two on one route, Kuadrant enforces only one of them. For the same reason, tenants that need different limits need a batch route each: a route attached to the Gateways of two tenants gets one of the two limits. While the two limits differ, both tenants report `Degraded` as described above, and the message names the route and the other tenant.

---

## TenantTelemetryConfig

`spec.telemetry` controls what telemetry data the platform collects.

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| enabled | bool | No | `true` | Whether telemetry collection is enabled |
| metrics | TenantMetricsConfig | No | - | Fine-grained control over metric dimensions |
| logs | TenantLogsConfig | No | - | Fine-grained control over usage-log identity fields |

### TenantMetricsConfig

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| captureOrganization | bool | No | `true` | Add an "organization" dimension to telemetry metrics |
| captureUser | bool | No | `false` | Add a "user" dimension containing the authenticated user ID. May have privacy implications; ensure compliance before enabling. |
| captureGroup | bool | No | `false` | Add a "group" dimension to telemetry metrics |
| captureModelUsage | bool | No | `true` | Capture per-model usage metrics |

### TenantLogsConfig

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| captureUser | bool | No | `false` | Include the authenticated user ID as `user_id` on usage logs. Independent of `metrics.captureUser`. May have privacy implications; ensure compliance before enabling. |
| captureOrganization | bool | No | `true` | Include the subscription organization ID as `organization_id` on usage logs. Independent of `metrics.captureOrganization`. |

---

## Status

### MaasTenantConfigStatus

| Field | Type | Description |
|-------|------|-------------|
| phase | string | High-level lifecycle phase. One of: `Pending`, `Active`, `Degraded`, `Failed` |
| conditions | []Condition | Latest observations. Types: `Ready`, `DependenciesAvailable`, `MaaSPrerequisitesAvailable`, `DeploymentsAvailable`, `UsageLogsAvailable`, `Degraded`, `IPPResponseModesApplied` |

### UsageLogsAvailable

Reports the tenant's controller-owned usage-logs EnvoyFilter. `True` means the filter was applied. `False` can mean telemetry is intentionally disabled, the monitoring namespace is not configured, the manifest or EnvoyFilter CRD is unavailable, or reconciliation/cleanup failed. The message identifies the specific outcome; `Ready` and `Degraded` still aggregate the overall tenant state.

### IPPResponseModesApplied

Reports the `ext_proc.ipp` response modes in the tenant's `payload-processing` EnvoyFilter (see [IPP response translation](../../install/external-model-setup.md#ipp-response-translation-opt-in)). It is set only while maas-controller applies that EnvoyFilter, for an IPP tenant or a praxis tenant whose migration is blocked. `Ready`, `Degraded` and the phase ignore it.

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `ResponseProcessingOff` | `ext_proc.ipp` is off the response path (`SKIP`/`NONE`/`SKIP`): no profile in the plugins ConfigMap has a response plugin |
| `True` | `ResponseProcessingOn` | `ext_proc.ipp` processes responses; the message says why |
| `False` | `EnvoyFilterUnmanaged` | The EnvoyFilter has `opendatahub.io/managed=false`, so the controller applies neither its response modes nor filter order changes; the message has the command that removes the annotation |

A change of status or reason also records an event on the `MaasTenantConfig`.

### Print Columns

`kubectl get maastenantconfig` displays:

| Column | Source |
|--------|--------|
| Ready | `.status.conditions[?(@.type=="Ready")].status` |
| Reason | `.status.conditions[?(@.type=="Ready")].reason` |
| Age | `.metadata.creationTimestamp` |

---

## Annotations

Optional metadata annotations that control per-tenant horizontal scaling and the [IPP to Praxis handover](#ipp-to-praxis-handover).

### Replica Count Overrides

| Annotation | Default | Valid Range | Description |
|------------|---------|-------------|-------------|
| `maas.opendatahub.io/maas-api-replicas` | 1 | 1–100 | Overrides the maas-api Deployment replica count. When `spec.maasApi.replicas` is also set, the spec value takes precedence. |
| `maas.opendatahub.io/payload-processing-replicas` | 1 | 1–100 | **Deprecated:** use `spec.payloadProcessing.replicas` instead. Still supported during the migration window but will be removed in a future release. |
| `maas.opendatahub.io/payload-pre-processing-replicas` | 1 | 1–100 | **Deprecated:** use `spec.payloadPreProcessing.replicas` instead. Still supported during the migration window but will be removed in a future release. |

When set, the controller patches the corresponding Deployment's `spec.replicas` during reconciliation. Invalid values (non-numeric, zero, negative, or exceeding 100) produce a `Degraded` status condition with a remediation message; the default replica count is preserved.

Remove the annotation to revert to the manifest default.

### Example: Scaling for High Concurrency

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaasTenantConfig
metadata:
  name: default-tenant
  namespace: models-as-a-service
  annotations:
    maas.opendatahub.io/maas-api-replicas: "3"
    maas.opendatahub.io/payload-processing-replicas: "2"
spec:
  apiKeys:
    maxExpirationDays: 90
    deletionRetentionDays: 90
```

### Example: Autoscaling Payload Processing

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaasTenantConfig
metadata:
  name: default-tenant
  namespace: models-as-a-service
spec:
  payloadProcessing:
    replicas: 2                     # minimum replicas (HPA minReplicas floor)
    autoscaling:
      maxReplicas: 15               # maximum replicas (ceiling)
      targetCPUUtilization: 60      # scale up when avg CPU > 60%
      targetMemoryUtilization: 75   # scale up when avg memory > 75%
  payloadPreProcessing:
    replicas: 2
    autoscaling:
      maxReplicas: 10
      targetCPUUtilization: 70
      targetMemoryUtilization: 80
  apiKeys:
    maxExpirationDays: 90
```

### IPP to Praxis Handover

When a tenant switches from the legacy IPP to Praxis (`maas.opendatahub.io/payload-processing-type: praxis`, once the [migration checks](../../migration/upgrade-to-3.6.md#ipp-praxis-api-translation-migration) allow it), IPP keeps serving until Praxis is running:

1. ai-gateway-controller starts a Praxis standby next to IPP: `payload-processing--praxis-<tenant>` and `payload-pre-processing--praxis-<tenant>` in the gateway namespace (`payload-processing--praxis` and `payload-pre-processing--praxis` for the default tenant). The tenant is `Ready=False` and names what it waits for.
2. When the standby is available, maas-controller stops the IPP controllers (the IPP pods keep answering from what they have already loaded), and ai-gateway-controller points the tenant's `payload-processing` EnvoyFilter at the standby. The tenant becomes `Ready`.
3. IPP runs for the drain period, so that the requests it took can finish. Then maas-controller deletes it.
4. ai-gateway-controller starts Praxis under the tenant's own names, moves the EnvoyFilter to it once it is available, and deletes the standby after one more drain period.

| Annotation | Default | Valid Range | Description |
|------------|---------|-------------|-------------|
| `maas.opendatahub.io/payload-processing-handover-drain` | `2m` | `0s`–`30m` | How long a replaced payload processor keeps running after the gateway has left it. Keep it longer than the gateway's listener drain (see Long requests below), because connections opened before the move use the old processor until then. An invalid value is ignored and the default applies; the tenant reports it in a `Degraded` status condition while the legacy IPP drains. |

What to expect:

- **Resources.** The tenant runs two payload processors at a time until the handover ends: IPP and the standby, then the standby and Praxis under the tenant's own names. Leave room in the gateway namespace for one more set of the `payload-processing` and `payload-pre-processing` pods.
- **Duration.** The time both payload processors need to start, plus two drain periods.
- **Long requests.** Each move of the gateway (steps 2 and 4) changes the gateway's listener. Connections opened before the move finish on the processor they started with, until the gateway's listener drain ends: 45 seconds with the default OpenShift gateway proxy settings. A request still running then, streamed or not, is cut, whatever the drain annotation says.
- **ExternalModels** are not covered: their routes and provider transport change owner when the gateway moves to the standby, and their requests can fail until their access and rate-limit policies follow the new routes, typically about a minute. That policy change also changes the gateway's listener once more, shortly after step 2.
- **Fallback.** maas-controller deletes IPP before Praxis starts, as in earlier releases, when ai-gateway-controller does not answer the request for a standby within 5 minutes, or when the tenant's IPP Services do not select their pods by the `maas.opendatahub.io/tenant-instance` label.
- **A reader binding maas-controller does not manage.** maas-controller stops the IPP controllers in step 2 by deleting the tenant's `payload-processing-reader` ClusterRoleBinding, and it deletes only a binding it manages. With any other binding of that name the handover waits at step 2 while IPP keeps serving, and the tenant's `Ready` condition names the binding. Delete it to continue.
- A switch back to IPP still removes Praxis before IPP starts.

The controllers record the progress in `maas.opendatahub.io/payload-processing-handover` and `maas.opendatahub.io/praxis-standby`. Do not edit them.

---

## Example

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaasTenantConfig
metadata:
  name: default-tenant
  namespace: models-as-a-service
spec:
  apiKeys:
    maxExpirationDays: 90
  telemetry:
    enabled: true
    metrics:
      captureOrganization: true
      captureUser: false
      captureGroup: false
      captureModelUsage: true
    logs:
      captureUser: false
      captureOrganization: true
```

---

## Migration Notes

During reconciliation, the controller copies `Tenant.spec.apiKeys` and `Tenant.spec.telemetry` into `MaasTenantConfig/default-tenant` when those fields are not already set. Legacy `Tenant.spec.gatewayRef` and `Tenant.spec.externalOIDC` are migrated to the owning `AITenant` where possible, because Gateway and OIDC are platform context rather than MaaS runtime configuration.

The copy is fill-only: if `MaasTenantConfig/default-tenant` already has `spec.apiKeys` or `spec.telemetry`, the controller does not overwrite those fields from the legacy `Tenant`. Treat `MaasTenantConfig` as the source of truth after it exists.

After migration, the controller marks the legacy singleton as migrated and removes it only after verifying that the expected AITenant-managed `MaasTenantConfig/default-tenant` exists and contains the migrated configuration. If the target is missing, ownership or tenant-namespace metadata does not match, copied configuration is incomplete, or the controller migration markers are absent, the legacy `Tenant/default-tenant` is not deleted. Note that migration markers and annotations may already have been applied to the legacy object even when deletion is skipped.

A namespace that only has the legacy `Tenant/default-tenant` object is unsupported after this migration. Admission compatibility may still allow older tenant-scoped resources during the grace window, but platform workload reconciliation runs from `MaasTenantConfig/default-tenant`; restore the owning `AITenant` bootstrap or create the `MaasTenantConfig` singleton before relying on that namespace.

## Related Documentation

- [AITenant CRD](ai-tenant.md) - Tenant namespace, Gateway, OIDC, and tenant-admin RBAC
- [MaaSModelRef CRD](maas-model-ref.md) - Model endpoint references
- [MaaSAuthPolicy CRD](maas-auth-policy.md) - Access control policies
- [MaaSSubscription CRD](maas-subscription.md) - Subscription and rate limiting
