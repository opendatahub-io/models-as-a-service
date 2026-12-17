# xKS Overlay for maas-controller

Deploys maas-controller on non-OpenShift Kubernetes clusters — Amazon EKS,
Google GKE, Azure AKS, vanilla Kubernetes. It inherits
[`deployment/base/maas-controller/default`](../../default) and removes its
OpenShift-specific resources.

## Prerequisites

- **cert-manager** — for certificate management
  ([official install](https://cert-manager.io/docs/installation/))
- **A CA issuer** — provided by the operator, Helm chart, or installer. The
  webhook and metrics certificates request it through the `ISSUER_REF_*`
  keys in `params.env` (default `opendatahub-ca-issuer`, the OpenDataHub
  community CA; the Red Hat product CA is for managed OpenShift clusters
  only).
- **Gateway API CRDs** — the controller watches Gateways and HTTPRoutes
- **A Gateway** — tenant reconciliation waits until the Gateway named by the
  tenant's gateway reference exists; create it (with the Kuadrant setup
  below) before expecting tenants to become ready
- **Istio, with the Kuadrant gateway setup** — tenant gateways are Istio
  Gateways with Kuadrant policies; the tenant flow needs both
- **Usage logs are off** — the `monitoring-namespace` param is empty: the
  usage-logs path relies on OpenShift primitives (SCCs, service-ca) that do
  not exist on xKS

## Installation

```bash
# 1. A CA issuer (provided by your installer; shown here for completeness)
# 2. The controller (the overlay renders into namespace: opendatahub but
#    does not create the Namespace itself)
kubectl create namespace opendatahub --dry-run=client -o yaml | kubectl apply -f -
kustomize build deployment/base/maas-controller/overlays/xks | kubectl apply --server-side -f -
```

## What differs from the base

| Removed                                        | Why                                                                |
|------------------------------------------------|--------------------------------------------------------------------|
| `rbac/ocp` ClusterRole + ClusterRoleBinding    | OpenShift-only APIs do not exist on xKS                            |
| ServiceMonitor + monitoring NetworkPolicy      | OpenShift cluster-monitoring specific                              |
| service-ca annotations (webhook + metrics Services) | cert-manager issues the certificates instead                  |

`params.env`, labels and image replacements are inherited from the base;
the overlay adds only the xKS-only keys (`ISSUER_REF_*`, `gateway-namespace`,
and an empty `monitoring-namespace` that disables the usage-logs path) in
its own `params.env`, merged into the base's `maas-parameters` ConfigMap.
Image bumps still only touch `default/params.env`.

The webhook CA bundle injection switches from the OpenShift annotation to
`cert-manager.io/inject-ca-from`, and the controller deploys maas-api from
`/maas-api/deploy/overlays/xks` instead of the ODH (OpenShift) variant.

## TLS Architecture

Webhook and metrics TLS come from cert-manager, using the CA issuer
configured through the `ISSUER_REF_*` keys in `params.env`:

```
<installer-provided CA issuer>
|-- maas-controller-webhook-server (webhook certificate -> maas-controller-webhook-cert)
|-- maas-controller-metrics (metrics certificate -> maas-controller-metrics-tls)
```

Both certificates issue into the Secrets the base Deployment already
mounts, so secure metrics (`--metrics-secure=true`, TCP 8443) and the
validating webhook work without OpenShift service-ca.

## Network access

The xKS NetworkPolicy (`networkpolicy.yaml`) admits TCP 8081 (kubelet
probes) and TCP 9443 (API-server webhook calls) from any source — neither
peer is a namespaced pod, so the policy restricts the ports, not the
source — and nothing else. Nothing scrapes metrics by default; to scrape
the HTTPS endpoint (TCP 8443) from a pod, add an ingress rule for that
port first.

Reference overlay: https://github.com/opendatahub-io/kserve/tree/master/config/overlays/odh-xks
