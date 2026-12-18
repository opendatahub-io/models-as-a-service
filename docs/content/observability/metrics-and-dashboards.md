# Metrics and Dashboards

## Key Metrics

### Token and Request Metrics

| Metric | Type | Labels | Use For |
|--------|------|--------|---------|
| `authorized_hits_total` | Counter | `tenant_name`, `tenant_namespace`, `priority_class`, `identity_resolution_outcome`, `model` | Model-level token consumption (input + output) |
| `authorized_calls_total` | Counter | `tenant_name`, `tenant_namespace`, `priority_class`, `identity_resolution_outcome` | Model-independent API request volume |
| `limited_calls_total` | Counter | `limitador_namespace` | **Rate Limiting** - Requests denied due to quotas |

!!! note "`model` label availability"
    `model` is only available on `authorized_hits_total`. Prometheus metrics intentionally do not contain user, subscription, organization, or cost-center labels. Use the structured access-log dashboards for identity, billing, and per-organization usage.

!!! note "Total tokens only"
    Token consumption is reported as total tokens (prompt + completion) per request. Input/output split requires upstream Kuadrant wasm-shim changes.

### Latency Metrics

| Metric | Labels | Description |
|--------|--------|-------------|
| `istio_request_duration_milliseconds_bucket` | `destination_service_name`, `tenant_name`, `tenant_namespace` | Gateway-level latency (no model or identity labels) |
| `vllm:e2e_request_latency_seconds` | `model_name` | Model inference end-to-end latency |
| `vllm:time_to_first_token_seconds` | `model_name` | Time to First Token (TTFT) |
| `vllm:inter_token_latency_seconds` | `model_name` | Inter-Token Latency (ITL) |

#### Gateway Latency Tracking

