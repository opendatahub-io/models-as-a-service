# Telemetry Defaults and Cardinality Guidance

This document explains MaaS telemetry dimensions, cardinality risks, and the
Prometheus-to-Loki boundary used for safely scaling observability. Prometheus
keeps bounded operational dimensions; identity and billing detail is retained
in structured OTel/Loki access logs.

!!! warning "Estimates, Not Load-Tested"
    The projections in this document are analytical estimates based on the Prometheus time-series model, not validated with load testing. Real-world cardinality depends on usage patterns, model adoption breadth, and label value counts that vary by deployment. These estimates should be validated with customer scale data before being used for capacity planning.

## How MaaS Telemetry Works

Limitador (Kuadrant's rate-limiting engine) maintains internal counters at the
Istio gateway. The [TelemetryPolicy](https://github.com/opendatahub-io/models-as-a-service/blob/main/deployment/base/observability/gateway-telemetry-policy.yaml)
defines the bounded labels exposed on Prometheus metrics. The Envoy access-log
pipeline separately records identity and billing fields for OTel/Loki queries:

| Label | Source | Default | Cardinality |
|-------|--------|---------|-------------|
| `tenant_name` | Reconciled MaaS tenant | Always enabled | Bounded by tenant count |
| `tenant_namespace` | Reconciled MaaS tenant namespace | Always enabled | Bounded by tenant count |
| `priority_class` | Resolved inference priority | Always enabled | Bounded by the priority contract |
| `identity_resolution_outcome` | Resolved identity outcome | Always enabled | Bounded by the outcome contract |
| `model` | `responseBodyJSON("/model")` | Enabled (`captureModelUsage: true`) | Grows with deployed models (see [Model Cardinality](#model-cardinality)) |
| `user`, `subscription`, `organization_id`, `cost_center` | Auth/subscription identity | **Not emitted on Prometheus metrics** | Available in OTel/Loki structured access logs |

!!! note "Prometheus cardinality boundary"
    `tenant_name`, `tenant_namespace`, priority, and identity outcome are
    bounded operational dimensions. The model label can grow with the model
    inventory. User, subscription, organization, and cost-center values are
    intentionally kept out of Prometheus series and remain queryable in Loki.

## Metrics Affected

| Metric | Type | Observed Labels | Purpose |
|--------|------|-----------------|---------|
| `authorized_hits` | Counter | `tenant_name`, `tenant_namespace`, `priority_class`, `identity_resolution_outcome`, `model` | Model-level token consumption (from `usage.total_tokens` in response body) |
| `authorized_calls` | Counter | `tenant_name`, `tenant_namespace`, `priority_class`, `identity_resolution_outcome` | Requests allowed through rate limiting |
| `limited_calls` | Counter | `limitador_namespace` | Requests denied by rate limits |

!!! note "Label availability varies by metric"
    The `model` label is available **only on `authorized_hits`**. The
    `limited_calls` metric carries only `limitador_namespace`; it does not
    include TelemetryPolicy labels. Identity and billing dimensions are
    available from structured access logs, where dashboards exclude literal
    `-` values and use the split token fields.

Metrics that intentionally avoid high-cardinality labels:

- `istio_request_duration_milliseconds_bucket` — uses bounded tenant scope,
  but not subscription, organization, model, or per-user labels (histograms
  have high base cardinality from bucket boundaries)
- `vllm:*` — uses `model_name` only (vLLM has no visibility into user identity)

### Model Cardinality

The `model` label is not bounded by MaaS. Real deployments can have significantly more models than a typical dev cluster:

| Deployment Size | Typical Model Count | Source |
|----------------|-------------------|--------|
| Dev/test | 5-10 | Small set for development |
| Production (small) | 10-50 | Focused enterprise use case |
| Production (medium-large) | ~200 | RHAISTRAT-730 sizing guidance |
| Aggregator platforms | 500+ | e.g., OpenRouter serves 653 models |

A single API call to any model creates time series in the retention period. Users who experiment across many models amplify the effective cardinality multiplier.

## Cardinality Analysis

### Cardinality Dimensions

The theoretical maximum Prometheus series count is the cross-product of its
exported label values:

```text
prometheus_worst_case = tenants × models × bounded_outcomes × limitador_namespaces
```

`tenant_namespace` is bounded by tenant count. `organization_id` and
`cost_center` are not Prometheus multipliers because they are stored in Loki.

Limitador's internal quota state still has an identity-oriented profile:

```text
limitador_counters ≈ subscriptions × models × unique_users × rate_limit_windows
```

The primary cardinality drivers are:

- **`model`** — grows with deployed models (see [Model Cardinality](#model-cardinality))
- Limitador's internal **user/subscription counters** — still required for
  quota enforcement but not copied into Prometheus labels

At small to moderate scale (tens of models, tens of subscriptions), the
Prometheus dimensions remain manageable. Limitador's internal identity
counters and Loki stream/index sizing must still be reviewed as the active user
base grows.

!!! note "These projections are not load-tested"
    The cardinality impact on Prometheus ingestion, Limitador memory, Loki
    indexing, and scrape duration has not been validated with load testing.
    Actual thresholds depend on hardware, retention settings, and usage
    patterns.

### Key Consideration: Active Users

Only models and bounded tenant dimensions create MaaS Prometheus series.
Limitador and Loki retain identity-specific state for requests that actually
occur during the retention period.

## Impact on Limitador

Cardinality does not only affect Prometheus. Each unique label combination creates a counter inside Limitador itself:

| Impact Area | Description |
|------------|-------------|
| **Memory** | Limitador holds all active counters in memory (or Redis). High cardinality increases memory pressure on the Limitador pod. |
| **`/metrics` endpoint** | Prometheus scrapes Limitador's `/metrics` endpoint every 30s. Each series adds ~100 bytes to the response. At 500k series, scrape responses reach ~50 MB, potentially exceeding the 30s scrape interval and causing missed scrapes. |
| **Counter lookup** | Each incoming request requires a counter lookup by label combination. Larger counter sets may increase lookup latency, though this is typically sub-millisecond with hash-based storage. |
| **Redis (if used)** | With Redis-backed persistence, each counter is a Redis key. High cardinality increases Redis memory usage and network traffic for counter sync. |

!!! warning "Limitador impact is not well-characterized"
    The effect of high identity cardinality on Limitador performance (memory,
    lookup latency, scrape duration) and Loki indexing has not been load-tested.
    This is a sizing gap for large user populations.

## Dangerous Combinations

!!! warning "High-Risk Configurations"
    Enabling a large identity keyspace can overwhelm Limitador or Loki:

    - **Large Limitador identity keyspaces**: user/subscription combinations
      still create internal quota counters even though they are not Prometheus
      labels.
    - **Per-user histograms**: Never add `user` to Istio latency histograms. Each histogram has 23 buckets by default — with 10k users this creates 230k series from one metric alone.
    - **Short scrape intervals**: Reducing scrape interval below 30s doubles ingestion load without proportional observability benefit. At high cardinality, scrape duration may already exceed the interval.

## Realistic Mitigation Options

### Option 1: Keep Prometheus labels bounded (Implemented)

The controller does not emit user, subscription, organization, or cost-center
dimensions on Prometheus metrics. `captureUser`, `captureOrganization`, and
`captureGroup` under `telemetry.metrics` remain accepted for backwards
compatibility but no longer add Prometheus labels. `captureModelUsage` still
controls the model dimension:

```yaml
spec:
  telemetry:
    metrics:
      captureModelUsage: true     # default — retain model-level metrics
```

### Option 2: Move high-cardinality data to logs (Implemented)

Identity and billing fields are emitted as structured access-log attributes.
Logs can be aggregated and queried through OTel/Loki without creating
Prometheus cardinality pressure.

Usage logs include `organization_id` by default when that field is set on the
subscription (`logs.captureOrganization` defaults to `true`). Set it to
`false` to omit. This is independent of the deprecated
`metrics.captureOrganization` field. `cost_center` is included when that field
is set on the subscription.

Metrics remain for aggregated operational visibility (per-model and bounded
tenant/priority scope). Logs handle per-user attribution and billing queries.

### Option 3: Size identity systems independently

Prometheus identity-label growth is prevented by the controller contract.
Capacity planning still needs separate limits and load tests for Limitador's
internal user/subscription counters and the OTel/Loki access-log pipeline.

### Recording Rules (Query Optimization Only)

Pre-aggregate metrics for dashboards so they don't scan all series on every panel load:

```yaml
groups:
- name: maas-aggregated
  interval: 1m
  rules:
  - record: maas:authorized_hits:rate5m_by_model
    expr: sum by (model) (rate(authorized_hits[5m]))
  - record: maas:authorized_calls:rate5m_by_tenant
    expr: sum by (tenant_name, tenant_namespace) (rate(authorized_calls[5m]))
```

!!! note "Recording rules are not a cardinality fix"
    Recording rules improve query performance but do not reduce storage, ingestion, or Limitador memory pressure. They are a useful complement to other mitigations, not a standalone solution.

### Cardinality Alert

Add this alert to detect cardinality growth before it causes problems:

```yaml
- alert: MaaSHighMetricCardinality
  expr: count({__name__=~"authorized_hits|authorized_calls|limited_calls"}) > 100000
  for: 10m
  labels:
    severity: warning
  annotations:
    summary: "MaaS Limitador metrics exceed 100k active series"
    description: "Review telemetry label cardinality. See docs/advanced-administration/telemetry-defaults-and-cardinality.md"
```

## Open Questions

The following questions should be answered with real customer data before finalizing telemetry defaults:

1. **What is the realistic Limitador counter multiplier per user?** How many unique model/subscription combinations does a typical user touch during a retention period?
2. **What is the Limitador performance impact?** At what counter count does Limitador's `/metrics` scrape exceed the scrape interval? Does counter lookup latency degrade?
3. **What model counts are realistic?** Do production customers deploy 10 models or 200?
4. **What Loki stream/index sizing is needed?** User and organization access-log views must be sized independently from Prometheus cardinality.

## Prometheus Capacity Reference

These are rough reference points, not validated limits. Actual capacity depends on retention, query load, and hardware.

| Configuration | Approximate Active Series |
|--------------|--------------------------|
| OpenShift User Workload Monitoring (default) | ~1M |
| OpenShift User Workload Monitoring (tuned, 16-32GB) | ~5M |
| Standalone Prometheus (64GB, NVMe) | ~10M |
| Mimir / Thanos / VictoriaMetrics | 100M+ |

## See Also

- [Observability Guide](../observability/index.md) — full metrics reference, dashboards, and installation
