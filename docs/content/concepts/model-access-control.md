# Model Access Control

This page explains how the MaaS platform determines which models a user can access. For practical guides, see:

- [Model Discovery](../user-guide/model-discovery.md) - Listing available models
- [Inference](../user-guide/inference.md) - Making inference requests
- [Quota and Access Configuration](../configuration-and-management/quota-and-access-configuration.md) - For administrators

---

## Overview

Access to models in MaaS requires both **permission** (MaaSAuthPolicy) and **quota** (MaaSSubscription):

- **MaaSAuthPolicy** defines which groups can access which models
- **MaaSSubscription** defines token rate limits and model availability for owner groups
- **API keys** bind to one subscription at creation and inherit group membership

A user must match both a MaaSAuthPolicy and a MaaSSubscription to access a model.

---

## Model Discovery Implementation

For `GET /v1/models`, MaaS checks your subscriptions, access policies and the model's readiness. It never contacts model backends or forwards your credentials to them during listing. See [Model listing flow](../configuration-and-management/model-listing-flow.md) for how your credentials affect the results.

!!! note "Inference vs listing"
    For inference, send your API key as a bearer token. Omit `X-MaaS-Subscription` because the key already identifies the subscription. For listing with a user token, you can use this header to select a subscription.

### Interim OIDC Flow

When the `maas-api` AuthPolicy is configured for OIDC but model HTTPRoutes still use the existing API-key-only policy, the flow is:

1. Authenticate to your IdP and obtain an OIDC access token.
2. Call `POST /v1/api-keys` with that OIDC token.
3. Use the returned `sk-oai-*` key for `GET /v1/models` and inference requests.

This preserves compatibility with the current model-route policy while allowing non-OpenShift identities to onboard through `maas-api`.

---

## AuthPolicy and Subscription Interaction

### MaaSAuthPolicy

MaaSAuthPolicy resources grant **permission** to access models. Each policy:

- Lives in the `models-as-a-service` namespace
- References one or more MaaSModelRef resources (by name and namespace)
- Specifies which groups or users can access those models
- Access checks are evaluated by maas-api during subscription selection and surfaced as `accessAllowed` in the gateway's subscription-info metadata

**Multiple policies per model**: You can create multiple MaaSAuthPolicies that reference the same model. The controller aggregates them—a user matching any policy gets access.

### MaaSSubscription

MaaSSubscription resources grant **quota** and define rate limits. Each subscription:

- Lives in the `models-as-a-service` namespace
- References one or more MaaSModelRef resources (by name and namespace)
- Specifies owner groups or users
- Defines per-model token rate limits (e.g., 100 tokens/min, 100000 tokens/24h)
- Has a priority for automatic selection

**API key binding**: When you create an API key, it binds to one subscription (explicit or highest priority). The bound subscription determines which models you can access and what rate limits apply.

**Owner semantics**: `owner` means entitlement to select and bind the subscription. It is not a Kubernetes `ownerReference`, does not grant RBAC permissions, and is not exclusive. Group and user names are matched as opaque identity strings; a `/` in a group name is not interpreted as a namespace/name separator.

### Access Decision Flow

For a user to access a model:

1. **Authentication**: User presents an API key or identity token
2. **Subscription selection and authorization** (AuthPolicy → maas-api):
   - maas-api resolves which MaaSSubscription applies and checks the caller's groups/username against MaaSAuthPolicy rules for the requested model
   - The result includes `accessAllowed` in the subscription-info metadata
   - If the user has no matching MaaSAuthPolicy or MaaSSubscription: 403 Forbidden
3. **Rate limit check** (TokenRateLimitPolicy):
   - Has the user exceeded token limits for this subscription?
   - If yes: 429 Too Many Requests
4. **If all checks pass**: Request forwarded to model backend

---

## Related Documentation

**User Guides:**

- [Model Discovery](../user-guide/model-discovery.md) - Listing available models
- [Inference](../user-guide/inference.md) - Making inference requests
- [API Key Management](../user-guide/api-key-management.md) - Creating and managing API keys

**Concepts:**

- [API Key Authentication](api-key-authentication.md) - How API key creation and validation works
- [Access and Quota Overview](subscription-overview.md) - High-level overview of policies and subscriptions

**Administration:**

- [Quota and Access Configuration](../configuration-and-management/quota-and-access-configuration.md) - Configuring MaaSAuthPolicy and MaaSSubscription
