# ExternalModel and ExternalProvider

Two `inference.opendatahub.io/v1alpha1` resources describe a model hosted outside the cluster by a provider such as OpenAI, Anthropic or Azure OpenAI:

- An [ExternalProvider](#externalprovider) holds the provider type, its endpoint and the credential.
- An ExternalModel gives the model its client-facing name, binds it to one or more providers and selects the Gateways that serve it.

ai-gateway-controller reconciles both. For a walk-through, see [External Model Setup](../../install/external-model-setup.md).

!!! warning "Two kinds are named ExternalModel"
    The `maas.opendatahub.io/v1alpha1` ExternalModel is [deprecated](#deprecated-maasopendatahubio-externalmodel). With `kubectl`, use the full resource name `externalmodels.inference.opendatahub.io`.

---

## ExternalModel

### ExternalModelSpec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| externalProviderRefs | []ExternalProviderRef | Yes | Provider bindings, 1 to 64 |
| modelName | string | No | Client-facing model name, which clients send in the `model` field of requests. Defaults to `metadata.name`. Set it when the name is not a valid resource name, for example `meta-llama/Llama-3.1-8B-Instruct`. Max length: 253 characters. |
| gatewayRefs | []NamespacedObjectReference | No | Gateways that serve the model: 1 to 16 entries, each with a `name` and a `namespace`. An empty list is rejected: omit the field instead. See [Gateway attachment](#gateway-attachment). |

### ExternalProviderRef

Each entry in `spec.externalProviderRefs` binds the model to one provider. [Providers](../../install/external-model-setup.md#providers) lists the provider and format combinations that are served.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| ref.name | string | Yes | ExternalProvider name |
| ref.namespace | string | No | ExternalProvider namespace. Defaults to the model's namespace. See [Providers in another namespace](#providers-in-another-namespace). |
| targetModel | string | Yes | Model identifier the provider expects. If it differs from the client-facing name, the tenant needs [API translation](../../install/external-model-setup.md#api-translation). Max length: 253 characters. |
| apiFormat | string | Yes | `openai-chat` (OpenAI Chat Completions) or `messages` (Anthropic Messages) |
| path | string | Yes | Request path sent to the provider, e.g. `/v1/chat/completions`. `{key}` placeholders are filled from the merged provider and binding `config`, and `{model}` from `targetModel`. Applied only with [API translation](../../install/external-model-setup.md#api-translation): without it the provider receives the path the client called, without the `/<namespace>/<model>` prefix of a path-based URL, and the model still reports `Ready`. Max length: 512 characters. |
| weight | integer | No | Relative share of traffic for this binding among the model's bindings, 0 to 100. `0` sends it no traffic. Default: `1`. |
| config | map[string]string | No | Overrides the provider's `spec.config` for this binding, except the [private CA settings](../../install/external-model-setup.md#provider-endpoint-options), which are set on the provider only |
| auth | AuthConfig | No | Overrides the provider's credential for this binding. It has the fields of the provider's [`auth`](#externalproviderspec), and its Secret is in the ExternalModel namespace. |

### Gateway attachment

`spec.gatewayRefs` selects the tenant Gateways that serve the model. Each entry names the Gateway of an [AITenant](ai-tenant.md), as reported in its `status.gatewayRef`.

| `spec.gatewayRefs` | Model namespace | Served by |
|--------------------|-----------------|-----------|
| Omitted | A tenant namespace (it has a `MaasTenantConfig`) | That tenant's Gateway |
| Omitted | Any other namespace | The default tenant's Gateway |
| Set | Any namespace | Only the listed Gateways |

A model with `spec.gatewayRefs` never falls back to another Gateway. Set the field to serve a model in a project namespace through a tenant other than the default one, or through several tenants. For the steps, see [Multi-Tenant Setup](../../install/multi-tenant-setup.md#external-models).

For each Gateway that serves the model:

- ai-gateway-controller creates the model's HTTPRoute in the model's namespace, so the Gateway listener's `allowedRoutes` must admit that namespace. Tenant namespaces are labeled automatically. Label any other namespace as described in [Gateway Patterns](../../configuration-and-management/gateway-patterns.md#automatic-infrastructure-and-tenant-namespace-labeling).
- A Gateway in `spec.gatewayRefs` needs a tenant on Praxis. For a tenant that still runs the RHOAI 3.5 payload processor, the attachment reports `TenantNotPraxis`; see [Tenants still on the legacy payload processor](../../install/external-model-setup.md#tenants-still-on-the-legacy-payload-processor).
- A binding that needs [API translation](../../install/external-model-setup.md#api-translation) is served only if the tenant that owns the Gateway enables it.
- Models in different namespaces cannot use the same client-facing name on one Gateway. The tenant's own model wins, then the oldest, and the others report `ModelNameConflict`.
- A credential Secret outside the tenant namespace is copied into it once the Gateway accepts the route. Anyone who can read Secrets or create pods in the tenant namespace can read the copy.

### Providers in another namespace

A binding can reference an ExternalProvider in another namespace when a ReferenceGrant in the provider's namespace allows it. Without the grant, the binding is not served and reports `RefNotPermitted`.

```yaml
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata:
  name: allow-team-a-models
  namespace: shared-providers   # ExternalProvider namespace
spec:
  from:
  - group: inference.opendatahub.io
    kind: ExternalModel
    namespace: team-a           # ExternalModel namespace
  to:
  - group: inference.opendatahub.io
    kind: ExternalProvider
    name: openai                # omit to allow every provider in the namespace
```

### ExternalModelStatus

| Field | Type | Description |
|-------|------|-------------|
| phase | string | `Pending`, `Ready` or `Failed`. It reports reconciliation, not whether requests succeed. |
| conditions | []Condition | Latest observations of the model's state. `Ready` is `True` only when every Gateway attachment is ready; otherwise it carries the reason of the first one that is not. |
| gateways | []ExternalModelGatewayStatus | One result per `spec.gatewayRefs` entry, or one for a model that the default tenant serves from a namespace of no tenant. Empty for a model in a tenant namespace without `spec.gatewayRefs`: read `phase` and `httpRouteName`. |
| httpRouteName | string | HTTPRoute of a model with one attachment whose route is in the model's namespace. Empty for a model with several attachments: read `gateways[].httpRouteRef` instead. |
| observedGeneration | integer | Latest `metadata.generation` the controller processed |
| overlayGeneration | integer | Generation of the configuration distributed to Praxis. Set only for a model that the tenant of its own namespace serves. |
| overlayDigest | string | Digest of the configuration distributed to Praxis. It reports distribution, not serving. Set only for a model that the tenant of its own namespace serves. |

### ExternalModelGatewayStatus

Each entry in `status.gateways` is the result for one Gateway. An attachment that is ready keeps serving while another one fails.

| Field | Type | Description |
|-------|------|-------------|
| name | string | Gateway name |
| namespace | string | Gateway namespace |
| conditions | []Condition | `Ready` for this attachment, with its own reason |
| httpRouteRef | NamespacedObjectReference | `name` and `namespace` of the attachment's HTTPRoute. Set only while the attachment is ready. |

Reasons a model or an attachment reports when it is not ready include the following. New reasons may be added.

| Reason | Meaning |
|--------|---------|
| `TenantNotResolved` | The model has no `spec.gatewayRefs` and no tenant serves its namespace |
| `GatewayNotManaged` | No AITenant manages a Gateway in `spec.gatewayRefs` |
| `AmbiguousTenant` | Several AITenants reference the Gateway |
| `TenantNotPraxis` | The tenant that owns the Gateway does not run Praxis |
| `ModelNameConflict` | A model in another namespace uses the same client-facing name on the Gateway |
| `APITranslationDisabled` | A binding needs API translation, which the tenant has not enabled |
| `RefNotPermitted` | A provider in another namespace has no ReferenceGrant for the model's namespace |
| `ProviderNotReady` | No binding has an ExternalProvider that is `Ready` and a credential Secret with the `api-key` key |
| `AttachmentPending` | The attachment is still being set up or withdrawn, and `phase` is `Pending`. A model that loses its name to another one stays in this state for several minutes while requests drain. |
| A Gateway reason, such as `NotAllowedByListeners` | The Gateway does not accept the HTTPRoute, for example because `allowedRoutes` does not admit the model's namespace |

### Use with MaaS

- Create the MaaSModelRef in the ExternalModel's namespace. [MaaSModelRef](maas-model-ref.md#externalmodel) describes how it finds the model's HTTPRoute and tenant.
- Request priority (`inferencePriority`) does not apply to ExternalModels: MaaSSubscription reports them as `NotApplicable` in [`flowControlStatuses`](maas-subscription.md#status-flowcontrolstatuses).

---

## ExternalProvider

Several ExternalModels can use the same ExternalProvider.

### ExternalProviderSpec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| provider | string | Yes | Provider type, such as `openai`, `anthropic`, `azure-openai`, or `bedrock-openai`. See [Providers](../../install/external-model-setup.md#providers). Max length: 63 characters. |
| endpoint | string | Yes | Provider FQDN, without scheme or path (e.g., `api.openai.com`). Max length: 253 characters. |
| auth.type | string | Yes | `apikey`. `simple` is accepted and served as `apikey`. The schema also lists `sigv4` and `oauth2`, which are not served. |
| auth.secretRef.name | string | Yes | Secret with the `api-key` data key, in the ExternalProvider namespace |
| config | map[string]string | No | Provider-specific key-value settings, and the [private CA settings](../../install/external-model-setup.md#provider-endpoint-options) |

ai-gateway-controller connects to the endpoint over HTTPS on port `443`. For another port or a private CA, see [Provider endpoint options](../../install/external-model-setup.md#provider-endpoint-options).

### ExternalProviderStatus

| Field | Type | Description |
|-------|------|-------------|
| phase | string | `Pending`, `Ready` or `Failed`. It reports reconciliation, not whether requests succeed. |
| conditions | []Condition | Latest observations of the provider's state |
| observedGeneration | integer | Latest `metadata.generation` the controller processed |

---

## Deprecated: `maas.opendatahub.io` ExternalModel

The `maas.opendatahub.io/v1alpha1` ExternalModel described the provider, the credential and the model in one resource. RHOAI 3.6 rejects new ones at admission. For existing objects, see [Upgrade to 3.6](../../migration/upgrade-to-3.6.md#legacy-maasopendatahubio-externalmodels).

Its fields map to the current kinds as follows:

| Deprecated ExternalModel | Current location |
|--------------------------|------------------|
| `spec.provider` | ExternalProvider `spec.provider` |
| `spec.endpoint` | ExternalProvider `spec.endpoint` |
| `spec.credentialRef.name` | ExternalProvider `spec.auth.secretRef.name` |
| `spec.targetModel` | ExternalModel `spec.externalProviderRefs[].targetModel` |
| `maas.opendatahub.io/port` annotation | `inference.opendatahub.io/port` annotation on the ExternalProvider |
| `maas.opendatahub.io/tls: "false"` annotation | None: plain HTTP is not supported |

---

## Related Documentation

- [External Model Setup](../../install/external-model-setup.md) - Deploy an external model through the default tenant
- [Multi-Tenant Setup](../../install/multi-tenant-setup.md#external-models) - Serve an external model through a tenant Gateway
- [MaaSModelRef CRD](maas-model-ref.md) - Register the model in MaaS
