# Metrics and Dashboards

## Key Metrics

### Token and Request Metrics

| Metric | Type | Labels | Use For |
|--------|------|--------|---------|
| `authorized_hits` | Counter | `user`, `tenant_name`, `tenant_namespace`, `subscription`, `priority_class`, `identity_resolution_outcome`, `model` | **Billing/Cost** - Total tokens consumed (input + output) |
| `authorized_calls` | Counter | `user`, `tenant_name`, `tenant_namespace`, `subscription`, `priority_class`, `identity_resolution_outcome` | **API Usage** - Number of API calls allowed |
| `limited_calls` | Counter | `limitador_namespace` | **Rate Limiting** - Requests denied due to quotas |

!!! note "`model` label availability"
    `model` label is only available on `authorized_hits`. `limited_calls` does not carry MaaS producer-scope labels. Organization-specific queries must require nonempty `organization_id`, tenant, and subscription scope; empty values identify incomplete or unscopable series.

!!! note "Total tokens only"
    Token consumption is reported as total tokens (prompt + completion) per request. Input/output split requires upstream Kuadrant wasm-shim changes.

### Latency Metrics

| Metric | Labels | Description |
|--------|--------|-------------|
| `istio_request_duration_milliseconds_bucket` | `destination_service_name`, `tenant_name`, `tenant_namespace`, `subscription`, `organization_id` (optional) | Gateway-level latency (no model or user label) |
| `vllm:e2e_request_latency_seconds` | `model_name` | Model inference end-to-end latency |
| `vllm:time_to_first_token_seconds` | `model_name` | Time to First Token (TTFT) |
| `vllm:inter_token_latency_seconds` | `model_name` | Inter-Token Latency (ITL) |

#### Per-Subscription Latency Tracking

Istio Telemetry adds producer-scope and subscription dimensions to gateway latency from controller-resolved values and the `X-MaaS-Subscription` and `x-maas-organization-id` response headers. The organization dimension is controlled by `metrics.captureOrganization`. See [Identity headers](../architecture-internals/authentication-internals.md#identity-headers-and-defense-in-depth).

```yaml
apiVersion: telemetry.istio.io/v1
kind: Telemetry
metadata:
  name: latency-per-subscription
spec:
  metrics:
  - overrides:
    - match:
        metric: REQUEST_DURATION
      tagOverrides:
        subscription:
          value: request.headers["x-maas-subscription"]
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

#### Auth Decision Recording Rules

Pre-aggregated recording rules for dashboards and alerting. Defined in `authorino-maas-metadata-evaluator-prometheusrule.yaml` under the `maas.authorino.auth-decisions` rule group.

| Recording Rule | Description |
|---------------|-------------|
| `maas:auth_decisions:rate5m` | 5-minute rate of auth decisions by `authconfig`, `namespace`, and `status` |
| `maas:auth_deny_ratio:rate5m` | 5-minute deny ratio per `authconfig` and `namespace` (includes zero fallback for policies with no denials) |
| `maas:auth_latency_p95:5m` | P95 auth evaluation latency per `authconfig` and `namespace` |

| Alert | Condition | Severity |
|-------|-----------|----------|
| **`MaaSHighAuthDenyRate`** | >10% deny ratio sustained for 10 minutes (with minimum traffic guard >0.001 rps) | warning |

**Remediate:** AuthPolicy configuration; credential validity (expired tokens, revoked API keys); Authorino logs for the specific `authconfig` hash.

!!! note "`authconfig` labels are SHA-256 hashes"
    Authorino names AuthConfigs as SHA-256 hashes of the policy name. Recording rules and alerts use these hash values directly. Map hashes to policies via `kubectl get authconfig -n <authorino-namespace>`.

!!! note "Relationship to `MaaSAuthorinoAuthenticationHighFailureRate`"
    Both alerts can fire on sustained `UNAUTHENTICATED` spikes — this is intentional. `MaaSAuthorinoAuthenticationHighFailureRate` is cluster-wide and `UNAUTHENTICATED`-only (answers "is the IdP broken?"). `MaaSHighAuthDenyRate` is per-authconfig and covers all non-OK statuses including `PERMISSION_DENIED` and `NOT_FOUND` (answers "which policy is denying traffic?"). Dual-firing gives operators both the aggregate signal and per-policy attribution.

!!! note "Namespace filtering"
    Recording rules filter on `namespace=~"rh-connectivity-link|kuadrant-system"` to cover both RHOAI and ODH deployments. Custom Authorino namespace deployments need to update this filter.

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
# Total tokens per user
sum by (user) (authorized_hits)

# Token rate per model (tokens/sec)
sum by (model) (rate(authorized_hits[5m]))

# Top 10 users by tokens
topk(10, sum by (user) (authorized_hits))
```

**Request volume (capacity):**

```promql
# Request rate per subscription
sum by (subscription) (rate(authorized_calls[5m]))

# Top 10 users by request count
topk(10, sum by (user) (authorized_calls))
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
(sum(limited_calls) / (sum(authorized_calls) + sum(limited_calls))) OR vector(0)

# Rate limit violations per second by limitador namespace
sum by (limitador_namespace) (rate(limited_calls[5m]))
```

**Auth decisions:**

```promql
# Deny ratio per policy (by authconfig and namespace)
maas:auth_deny_ratio:rate5m

# Overall deny rate across all policies (0 when all traffic is allowed)
(sum(maas:auth_decisions:rate5m{status!="OK"}) or vector(0)) /
  sum(maas:auth_decisions:rate5m)

# P95 auth latency per policy (by authconfig and namespace)
maas:auth_latency_p95:5m
```

**Latency (per-subscription SLA):**

```promql
# P99 latency per subscription
histogram_quantile(0.99, sum by (subscription, le)
  (rate(istio_request_duration_milliseconds_bucket{subscription!=""}[5m])))

# P50 latency per subscription
histogram_quantile(0.5, sum by (subscription, le)
  (rate(istio_request_duration_milliseconds_bucket{subscription!=""}[5m])))
```

## Perses Dashboards

Usage dashboards appear in the ODH/RHOAI observability console. The logs-based dashboards are deployed with the usage-log resources. The legacy metrics dashboard is optional via `usageMetricsDashboard`. See [Setup](setup.md). Operator vs Kustomize ownership and cleanup: [Operations](operations.md#cleanup).

| Dashboard | When | Contents |
|-----------|------|----------|
| **Usage (legacy)** (`dashboard-3-maas-usage-admin`) | `usageMetricsDashboard: true` | Token consumption overview and per-user usage (Prometheus) |
| **Usage** (`dashboard-4-maas-usage-logs-admin`) | Always, while `Config/default` exists | Admin usage from structured access logs (Loki) |
| **My Usage** (`dashboard-5-maas-usage-logs`) | Always, while `Config/default` exists | User-scoped usage from structured access logs |

!!! note "Inference Success Rate"
    Dashboards use `rate()` on vLLM counters to handle pod restarts correctly. `NaN` (when no traffic) is filtered to default to 100%.

!!! info "Tokens vs Requests"
    **Token consumption** (`authorized_hits`) for billing/cost. **Request counts** (`authorized_calls`) for capacity planning.
