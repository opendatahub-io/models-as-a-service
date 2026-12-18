# Setup

## Prerequisites

### ODH Monitoring Stack

Verify the ODH monitoring stack is available by checking the status of both `MonitoringStackAvailable` and `MonitoringReady` conditions is `True`:

```bash
kubectl get dscinitialization default-dsci -o json | jq '.status.conditions[] | select(.type=="MonitoringReady" or .type=="MonitoringStackAvailable") | {type, status}'
```

See [Observability Prerequisites](../install/prerequisites.md#observability-prerequisites-recommended)

### Perses

For MaaS dashboards to appear in the ODH console, verify that the status of the `PersesAvailable` condition is `True`:

```bash
kubectl get dscinitialization default-dsci -o json | jq '.status.conditions[] | select(.type=="PersesAvailable") | {type, status}'
```

### Loki for Access Logs

Logs-based showback and auditing use the Loki destination selected by `Config.spec.usageLogging`.

When `usageLogging` is `false` or omitted, the gateway EnvoyFilter sends access logs to `data-science-usage-logs-collector`. The tenancy proxy and usage-log dashboards read LokiStack `data-science-usage-logs-lokistack` in the monitoring namespace configured in DSCI `spec.monitoring.namespace`. Verify that the status of its `Ready` condition is `True`:

```bash
kubectl get lokistack data-science-usage-logs-lokistack -n <monitoring-namespace> -o json | jq '.status.conditions[] | select(.type=="Ready") | {type, status}'
```

LokiStack `usage` is required only when `usageLogging` is `true`. The usage-logs collector then exports to that stack's gateway. Verify that the status of its `Ready` condition is `True`:

```bash
kubectl get lokistack usage -n <monitoring-namespace> -o json | jq '.status.conditions[] | select(.type=="Ready") | {type, status}'
```

See [Installing Loki for Access logs](../install/prerequisites.md#loki-for-access-logs) for the `usage` LokiStack.

## Installation

### Option 1: Operator-Managed (Recommended)

Enable via MaasTenantConfig CR:

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaasTenantConfig
metadata:
  name: default-tenant
  namespace: models-as-a-service
spec:
  telemetry:
    enabled: true
    metrics:
      captureOrganization: true
      captureUser: false      # GDPR
      captureGroup: false     # High cardinality
      captureModelUsage: true
```

Or patch:

```bash
kubectl patch maastenantconfig default-tenant -n models-as-a-service --type=merge \
  -p '{"spec":{"telemetry":{"enabled":true}}}'
```

This creates:

- **TelemetryPolicy** (`maas-telemetry`) - Adds canonical `tenant_name`, `tenant_namespace`, `subscription`, `organization_id`, `priority_class`, `identity_resolution_outcome`, and `model` labels to supported Limitador metrics (user and group labels disabled by default). Priority class and identity-resolution labels are bounded to their contract values.
- **Istio Telemetry** (`latency-per-subscription`) - Adds producer scope, subscription, and organization labels to gateway latency; organization is controlled by `metrics.captureOrganization` and defaults to enabled

**Verify:**

```bash
kubectl get telemetry -n openshift-ingress latency-per-subscription
```

!!! note "Prerequisites"
    Requires OpenShift Service Mesh 2.4+, Kuadrant/RHCL, and deployed Gateway.

!!! warning "AuthPolicy Dependency"
    Istio Telemetry reads `X-MaaS-Subscription` and `x-maas-organization-id`. MaaS sets these response headers from resolved subscription data, using empty values when scope is unresolved. The organization label is emitted only when `metrics.captureOrganization` is enabled. See [Identity headers](../architecture-internals/authentication-internals.md#identity-headers-and-defense-in-depth).

Additionally, a Perses dashboard for metrics-based usage is applied by the operator (`LifecycleReconciler.ensureUsageDashboard`) when `usageMetricsDashboard` is `true` on `Config` (defaults to `false`). It is **not** created by `install-observability.sh`. The dashboard shows data when `captureUser` and `captureModelUsage` are turned on.

To enable the legacy metrics-based usage dashboard:

```bash
kubectl patch configs.maas.opendatahub.io default --type=merge -p '{"spec":{"usageMetricsDashboard":true}}'
```

The admin auth decisions dashboard (`dashboard-4-maas-auth-decisions-admin`) is separate and needs no opt-in. `LifecycleReconciler.ensureAuthDecisionsDashboard` applies it from `deployment/components/observability/observability/dashboards/auth-decisions/` whenever a `Config` instance and the monitoring namespace exist. It is deliberately not gated by `usageMetricsDashboard`, which defaults to `false` and removes controller-owned dashboards when off, and it is not listed in the usage dashboards kustomization. Like the usage dashboards it is **not** created by `install-observability.sh`. Its panels read the `maas:auth_*` recording rules through `cluster-prometheus-datasource`, so they render only where user-workload monitoring is enabled and the Kuadrant observability resources are installed; see [Metrics and dashboards](metrics-and-dashboards.md).

`MaasTenantConfig` phase is `Degraded` when `MonitoringReady` or `MonitoringStackAvailable` is not `True` on `DSCInitialization` only when `usageMetricsDashboard` is `true` and tenant telemetry is enabled. That same check also warns when `PersesAvailable` is not `True`. Separately, a non-`True` `PersesAvailable` produces a usage-logging warning and degrades `MaasTenantConfig` when telemetry is enabled, regardless of the `usageMetricsDashboard` setting.

!!! note "Operator prerequisite"
    Operator-managed `PersesDashboard` CRs require a running maas-controller, a `Config` instance, a monitoring namespace, and Perses CRDs (`PersesAvailable` above). Ownership and cleanup differ from Kustomize-applied dashboards — see [Operations: Cleanup](operations.md#cleanup).

#### Logs-based usage dashboards

We have introduced usage dashboards that are based on structured access logs rather than on metrics for both administrators and non-admin users as a tech-preview feature. The data presented in these dashboards is more accurate and consistent, and a bit more enriched, compared to the data in the metrics-based dashboard.

The controller deploys the tenancy proxy and usage-log dashboards whenever `Config/default` is present, from `deployment/components/observability/usage-logs/dsci-managed/`. When `Config.spec.usageLogging` is `true`, it renders `usage-logs/` instead, which also deploys the usage-logs collector. The per-tenant EnvoyFilter is removed only when `MaasTenantConfig.spec.telemetry.enabled` is explicitly `false`. When `usageLogging` is `true`, the EnvoyFilter sends plaintext OTLP to `usage-logs-collector`. When it is `false` or omitted, the EnvoyFilter sends OTLP over TLS to the headless `data-science-usage-logs-collector-headless` Service, trusting the OpenShift service CA and verifying the headless-service DNS name as SNI with TLS 1.2 or newer.

When tenant telemetry is enabled and `usageLogging` is `false` or omitted, `MaasTenantConfig` phase is `Degraded` if `UsageLogsCollectorAvailable` or `PersesAvailable` is not `True` on `DSCInitialization`. When `usageLogging` is `true` and tenant telemetry is enabled, the phase is `Degraded` if `PersesAvailable` is not `True`. With telemetry disabled, `MaasTenantConfig` stays independent of those platform conditions.

- **EnvoyFilter** (`maas-model-access-logs`) - emits OTLP structured access logs from the gateway
- **OpenTelemetry Collector** (`usage-logs-collector`) - collects the logs and exports them to Loki; deployed only when `usageLogging` is `true`
- **Tenancy Proxy** (`usage-logs-tenancy-proxy`) - filters user-scoped usage data for non-admin users; serves TLS 1.3 only and negotiates the `X25519MLKEM768` hybrid post-quantum key-exchange group when the client offers it, with classical groups as fallback (OpenSSL configuration in the `usage-tenancy-proxy-source` ConfigMap, selected via `OPENSSL_CONF`)
- **Perses Dashboard** (`dashboard-4-maas-usage-logs-admin`) - usage dashboard for administrators (shows information on all users)
- **Perses Dashboard** (`dashboard-5-maas-usage-logs`) - user-scoped usage dashboard

When the `usage-logs-loki` Secret is configured for maas-api, the controller additionally creates `maas-portal-usage-logs`, `maas-portal-usage-logs-admin`, and their Portal-only datasources. These copies use the maas-api Loki proxy, while the shared dashboards and datasources keep their rendered LokiStack defaults. The MaaS Portal must select the Portal copy names; the RHOAI Dashboard does not list them because they do not use its `dashboard-` naming convention.

On a cluster with a local LokiStack, the Secret alone does not make the maas-api proxy usable. Complete these steps:

1. Create `usage-logs-loki` in the maas-api namespace with `LOKI_READ_ENDPOINT`, `LOKI_READ_TOKEN`, and, when the gateway uses a private CA, `LOKI_READ_CA`:

    ```bash
    kubectl create secret generic usage-logs-loki -n <maas-api-namespace> \
      --from-literal=LOKI_READ_ENDPOINT=https://<loki-gateway>.<monitoring-namespace>.svc:8080/api/logs/v1/application \
      --from-literal=LOKI_READ_TOKEN=<loki-reader-token> \
      --from-file=LOKI_READ_CA=<loki-gateway-ca.pem>
    ```

2. Bind the token's service account to a ClusterRole that permits the LokiStack gateway's authorization checks:

    ```yaml
    apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRole
    metadata:
      name: maas-api-usage-logs-reader
    rules:
      - apiGroups: ["loki.grafana.com"]
        resources: ["application"]
        resourceNames: ["logs"]
        verbs: ["get"]
      - apiGroups: [""]
        resources: ["namespaces"]
        verbs: ["get"]
    ---
    apiVersion: rbac.authorization.k8s.io/v1
    kind: ClusterRoleBinding
    metadata:
      name: maas-api-usage-logs-reader
    roleRef:
      apiGroup: rbac.authorization.k8s.io
      kind: ClusterRole
      name: maas-api-usage-logs-reader
    subjects:
      - kind: ServiceAccount
        name: <loki-reader-service-account>
        namespace: <loki-reader-service-account-namespace>
    ```

3. Verify network access from maas-api to the LokiStack gateway. The controller applies `usage-logs-lokistack-allow-maas-api` for the default `redhat-ai-gateway-infra` maas-api namespace. If maas-api runs in another namespace, create a separately named NetworkPolicy in the LokiStack gateway's namespace, selecting the gateway pods and allowing the custom maas-api namespace. Do not edit the controller-managed policy; Kubernetes combines applicable ingress rules.

!!! warning "Privacy"
    Structured access logs record request attributes.
    User identity (`user_id`) is included only when `MaasTenantConfig.spec.telemetry.logs.captureUser` is `true`.
    Tenant attribution (`tenant_name` and `service.namespace`) is always included from controller-resolved values. Cluster attribution is owned by the telemetry collector.
    Organization ID (`organization_id`) is included by default when the field is set on the `MaaSSubscription`. Set `MaasTenantConfig.spec.telemetry.logs.captureOrganization` to `false` to omit it. Independent of `metrics.captureOrganization`.
    Cost center is included when that field is set on the `MaaSSubscription`.
    Inference identity correlation is always included: `fairness_id`, `priority_class`, `identity_resolution_outcome`, and `request_id`. `fairness_id` is the AITenant fairness ID for subscription-attributed traffic and is `unattributed` on explicitly allowlisted unmapped routes.
    Review GDPR/privacy requirements, retention, and dashboard access before enabling either setting.

To include user identity (`user_id`) in those logs:

```bash
kubectl patch maastenantconfig default-tenant -n models-as-a-service --type=merge \
  -p '{"spec":{"telemetry":{"logs":{"captureUser":true}}}}'
```

To omit organization ID (`organization_id`) from those logs:

```bash
kubectl patch maastenantconfig default-tenant -n models-as-a-service --type=merge \
  -p '{"spec":{"telemetry":{"logs":{"captureOrganization":false}}}}'
```

### Option 2: Kustomize (Development)

!!! warning "Development Only"
    Production deployments should use operator-managed telemetry (Option 1).

```bash
# Deploy base telemetry + conditional ServiceMonitors (does not apply Perses dashboards)
./scripts/observability/install-observability.sh
```

**Manual deployment:**

```bash
# Base telemetry (requires Gateway + AuthPolicy)
kustomize build deployment/base/observability | kubectl apply -f -

# Conditional ServiceMonitors (auto-detects Kuadrant monitors)
./scripts/observability/install-observability.sh

# Perses metrics Usage dashboard (optional; labeled app.kubernetes.io/managed-by: maas-observability)
kustomize build deployment/components/observability/observability/dashboards | kubectl apply -f -
```

**Kustomize entrypoints:**

| Path | Contents |
|------|----------|
| `deployment/base/observability/` | TelemetryPolicy, Istio Telemetry, metadata-evaluator PrometheusRule |
| `deployment/components/observability/prometheus/` | Standalone Prometheus (dev/test) |
| `deployment/components/observability/observability/dashboards/` | Perses usage dashboard (metrics) |
| `deployment/components/observability/usage-logs/dsci-managed/` | Perses usage-log dashboards and tenancy proxy |
| `deployment/components/observability/usage-logs/` | Same resources plus the usage-logs collector; rendered when `usageLogging` is `true` |

**Operator vs Kustomize drift:**

| Resource | Kustomize | Operator |
|----------|-----------|----------|
| TelemetryPolicy | `base/observability/` | Yes (Tenant reconciler) |
| Istio Telemetry | `base/observability/` | Yes (Tenant reconciler) |
| Limitador ServiceMonitor | Conditional | Kuadrant PodMonitor when `observability.enable: true` |
| Authorino /server-metrics | `authorino-server-metrics-servicemonitor.yaml` | No (Kuadrant only scrapes `/metrics`) |
| Perses usage dashboards | `deployment/components/observability/observability/dashboards/` (`managed-by: maas-observability`) | Yes (`ensureUsageDashboard` when `usageMetricsDashboard: true`; `Config` controller owner). Not applied by `install-observability.sh`. |
| Usage-log resources | `deployment/components/observability/usage-logs/dsci-managed/` (or `usage-logs/` when `usageLogging` is `true`) plus the gateway EnvoyFilter | Yes (while `Config/default` exists). `usageLogging` selects the kustomization. |