Istio Telemetry adds only bounded tenant scope to gateway latency. Subscription
and organization attribution is available from structured access logs, not from
Prometheus series. The controller-rendered `REQUEST_DURATION` override supplies
the tenant labels shown below; a standalone provider-only Telemetry without
these overrides does not add them. See [Identity headers](../architecture-internals/authentication-internals.md#identity-headers-and-defense-in-depth).

```yaml
apiVersion: telemetry.istio.io/v1
kind: Telemetry
metadata:
  name: latency-per-subscription
  namespace: <gateway-namespace>
spec:
  selector:
    matchLabels:
      gateway.networking.k8s.io/gateway-name: <gateway-name>
  metrics:
    - providers:
        - name: prometheus
      overrides:
        - match:
            metric: REQUEST_DURATION
            mode: CLIENT_AND_SERVER
          tagOverrides:
            tenant_name:
              operation: UPSERT
              value: '"<tenant-name>"'
            tenant_namespace:
              operation: UPSERT
              value: '"<tenant-namespace>"'
```

### Limitador Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `limitador_up` | Gauge | Limitador running (1 = up) |
| `datastore_partitioned` | Gauge | Partitioned from datastore (0 = healthy) |
| `datastore_latency` | Histogram | Latency to backing datastore |

See [Limitador source](https://github.com/Kuadrant/limitador/blob/main/limitador-server/src/prometheus_metrics.rs).

### Authorino Metrics

Exposed on `/server-metrics` (port 8080):

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `auth_server_authconfig_total` | Counter | `namespace`, `authconfig` | Total AuthConfig evaluations |
| `auth_server_authconfig_duration_seconds` | Histogram | `namespace`, `authconfig` | Auth evaluation latency |
| `auth_server_authconfig_response_status` | Counter | `namespace`, `authconfig`, `status` | Auth response status (OK, denied) |
| `auth_server_response_status` | Counter | `status` | Aggregate auth response status |
| `auth_server_evaluator_total` | Counter | `namespace`, `authconfig`, `evaluator_type`, `evaluator_name` | Per-evaluator runs (MaaS enables `metrics` on **`apiKeyValidation`**, **`subscription-info`**, and the fixed-name **`reject-invalid-request-id`** denial rule) |
| `auth_server_evaluator_cancelled` | Counter | same | Failures/cancellations (metadata alert below) |

!!! note "Two endpoints"
    Kuadrant `authorino-operator-monitor` scrapes `/metrics` (controller-runtime). MaaS `authorino-server-metrics` ServiceMonitor scrapes `/server-metrics` (auth evaluation).

!!! note "Metadata evaluator metrics"
    Query `evaluator_type="METADATA_GENERIC_HTTP"` and `evaluator_name=~"apiKeyValidation|subscription-info"`. Series appear after traffic hits each evaluator.

**Alert:** `authorino-maas-metadata-evaluator-prometheusrule.yaml` — **`MaaSAuthorinoMetadataEvaluatorHighFailureRate`** (`cancelled`/`total` > 10% over 5m, traffic guard, **`for: 5m`**). **Remediate:** maas-api health; Authorino → maas-api TLS/NetworkPolicy; confirm **`/server-metrics`** is scraped.

**Authentication Alerts:** `authorino-maas-authentication-alerts` — two alerts for gateway authentication health (covers all auth methods: OIDC/JWT, API key, TokenReview):

| Alert | Condition | Severity |
|-------|-----------|----------|
| **`MaaSAuthorinoAuthenticationHighFailureRate`** | >10% of auth attempts return `UNAUTHENTICATED` over 5m | warning |
| **`MaaSAuthorinoAuthenticationHighLatency`** | P95 `auth_server_authconfig_duration_seconds` >2s over 5m | warning |

**Remediate:** IdP (Keycloak/OIDC provider) health; JWKS endpoint reachability; API key / token validity; consider increasing `Tenant.spec.externalOIDC.ttl` if IdP is slow but reliable. See [External OIDC Configuration](../advanced-administration/external-oidc.md).

### vLLM Metrics

Exposed on `/metrics` (port 8000). Supported backends: vLLM v0.7.x, llm-d v0.1.x, llm-d-inference-sim v0.8.2.

| Metric | Type | Description |
|--------|------|-------------|
| `vllm:num_requests_running` | Gauge | Requests currently processing |
| `vllm:num_requests_waiting` | Gauge | Requests queued waiting |
| `vllm:request_prompt_tokens` | Histogram | Per-request prompt token counts (`_sum` gives cumulative) |
| `vllm:request_generation_tokens` | Histogram | Per-request generation token counts |
| `vllm:prompt_tokens_total` | Counter | Total prompt tokens processed |
| `vllm:generation_tokens_total` | Counter | Total generation tokens processed |
| `vllm:kv_cache_usage_perc` | Gauge | KV-cache usage (0-1) |
| `vllm:request_queue_time_seconds` | Histogram | Time in queue before processing (vLLM/llm-d only) |
| `vllm:request_success_total` | Counter | Successful requests |
| `vllm:request_prefill_time_seconds` | Histogram | Prefill phase time |
| `vllm:request_decode_time_seconds` | Histogram | Decode phase time |

!!! note "Counter `_total` suffix"
    Python prometheus_client appends `_total` when exposing counters. The actual metric names are `vllm:prompt_tokens_total` and `vllm:generation_tokens_total`.

!!! note "Lazily registered"
    Some metrics only appear after first event (e.g., `request_queue_time_seconds` after first queued request). Dashboard panels show "No Data" until traffic is generated.

See [vLLM metrics docs](https://docs.vllm.ai/en/stable/usage/metrics/).

## Common Queries

**Token consumption (billing):**

```promql
# Total tokens per model
sum by (model) (authorized_hits_total)

# Token rate per model (tokens/sec)
sum by (model) (rate(authorized_hits_total[5m]))

# Total API request rate
(sum(rate(authorized_calls_total[5m])) OR vector(0)) +
  (sum(rate(limited_calls_total[5m])) OR vector(0))
```

**Request volume (capacity):**

```promql
# Request rate by tenant
sum by (tenant_name, tenant_namespace) (rate(authorized_calls_total[5m]))
```

**Inference success rate:**

```promql
# Success rate (defaults to 100% when no data)
sum(rate(vllm:request_success_total[5m])) /
  sum(rate(vllm:e2e_request_latency_seconds_count[5m])) OR vector(1)
```

**Rate limiting:**

```promql
# Rate limit ratio (% rejected)
(100 * sum(limited_calls_total) /
  (sum(authorized_calls_total) + sum(limited_calls_total))) OR vector(0)

# Rate limit violations per second by limitador namespace
sum by (limitador_namespace) (rate(limited_calls_total[5m]))
```

**Latency (tenant scope):**

```promql
# P99 gateway latency by tenant
histogram_quantile(0.99, sum by (tenant_name, tenant_namespace, le)
  (rate(istio_request_duration_milliseconds_bucket[5m])))

# P50 gateway latency by tenant
histogram_quantile(0.5, sum by (tenant_name, tenant_namespace, le)
  (rate(istio_request_duration_milliseconds_bucket[5m])))
```

## Perses Dashboards

Usage dashboards appear in the ODH/RHOAI observability console. The Loki-based
dashboards are deployed with the usage-log resources and are the supported
location for user, subscription, organization, and cost-center attribution. The
legacy Prometheus dashboard is optional via `usageMetricsDashboard` and is
limited to model-level aggregates. See [Setup](setup.md). Operator vs Kustomize
ownership and cleanup: [Operations](operations.md#cleanup).

| Dashboard | When | Contents |
|-----------|------|----------|
| **Usage (legacy)** (`dashboard-3-maas-usage-admin`) | `usageMetricsDashboard: true` | Model-level token and request aggregates (Prometheus) |
| **Usage** (`dashboard-4-maas-usage-logs-admin`) | Always, while `Config/default` exists | Admin usage from structured access logs (Loki) |
| **My Usage** (`dashboard-5-maas-usage-logs`) | Always, while `Config/default` exists | User-scoped usage from structured access logs |

## Identity-label migration audit

The Prometheus path is deliberately bounded:

- `TelemetryPolicy` retains `model` and bounded tenant/priority/outcome
  dimensions. It does not emit `user`, `subscription`, `organization_id`, or
  `cost_center`.
- Istio gateway latency telemetry retains tenant scope but does not emit
  subscription or organization dimensions.
- The legacy `dashboard-3-maas-usage-admin` is model-level only. It remains
  available as an opt-in compatibility view through
  `Config.spec.usageMetricsDashboard`.
- The admin and user usage dashboards (`dashboard-4` and `dashboard-5`) use
  OTel/Loki structured access logs for per-user, subscription, organization,
  cost-center, API-key, and model views. Loki queries exclude literal `-`
  identity/model values and read the split `tokens_prompt`,
  `tokens_completion`, and `tokens_total` fields.
- AI Grid and attribution tests assert model-scoped Prometheus counters and
  retain organization/subscription assertions on Loki records.

The usage-log collector and Loki index configuration continue to promote
`organization_id`, `user_id`, `tenant_name`, `subscription`, and model fields.
The per-tenant EnvoyFilter supplies the tenant namespace and organization
identity at reconcile time, so the same manifests work when the policy engine
is installed in either `kuadrant-system` or `rh-connectivity-link`. The
observability install script selects the Authorino namespace dynamically for
conditional monitors and rules.

End-to-end Loki parity remains environment-dependent. QE tracking currently
blocks claiming full cross-cluster validation under `RHOAIENG-102420`,
`RHOAIENG-102728`, and `RHOAIENG-102729`; the checked-in contract tests still
validate the Prometheus label boundary and the Loki query/schema contract.

!!! note "Inference Success Rate"
    Dashboards use `rate()` on vLLM counters to handle pod restarts correctly. `NaN` (when no traffic) is filtered to default to 100%.

!!! info "Tokens vs Requests"
    **Model-level token consumption** (`authorized_hits_total`) is for operational
    aggregates. **Request counts** (`authorized_calls_total`) are for capacity
    planning. Use OTel/Loki access logs for billing and identity attribution.
