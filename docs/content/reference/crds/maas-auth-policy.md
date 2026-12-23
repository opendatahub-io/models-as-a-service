# MaaSAuthPolicy

Defines who (groups/users) can access which models. Creates Kuadrant AuthPolicies that validate API keys via MaaS API callback and perform subscription selection.

**Namespace requirement:** Must be created in the tenant namespace:
- Default tenant: `models-as-a-service`
- Additional tenants: `ai-tenant-{tenantID}`

## MaaSAuthPolicySpec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| modelRefs | []ModelRef | Yes | List of `{name, namespace}` references to MaaSModelRef resources |
| subjects | SubjectSpec | Yes | Who has access (OR logic—any match grants access) |
| meteringMetadata | MeteringMetadata | No | Billing and tracking information |

## SubjectSpec

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| groups | []GroupReference | No | Identity group names that may access the referenced models; matched exactly |
| users | []string | No | List of Kubernetes user names |

At least one of `groups` or `users` must be specified.

## ModelRef (modelRefs item)

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| name | string | Yes | Name of the MaaSModelRef |
| namespace | string | Yes | Namespace where the MaaSModelRef lives |

## GroupReference

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| name | string | Yes | Name of the group |

## MeteringMetadata

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| organizationId | string | No | Organization identifier for billing |
| costCenter | string | No | Cost center for billing attribution |
| labels | map[string]string | No | Additional labels for tracking |

## MaaSAuthPolicyStatus

| Field | Type | Description |
|-------|------|-------------|
| phase | string | One of: `Pending`, `Active`, `Degraded`, `Failed`, `Invalid`. `Degraded` means some model references or AuthPolicies are unhealthy. `Invalid` means the spec is missing or structurally invalid. |
| conditions | []Condition | Latest observations of the policy's state |
| authPolicies | []AuthPolicyRefStatus | Underlying Kuadrant AuthPolicies and their state |

`phase` returns to `Pending` when the policy engine stops reporting enforcement of the Gateway's current access policy. It also stays `Pending` while that policy opts out of controller management (`opendatahub.io/managed: "false"`), even if `AccessEnforced` is `True`.

A non-default tenant using the default Gateway keeps its `Active` phase and reports the shared policy in `AccessEnforced`.

When another tenant holds the claim on a dedicated Gateway, the `MaaSAuthPolicy` stays `Pending` with `Ready=Unknown` and `AccessEnforced=Unknown` (`ClaimedByAnotherTenant`). A claim transfer triggers reconciliation for both tenants.

If `spec.targetRef.sectionName` restricts the Gateway's `AuthPolicy` to one listener, the `MaaSAuthPolicy` can stay `Active` while reporting `AccessEnforced=False` with reason `NotFound`. The policy covers only part of the Gateway. Reconciliation leaves the restriction in place when the managed fields already match. If those fields change, the controller can replace the entire spec and remove a manually added `sectionName`.

With such a restriction, per-model `AuthPolicies` from an earlier release stay in place. While one of them belongs to a model that any `MaaSAuthPolicy` of the tenant references, all of the tenant's policies wait in `Pending`. Policies of a non-default tenant that uses the default Gateway stay `Active`. One that belongs to a model nobody references any more also stays until the restriction is removed, but does not affect the phase. Deleting a `MaaSAuthPolicy` still removes the per-model policies of its models, even if another `MaaSAuthPolicy` references them. If another tenant holds the claim on the Gateway, or the tenant itself is gone, the deletion keeps those that a `MaaSAuthPolicy` in any namespace still references.

Deleting a `MaaSAuthPolicy` can wait while such a per-model `AuthPolicy` exists and the tenant does not hold the claim on its Gateway, for example after a move to a Gateway that does not exist yet. The `Ready` message then says what the deletion waits for.

### AccessEnforced condition

Every MaaSAuthPolicy of a tenant reports the policy engine's last observation of the same Gateway access policy. To verify access on a governed model, check that a request without credentials gets `401` and a request with a valid key but no grant gets `403`.

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `Enforced` | The policy is enforced at its current generation. An `AuthPolicy` attached to a route can still override it for that route |
| `Unknown` | `EnforcementUnconfirmed` | The engine has no report for the current policy generation or has reported "not enforced yet" for less than 2 minutes. A tenant that gains the Gateway claim after skipping a policy write also reports this until its next reconciliation, and so do tenants that request the same Gateway while none of them holds the claim, and a `MaaSAuthPolicy` whose deletion waits for the claim |
| `Unknown` | `GetFailed` | The controller could not read the policy, resolve the tenant's Gateway or verify its claim. The message gives the error |
| `Unknown` | `ClaimedByAnotherTenant` | Another tenant has claimed the Gateway, so the state of its access policy says nothing about this tenant |
| `False` | `NotEnforced` | The policy has not been enforced for 2 minutes, or the policy engine gave another reason, which the message repeats. Normal until the first model is published |
| `False` | `NotAccepted` | The policy engine rejected the policy, or something it needs is not installed |
| `False` | `NotFound` | The Gateway has no access policy, or the policy does not apply to the whole Gateway |

The controller does not probe the authorization service. During an outage or recovery the condition can retain its last value until the policy engine evaluates the policy again. Downgrading to a controller that predates this condition leaves its last value in place.

The Gateway policy generation covers only changes already written to that policy. MaaS API evaluates `subjects` separately, so editing them leaves that generation unchanged. A removed user can keep access until the cached answer expires (60 seconds by default, see [Authorino caching](../../configuration-and-management/authorino-caching.md)).

The two-minute timer starts at the policy engine's `Enforced` transition time when it reports "not enforced yet". A missing enforcement report or a report for an older generation stays `Unknown` indefinitely. If this persists, check that the policy engine is running.

## AuthPolicyRefStatus

Reports the status of each underlying Kuadrant AuthPolicy created by this MaaSAuthPolicy.

| Field | Type | Description |
|-------|------|-------------|
| name | string | Name of the AuthPolicy resource |
| namespace | string | Namespace of the AuthPolicy resource |
| model | string | MaaSModelRef name this AuthPolicy targets |
| modelNamespace | string | Namespace of the MaaSModelRef |
| ready | bool | Whether the AuthPolicy resource is valid and healthy |
| reason | ConditionReason | Machine-readable reason code (e.g. `Ready`, `NotReady`, `Unknown`) |
| message | string | Human-readable description of the status |

## Annotations

MaaSAuthPolicy supports standard Kubernetes and OpenShift annotations for use by `kubectl`, the OpenShift console, and other tooling.

| Annotation | Description | Example |
| ---------- | ----------- | ------- |
| `openshift.io/display-name` | Human-readable display name | `"Premium Access Policy"` |
| `openshift.io/description` | Free-text description | `"Grants premium-users group access to premium models"` |

**Example:**

```yaml
apiVersion: maas.opendatahub.io/v1alpha1
kind: MaaSAuthPolicy
metadata:
  name: premium-access
  namespace: models-as-a-service
  annotations:
    openshift.io/display-name: "Premium Access Policy"
    openshift.io/description: "Grants premium-users group access to premium models"
spec:
  # ...
```
