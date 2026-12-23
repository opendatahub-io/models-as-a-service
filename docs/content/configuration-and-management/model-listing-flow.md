# Model listing flow

This document describes how the **GET /v1/models** endpoint discovers and returns the list of available models.

The list is **based on MaaSModelRef** custom resources: the API considers MaaSModelRef objects cluster-wide (all namespaces), then filters by access.

## Overview

When a client calls **GET /v1/models** with an **Authorization** header, the MaaS API returns an OpenAI-compatible list of models.

The API lists ready models that the caller's subscriptions and access policies cover. It reads cached **MaaSModelRef** status without contacting model backends. A model can still appear in the list while the controller is processing a change.

!!! note "Model endpoints and routing"
    With [body-based routing](../user-guide/inference.md#endpoint-overview), append the API path, such as `/v1/chat/completions`, to the returned `url` and send the returned `id` as `model` in the request body.

## MaaSModelRef flow

When the [MaaS controller](https://github.com/opendatahub-io/models-as-a-service/tree/main/maas-controller) is installed and the API is configured with a MaaSModelRef lister, the flow is:

1. The MaaS API discovers **MaaSModelRef** custom resources **cluster-wide** (all namespaces) using a cached lister (informer-backed).

2. For each MaaSModelRef, the API derives these response fields.

    | Field | Source |
    |-------|--------|
    | `id` | `status.resolvedModelAlias` when set. Otherwise the API uses `spec.modelRef.name` for an ExternalModel and `metadata.name` for an LLMInferenceService. |
    | `kind` | `spec.modelRef.kind`, defaulting to `llmisvc` when absent. |
    | `url` | The first hostname in `status.httpRouteHostnames` over HTTPS, falling back to the base URL from `status.endpoint` without the model path. |
    | `ready` | Always `true` in the response because the API filters out models that are not ready. |
    | `owned_by` | The MaaSModelRef's `<namespace>/<name>`. |

3. For each [selected subscription](#subscription-filtering-and-aggregation), the API keeps ready models in its `modelRefs` that the caller's access policies allow. The same readiness check applies to LLMInferenceService and ExternalModel.

4. For each model, the API reads **annotations** from the MaaSModelRef to populate `modelDetails` in the response (display name, description, use case, context window, model capabilities). See [MaaSModelRef annotations](../reference/crds/maas-model-ref.md#annotations) for the full list.

5. The filtered list is returned to the client.

```mermaid
sequenceDiagram
    participant Client
    participant API as MaaS API
    participant Cache as MaaSModelRef informer cache

    Client->>API: GET /v1/models (Authorization header)
    API->>Cache: List cached MaaSModelRefs
    Cache-->>API: MaaSModelRef list
    API->>API: Filter by subscription, access and readiness
    API->>API: Map to OpenAI-style entries
    API-->>Client: JSON data array of models
```

Without a MaaSModelRef lister, the API returns an empty list. If the lister returns an error, the API responds with HTTP 500.

## Subscription Filtering and Aggregation

With a user token, the default list includes accessible `Active` and `Degraded` subscriptions that are not being deleted. An API key or the `X-MaaS-Subscription` header selects one subscription. That subscription can also be `Pending` or `Invalid`. In every case, the model must be ready and the caller must have access. A listing does not guarantee that inference will succeed.

### Authentication-Based Behavior

#### API Key Authentication (Bearer sk-oai-*)

The API lists only models from the subscription bound to the key at mint time.

```bash
# API key bound to "premium-subscription"
curl -H "Authorization: Bearer sk-oai-abc123..." \
     https://maas.example.com/maas-api/v1/models

# Returns models from "premium-subscription" only
```

#### User Token Authentication (OpenShift/OIDC tokens)

By default, the API combines matching models across subscriptions and attaches subscription metadata to each entry.

```bash
# User with access to "basic" and "premium" subscriptions
curl -H "Authorization: Bearer $(oc whoami -t)" \
     https://maas.example.com/maas-api/v1/models

# Returns models from both subscriptions with subscription metadata
```

To list models from one subscription, specify its name in `X-MaaS-Subscription`.

```bash
# Filter to only "premium" subscription models
curl -H "Authorization: Bearer $(oc whoami -t)" \
     -H "X-MaaS-Subscription: premium-subscription" \
     https://maas.example.com/maas-api/v1/models

# Returns only "premium-subscription" models
```

### Subscription Metadata

All models in the response include a `subscriptions` array with metadata for each subscription providing access to that model:

```json
{
  "object": "list",
  "data": [
    {
      "id": "llama-2-7b-chat",
      "kind": "LLMInferenceService",
      "created": 1672531200,
      "object": "model",
      "owned_by": "model-namespace/llama-2-7b-chat",
      "url": "https://maas.example.com",
      "ready": true,
      "subscriptions": [
        {
          "name": "basic-subscription",
          "displayName": "Basic Tier",
          "description": "Basic subscription with standard rate limits"
        },
        {
          "name": "premium-subscription",
          "displayName": "Premium Tier",
          "description": "Premium subscription with higher rate limits"
        }
      ]
    }
  ]
}
```

## Registering models

To have models appear via the **MaaSModelRef** flow:

1. Install the **MaaS controller** (CRDs, controller deployment, and optionally the default-deny policy). See [maas-controller README](https://github.com/opendatahub-io/models-as-a-service/tree/main/maas-controller).

2. Ensure the underlying **LLMInferenceService** exists and (if applicable) has an HTTPRoute created by KServe.

3. Create a **MaaSModelRef** for each model you want to expose, in the **same namespace** as the backend:

        apiVersion: maas.opendatahub.io/v1alpha1
        kind: MaaSModelRef
        metadata:
          name: my-model-name
          namespace: llm        # MUST match LLMInferenceService namespace
          annotations:
            openshift.io/display-name: "My Model"
            openshift.io/description: "A general-purpose LLM"
        spec:
          modelRef:
            kind: LLMInferenceService
            name: my-llm-isvc-name   # References resource in same namespace

4. Include the MaaSModelRef in a MaaSSubscription and grant access through a MaaSAuthPolicy. Once the controller reports `Ready=True`, check `GET /v1/models` as a subscriber.

You can use the [maas-system samples](https://github.com/opendatahub-io/models-as-a-service/tree/main/docs/samples/maas-system) as a template; the install script deploys LLMInferenceService + MaaSModelRef + MaaSAuthPolicy + MaaSSubscription together so dependencies resolve correctly.

## MaaSModelRef Status and Phases

The controller populates `status.endpoint` and `status.phase` during reconciliation. The API uses these fields when listing models.

**Phase values:**

| Phase | Meaning |
|-------|---------|
| **Pending** | The controller is waiting for a route, tenant, subscription, access policy or backend |
| **Ready** | The controller reports the model as ready for listing |
| **Unhealthy** | Model is governed but has no endpoint: the backend is not ready, or the Gateway's OpenShift Route lookup failed |
| **Failed** | Reconciliation failed (unknown `kind`, backend error, or unsupported) |
| **Invalid** | The model specification is invalid |

See [MaaSModelRef CRD reference](../reference/crds/maas-model-ref.md) for complete status field documentation.

## Annotations for UI and API

MaaSModelRef annotations (`openshift.io/display-name`, `openshift.io/description`, `opendatahub.io/genai-use-case`, `opendatahub.io/context-window`) are consumed by both the OpenShift console and the MaaS API `/v1/models` endpoint (`modelDetails` field).

See [MaaSModelRef annotations](../reference/crds/maas-model-ref.md#annotations) for the complete list and examples.

---

## Related documentation

- [MaaS Controller README](https://github.com/opendatahub-io/models-as-a-service/tree/main/maas-controller) — install and MaaSModelRef/MaaSAuthPolicy/MaaSSubscription
- [Model setup](./model-setup.md) — configuring LLMInferenceServices (gateway reference) as backends for MaaSModelRef
- [Architecture](../concepts/architecture.md) — overall MaaS architecture
