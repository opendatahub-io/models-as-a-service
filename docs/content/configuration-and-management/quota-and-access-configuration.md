# Quota and Access Configuration

This guide provides step-by-step instructions for configuring MaaSModelRef, MaaSAuthPolicy, and MaaSSubscription. For conceptual overview, see [Access and Quota Overview](../concepts/subscription-overview.md) and [Model Reference](../concepts/model-reference.md).

## Prerequisites

- **MaaS platform installed** — See [Install MaaS Components](../install/maas-setup.md)
- **LLMInferenceService** for your model (or external model endpoints)
- Cluster admin or equivalent permissions to create CRs in the `models-as-a-service` and model namespaces

!!! note "Deploy a sample model"
    Command to deploy simulator model as `free-model`:

    ```bash
    kustomize build 'https://github.com/opendatahub-io/models-as-a-service//docs/samples/maas-system/free/llm?ref=main' | \
      sed 's/facebook-opt-125m-simulated/free-model/g' | kubectl apply -f -
    ```

## Overview: What You'll Accomplish

Before running the configuration steps, here is the flow you will set up:

1. **Register models** — Create a MaaSModelRef for each model so MaaS knows about it and can expose it through the API. The controller reconciles each ref and populates the endpoint.

2. **Grant access** — Create MaaSAuthPolicy resources that define *which* groups or users can use *which* models. A user must match a policy to see and call a model.

3. **Define subscriptions** — Create MaaSSubscription resources that define *quota* (token rate limits) for groups or users. A user must have both access (policy) and quota (subscription) to use a model.

4. **Validate** — Confirm the CRs are reconciled, policies are enforced, and you can list models and run inference.

## Configuration Steps

Set the namespace and name of your LLMInferenceService (used in the commands below):

```bash
MODEL_NS=llm
MODEL_NAME=free-model  # From the Prerequisites deploy; or: kubectl get llminferenceservice -n $MODEL_NS -o jsonpath='{.items[0].metadata.name}'
```

### 1. Register Models (MaaSModelRef)

Create a MaaSModelRef for each model you want to expose through MaaS. The MaaSModelRef must be in the **same namespace** as the LLMInferenceService. The `spec.modelRef.name` must match the LLMInferenceService name.

```yaml
kubectl apply -f - <<EOF
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSModelRef
metadata:
  name: ${MODEL_NAME}-ref
  namespace: ${MODEL_NS}
spec:
  modelRef:
    kind: LLMInferenceService
    name: ${MODEL_NAME}
EOF
```

Verify the controller has reconciled and set the endpoint:

```bash
kubectl get maasmodelref -n ${MODEL_NS}
# Check status.endpoint and status.phase
```

### 2. Grant Access (MaaSAuthPolicy)

Create an MaaSAuthPolicy to define which groups/users can access which models:

```yaml
kubectl apply -f - <<EOF
# MaaSAuthPolicy must be deployed to the models-as-a-service namespace
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSAuthPolicy
metadata:
  name: free-access
  namespace: models-as-a-service
spec:
  modelRefs:
    - name: ${MODEL_NAME}-ref
      namespace: ${MODEL_NS}
  subjects:
    groups:
      - name: free-users
    users: []
EOF
```

Verify that the `MaaSAuthPolicy` is ready and that the access policy of the tenant's Gateway is enforced:

```bash
kubectl wait --for=condition=Ready maasauthpolicy/free-access -n models-as-a-service --timeout=120s
kubectl wait --for=condition=AccessEnforced maasauthpolicy/free-access -n models-as-a-service --timeout=120s
```

