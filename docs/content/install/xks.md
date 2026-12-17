# Install on non-OpenShift Kubernetes (xKS)

Models-as-a-Service can be deployed on non-OpenShift Kubernetes clusters
(Amazon EKS, Google GKE, Azure AKS, vanilla Kubernetes) using the xKS
overlay, which follows the same pattern as kserve's
[odh-xks overlay](https://github.com/opendatahub-io/kserve/tree/master/config/overlays/odh-xks).

!!! note "Red Hat OpenShift AI"
    These steps are for non-OpenShift clusters. For OpenShift / RHOAI,
    follow the [standard installation](platform-setup.md) instead.

## Prerequisites

* A Kubernetes cluster version 1.33 or later
* **cert-manager** — issues the webhook and metrics TLS certificates
  ([official install](https://cert-manager.io/docs/installation/))
* **A CA issuer** — provided by your operator, Helm chart, or installer.
  The certificates request it through the `ISSUER_REF_*` keys in the
  overlay's `params.env` (default `opendatahub-ca-issuer`, the OpenDataHub
  community CA)
* **Gateway API CRDs**, **Istio with the Kuadrant gateway setup**, and the
  MaaS Gateway — the same dataplane prerequisites as on OpenShift
  (see [Platform Setup](platform-setup.md))
* **Namespace** — the overlay renders into `opendatahub` and does not
  create the Namespace itself

## Installation

```bash
kubectl create namespace opendatahub --dry-run=client -o yaml | kubectl apply -f -
kustomize build deployment/base/maas-controller/overlays/xks | kubectl apply --server-side -f -
```

## What differs from OpenShift

| Aspect                | OpenShift                                        | xKS                                                     |
|-----------------------|--------------------------------------------------|---------------------------------------------------------|
| Webhook/metrics TLS   | OpenShift service-ca                             | cert-manager (`ISSUER_REF_*` params)                    |
| Webhook CA bundle     | `service.beta.openshift.io/inject-cabundle`      | `cert-manager.io/inject-ca-from`                        |
| Metrics scraping      | ServiceMonitor + cluster monitoring              | Not deployed; open TCP 8443 via a NetworkPolicy if needed |
| OpenShift RBAC        | `rbac/ocp` ClusterRole (Routes, OAuthClients)    | Omitted; the controller tolerates the missing APIs      |

Images, namespace and other parameters come from the shared
`default/params.env`; the overlay only adds xKS-specific keys. See the
[overlay README](https://github.com/opendatahub-io/models-as-a-service/blob/main/deployment/base/maas-controller/overlays/xks/README.md)
for the full details.

## Validation

After installation, verify the certificates are issued and the controller
is running:

```bash
kubectl -n opendatahub wait --for=condition=Ready certificate --all --timeout=120s
kubectl -n opendatahub wait --for=condition=Available deployment/maas-controller --timeout=180s
```

## Next steps

The operator-driven setup steps in [MaaS Setup](maas-setup.md) apply when
MaaS is deployed through the ODH operator on xKS. On a standalone cluster
(without the operator and its `DataScienceCluster` API), create the tenant
resources directly: a Gateway in the namespace named by the
`gateway-namespace` param, then an `AITenant`:

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: AITenant
metadata:
  name: team-red
  namespace: ai-tenants
spec:
  gateway:
    name: team-red-gateway  # Must already exist in the gateway namespace
```

The controller creates the tenant namespace (`ai-tenant-team-red`), its
`Config` anchor, the `maas-api-team-red` deployment, and the tenant's
HTTPRoute. Continue with [Multi-Tenant
Setup](multi-tenant-setup.md) for the full tenant flow.
