# Multi-Tenant Setup

This guide covers deploying additional tenants beyond the default `models-as-a-service` tenant. Each tenant gets its own namespace, Gateway, maas-api instance, and isolated set of MaaS resources (subscriptions, auth policies, model refs).

## Prerequisites

Before creating additional tenants:

- Default tenant is working (`oc get aitenant models-as-a-service -n ai-tenants` shows `Ready`)
- Gateway API is available (`oc get gatewayclass openshift-default`)
- cert-manager operator is installed (for TLS certificate provisioning)
- MaaS controller is running with `--enable-tenant-namespace-discovery=true`

## 1. Create a Tenant Gateway

Each AITenant requires a dedicated Gateway. Gateways cannot be shared between AITenants.

Get the cluster domain and create the Gateway.

The Gateway uses a per-tenant label selector for `allowedRoutes` so only explicitly
labelled namespaces can attach HTTPRoutes. The controller automatically labels
the infrastructure namespace and the tenant namespace (`ai-tenant-${TENANT_NAME}`)
with the gateway's `matchLabels` (see
[Automatic infrastructure and tenant namespace labeling](../configuration-and-management/gateway-patterns.md#automatic-infrastructure-and-tenant-namespace-labeling)).
Other model namespaces still require manual labeling.

```bash
TENANT_NAME="red-team"
CLUSTER_DOMAIN=$(oc get ingresses.config.openshift.io cluster -o jsonpath='{.spec.domain}')
GATEWAY_HOSTNAME="${TENANT_NAME}-maas.${CLUSTER_DOMAIN}"
GATEWAY_NAMESPACE="openshift-ingress"
CERT_NAME="router-certs-default"
GATEWAY_ACCESS_LABEL="maas.opendatahub.io/gateway-access-${TENANT_NAME}"

# Label model namespaces that need to attach HTTPRoutes to this tenant Gateway.
# The infrastructure and tenant namespaces are labeled automatically by the controller.
# oc label namespace llm "${GATEWAY_ACCESS_LABEL}=true" --overwrite  # repeat for model namespaces

cat <<EOF | oc apply -f -
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: ${TENANT_NAME}
  namespace: ${GATEWAY_NAMESPACE}
  annotations:
    opendatahub.io/managed: "false"
    security.opendatahub.io/authorino-tls-bootstrap: "true"
  labels:
    app.kubernetes.io/name: maas
    app.kubernetes.io/instance: ${TENANT_NAME}
    app.kubernetes.io/component: gateway
    opendatahub.io/managed: "false"
spec:
  gatewayClassName: openshift-default
  listeners:
    - name: https
      hostname: ${GATEWAY_HOSTNAME}
      port: 443
      protocol: HTTPS
      allowedRoutes:
        namespaces:
          from: Selector
          selector:
            matchLabels:
              ${GATEWAY_ACCESS_LABEL}: "true"
      tls:
        mode: Terminate
        certificateRefs:
          - group: ""
            kind: Secret
            name: ${CERT_NAME}
EOF
```

!!! note "Route auto-provisioning"
    On OpenShift with `gatewayClassName: openshift-default`, the Gateway controller typically auto-provisions a Route for external access. Check whether a Route was created automatically before creating one manually:
    ```bash
    oc get route -n ${GATEWAY_NAMESPACE} -l gateway.networking.k8s.io/gateway-name=${TENANT_NAME}
    ```
    If no Route was auto-provisioned, create one manually:

```bash
GATEWAY_SERVICE_NAME="${TENANT_NAME}-openshift-default"

cat <<EOF | oc apply -f -
apiVersion: route.openshift.io/v1
kind: Route
metadata:
  name: ${TENANT_NAME}-gateway
  namespace: ${GATEWAY_NAMESPACE}
  labels:
    app.kubernetes.io/name: maas
    app.kubernetes.io/instance: ${TENANT_NAME}
    gateway.networking.k8s.io/gateway-name: ${TENANT_NAME}
spec:
  host: "${GATEWAY_HOSTNAME}"
  to:
    kind: Service
    name: ${GATEWAY_SERVICE_NAME}
    weight: 100
  port:
    targetPort: https
  tls:
    termination: reencrypt
    insecureEdgeTerminationPolicy: Redirect
  wildcardPolicy: None
EOF
```

Verify the Gateway is Programmed:

```bash
oc get gateway ${TENANT_NAME} -n ${GATEWAY_NAMESPACE}
```

!!! tip "Automated script"
    The `scripts/create-ai-tenant.sh` script automates Gateway and AITenant creation.
    For multi-tenant deployments use the per-gateway label selector:
    ```bash
    NAMESPACE_SELECTOR_LABELS="maas.opendatahub.io/gateway-access-red-team=true" \
      ./scripts/create-ai-tenant.sh red-team
    ```
    The controller labels the infrastructure and tenant namespaces automatically.
    Label any other model namespaces manually:
    ```bash
    oc label namespace llm maas.opendatahub.io/gateway-access-red-team=true --overwrite
    ```

## 2. Create the AITenant CR

AITenant resources must be created in the infrastructure namespace (`ai-tenants` by default):

```bash
cat <<EOF | oc apply -f -
apiVersion: maas.opendatahub.io/v1alpha1
kind: AITenant
metadata:
  name: ${TENANT_NAME}
  namespace: ai-tenants
spec:
  gateway:
    name: ${TENANT_NAME}
  # Optional: configure an external OIDC provider for this tenant.
  # Each tenant can use a different IdP realm/client. Omit to rely on OpenShift TokenReview only.
  # oidc:
  #   issuerUrl: "https://keycloak.example.com/realms/${TENANT_NAME}"
  #   clientId: ${TENANT_NAME}-maas
  #   ttl: 300
EOF
```

For OIDC configuration details, per-tenant isolation, and verification steps, see [External OIDC Configuration](../advanced-administration/external-oidc.md).

The controller bootstraps the following resources:

| Resource | Location | Name |
|----------|----------|------|
| Namespace | Cluster | `ai-tenant-${TENANT_NAME}` |
| MaasTenantConfig CR | `ai-tenant-${TENANT_NAME}` | `default-tenant` |
| maas-api Deployment | Infrastructure namespace | `maas-api-${TENANT_NAME}` |
| AuthPolicy | Gateway namespace | `${TENANT_NAME}-maas-auth` |
| tenant-admin Role | `ai-tenant-${TENANT_NAME}` | `aitenant-${TENANT_NAME}-tenant-admin` |
| object-admin Role | `ai-tenants` | `aitenant-${TENANT_NAME}-object-admin` |

### Tenant Name Constraints

- Must be a valid DNS-1123 label (lowercase alphanumeric and hyphens)
- Maximum 41 characters (to fit derived resource names within the 63-character Kubernetes limit)
- Must not conflict with existing AITenant names

### Namespace Derivation

The tenant namespace is derived from the AITenant name: `ai-tenant-<aitenant-name>`. The default tenant uses `models-as-a-service` as both the AITenant name and namespace.

## 3. Verify Bootstrap Resources

Wait for the AITenant to become Ready:

```bash
oc get aitenant ${TENANT_NAME} -n ai-tenants -w
```

Verify the tenant namespace was created with correct labels:

```bash
oc get namespace ai-tenant-${TENANT_NAME} --show-labels
```

Expected labels:

- `ai-gateway.opendatahub.io/tenant=<tenant-name>`
- `maas.opendatahub.io/managed-by-aitenant=true`
- the tenant Gateway's `matchLabels`, for example `maas.opendatahub.io/gateway-access-${TENANT_NAME}=true`

Verify the MaasTenantConfig CR exists:

```bash
oc get maastenantconfig default-tenant -n ai-tenant-${TENANT_NAME}
```

Verify the maas-api deployment is running in the infrastructure namespace:

```bash
INFRA_NS=$(oc get deployment -A -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name --no-headers | grep "maas-api-${TENANT_NAME}" | awk '{print $1}')
oc get deployment maas-api-${TENANT_NAME} -n ${INFRA_NS}
```

## 4. Grant Tenant-Admin Access

The controller creates Roles but does not create RoleBindings. Grant access with standard Kubernetes RoleBindings:

```bash
oc create rolebinding ${TENANT_NAME}-tenant-admin \
  --role=aitenant-${TENANT_NAME}-tenant-admin \
  --group=red-team-admins \
  -n ai-tenant-${TENANT_NAME}
```

See [Tenant RBAC](../configuration-and-management/tenant-rbac.md) for examples with users, groups, and ServiceAccounts.

## 5. Configure Models

Create the MaaSModelRef in the **model namespace** (co-located with the backend resource). The controller auto-resolves the tenant from the HTTPRoute's gateway parentRef — `spec.tenantRef` can be omitted. MaaSAuthPolicy and MaaSSubscription must be created in the **tenant namespace** (where the MaasTenantConfig CR lives).

```bash
TENANT_NS="ai-tenant-${TENANT_NAME}"
MODEL_NS="llm"   # namespace where the LLMInferenceService runs

# The model namespace must carry the tenant Gateway's access label
# so the controller-generated HTTPRoute can attach.
oc label namespace "${MODEL_NS}" "maas.opendatahub.io/gateway-access-${TENANT_NAME}=true" --overwrite

# Create a MaaSModelRef in the model namespace.
# The controller auto-resolves the tenant from the LLMInferenceService's
# HTTPRoute gateway parentRef. No tenantRef needed.
cat <<EOF | oc apply -f -
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSModelRef
metadata:
  name: my-model
  namespace: ${MODEL_NS}
spec:
  modelRef:
    kind: LLMInferenceService
    name: my-llm-inference-service
  # tenantRef: ${TENANT_NAME}  # optional — set only as an advanced override
EOF

# Create a MaaSAuthPolicy in the tenant namespace.
# modelRefs point to the MaaSModelRef by name and namespace.
cat <<EOF | oc apply -f -
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSAuthPolicy
metadata:
  name: my-model-access
  namespace: ${TENANT_NS}
spec:
  modelRefs:
    - name: my-model
      namespace: ${MODEL_NS}
  subjects:
    groups:
      - name: system:authenticated
    users: []
EOF

# Create a MaaSSubscription in the tenant namespace.
cat <<EOF | oc apply -f -
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSSubscription
metadata:
  name: my-subscription
  namespace: ${TENANT_NS}
spec:
  owner:
    groups:
      - name: system:authenticated
    users: []
  modelRefs:
    - name: my-model
      namespace: ${MODEL_NS}
      tokenRateLimits:
        - limit: 1000
          window: 1m
EOF
```

!!! note
    MaaSAuthPolicy and MaaSSubscription must be created in a namespace that contains a `MaasTenantConfig` CR. The admission webhook rejects them otherwise.

!!! tip "Explicit tenantRef override"
    Setting `spec.tenantRef` explicitly is an advanced override that bypasses auto-resolution. Use it only when the HTTPRoute's gateway does not match the intended tenant, or for a model on several tenant Gateways, such as a [shared external model](#external-models). See [MaaSModelRef CRD Reference](../reference/crds/maas-model-ref.md#multi-tenant-models) for details.

### External models

An ExternalModel reaches a tenant Gateway in one of two ways:

- **In the tenant namespace**, the tenant's Gateway serves it. No extra field is needed.
- **In any other namespace**, set `spec.gatewayRefs` to the tenant's Gateway and label the namespace as above. Without `spec.gatewayRefs`, a model in a namespace that belongs to no tenant is served by the default tenant instead.

In both cases, create the ExternalProvider and its Secret in the ExternalModel's namespace: [External Model Setup](external-model-setup.md) shows the steps with `llm`. To use a provider from another namespace instead, see [Providers in another namespace](../reference/crds/external-model.md#providers-in-another-namespace). Then create the MaaSModelRef, also in the ExternalModel's namespace, and the MaaSAuthPolicy and MaaSSubscription as above, with `kind: ExternalModel` and the ExternalModel's name in `spec.modelRef`.

```bash
cat <<EOF | oc apply -f -
apiVersion: inference.opendatahub.io/v1alpha1
kind: ExternalModel
metadata:
  name: gpt-4o
  namespace: ${MODEL_NS}
spec:
  gatewayRefs:
  - name: ${TENANT_NAME}
    namespace: ${GATEWAY_NAMESPACE}
  externalProviderRefs:
  - ref:
      name: openai
    targetModel: gpt-4o
    apiFormat: openai-chat
    path: /v1/chat/completions
EOF

# One line per spec.gatewayRefs entry: Gateway, Ready status and reason
oc get externalmodels.inference.opendatahub.io gpt-4o -n "${MODEL_NS}" \
  -o jsonpath='{range .status.gateways[*]}{.namespace}/{.name}{"\t"}{.conditions[?(@.type=="Ready")].status}{"\t"}{.conditions[?(@.type=="Ready")].reason}{"\n"}{end}'
```

To share one model between tenants, list each tenant's Gateway in `spec.gatewayRefs` and label the namespace for each of them. Then create one MaaSModelRef per tenant with `spec.tenantRef`, each in the ExternalModel's namespace; without `spec.tenantRef`, a MaaSModelRef for a model on several Gateways fails as ambiguous.

```bash
cat <<EOF | oc apply -f -
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSModelRef
metadata:
  name: gpt-4o-${TENANT_NAME}
  namespace: ${MODEL_NS}
spec:
  modelRef:
    kind: ExternalModel
    name: gpt-4o
  tenantRef: ${TENANT_NAME}
EOF
```

In each tenant namespace, point the MaaSAuthPolicy and MaaSSubscription at that tenant's MaaSModelRef.

A binding that needs [API translation](external-model-setup.md#api-translation), such as Anthropic, is served only on the tenants that enable it. For the attachment rules and the status fields, see the [ExternalModel CRD Reference](../reference/crds/external-model.md#gateway-attachment).

## Webhook Validation

The AITenant admission webhook enforces two rules:

1. **Namespace restriction**: AITenant must be created in the configured infrastructure namespace (default: `ai-tenants`). Creating it in any other namespace is rejected.

2. Each AITenant requires a **unique Gateway**. The webhook checks for conflicts when you create an AITenant or change its Gateway. Updates that keep the same Gateway can proceed, including finalizer changes during deletion. If two AITenants already reference the same Gateway, move one to an unused Gateway or [delete only the unwanted AITenant](#delete-a-tenant).

## Operator Behavior

### Self-Bootstrap

On startup, the controller automatically creates `AITenant/models-as-a-service` in the infrastructure namespace for the default tenant. This AITenant bootstraps the default tenant namespace and `MaasTenantConfig` CR.

### Namespace Discovery

When `--enable-tenant-namespace-discovery=true` is set, the controller watches for namespaces with the `ai-gateway.opendatahub.io/tenant` label. Changes to this label trigger tenant reconciliation.

### Controller Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--aitenant-namespace` | `ai-tenants` | Namespace for AITenant CRs |
| `--enable-tenant-namespace-discovery` | `false` | Watch namespaces for tenant label changes |
| `--gateway-namespace` | `openshift-ingress` | Namespace where Gateways are deployed |
| `--gateway-name` | `maas-default-gateway` | Default Gateway name for the default tenant |
| `--infra-namespace` | `AUTO` | Infrastructure namespace for maas-api and maas-db-config. See [Infrastructure Namespace Migration](../configuration-and-management/infra-namespace-migration.md) |

## Delete a Tenant

To remove a tenant:

```bash
oc delete aitenant ${TENANT_NAME} -n ai-tenants
```

The controller finalizer cleans up:

- Tenant CR in the tenant namespace
- Controller-created Roles and RoleBindings
- Namespace labels and annotations (namespace itself is preserved)

!!! warning
    User-created RoleBindings are **not** deleted. Remove them manually before or after deleting the AITenant. Stale RoleBindings that reference recreated Roles can re-enable access.

!!! warning "Full cleanup deletes the Gateway and tenant namespace"
    The cleanup script deletes the Gateway named after the tenant and the `ai-tenant-${TENANT_NAME}` namespace, including its contents. If another AITenant references that Gateway or you need to keep the namespace, use only the `oc delete aitenant` command above.

    ```bash
    ./scripts/delete-ai-tenant.sh red-team
    ```

## Known Limitations

!!! warning "External models on tenants still on the legacy payload processor"
    A tenant on Praxis serves the external models in its own namespace and those attached to its Gateway with `spec.gatewayRefs`. For a tenant that still runs the RHOAI 3.5 payload processor (IPP) after an upgrade, see [External Model Setup — Tenants still on the legacy payload processor](external-model-setup.md#tenants-still-on-the-legacy-payload-processor).

## See Also

- [AITenant CRD Reference](../reference/crds/ai-tenant.md)
- [MaasTenantConfig CRD Reference](../reference/crds/tenant.md)
- [ExternalModel CRD Reference](../reference/crds/external-model.md)
- [Tenant RBAC](../configuration-and-management/tenant-rbac.md)
- [Multi-Tenant Validation](multi-tenant-validation.md)
- [API Reference](../reference/api-reference.md)