If the first command times out, check the message of the `Ready` condition. If the second one does, see [AccessEnforced condition](../reference/crds/maas-auth-policy.md#accessenforced-condition) for the possible reasons.

**Multiple policies per model**: You can create multiple MaaSAuthPolicies that reference the same model. The controller aggregates them — a user matching any policy gets access.

### 3. Define Subscriptions (MaaSSubscription)

Create a MaaSSubscription to define per-model token rate limits for owner groups:

```yaml
kubectl apply -f - <<EOF
# MaaSSubscription must be deployed to the models-as-a-service namespace
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSSubscription
metadata:
  name: free-subscription
  namespace: models-as-a-service
spec:
  owner:
    groups:
      - name: free-users
    users: []
  modelRefs:
    - name: ${MODEL_NAME}-ref
      namespace: ${MODEL_NS}
      tokenRateLimits:
        - limit: 100
          window: 1m
  priority: 10
EOF
```

**Subscription-specific Gateway headers (experimental):** Add the `experimental.maas.opendatahub.io/headers` annotation to inject one or more upstream request headers when Gateway authentication resolves a request to that subscription. The value must be a JSON object mapping `x-grid-*` header names to arrays of strings; multiple values are sent as a comma-separated header.
Client-supplied `x-grid-*` headers are rejected unless their names are configured, and configured names are replaced with the selected subscription's values.

```yaml
metadata:
  annotations:
    experimental.maas.opendatahub.io/headers: '{"x-grid-geo-fencing":["region1","region2"]}'
```

Verify the MaaSSubscription is active (TokenRateLimitPolicy created and enforced):

```bash
# List generated TokenRateLimitPolicy (may take a moment for controller to reconcile)
kubectl get tokenratelimitpolicy -n ${MODEL_NS} -l maas.opendatahub.io/model=${MODEL_NAME}-ref

# Wait for this model's TokenRateLimitPolicy to be accepted by the controller, then
# confirm that some policy targeting the same HTTPRoute is enforced at the gateway. On
# a shared route (see the note below) the enforced policy may be a sibling's, with this
# one Accepted but Overridden — that is benign, so do not wait for Enforced on it.
# (kubectl wait cannot check the route-wide Enforced condition: overridden policies are
# never Enforced, so check with jq instead — re-run until it prints true.)
TRLP=$(kubectl get tokenratelimitpolicy -n ${MODEL_NS} -l maas.opendatahub.io/model=${MODEL_NAME}-ref -o jsonpath='{.items[0].metadata.name}')
[[ -n "$TRLP" ]] && kubectl wait --for=condition=Accepted=true tokenratelimitpolicy/${TRLP} -n ${MODEL_NS} --timeout=120s
ROUTE=$(kubectl get tokenratelimitpolicy ${TRLP} -n ${MODEL_NS} -o jsonpath='{.spec.targetRef.name}')
kubectl get tokenratelimitpolicy -n ${MODEL_NS} -o json | jq --arg route "${ROUTE}" \
  '[.items[] | select(.spec.targetRef.name == $route) | .status.conditions[]? | select(.type == "Enforced" and .status == "True")] | length > 0' 
```

!!! note "Multiple model references on one HTTPRoute"
    When more than one **MaaSModelRef** resolves to the same **HTTPRoute** (for example, per-tenant model refs for one shared model), the controller still creates one **TokenRateLimitPolicy** per model ref, but every policy on that route carries the limit groups of **all** model refs on it. Per-subscription limits therefore stay independent regardless of which policy the gateway enforces (RHAI-135613).
    
    Kuadrant applies only one **TokenRateLimitPolicy** per route (oldest wins, ties by name), so the other policies on the route can show an **`Enforced`** condition with reason **`Overridden`** (or similar). That is expected and benign: the enforced policy carries the same limits as the overridden ones. For **MaaSSubscription** readiness, the controller checks each TRLP's **`Accepted`** condition.
    
    **Inspection:**
    
    List TRLPs that target an HTTPRoute, then inspect **`Accepted`** (controller readiness) and **`Enforced`** (gateway application):
    
    ```bash
    # List TRLPs that target an HTTPRoute (namespace/name → route name)
    kubectl get tokenratelimitpolicy -A -o json | jq -r '.items[] | select(.spec.targetRef.kind=="HTTPRoute") | "\(.metadata.namespace)/\(.metadata.name) → \(.spec.targetRef.name)"' | sort
    
    # Accepted + Enforced condition status per TRLP (needs jq; if this fails, use kubectl describe on each TRLP)
    kubectl get tokenratelimitpolicy -A -o json | jq -r '
      .items[] | select(.spec.targetRef.kind == "HTTPRoute")
      | . as $i
      | (($i.status.conditions // []) | map(select(.type == "Accepted")) | .[0]) as $a
      | (($i.status.conditions // []) | map(select(.type == "Enforced")) | .[0]) as $e
      | [
          $i.metadata.namespace,
          $i.metadata.name,
          $i.spec.targetRef.name,
          (($a // {}) | .status // "?"),
          (($e // {}) | .status // "?"),
          (($e // {}) | .reason // "")
        ] | @tsv'
    ```
    
    **How to interpret it:** Several TRLPs sharing the same `spec.targetRef.name` is expected on a shared route. `Overridden` on the younger policies is benign; every policy on the route lists the same subscriptions in its **`maas.opendatahub.io/shared-route-subscriptions`** annotation and the same limit groups in **`spec.limits`**.
    
!!! warning "Token rate limiting and API format"
    **TokenRateLimitPolicy** enforcement applies to **`/v1/chat/completions`** and **`/v1/embeddings`** endpoints (OpenAI format). Requests using **`/v1/messages`** (Anthropic Messages API) or **`/v1/responses`** (OpenAI Responses API) are **not** subject to token rate limits.
    
    Limitador counts tokens using the `usage.total_tokens` field in the response body. OpenAI Chat Completions and Embeddings responses both include this field. Embedding requests consume **prompt tokens only** (no completion tokens); these count toward the same subscription token budget as chat completions. Anthropic Messages and OpenAI Responses report usage differently (`input_tokens`/`output_tokens` without `total_tokens`), so the rate limiting integration cannot extract the token count.
    
    Authentication, subscription validation, and model access controls still apply to all endpoints — only token-based rate limiting enforcement is affected.

!!! note "`/v1/rerank` (JSON body-based routing)"
    **AuthPolicy** and **MaaSSubscription** apply to **`POST {gateway}/v1/rerank`** the same way as chat: clients send `Authorization` and a JSON **`model`** field; the gateway promotes **`model`** to **`X-Gateway-Model-Name`** internally (Praxis pre-ExtProc). **TokenRateLimitPolicy does not meter rerank** when responses omit `usage.total_tokens` (typical Jina/Cohere-compatible rerank shapes). Usage logs include `/v1/rerank` in OTEL path matchers; token columns may be **`0`** when the response has no usage block.

    Per-modality request quotas (for example rerank RPM separate from subscription token limits) are not configured here; auth and subscription enforcement apply as for other JSON BBR paths.

### Model server must include usage data

Token rate limiting requires the model server to return `usage.total_tokens` in every OpenAI-format response, including streaming chat completions. Without this, the gateway sees 0 tokens consumed and rate limits are never triggered. Embedding endpoints are unaffected because they always return non-streaming JSON with `usage.total_tokens`.

How to enable this depends on the model server:

**vLLM / llm-d** — start the server with `--enable-force-include-usage`. This can be passed as a container arg, appended to `VLLM_ADDITIONAL_ARGS`, or added to the `vllm serve` command line. See the [vLLM documentation](https://docs.vllm.ai/en/stable/cli/serve/#-enable-force-include-usage-no-enable-force-include-usage) for details.

**TGI (Text Generation Inference)** — consult the TGI documentation for the equivalent server option that includes usage data in streaming responses.

**Other servers** — ensure the server includes a `usage` object with `total_tokens` in every `/v1/chat/completions` response, including streamed (SSE) responses. The gateway extracts this field for rate limiting regardless of which server produced it.

### Compressed responses

The token counter reads `usage.total_tokens` from the response body and cannot read a compressed body. Most clients ask for compression without being told to: the OpenAI and Anthropic SDKs, Python `requests` and Node `fetch` all send `Accept-Encoding: gzip` by default. MaaS gateways therefore handle compression themselves:

- The gateway removes the client's `Accept-Encoding` header, so the model server or external provider is not asked to compress.
- A response the provider gzips anyway is decoded at the gateway before tokens are counted. Counting such a response needs RHCL 1.5 or later: RHCL 1.4 serves it without counting it.
- A client that accepts `gzip` gets JSON and other text responses (`text/plain`, `text/html`, XML) back gzip-compressed. A response stays uncompressed when its `Content-Length` is under 30 bytes, when the provider sent it with `Cache-Control: no-transform`, or when it is streamed (`text/event-stream`). The gateway does not compress with `br` or `zstd`. Clients should go by the `Content-Encoding` header of each response.

maas-controller renders this as the `maas-gateway-encoding` EnvoyFilter (`maas-gateway-encoding-<tenant>` for other tenants) in the gateway namespace, one per tenant Gateway. It must be applied after the other EnvoyFilters on the gateway, which its `priority` takes care of. Do not remove it or lower its priority: responses would still be served, but compressed ones would no longer be counted, and usage logs would lose their token counts.

!!! note "Namespace requirements"
    Both **MaaSAuthPolicy** and **MaaSSubscription** must be installed in the `models-as-a-service` namespace. Each `modelRefs` entry must specify the `namespace` where the MaaSModelRef lives (e.g. `llm`).

!!! warning "Using the `users` field"
    The `subjects.users` (MaaSAuthPolicy) and `owner.users` (MaaSSubscription) fields should be used only for **Service Accounts** and similar programmatic identities, not for many individual human users. Having too many distinct users can cause cardinality issues in rate limiting and policy enforcement. Prefer `groups` for human users. For detailed guidance on cardinality limits, monitoring, and when to use groups vs users, see [Subscription Cardinality](../advanced-administration/subscription-cardinality.md).

**Premium example** with higher limits:

```yaml
kubectl apply -f - <<EOF
# MaaSSubscription must be deployed to the models-as-a-service namespace
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSSubscription
metadata:
  name: premium-subscription
  namespace: models-as-a-service
spec:
  owner:
    groups:
      - name: premium-users
    users: []
  modelRefs:
    - name: ${MODEL_NAME}-ref
      namespace: ${MODEL_NS}
      tokenRateLimits:
        - limit: 100000
          window: 24h
  priority: 20
  tokenMetadata:
    organizationId: "premium-org"
    costCenter: "ai-team"
EOF
```

**Unlimited example** with no token budget:

Some subscriptions should not be throttled at all - internal tooling, a batch pipeline, or the team that owns the model. Set `unlimited: true` on the model reference instead of `tokenRateLimits`:

```yaml
  modelRefs:
    - name: ${MODEL_NAME}-ref
      namespace: ${MODEL_NS}
      unlimited: true
```

Each model reference sets exactly one of `unlimited: true` or `tokenRateLimits`. Token usage is still metered, so `authorized_hits` and the usage dashboards keep reporting it.

!!! tip "Replace fake high limits with `unlimited`"
    A rate like `limit: 99999` / `window: 1s` approximates "no limit" at a real cost. Kuadrant copies every token rate limit into every route match of the gateway's WasmPlugin, a single object that etcd caps at 1.5 MiB. All unlimited subscriptions on a model share one metering-only limit, so each one adds a short predicate clause instead of a full limit.

### 4. Validate the Configuration

**Check CRs and generated policies:**

```bash
kubectl get maasmodelref -n ${MODEL_NS}
kubectl get maasauthpolicy,maassubscription -n models-as-a-service
kubectl get tokenratelimitpolicy,ratelimitpolicy -n ${MODEL_NS}
```

**Create groups and add users** (OpenShift example):

```bash
# Create groups if they do not exist
oc adm groups new free-users 2>/dev/null || true
oc adm groups new premium-users 2>/dev/null || true

# Add users to each group
oc adm groups add-users free-users alice@example.com
oc adm groups add-users premium-users bob@example.com
```

**Create API keys and verify access:**

Create an API key as a user in `free-users` and another as a user in `premium-users`. Follow the [Validation](../install/validation.md) guide to:

1. Get the gateway endpoint and create an API key for each user
2. List models and run inference with each API key
3. Test with both groups to confirm access and different rate limits — free-users (100 tokens/min) vs premium-users (100,000 tokens/24h)

## Multiple Subscriptions per User

When a user belongs to multiple groups that each have a subscription, the access depends on the API key used. A subscription is bound to each API key at minting (explicit or highest priority). See [API Key Management](../user-guide/api-key-management.md).

## Troubleshooting

### 403 Forbidden: "access denied to requested subscription"

**Cause:** User requested a subscription they do not belong to (group membership), or one that does not exist. The response is the same in both cases.

**Fix:** Check the subscription name and ensure the user is in a group listed in the subscription's `spec.owner.groups`.

### 403 Forbidden: "subscription is not ready"

**Cause:** `GET /v1/models` was called for a subscription that is `Failed` or that the controller has not reconciled yet. Without `X-MaaS-Subscription`, a user token gets a list that leaves such subscriptions out.

**Fix:** Check the `Ready` condition of the MaaSSubscription for the reason:

```bash
kubectl describe maassubscription <subscription-name> -n models-as-a-service
```

A new subscription, or one whose models have no HTTPRoute yet, becomes ready without a change to the MaaSSubscription once the controller catches up. Otherwise, correct the `spec.modelRefs` entries that the status reports as not ready.

### 429 Too Many Requests

**Cause:** User exceeded token rate limit for the model.

**Fix:** Wait for the rate limit window to reset, or upgrade to a subscription with higher limits.

### Model not appearing in GET /v1/models

**Cause:** MaaSModelRef missing, not reconciled, or access probe failed.

**Fix:**

- Verify MaaSModelRef exists in the model namespace (e.g. `llm`) and has `status.phase: Ready`
- Check MaaSAuthPolicy in `models-as-a-service` includes the user's groups and references the MaaSModelRef with correct `name` (e.g. `${MODEL_NAME}-ref`) and `namespace`
- Ensure MaaSSubscription in `models-as-a-service` exists for the model and user's groups

### Token rate limits not enforced (no 429 errors)

**Cause:** The model server is not returning `usage.total_tokens` in responses. The gateway sees 0 tokens consumed and never triggers the rate limit. This commonly affects streaming chat completion requests.

**Fix:** Ensure the model server returns `usage.total_tokens` in every response. For vLLM / llm-d, start with `--enable-force-include-usage`; for other servers, use the equivalent option. See [Model server must include usage data](#model-server-must-include-usage-data) for server-specific instructions.

**Cause:** The provider's responses reach the token counter compressed. This happens when the `maas-gateway-encoding` EnvoyFilter is missing from the gateway namespace or is not applied last (see [Compressed responses](#compressed-responses)). For each such response the gateway pod logs a wasm `JSON parse error: UnexpectedByte(31)` (byte 31 is the first byte of a gzip stream).

**Fix:** Check that the EnvoyFilter exists for the tenant's Gateway, and that in the gateway's Envoy configuration `envoy.filters.http.compressor` is the first HTTP filter and `envoy.filters.http.decompressor` is the one directly in front of `envoy.filters.http.router`.

**Cause:** The provider gzips its responses without being asked to, and the cluster runs RHCL 1.4. The gateway decodes those responses, but RHCL 1.4 does not count a decoded response, and the gateway logs no parse error for it.

**Fix:** Upgrade to RHCL 1.5 or later (see [Version Compatibility](../install/prerequisites.md#version-compatibility)).

### Policies not enforced

**Cause:** Kuadrant controller may need to re-sync.

**Fix:**

```bash
kubectl delete pod -l control-plane=controller-manager -n kuadrant-system
kubectl wait --for=condition=Enforced=true tokenratelimitpolicy/<policy-name> -n llm --timeout=2m
```

## Related Documentation

- [Access and Quota Overview](../concepts/subscription-overview.md) — How policies and subscriptions work together
- [Model Reference](../concepts/model-reference.md) — Conceptual overview
- [API Key Management](../user-guide/api-key-management.md)
- [Validation](../install/validation.md)
