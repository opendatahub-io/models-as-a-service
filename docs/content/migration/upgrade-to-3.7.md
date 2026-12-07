# Upgrade to 3.7

## Delete the 3.6 batch route policies

This step applies only if you exposed the Batch API through the MaaS gateway on 3.6. The 3.6 batch-gateway MaaS integration guide had you create two policies on the batch HTTPRoute, in the namespace of the `LLMBatchGateway`:

- AuthPolicy `batch-auth`
- RateLimitPolicy `batch-ratelimit`

In 3.7 the MaaS gateway policies serve the batch paths, `/v1/batches` and `/v1/files`, on the default gateway and on every tenant gateway:

- `maas-gateway-auth` authenticates them like any other path, with API keys, OpenShift tokens and OIDC tokens. It sets `X-MaaS-Username` and rejects a request that carries a client-supplied identity header.
- `gateway-default-deny` no longer applies to them.

A policy attached to an HTTPRoute replaces the gateway policy on that route. While `batch-auth` exists, the batch route accepts API keys only and does not reject client-supplied identity headers. MaaS now attaches its own per-user limit on job and file creation to the batch route (see [BatchCreationRateLimit](../reference/crds/tenant.md#batchcreationratelimit)). Kuadrant enforces only one RateLimitPolicy on a route, so a leftover `batch-ratelimit` can take the place of that limit. Delete both:

```bash
kubectl delete authpolicy batch-auth -n <batch-namespace>
kubectl delete ratelimitpolicy batch-ratelimit -n <batch-namespace>
```

Delete them after the upgrade, not before: in 3.6 `gateway-default-deny` does not exempt the batch paths.

If GitOps manages the two policies, remove them from the source so they are not created again. If you later follow a 3.6 copy of the integration guide, skip its "Batch AuthPolicy" and "Batch RateLimitPolicy" steps.

### Verify

A batch path now accepts an OpenShift token. With `batch-auth` in place the same request returns `403`.

```bash
curl -sS -o /dev/null -w '%{http_code}\n' \
  -H "Authorization: Bearer $(oc whoami -t)" \
  "https://<gateway-host>/v1/batches"
```

Expected: `200`.
