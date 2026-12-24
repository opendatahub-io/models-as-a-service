# MaaS Installation Overview

_Models-as-a-Service_ is compatible with the Open Data Hub project (ODH) and
Red Hat OpenShift AI (RHOAI). MaaS is installed by enabling it in the DataScienceCluster resource:

* [Install your platform](platform-setup.md) (ODH or RHOAI operators and DSCInitialization).
* [Install MaaS Components](maas-setup.md) (Database, Gateways, DataScienceCluster).

## Version Compatibility

| MaaS Version | OCP | Kuadrant (ODH) / RHCL (RHOAI) | Gateway API |
|--------------|-----|-------------------------------|-------------|
| v0.0.2       | 4.19.9+ | v1.3+ / v1.2+             | v1.2+       |
| v0.1.0 – v0.2.x | 4.19.9+ | v1.4.2+ / v1.3         | v1.2+       |
| Unreleased (RHOAI 3.6) | 4.19.9+ | v1.4.2+ (except v1.6.0) / v1.5.1+ | v1.2+ |

!!! warning "RHCL v1.4.0 — silent auth bypass"
    RHCL v1.4.0 contains a Wasm shim bug that silently bypasses gateway authentication.
    Management endpoints return `AUTH_FAILURE`; inference endpoints work but are
    unauthenticated. Upgrade to **RHCL v1.4.1+**. See
    [Troubleshooting #16](troubleshooting.md#16-management-endpoints-return-auth_failure-on-rhcl-v140)
    for diagnosis.

!!! warning "RHOAI 3.6 — use RHCL v1.5.1"
    For RHOAI 3.6, use **RHCL v1.5.1+** (OLM channel `stable-1.5`).

    - **RHCL 1.5.0:** the gateway closes every request still open after about 45 s,
      streamed or not, and the client gets a truncated response with no error. On a
      fresh install the gateway can also be OOM-killed in a loop. RHOAI 3.6 creates the
      `maas-telemetry` TelemetryPolicy for every tenant, and RHCL 1.5.0 renders its
      labels in random order, so it rewrites the gateway's Wasm EnvoyFilter every few
      seconds and each rewrite drains the listener
      ([Kuadrant/kuadrant-operator#2398](https://github.com/Kuadrant/kuadrant-operator/pull/2398)).
    - **RHCL 1.4.x**, including the 1.4.3 that the default `stable` channel installs:
      a provider error response without token usage can hang for a caller with two or
      more MaaSSubscriptions while a TokenRateLimitPolicy is active
      ([Kuadrant/wasm-shim#425](https://github.com/Kuadrant/wasm-shim/issues/425)).
      The 1.4 backport is not merged, and `stable-1.4` is not a confirmed fix.

    On ODH, community Kuadrant v1.6.0 has the same bug as RHCL 1.5.0. Earlier versions are
    not affected; on v1.6.0, upgrade to v1.6.1 or later.

    When upgrading, switch the RHCL Subscription channel to `stable-1.5` and check that
    the installed CSV is `rhcl-operator.v1.5.1` or later.

!!! note "Other Kubernetes flavors"
    Other Kubernetes flavors (e.g., upstream Kubernetes, other distributions) are currently being validated.

For the mapping between RHOAI product versions and MaaS releases, see [RHOAI to MaaS Release Mapping](../release-notes/index.md#rhoai-to-maas-release-mapping).


## Required Tools

The following tools are used across the installation guides:

* `kubectl` or `oc` — cluster access
* `curl` — used by Operator Setup (ODH/LWS)
* `jq` — used for validation and version parsing
* `kustomize` — used for Gateway AuthPolicy (MaaS Components)
* `envsubst` — used for policy templates (MaaS Components)

## Requirements for Open Data Hub project

MaaS requires Open Data Hub version 3.0 or later, with the Model Serving component
enabled (KServe) and properly configured for deploying models with `LLMInferenceService`
resources.

## Requirements for Red Hat OpenShift AI

MaaS requires Red Hat OpenShift AI (RHOAI) version 3.0 or later, with the Model Serving
component enabled (KServe) and properly configured for deploying models with
`LLMInferenceService` resources.

A specific requirement for MaaS v0.1.0+ is to set up RHOAI Model Serving with Red Hat Connectivity Link (RHCL) v1.3 or later. RHOAI 3.6 requires RHCL v1.5.1 or later; see [Version Compatibility](#version-compatibility).

## Observability Prerequisites (Recommended)

If you plan to use MaaS dashboards, showback, or usage metrics, the ODH monitoring stack needs to be enabled in the [Platform Operator](../install/platform-setup.md#install-platform-operator).

To enable the ODH monitoring stack, you need to configure DSCI `monitoring.metrics`. For example:

```shell
kubectl apply -f - <<EOF
apiVersion: dscinitialization.opendatahub.io/v2
kind: DSCInitialization
metadata:
    name: default-dsci
spec:
    applicationsNamespace: opendatahub
    monitoring:
        managementState: Managed
        namespace: opendatahub
        metrics:
            storage:
                size: 90Gi
    trustedCABundle:
        managementState: Managed
EOF
```

Note that enabling the ODH monitoring stack also requires to install the Cluster Observability Operator and OpenTelemetry Operator.

See [Managing observability (RHOAI 3.4)](https://docs.redhat.com/en/documentation/red_hat_openshift_ai_self-managed/3.4/html/managing_openshift_ai/managing-observability_managing-rhoai).

### Loki for Access logs

Access logs for logs-based showback or auditing follow `Config.spec.usageLogging`. When it is `false` or omitted, the gateway sends logs to `data-science-usage-logs-collector` and the dashboards read LokiStack `data-science-usage-logs-lokistack` in the monitoring namespace configured in DSCI `spec.monitoring.namespace`. Create LokiStack `usage` in that namespace only when `usageLogging` is `true`. Install the Loki Operator, then apply a stack named `usage`, for example:

```yaml
apiVersion: loki.grafana.com/v1
kind: LokiStack
metadata:
  name: usage
  namespace: opendatahub
spec:
  limits:
    global:
      otlp:
        streamLabels:
          resourceAttributes:
            - name: service.name
            - name: tenant_name
            - name: subscription
            - name: model
            - name: response_type
            - name: kubernetes_namespace_name
  managementState: Managed
  size: 1x.demo
  storage:
    schemas:
      - effectiveDate: '2024-10-01'
        version: v13
    secret:
      credentialMode: static
      name: <storage-secret-name>
      type: s3
  tenants:
    mode: openshift-logging
```

!!! note "Logs-based usage dashboards"
    The usage dashboards query Loki through the maas-api read-only Loki proxy,
    which is always enabled and defaults to the LokiStack gateway in the
    monitoring namespace. Every proxy query is scoped by the `tenant_name`
    stream label, so it must be listed in
    `spec.limits.global.otlp.streamLabels.resourceAttributes`. For the
    organization and user filters to match logs, add `organization_id` and
    `user_id` to the same list in the `LokiStack` spec:

    ```yaml
    streamLabels:
      resourceAttributes:
        # Keep the existing resource attributes and add these entries.
        - name: organization_id
        - name: user_id
    ```

    The collector must also export those fields as OTLP resource attributes.
    If it uses the `groupbyattrs` processor, include the fields in
    `groupbyattrs.keys`. These changes affect newly ingested logs; existing
    logs retain their original label configuration.
    See [Logs-based usage dashboards](../observability/setup.md#logs-based-usage-dashboards)
    for identity capture settings.

## GenAI Studio

To enable **GenAI Studio** in the RHOAI Dashboard, you need the LlamaStack Operator enabled in your
DSC and a Dashboard feature flag. See [OdhDashboardConfig Feature Flags](maas-setup.md#odhdashboardconfig-feature-flags) for setup.
