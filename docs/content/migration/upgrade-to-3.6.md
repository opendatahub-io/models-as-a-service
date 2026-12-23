# Upgrade to 3.6

## RHCL 1.5.1 or later

RHOAI 3.6 requires Red Hat Connectivity Link (RHCL) **1.5.1 or later**. The default `stable` OLM channel installs RHCL 1.4.x, so switch the RHCL Subscription channel to `stable-1.5`, then check that the installed CSV is `rhcl-operator.v1.5.1` or later:

```bash
kubectl get subscription -A -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,VERSION:.status.installedCSV' | grep -i rhcl
```

On RHCL 1.5.0, the gateway closes every request still open after about 45 s. See [Version Compatibility](../install/prerequisites.md#version-compatibility) for this and the RHCL 1.4.x issue.

## Recommended downtime

When upgrading from RHOAI **3.5** to **3.6**, schedule a **short maintenance window**.

MaaS rewrites gateway `AuthPolicy` identity fields and per-model `TokenRateLimitPolicy` predicates so **new** subscriptions can rate-limit on a short ID from maas-api. Until maas-api, Authorino’s subscription-info cache, and the controller-managed policies are all on the new contract, rate-limit matching for those new subscriptions can briefly fail open. A small planned downtime (or a traffic pause through the gateway) avoids that window.

Existing subscriptions keep matching on `selected_subscription_key` and do not depend on `rateLimitId` being present.

## Existing subscriptions keep their live quotas

Subscriptions that already exist at upgrade time stay on the pre-1546 identity:

- TRLP **`when`** predicates and Limitador **counters** continue to use `auth.identity.selected_subscription_key`.
- maas-api does **not** return `rateLimitId` for those CRs.
- The controller stamps `status.rateLimitIdentity: legacy` so a later reconcile cannot silently switch them to short IDs. Status is ignored by GitOps diffing by default, so the stamp does not flap OutOfSync.

Subscriptions **created after** the 3.6 controller is running are stamped `status.rateLimitIdentity: short`. Those use `selected_subscription_id` (16-hex SHA-256 of `namespace/name@modelNs/model`) for matching and counters, and may expose `X-MaaS-Subscription-Rate-Limit-Id` when select returns `rateLimitId`.

Delete-and-recreate of an old subscription is treated as a **new** CR: it opts into short IDs and starts a **fresh** Limitador counter for that subscription. In-place spec edits do not migrate identity unless `spec.rateLimitIdentity` is set.

Explicitly setting `spec.rateLimitIdentity` to `short` or `legacy` is allowed as an operator escape hatch, but **also resets that subscription’s in-window Limitador counter** because the TRLP predicate and counter expression change. Unknown values are rejected by the CRD / validating webhook. Clearing the spec field leaves the sticky `status.rateLimitIdentity` unchanged.

## Trade-off: size savings only accrue on new subscriptions

Short IDs exist to keep long `namespace/name@modelNs/model` strings out of Kuadrant WASM / EnvoyFilter predicates (the ~1.5 MiB object-size problem). Grandfathering existing CRs buys quota continuity at the cost of that size win:

| | Existing subscriptions | Subscriptions created after upgrade |
|--|--|--|
| TRLP match / counters | `selected_subscription_key` (long string in each predicate clause) | `selected_subscription_id` (16 hex chars) |
| Live Limitador quota | Unchanged by the identity change | Starts at zero (correct for a new CR) |
| EnvoyFilter / WasmPlugin size | Still pays the long-key clause cost | Compact clauses |

Further costs while a cluster has both generations:

- **A mixed-rate group splits into two TRLP limits** (`tokens-{limit}-per-{window}` for legacy members, `tokens-{limit}-per-{window}-id` for short-ID members). Kuadrant copies every limit into every route-match ActionSet, so mixed generations partially undo rate grouping (see [Subscription Cardinality](../advanced-administration/subscription-cardinality.md#gateway-config-size)) until the legacy members are gone.
- There is **no automatic backfill**. To reclaim the size win for an old subscription you must recreate it (or set `spec.rateLimitIdentity: short`), which **resets that subscription’s in-window quota**.
- Historical quota counters remain keyed by subscription identity inside
  Limitador, but Prometheus usage labels are now bounded: model and tenant
  dimensions remain, while user, subscription, organization, and cost-center
  attribution is retained in structured Loki access logs. For token requests
  where maas-api selects a subscription without an incoming
  <a id="observability-subscription-header"></a>
  `X-MaaS-Subscription` header, the Loki `subscription` field is empty; this
  also applies to local `429` responses, whose fallback can only read the
  request header. Send the trusted header when Loki subscription attribution is
  required. API-key requests bound to a subscription receive that header from
  the gateway.

### Controller-only observability upgrade

After a controller-only upgrade, the first tenant reconciliation re-applies the
current default-tenant `maas-telemetry` policy. This replaces stale metric
labels from an observability installer, including `user`, `subscription`,
`organization_id`, and `cost_center`; those labels must not remain in the live
policy. Verify the default-tenant policy after reconciliation:

```bash
kubectl get telemetrypolicy maas-telemetry -n <gateway-namespace> -o json | \
  jq '(.spec.metrics.default.labels // {}) | with_entries(select(.key | IN("user", "subscription", "organization_id", "cost_center")))'
# Expected: {}
```

If reconciliation skips `maas-telemetry` because it has
`opendatahub.io/managed=false` or a different controller owner, remove the
legacy labels from both the live `TelemetryPolicy` and the managing source
(such as an observability installer manifest, Helm value, or generated
resource). Then, only if the policy is intended to be managed by
maas-controller, remove the opt-out annotation or set it to
`opendatahub.io/managed=true` and resolve the competing owner first. Otherwise,
leave the policy under its existing owner after correcting that owner's source.
Do not remove labels only from the live object if the managing source still
renders them; the next reconciliation will restore them.

Also inspect the Istio `Telemetry` resource that controls gateway request
duration. A stale `subscription` tag there can preserve identity dimensions in
Prometheus even when the `maas-telemetry` check above returns `{}`:

```bash
kubectl get telemetry latency-per-subscription -n openshift-ingress -o json | \
  jq '[.spec.metrics[]?.overrides[]?
       | select(.match.metric == "REQUEST_DURATION")
       | .tagOverrides.subscription?]
      | map(select(. != null))'
# Expected: []
```

If the result is not empty, remove the `subscription` entry from the live
`REQUEST_DURATION` override (for example with `kubectl edit telemetry
latency-per-subscription -n openshift-ingress`) and then correct the source
that manages it. For an operator-managed tenant, update or upgrade the
maas-controller renderer and let reconciliation restore the resource. For a
Kustomize-managed installation, remove the tag from
`deployment/base/observability/istio-gateway-telemetry.yaml` (or the equivalent
overlay) and reapply that source. A live-only edit is not sufficient because
the managing source will restore the stale tag.

If the cluster still uses per-subscription TRLP limit names from before rate grouping, those names still change to `tokens-{limit}-per-{window}` on upgrade. That rename is independent of short IDs and can still start fresh Limitador counters for the current window.

## What else to know

- `auth.identity.selected_subscription_key` remains available to policy
  telemetry and debugging, and is still the rate-limit identity for legacy
  subscriptions; it is not emitted as a Prometheus label.
- Rate limiting for **new** subscriptions matches `auth.identity.selected_subscription_id` (see [Authentication Internals](../architecture-internals/authentication-internals.md)).
- Response header `X-MaaS-Subscription-Rate-Limit-Id` may be injected when select returns `rateLimitId` (new subscriptions only). Gateway AuthPolicy rejects inbound client values for that header; also ensure Praxis / identity-header strip configs treat `x-maas-*` (prefix or explicit list) so it cannot be spoofed upstream.

## IPP response modes

On OpenShift 4.22 (Envoy 1.36), pool-backed models could return empty or stalled responses when the EPP and `ext_proc.ipp` both streamed the response body ([envoyproxy/envoy#47449](https://github.com/envoyproxy/envoy/issues/47449)). For tenants that stay on the IPP (`payload-processing-type: ipp`, or a blocked migration below), maas-controller now takes `ipp` off the response path when no profile in the plugins ConfigMap has a response plugin, and reports it in the [`IPPResponseModesApplied`](../reference/crds/tenant.md#ippresponsemodesapplied) condition. See [IPP response translation](../install/external-model-setup.md#ipp-response-translation-opt-in) for how the ConfigMap decides the modes.

The first reconcile after the upgrade rewrites the `payload-processing` EnvoyFilter of those tenants, which rebuilds the gateway listeners once and cuts requests still open after the drain (about 45 s). The maintenance window above covers it.

If you applied one of the 3.5 workarounds for empty responses, remove it during the upgrade:

- **`opendatahub.io/managed=false` on the tenant's `payload-processing` EnvoyFilter** (`payload-processing-<tenant>` for an AITenant tenant). It stops maas-controller from applying the response modes and any later filter order change. The condition stays `False` with reason `EnvoyFilterUnmanaged`, and its message has the command for the tenant's EnvoyFilter:

    ```bash
    kubectl annotate envoyfilter payload-processing -n <gateway-namespace> opendatahub.io/managed-
    ```

- **The route-level `ipp-response-off` EnvoyFilter.** It keeps `ipp` off the response path even after a profile adds a response plugin, and its request modes are those of the 3.5 IPP: on a tenant that migrates to Praxis they replace the modes Praxis needs. maas-controller cannot see it, so the condition does not report it:

    ```bash
    kubectl delete envoyfilter ipp-response-off -n <gateway-namespace>
    ```

## IPP → Praxis API translation migration

When a tenant flips to Praxis (`maas.opendatahub.io/payload-processing-type=praxis`),
maas-controller inspects the live `payload-processing-plugins` ConfigMap
**before** deleting legacy IPP resources ([RHOAIENG-98846](https://issues.redhat.com/browse/RHOAIENG-98846)):

| RHOAI 3.5 ConfigMap | Behavior |
| --- | --- |
| Exact product default | IPP already translated requests, sending each provider its `targetModel` and `path`. Praxis applies those only with `spec.apiTranslation.enabled`, so before cleanup maas-controller durably writes `spec.apiTranslation.enabled: true`, unless an operator already set the field. Cleanup proceeds only when every active ExternalModel binding passes the compatibility check below. |
| Exact default plus response `api-translation` | IPP translated requests and responses. Before cleanup, maas-controller durably writes `spec.apiTranslation.enabled: true`, unless an operator already set the field. The compatibility check still applies. |
| ODH 3.5.0 default (no `model-provider-resolver` in pre-processing, no `maas-headers-guard` in processing, response `api-translation`) | An earlier shape of the previous row, handled the same way. |
| Unknown or customized ConfigMap | Migration **blocked**; the controller does not infer equivalent Praxis behavior. |

The legacy IPP request translator was a multi-provider catch-all documented for
OpenAI, Anthropic, Azure OpenAI, Vertex AI, and Bedrock Mantle. The `apiTranslation` permission is not a
tenant-wide translator choice: it permits both the shared **Anthropic Messages
client → OpenAI-compatible backend** flow and the ExternalModel **OpenAI Chat
Completions client → selected Anthropic Messages provider** flow. In the
ExternalModel path, `intelligent_route` selects the provider per request, and
the selected provider's profile remains bound through request and response
translation. OpenAI-compatible candidates remain pass-through.

An active Azure OpenAI, Vertex AI, Bedrock, custom provider, or unqualified
format/auth binding is not claimed as compatible, so the migration
compatibility check keeps IPP state until that binding is qualified or an
operator explicitly accepts the compatibility risk. For the bindings
ai-gateway-controller serves on Praxis, see
[External Model Setup](../install/external-model-setup.md#providers); for any
other, its resolver fails that reconcile before publishing or cleaning serving
resources, preserving the last-known route and overlay. A passing
shared `/v1/messages` request does not prove ExternalModel compatibility, and a
recognized IPP ConfigMap fingerprint alone does not prove every historical
provider direction.

The compatibility check passes an active binding only when it is:

- an `openai` provider with `apiFormat: openai-chat` (pass-through), or
- an `anthropic` provider with `apiFormat: messages` while API translation is
  enabled: an explicit `spec.apiTranslation.enabled: true`, or the `true` that
  maas-controller writes for a recognized baseline before the check runs.
  ai-gateway-controller serves it through Praxis translation. With
  `spec.apiTranslation.enabled: false` it skips Anthropic `messages` bindings,
  so they count as a compatibility loss.

Any other active binding (Azure OpenAI, Vertex AI, Bedrock, a custom provider,
or another format) blocks cleanup, and the blocked message names only those
bindings.

The pure-default IPP ConfigMap already enabled request-side `api-translation`;
its response chain was empty. Baseline #2 added response-side processing.
Recognizing any of these fingerprints preserves that migration intent, but does not
prove support for every provider or response mode. The recognized fingerprints
and migration decisions are intentionally strict.

For a recognized ConfigMap baseline, an explicit
`spec.apiTranslation.enabled: false` accepts the compatibility loss for an
unsupported active ExternalModel and lets cleanup proceed. It also turns off
`targetModel` and provider `path` rewriting for **every** ExternalModel, OpenAI
included, and stops Anthropic `messages` bindings from being served. A model
whose name differs from its `targetModel`, or whose provider uses a non-default
`path`, stops working too. To keep translation on and lose IPP parity only for
the listed bindings, use the force annotation below instead: the migration keeps
the `spec.apiTranslation.enabled: true` it wrote for the recognized baseline.
An explicit `false` does not bypass the fingerprint check for a customized
ConfigMap; the force annotation can bypass that separate check. Both choices
accept compatibility risk; they are overrides, not parity. Review and test
affected model/provider bindings before using them. MaaS records an accepted
risk on `MaasTenantConfig` and keeps it in the `Degraded` condition after the
one-shot cleanup while affected provider bindings remain active. The warning clears when no active
ExternalModel needs the unsupported legacy transform. Forced cleanup of a
customized ConfigMap retains a warning that the migration does not establish
IPP parity.

While blocked:

- `MaasTenantConfig` stays `Ready=False` with a message naming the force annotation
- Annotation `maas.opendatahub.io/payload-processing-migration=blocked` is set
- Legacy IPP resources remain until an operator acknowledges the risk
- The legacy IPP keeps serving the tenant, so maas-controller keeps its `payload-processing` EnvoyFilter rendered, `ipp` response modes included (see [IPP response translation](../install/external-model-setup.md#ipp-response-translation-opt-in)), and leaves the other legacy IPP resources as they are

Force migration after reviewing release notes. Back up the current tenant plugins
ConfigMap from the gateway namespace first — cleanup deletes it and the controller
does not retain the previous custom data:

```bash
kubectl get configmap <tenant-plugins-configmap> -n <gateway-namespace> -o yaml > plugins-backup.yaml
kubectl annotate maastenantconfig default-tenant -n <tenant-namespace> \
  maas.opendatahub.io/force-payload-processing-migration=true --overwrite
```

Known-good ConfigMaps do **not** need the force annotation when their active
ExternalModels are compatible. Applying force on a customized ConfigMap
replaces it with the Praxis plugins schema; re-apply any still-needed
customizations in the Praxis ConfigMap shape afterward. An override does not
establish parity for Azure, Vertex, Bedrock, OpenAI variants, streaming, or
other provider behavior without matching deployed evidence.

### Known issue: a blocked tenant's payload processor is not tenant-scoped

While a tenant's migration is blocked, maas-controller leaves its RHOAI 3.5
payload processor (`payload-processing` and `payload-pre-processing` in the
gateway namespace) as it is. That processor is not tenant-scoped, so it also
acts on the ExternalModels of other tenants:

- A new ExternalModel in another tenant can return `403` for a few minutes
  after it is created.
- An ExternalModel in another tenant that reuses the name of a model the
  blocked tenant serves can make the blocked tenant's model return `500`.

To clear it, let the migration finish: change or remove the bindings that the
blocked message names, or set the force annotation above after reviewing the
risk. maas-controller then deletes the legacy payload processor.

## ExternalModels outside tenant namespaces

In 3.5 the default tenant served ExternalModels in every namespace. 3.6 keeps
that behavior: ai-gateway-controller serves an ExternalModel without
`spec.gatewayRefs`, in a namespace with no `MaasTenantConfig` that no
`AITenant` claims, through the default tenant's Gateway
(`AITenant/models-as-a-service`) without changing its spec
([RHOAIENG-101754](https://redhat.atlassian.net/browse/RHOAIENG-101754)). Its
HTTPRoute stays in the model namespace, so the Gateway listener's
`allowedRoutes` must still admit that namespace, as in 3.5. `auth.type: simple`
is served as `apikey`. While the default tenant selects IPP, IPP keeps serving
these models.

When the default tenant switches to Praxis, the compatibility check above and
the cleanup of IPP-owned HTTPRoutes also cover these models, not only those in
the tenant namespace. The same cleanup removes the Service, ServiceEntry and
DestinationRule that IPP created next to each ExternalProvider;
ai-gateway-controller applies its own provider transport.

## Legacy `maas.opendatahub.io` ExternalModels

A legacy ExternalModel that IPP migrated reports `status.phase: Migrated`. When
it reconciles a legacy object, maas-controller removes its owner reference from
the `inference.opendatahub.io` ExternalModel and ExternalProvider created for it,
even before the object is Migrated, so deleting the deprecated legacy object no
longer deletes the live model. On releases without this change, or if
maas-controller has not reconciled the legacy object since the upgrade, delete
it with `kubectl delete externalmodels.maas.opendatahub.io <name> -n <namespace> --cascade=orphan`.
## Legacy metrics usage dashboard is aggregate-only

`Config.spec.usageMetricsDashboard` defaults to `false`. If enabled, the
operator deploys `dashboard-3-maas-usage-admin` as a model-level Prometheus
compatibility view. It no longer provides user, subscription, organization, or
cost-center breakdowns:

```bash
kubectl patch configs.maas.opendatahub.io default --type=merge \
  -p '{"spec":{"usageMetricsDashboard":true}}'
```

Prefer the Loki-based usage dashboards for identity and billing detail. The
operator deploys them with the usage-log resources. See [Setup](../observability/setup.md).
