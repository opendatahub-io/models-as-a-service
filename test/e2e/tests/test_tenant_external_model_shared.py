"""E2E: one external model shared across multiple tenant gateways.

P0 scenario 2:

- One shared model attached to two supported tenant gateways has correct
  routes (one HTTPRoute per attachment, in the model namespace) and
  per-gateway status.
- Requests verify that authorization and quota consumption remain isolated:
  a user authorized in one tenant cannot call the model through the other
  tenant's gateway (both tenants authorize the model, so the cross-tenant
  rejections prove key isolation rather than an absent grant), and
  exhausting tenant A's token budget does not consume tenant B's.
- A MaaSModelRef that does not name its tenant on a two-gateway model
  reports the ambiguity instead of guessing a gateway (see
  TestSharedModelAmbiguousModelRef).

Shares the tenant_external_model session tenants (see conftest.tenant_external_model_tenants);
this module creates its own user namespace with unique names.

The model is served by one MaaSModelRef per tenant (``spec.tenantRef``
pinned): per-gateway status makes the controller's tenant selection require
it for models attached to more than one gateway, and each tenant's
subscription references its own modelRef.

The route/status tests always run. The serving tests (auth and quota
isolation, real inference) additionally need two capabilities, each with its
own skip gate:

- the AGC's per-gateway ``status.gateways`` results: aggregate-status AGC
  builds write ``status.httpRouteName`` for single-attachment models only,
  so the MaaS stack cannot resolve the multi-gateway model's route and those
  tests skip there (see ``_require_maas_route``);
- the client-facing ``spec.modelName`` carried as the model identity: the
  request path and the modelRefs' names disagree here by construction
  (per-tenant refs have distinct names), so path-routed requests only
  authorize once ``status.resolvedModelAlias`` carries the client-facing
  name and maas-api matches pairs against it (see
  ``_require_client_name_alias``). Unknown-key rejection needs no model
  identity resolution and runs with per-gateway status alone.
"""

from __future__ import annotations

import json
import logging
import re
import time
import uuid
from dataclasses import dataclass
from functools import partial
from pathlib import Path

import pytest
import requests
from gzip_usage_provider import LONG_PROMPT, LONG_REPLY, UNASKED_PROMPT
from multitenancy_helpers import (
    delete_namespace_best_effort,
    get_json_or_none,
    list_json,
    redact_sensitive,
    wait_until,
)
from tenant_external_model_helpers import (
    TENANT_EXTERNAL_MODEL_READY_TIMEOUT,
    TenantExternalModelResources,
    apply_maas_model_ref_for_external,
    assert_returns_usage,
    assert_served_by_provider,
    external_chat_url,
    external_model_reports_maas_route,
    gateway_ref,
    gateway_status_entry,
    infer_external_chat,
    maas_model_ref_alias,
    new_admitted_user_namespace,
    provision_external_model_stack,
    serve_external_model_in_tenant,
    wait_for_attachment_httproute,
    wait_for_gateway_attachment_ready,
)
from test_helper import (
    E2E_PYTHON_IMAGE,
    LLM_D_INFERENCE_SIM_IMAGE,
    TLS_VERIFY,
    _apply_cr,
    _is_transient_gateway_response,
)

log = logging.getLogger(__name__)

pytestmark = pytest.mark.xdist_group("tenant_ipp_ext_shared")

# Tenant A gets a tiny budget so quota isolation is observable quickly;
# tenant B gets a large one (mirrors test_tenant_rate_limit_isolation.py).
LIMITED_TOKEN_LIMIT = 3
UNLIMITED_TOKEN_LIMIT = 100

# Token budgets are accounted from usage.total_tokens in inference
# responses, which the header-echo endpoint never returns — so the quota
# model's provider is a dedicated in-cluster simulator instead. The gateway
# envoy verifies provider certificates, so the simulator's Service gets an
# OpenShift service serving certificate (signed by the cluster service CA),
# and the provider points envoy at the CA bundle mounted in every pod via
# spec.config["tls.caCertificates"] — see _usage_provider.
SA_SERVICE_CA = "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt"
SERVING_CERT_ANNOTATION = "service.beta.openshift.io/serving-cert-secret-name"

# The simulator never compresses, so a second provider covers what the gateway
# does about compression: it gzips when it is asked to, or unasked for the
# prompts that say so, and reports two tokens on every response.
GZIP_USAGE_PROVIDER = Path(__file__).with_name("gzip_usage_provider.py")
# What that provider reports after gzipping a response the gateway did not ask it to.
GZIPPED_UNASKED = "accept-encoding=none content-encoding=gzip"


@pytest.fixture(scope="module")
def shared_env(tenant_external_model_tenants):
    tenant_a = tenant_external_model_tenants["tenant_a"]
    tenant_b = tenant_external_model_tenants["tenant_b"]
    user_ns = new_admitted_user_namespace(
        "e2e-extmod-shr-user", tenant_a["gateway_name"], tenant_b["gateway_name"]
    )
    resources = TenantExternalModelResources()
    try:
        yield {
            "tenant_a": tenant_a,
            "tenant_b": tenant_b,
            "user_ns": user_ns,
            "resources": resources,
        }
    finally:
        resources.cleanup()
        delete_namespace_best_effort(user_ns)


def _serve_in_tenant(env: dict, case: dict, model: dict, **kwargs) -> dict:
    ref_name = model["model_refs"][case["tenant_label_name"]]
    access = serve_external_model_in_tenant(
        case,
        ref_name,
        model["namespace"],
        policy_name=f"{model['name']}-access",
        subscription_name=f"{model['name']}-sub",
        **kwargs,
    )
    env["resources"].track("maasauthpolicy", access["policy"], case["tenant_ns"])
    env["resources"].track("maassubscription", access["subscription"], case["tenant_ns"])
    return access


def _wait_attachments_ready(env: dict, model: dict) -> None:
    for case in (env["tenant_a"], env["tenant_b"]):
        wait_for_gateway_attachment_ready(model["name"], model["namespace"], case["gateway_name"])


def _require_maas_route(model: dict) -> None:
    """Skip when the MaaS stack cannot resolve this multi-gateway model.

    Aggregate-status AGC builds report no per-gateway ``status.gateways``
    results and no ``status.httpRouteName`` for multi-attachment models, so
    maas-controller cannot select a route: the MaaSModelRef never reports an
    endpoint and the subscription TRLP backend stays not-ready, which makes
    per-tenant auth keys and quotas impossible to wire for the shared model.
    """
    if not external_model_reports_maas_route(model["name"], model["namespace"]):
        pytest.skip(
            "AGC reports aggregate model status only (no per-gateway status.gateways "
            "results); the MaaS stack cannot resolve a multi-gateway model's route, so "
            "per-tenant auth/quota serving for a shared model cannot be exercised"
        )


def _require_client_name_alias(model: dict, case: dict) -> None:
    """Skip until the published model identity is the client-facing name.

    The per-tenant stacks go green with per-gateway status alone, but a
    path-routed request carries ``{namespace}/{client-facing name}`` while
    the modelRefs are named after their tenants: requests only authorize
    once the controller publishes ``spec.modelName`` as
    ``status.resolvedModelAlias`` and maas-api matches pairs against it.
    Both halves ship together, so one alias check gates both.
    """
    ref_name = model["model_refs"][case["tenant_label_name"]]
    alias = maas_model_ref_alias(model["namespace"], ref_name)
    if alias != model["client_name"]:
        pytest.skip(
            "client-facing model names are not resolvable through the gateway "
            f"yet: MaaSModelRef {model['namespace']}/{ref_name} "
            f"status.resolvedModelAlias={alias!r} != {model['client_name']!r}"
        )


class TestSharedModelTwoGateways:
    """One model, two attachments: routes, status and serving on both."""

    @pytest.fixture(scope="class")
    def shared_model(self, shared_env):
        env = shared_env
        name = f"e2e-shr-shared-{uuid.uuid4().hex[:6]}"
        model = provision_external_model_stack(
            env["resources"],
            name=name,
            namespace=env["user_ns"],
            gateway_refs=[
                gateway_ref(env["tenant_a"]["gateway_name"]),
                gateway_ref(env["tenant_b"]["gateway_name"]),
            ],
            # The client-facing name deliberately differs from the CRD name:
            # per-tenant modelRefs necessarily have distinct names, so shared
            # requests must resolve through the client-facing identity (the
            # alias gate keys on that difference).
            model_name=f"{name}-client",
            tenant_refs=[
                env["tenant_a"]["tenant_label_name"],
                env["tenant_b"]["tenant_label_name"],
            ],
        )
        _wait_attachments_ready(env, model)
        return {"model": model}

    @pytest.fixture(scope="class")
    def shared_serving(self, shared_env, shared_model):
        """Per-tenant auth/subscription stacks and API keys for the shared model."""
        env = shared_env
        model = shared_model["model"]
        _require_maas_route(model)
        access_a = _serve_in_tenant(env, env["tenant_a"], model)
        access_b = _serve_in_tenant(env, env["tenant_b"], model)
        return {"access_a": access_a, "access_b": access_b}

    def test_one_httproute_per_attachment(self, shared_env, shared_model):
        """Each attachment has its own HTTPRoute in the model namespace."""
        env = shared_env
        model = shared_model["model"]
        routes_by_gateway = {}
        for case in (env["tenant_a"], env["tenant_b"]):
            # Scoped by model name: other classes' models share this
            # namespace, and the exact-two-UIDs assertion below must not
            # count their routes.
            routes = wait_for_attachment_httproute(
                model["namespace"], case["gateway_name"], model_name=model["name"]
            )
            assert routes, f"no HTTPRoute attached to {case['gateway_name']}"
            routes_by_gateway[case["gateway_name"]] = routes
        route_uids = {
            route["metadata"]["uid"]
            for routes in routes_by_gateway.values()
            for route in routes
        }
        assert len(route_uids) == 2, (
            f"expected two distinct HTTPRoutes (one per gateway), got uids {route_uids}"
        )

    def test_per_gateway_status(self, shared_env, shared_model):
        """status.gateways carries an independent ready result per gateway."""
        env = shared_env
        model = shared_model["model"]
        if gateway_status_entry(
            model["name"], model["namespace"], env["tenant_a"]["gateway_name"]
        ) is None:
            pytest.skip(
                "AGC reports aggregate model status only (no status.gateways entries); "
                "per-gateway readiness is covered by test_both_gateways_serve"
            )
        for case in (env["tenant_a"], env["tenant_b"]):
            wait_for_gateway_attachment_ready(model["name"], model["namespace"], case["gateway_name"])

    def test_both_gateways_serve(self, shared_env, shared_model, shared_serving):
        """Real inference succeeds through both gateways with the same provider
        binding and credential."""
        env = shared_env
        model = shared_model["model"]
        _require_client_name_alias(model, env["tenant_a"])
        for case, access in (
            (env["tenant_a"], shared_serving["access_a"]),
            (env["tenant_b"], shared_serving["access_b"]),
        ):
            response = infer_external_chat(
                case["gateway_url"], model["namespace"], model["client_name"], access["api_key"],
                path_tag=model["path_tag"],
            )
            assert_served_by_provider(response, model["path_tag"], credential=model["credential"])


class TestTenantAuthIsolation:
    """Each tenant's key serves only through its own gateway.

    Both tenants authorize the model, so a cross-tenant rejection proves
    key isolation rather than an absent grant on the rejecting tenant's
    gateway."""

    @pytest.fixture(scope="class")
    def isolated_keys(self, shared_env):
        env = shared_env
        name = f"e2e-shr-auth-{uuid.uuid4().hex[:6]}"
        model = provision_external_model_stack(
            env["resources"],
            name=name,
            namespace=env["user_ns"],
            gateway_refs=[
                gateway_ref(env["tenant_a"]["gateway_name"]),
                gateway_ref(env["tenant_b"]["gateway_name"]),
            ],
            model_name=f"{name}-client",
            # Both tenants authorize the model, so a cross-tenant rejection
            # proves key isolation rather than a missing grant on the
            # rejecting tenant.
            tenant_refs=[
                env["tenant_a"]["tenant_label_name"],
                env["tenant_b"]["tenant_label_name"],
            ],
        )
        _wait_attachments_ready(env, model)
        _require_maas_route(model)
        access_a = _serve_in_tenant(env, env["tenant_a"], model)
        access_b = _serve_in_tenant(env, env["tenant_b"], model)
        return {
            "model": model,
            "key_a": access_a["api_key"],
            "key_b": access_b["api_key"],
        }

    def test_tenant_keys_authorized_only_on_their_own_gateway(self, shared_env, isolated_keys):
        """Each tenant's key serves through its own gateway and is rejected
        by the other's.

        The own-gateway 200 is the positive control: the other tenant's
        stack is live and authorizing the model, so the cross-tenant 401/403
        is a key-isolation verdict, not a missing grant."""
        env = shared_env
        model = isolated_keys["model"]
        _require_client_name_alias(model, env["tenant_a"])
        for case, other, api_key in (
            (env["tenant_a"], env["tenant_b"], isolated_keys["key_a"]),
            (env["tenant_b"], env["tenant_a"], isolated_keys["key_b"]),
        ):
            served = infer_external_chat(
                case["gateway_url"],
                model["namespace"],
                model["client_name"],
                api_key,
                path_tag=model["path_tag"],
            )
            assert_served_by_provider(
                served, model["path_tag"], credential=model["credential"]
            )
            rejected = infer_external_chat(
                other["gateway_url"],
                model["namespace"],
                model["client_name"],
                api_key,
                path_tag=model["path_tag"],
                retries=1,
            )
            assert rejected.status_code in (401, 403), (
                f"{case['tenant_label_name']}'s API key must be rejected by "
                f"{other['tenant_label_name']}'s gateway, got "
                f"{rejected.status_code}: {redact_sensitive(rejected.text)}"
            )

    def test_unknown_key_rejected_on_both_gateways(self, shared_env, isolated_keys):
        env = shared_env
        model = isolated_keys["model"]
        for case in (env["tenant_a"], env["tenant_b"]):
            response = infer_external_chat(
                case["gateway_url"],
                model["namespace"],
                model["client_name"],
                api_key=f"sk-extmod-invalid-{uuid.uuid4().hex[:8]}",
                path_tag=model["path_tag"],
                retries=1,
            )
            assert response.status_code in (401, 403), (
                f"unknown API key must be rejected by {case['gateway_name']}, got "
                f"{response.status_code}: {redact_sensitive(response.text)}"
            )


class TestSharedModelAmbiguousModelRef:
    """A MaaSModelRef that does not name its tenant must not guess one.

    A model attached to two gateways has no unambiguous route for a
    tenantRef-less modelRef: it must report the ambiguity (Failed phase, a
    message directing the user to ``spec.tenantRef``) instead of silently
    selecting one gateway, while the per-tenant modelRefs that do pin
    ``tenantRef`` stay Ready.
    """

    @pytest.fixture(scope="class")
    def ambiguous_stack(self, shared_env):
        env = shared_env
        name = f"e2e-shr-amb-{uuid.uuid4().hex[:6]}"
        model = provision_external_model_stack(
            env["resources"],
            name=name,
            namespace=env["user_ns"],
            gateway_refs=[
                gateway_ref(env["tenant_a"]["gateway_name"]),
                gateway_ref(env["tenant_b"]["gateway_name"]),
            ],
            model_name=f"{name}-client",
            tenant_refs=[
                env["tenant_a"]["tenant_label_name"],
                env["tenant_b"]["tenant_label_name"],
            ],
        )
        _wait_attachments_ready(env, model)
        # The ambiguity verdict is produced from the AGC's per-gateway
        # status.gateways results; aggregate-status builds report no route
        # for multi-gateway models and cannot exercise this path.
        _require_maas_route(model)
        ambiguous_ref = f"{name}-ambiguous"
        apply_maas_model_ref_for_external(name, env["user_ns"], ref_name=ambiguous_ref)
        env["resources"].track("maasmodelref", ambiguous_ref, env["user_ns"])
        return {"model": model, "ambiguous_ref": ambiguous_ref}

    def test_tenantless_model_ref_reports_ambiguity(self, shared_env, ambiguous_stack):
        """The tenantRef-less modelRef fails with a message naming
        spec.tenantRef, and reports no endpoint."""
        model = ambiguous_stack["model"]

        def _check() -> dict:
            ref = get_json_or_none("maasmodelref", ambiguous_stack["ambiguous_ref"], model["namespace"])
            assert ref is not None, "ambiguous MaaSModelRef not found"
            status = ref.get("status") or {}
            assert status.get("phase") == "Failed", (
                f"tenantRef-less modelRef for a two-gateway model must be Failed, "
                f"got phase={status.get('phase')!r}: {redact_sensitive(status)}"
            )
            blob = json.dumps(status)
            assert re.search(r"tenantref", blob, re.IGNORECASE), (
                "failure must direct the user to spec.tenantRef: "
                f"{redact_sensitive(status)}"
            )
            return status

        status = wait_until(
            _check,
            TENANT_EXTERNAL_MODEL_READY_TIMEOUT,
            f"MaaSModelRef {model['namespace']}/{ambiguous_stack['ambiguous_ref']} "
            "report the two-gateway ambiguity",
        )
        assert not status.get("endpoint"), (
            f"ambiguous modelRef must not report an endpoint: {redact_sensitive(status)}"
        )

    def test_pinned_model_refs_stay_ready(self, shared_env, ambiguous_stack):
        """The per-tenant modelRefs pinning spec.tenantRef are unaffected by
        their ambiguous sibling: each resolves its own tenant's attachment
        (RuntimeReady, resolvedTenantRef and serving gateway set to its own
        tenant) with no ambiguity error.

        Full phase-Ready additionally needs a governance pairing and unique
        model identities (RHOAIENG-101609 — two per-tenant refs for one
        ExternalModel share a resolved alias today), which are separate
        gaps; this test proves the tenant selection the scenario is about."""
        env = shared_env
        model = ambiguous_stack["model"]
        cases = {
            env["tenant_a"]["tenant_label_name"]: env["tenant_a"],
            env["tenant_b"]["tenant_label_name"]: env["tenant_b"],
        }
        for tenant_label, ref_name in model["model_refs"].items():
            case = cases[tenant_label]

            def _check(ref_name=ref_name, case=case) -> dict:
                ref = get_json_or_none("maasmodelref", ref_name, model["namespace"])
                assert ref is not None, f"MaaSModelRef {model['namespace']}/{ref_name} not found"
                status = ref.get("status") or {}
                assert status.get("phase") != "Failed", (
                    f"pinned modelRef {ref_name} must not fail: {redact_sensitive(status)}"
                )
                conditions = {
                    c.get("type"): c for c in status.get("conditions") or []
                }
                runtime = conditions.get("RuntimeReady")
                assert runtime is not None and runtime.get("status") == "True", (
                    f"pinned modelRef {ref_name} runtime not ready: {redact_sensitive(status)}"
                )
                assert status.get("resolvedTenantRef") == case["tenant_label_name"], (
                    f"pinned modelRef {ref_name} resolved tenant "
                    f"{status.get('resolvedTenantRef')!r}, expected "
                    f"{case['tenant_label_name']!r}: {redact_sensitive(status)}"
                )
                assert status.get("httpRouteGatewayName") == case["gateway_name"], (
                    f"pinned modelRef {ref_name} resolved gateway "
                    f"{status.get('httpRouteGatewayName')!r}, expected "
                    f"{case['gateway_name']!r}: {redact_sensitive(status)}"
                )
                return status

            wait_until(
                _check,
                TENANT_EXTERNAL_MODEL_READY_TIMEOUT,
                f"pinned MaaSModelRef {model['namespace']}/{ref_name} resolving tenant "
                f"{case['tenant_label_name']} (RuntimeReady, own gateway)",
            )


def _usage_provider(
    resources: TenantExternalModelResources,
    namespace: str,
    client_model_name: str,
    *,
    compressing: bool = False,
) -> dict:
    """Deploy the usage-returning provider the quota model binds to.

    A dedicated in-cluster ``llm-d-inference-sim`` (``--mode random``): its
    responses carry ``usage.total_tokens``, which token budgets are
    accounted from. The gateway envoy verifies provider certificates, so
    the simulator cannot serve a self-signed cert: its Service is annotated
    for an OpenShift service serving certificate (signed by the cluster
    service CA) and the provider points envoy at the CA bundle mounted in
    every pod through ``spec.config["tls.caCertificates"]``. The simulator
    validates the request body's ``model`` field, so it is configured with
    the client-facing model name the requests will carry.

    The simulator is deployed in the model's namespace and is dedicated to
    that model, so no rate limits apply on the provider hop: a 429 seen
    through a tenant gateway can only be that tenant's own budget.

    An echo endpoint cannot stand in even with a synthetic usage field: the
    telemetry pipeline drops reports whose body does not name the model —
    the simulator's OpenAI-shaped bodies do.

    ``compressing`` swaps the simulator for ``gzip_usage_provider.py``, which
    can gzip its responses; the Service, certificate and provider config stay
    the same.
    """
    suffix = uuid.uuid4().hex[:6]
    sim = f"e2e-usage-sim-{suffix}"
    cert_secret = f"{sim}-cert"
    dns_name = f"{sim}.{namespace}.svc.cluster.local"
    _apply_cr(
        {
            "apiVersion": "v1",
            "kind": "Service",
            "metadata": {
                "name": sim,
                "namespace": namespace,
                "annotations": {SERVING_CERT_ANNOTATION: cert_secret},
            },
            "spec": {
                "selector": {"app": sim},
                # The ExternalProvider CRD rejects endpoints carrying a port
                # and the AGC dials 443, so the Service listens on 443 and
                # maps to the simulator's container port.
                "ports": [{"port": 443, "targetPort": 8000, "name": "https"}],
            },
        }
    )
    resources.track("service", sim, namespace)

    def _cert_injected() -> bool:
        secret = get_json_or_none("secret", cert_secret, namespace) or {}
        return bool((secret.get("data") or {}).get("tls.crt"))

    wait_until(_cert_injected, 120, f"service-ca cert secret {namespace}/{cert_secret}")

    container = {
        "name": "sim",
        "ports": [{"containerPort": 8000, "name": "https", "protocol": "TCP"}],
        "readinessProbe": {"httpGet": {"path": "/ready", "port": "https", "scheme": "HTTPS"}},
        "volumeMounts": [{"name": "tls", "mountPath": "/etc/sim/tls", "readOnly": True}],
    }
    volumes = [{"name": "tls", "secret": {"secretName": cert_secret}}]
    if compressing:
        script = f"{sim}-script"
        _apply_cr(
            {
                "apiVersion": "v1",
                "kind": "ConfigMap",
                "metadata": {"name": script, "namespace": namespace},
                "data": {"provider.py": GZIP_USAGE_PROVIDER.read_text()},
            }
        )
        resources.track("configmap", script, namespace)
        container.update(
            {
                "image": E2E_PYTHON_IMAGE,
                "command": ["python3", "/opt/provider/provider.py"],
                "env": [
                    {"name": "TLS_CERT", "value": "/etc/sim/tls/tls.crt"},
                    {"name": "TLS_KEY", "value": "/etc/sim/tls/tls.key"},
                ],
            }
        )
        container["volumeMounts"].append({"name": "script", "mountPath": "/opt/provider", "readOnly": True})
        volumes.append({"name": "script", "configMap": {"name": script}})
    else:
        container.update(
            {
                "image": LLM_D_INFERENCE_SIM_IMAGE,
                "command": ["/app/llm-d-inference-sim"],
                "args": [
                    "--port", "8000",
                    "--model", client_model_name,
                    "--mode", "random",
                    "--no-mm-encoder-only",
                    "--ssl-certfile", "/etc/sim/tls/tls.crt",
                    "--ssl-keyfile", "/etc/sim/tls/tls.key",
                ],
            }
        )

    _apply_cr(
        {
            "apiVersion": "apps/v1",
            "kind": "Deployment",
            "metadata": {"name": sim, "namespace": namespace},
            "spec": {
                "replicas": 1,
                "selector": {"matchLabels": {"app": sim}},
                "template": {
                    "metadata": {"labels": {"app": sim}},
                    "spec": {
                        "containers": [
                            {
                                "name": "sim",
                                "image": LLM_D_INFERENCE_SIM_IMAGE,
                                "command": ["/app/llm-d-inference-sim"],
                                "args": [
                                    "--port", "8000",
                                    "--model", client_model_name,
                                    "--mode", "random",
                                    "--no-mm-encoder-only",
                                    "--ssl-certfile", "/etc/sim/tls/tls.crt",
                                    "--ssl-keyfile", "/etc/sim/tls/tls.key",
                                ],
                                "ports": [
                                    {"containerPort": 8000, "name": "https", "protocol": "TCP"}
                                ],
                                "readinessProbe": {
                                    "httpGet": {
                                        # LLM_D_INFERENCE_SIM_IMAGE serves /health/ready.
                                        # /ready is 404 on that image, so availableReplicas
                                        # stays 0 and the quota fixture never becomes ready.
                                        "path": "/health/ready",
                                        "port": "https",
                                        "scheme": "HTTPS",
                                    }
                                },
                                "volumeMounts": [
                                    {"name": "tls", "mountPath": "/etc/sim/tls", "readOnly": True}
                                ],
                            }
                        ],
                        "volumes": [{"name": "tls", "secret": {"secretName": cert_secret}}],
                    },
                },
            },
        }
    )
    resources.track("deployment", sim, namespace)

    def _ready() -> bool:
        deployment = get_json_or_none("deployment", sim, namespace) or {}
        status = deployment.get("status") or {}
        return (status.get("availableReplicas") or 0) >= 1

    wait_until(_ready, 240, f"usage simulator deployment {namespace}/{sim}")
    return {
        "endpoint": dns_name,
        "provider_path": "/v1/chat/completions",
        "credential": f"sk-usage-{suffix}",
        "provider_config": {"tls.caCertificates": SA_SERVICE_CA},
    }


@dataclass
class _Stream:
    """A streamed inference, read to its end: its JSON events and when each arrived."""

    status_code: int
    text: str
    events: list[tuple[float, dict]]

    def json(self) -> dict:
        """The body of an answer that is not a stream, for _is_transient_gateway_response."""
        return json.loads(self.text)


def _stream_external_chat(
    gateway_url: str,
    model_namespace: str,
    client_model_name: str,
    api_key: str,
    *,
    provider_path: str,
    content: str = "multi-tenant external model e2e",
) -> _Stream:
    """infer_external_chat for a streamed completion, without the retries: the
    events are read as they arrive, and a stream that has started cannot be
    replayed."""
    with requests.post(
        external_chat_url(gateway_url, model_namespace, client_model_name, provider_path=provider_path),
        headers={"Authorization": f"Bearer {api_key}"},
        json={
            "model": client_model_name,
            "messages": [{"role": "user", "content": content}],
            "stream": True,
        },
        timeout=45,
        verify=TLS_VERIFY,
        stream=True,
    ) as response:
        if response.status_code != 200:
            return _Stream(response.status_code, response.text, [])
        # One byte at a time: a larger read may wait for bytes of a later event.
        events = [
            (time.monotonic(), json.loads(line[len(b"data: ") :]))
            for line in response.iter_lines(chunk_size=1)
            if line.startswith(b"data: {")
        ]
        return _Stream(200, "", events)


def _exhaust_budget(
    case: dict, model: dict, api_key: str, provider_path: str, *, infer=infer_external_chat
) -> tuple[list, object]:
    """Infer through a tenant's gateway until a 429 follows at least one 200.

    Returns the 200 responses and the last response, which is not a 429 if
    the budget was never exhausted. A fresh budget always admits the first
    request (see test_tenant_rate_limit_isolation._exhaust_until_429), so a
    429 with nothing served means the limits are not live yet.

    A 404 is tried again like a transient gateway response: the route or the
    tenant's ExtProc is still loading the model, and nothing was served or
    streamed. One that outlasts the wait fails as itself, not as a budget
    that was never exhausted.
    """
    served = []
    last = None
    deadline = time.time() + 90
    while time.time() < deadline:
        last = infer(
            case["gateway_url"],
            model["namespace"],
            model["client_name"],
            api_key,
            provider_path=provider_path,
        )
        if last.status_code == 200:
            served.append(last)
        elif last.status_code == 429:
            if served:
                break
        elif last.status_code != 404 and not _is_transient_gateway_response(last):
            raise AssertionError(
                f"unexpected inference response through {case['gateway_name']} "
                f"({last.status_code}): {redact_sensitive(last.text)}"
            )
        time.sleep(1.0)
    if last is not None and last.status_code == 404:
        raise AssertionError(f"{case['gateway_name']} still answers 404 for {model['client_name']} after 90s")
    return served, last


def _require_decompressed_responses_counted() -> None:
    """Skip where the policy engine serves a response the gateway decompressed
    without counting it, and where its version cannot be told.

    Envoy ends such a response with trailers, and an older wasm filter only
    reports token usage when the body ends the stream: RHCL 1.4.3 does not
    count it, RHCL 1.5.0 does. Kuadrant 1.6 is the upstream of RHCL 1.5.

    The version is read from the operator's OLM Subscription, whichever
    namespace it was installed in (ClusterServiceVersions are copied into
    every namespace, so listing those cluster-wide is far heavier).
    """
    counts_since = {"rhcl-operator": (1, 5), "kuadrant-operator": (1, 6)}
    needs = "that needs RHCL 1.5 or Kuadrant 1.6"
    version_found = False
    for subscription in list_json("subscriptions.operators.coreos.com", all_namespaces=True):
        name = subscription.get("status", {}).get("installedCSV") or ""
        match = re.match(r"(rhcl-operator|kuadrant-operator)\.v(\d+)\.(\d+)", name)
        if not match:
            continue
        if (int(match[2]), int(match[3])) < counts_since[match[1]]:
            pytest.skip(f"{name} does not count a response the gateway decompressed: {needs}")
        version_found = True
    if not version_found:
        pytest.skip(
            "no rhcl-operator or kuadrant-operator Subscription reports an installed version, "
            f"so it is unknown whether a response the gateway decompressed is counted: {needs}"
        )


class TestTenantQuotaIsolation:
    """Quota consumption is tracked per tenant: exhausting tenant A's token
    budget leaves tenant B's untouched.

    Token budgets are accounted from ``usage.total_tokens`` in inference
    responses, so this class's model is served by a dedicated in-cluster
    simulator (see ``_usage_provider``) rather than the header-echo
    endpoint, whose responses carry no usage and could never exhaust a
    budget.
    """

    @pytest.fixture(scope="class")
    def quota_model(self, shared_env):
        env = shared_env
        name = f"e2e-shr-quota-{uuid.uuid4().hex[:6]}"
        client_name = f"{name}-client"
        usage = _usage_provider(env["resources"], env["user_ns"], client_name)
        model = provision_external_model_stack(
            env["resources"],
            name=name,
            namespace=env["user_ns"],
            gateway_refs=[
                gateway_ref(env["tenant_a"]["gateway_name"]),
                gateway_ref(env["tenant_b"]["gateway_name"]),
            ],
            model_name=client_name,
            tenant_refs=[
                env["tenant_a"]["tenant_label_name"],
                env["tenant_b"]["tenant_label_name"],
            ],
            endpoint=usage["endpoint"],
            provider_path=usage["provider_path"],
            credential=usage["credential"],
            provider_config=usage["provider_config"],
        )
        _wait_attachments_ready(env, model)
        _require_maas_route(model)
        access_a = _serve_in_tenant(
            env, env["tenant_a"], model, token_limit=LIMITED_TOKEN_LIMIT, window="1m"
        )
        access_b = _serve_in_tenant(
            env, env["tenant_b"], model, token_limit=UNLIMITED_TOKEN_LIMIT, window="1m"
        )
        return {"model": model, "access_a": access_a, "access_b": access_b, "usage": usage}

    def test_quota_exhaustion_isolated_per_tenant(self, shared_env, quota_model):
        env = shared_env
        model = quota_model["model"]
        provider_path = quota_model["usage"]["provider_path"]
        _require_client_name_alias(model, env["tenant_a"])

        # Drive tenant A past its budget: at least one 200 must precede the 429.
        served, limited = _exhaust_budget(
            env["tenant_a"], model, quota_model["access_a"]["api_key"], provider_path
        )
        assert limited is not None and limited.status_code == 429, (
            f"tenant A did not hit its token budget after {len(served)} successes: "
            f"{redact_sensitive(limited.text if limited is not None else 'no response')}"
        )
        assert served, "tenant A hit 429 before any successful inference (limits not live?)"

        # Tenant B's budget is independent and still serves — with usage,
        # which is what keeps its own budget accountable.
        response = infer_external_chat(
            env["tenant_b"]["gateway_url"],
            model["namespace"],
            model["client_name"],
            quota_model["access_b"]["api_key"],
            provider_path=provider_path,
        )
        assert_returns_usage(response)

        # And tenant A stays limited while tenant B keeps serving.
        still_limited = infer_external_chat(
            env["tenant_a"]["gateway_url"],
            model["namespace"],
            model["client_name"],
            quota_model["access_a"]["api_key"],
            provider_path=provider_path,
            retries=1,
        )
        assert still_limited.status_code == 429, (
            f"tenant A should remain rate limited, got {still_limited.status_code}: "
            f"{redact_sensitive(still_limited.text)}"
        )
        again_b = infer_external_chat(
            env["tenant_b"]["gateway_url"],
            model["namespace"],
            model["client_name"],
            quota_model["access_b"]["api_key"],
            provider_path=provider_path,
        )
        assert_returns_usage(again_b)


@pytest.mark.full_suite
class TestCompressedResponsesAreCounted:
    """Compression does not keep a response out of the token budget.

    The token counter reads ``usage.total_tokens`` from the response body and
    cannot read a compressed one, so a client sending ``Accept-Encoding: gzip``
    (what ``requests``, httpx and the OpenAI and Anthropic SDKs do by default)
    was never rate limited (RHAI-48855). The gateway now takes that header off
    the request, so the provider is not asked to compress, and decodes a
    response the provider gzipped anyway before the counter sees it.

    The simulator never compresses, so the model is served by
    ``gzip_usage_provider.py``, which gzips when it is asked to, or unasked
    for the prompts that say so, and says in its answer what it was asked for
    and what it sent. The tests spend the same one-minute budget, so each one
    after the first may first wait for it to reset.
    """

    @pytest.fixture(scope="class")
    def compressed_model(self, shared_env):
        env = shared_env
        case = env["tenant_a"]
        name = f"e2e-shr-gzip-{uuid.uuid4().hex[:6]}"
        client_name = f"{name}-client"
        usage = _usage_provider(env["resources"], env["user_ns"], client_name, compressing=True)
        model = provision_external_model_stack(
            env["resources"],
            name=name,
            namespace=env["user_ns"],
            gateway_refs=[gateway_ref(case["gateway_name"])],
            model_name=client_name,
            tenant_refs=[case["tenant_label_name"]],
            endpoint=usage["endpoint"],
            provider_path=usage["provider_path"],
            credential=usage["credential"],
            provider_config=usage["provider_config"],
        )
        wait_for_gateway_attachment_ready(model["name"], model["namespace"], case["gateway_name"])
        _require_maas_route(model)
        access = _serve_in_tenant(env, case, model, token_limit=LIMITED_TOKEN_LIMIT, window="1m")
        return {"model": model, "access": access, "usage": usage}

    @pytest.fixture(params=["provider-not-asked", "provider-gzips-anyway"])
    def provider_case(self, request) -> tuple[dict, str]:
        """One way the provider answers: the request arguments that make it, and
        what it then reports. It is never asked to compress, whatever the client
        accepts, and a response it gzips anyway is only counted by a recent
        policy engine."""
        if request.param == "provider-not-asked":
            return {}, "accept-encoding=none content-encoding=identity"
        _require_decompressed_responses_counted()
        return {"content": UNASKED_PROMPT}, GZIPPED_UNASKED

    def test_responses_exhaust_the_budget(self, shared_env, compressed_model, provider_case):
        case = shared_env["tenant_a"]
        model = compressed_model["model"]
        _require_client_name_alias(model, case)
        prompt, report = provider_case

        # requests asks for "gzip, deflate" unless told otherwise: the header
        # is left at the client's default on purpose.
        served, limited = _exhaust_budget(
            case,
            model,
            compressed_model["access"]["api_key"],
            compressed_model["usage"]["provider_path"],
            infer=partial(infer_external_chat, **prompt),
        )
        provider_said = {r.json()["choices"][0]["message"]["content"] for r in served}
        assert limited is not None and limited.status_code == 429, (
            f"{len(served)} responses of two tokens each never exhausted a {LIMITED_TOKEN_LIMIT}-token "
            f"budget: they are not counted. Provider reported: {sorted(provider_said)}"
        )
        assert served, "hit 429 before any successful inference (limits not live?)"
        # The 429 only proves the point if the provider answered as this case has it.
        assert provider_said == {report}, f"the provider must report {report!r}, it reported: {sorted(provider_said)}"
        # And the client still gets the compression it asked for.
        client_got = {r.headers.get("Content-Encoding") for r in served}
        assert client_got == {"gzip"}, f"client asked for gzip, got Content-Encoding: {client_got}"

    def test_highly_compressible_responses_are_counted(self, shared_env, compressed_model):
        """A completion that repeats itself inflates to more than 100 times its
        compressed size. Envoy's decompressor stops there by default and hands
        the token counter a truncated body, so the gateway raises that limit."""
        _require_decompressed_responses_counted()
        case = shared_env["tenant_a"]
        model = compressed_model["model"]
        _require_client_name_alias(model, case)

        served, limited = _exhaust_budget(
            case,
            model,
            compressed_model["access"]["api_key"],
            compressed_model["usage"]["provider_path"],
            infer=partial(infer_external_chat, content=LONG_PROMPT),
        )
        assert limited is not None and limited.status_code == 429, (
            f"{len(served)} repetitive responses of two tokens each never exhausted a {LIMITED_TOKEN_LIMIT}-token "
            "budget: a response that inflates past 100:1 is not counted"
        )
        assert served, "hit 429 before any successful inference (limits not live?)"
        for response in served:
            said, _, reply = response.json()["choices"][0]["message"]["content"].partition("\n")
            # The provider only sends this reply when gzip packs it past 100:1.
            assert said == GZIPPED_UNASKED, f"the provider must report {GZIPPED_UNASKED!r}, it reported: {said!r}"
            whole = reply == LONG_REPLY
            assert whole, f"{len(reply)} of {len(LONG_REPLY)} bytes of the completion arrived"

    def test_streams_are_counted_as_they_arrive(self, shared_env, compressed_model, provider_case):
        case = shared_env["tenant_a"]
        model = compressed_model["model"]
        _require_client_name_alias(model, case)
        prompt, report = provider_case

        streams, limited = _exhaust_budget(
            case,
            model,
            compressed_model["access"]["api_key"],
            compressed_model["usage"]["provider_path"],
            infer=partial(_stream_external_chat, **prompt),
        )
        assert limited is not None and limited.status_code == 429, (
            f"{len(streams)} streams of two tokens each never exhausted a {LIMITED_TOKEN_LIMIT}-token "
            "budget: they are not counted"
        )
        assert streams, "hit 429 before any stream was served (limits not live?)"
        for stream in streams:
            said = "".join(
                choice["delta"].get("content", "") for _, event in stream.events for choice in event["choices"]
            )
            assert said == report, f"the provider must report {report!r}, it reported: {said!r}"
            # The provider waits a second after its first event. A gateway that
            # held the stream back until all of it was decoded would deliver
            # the events together.
            spread = stream.events[-1][0] - stream.events[0][0]
            assert spread >= 0.5, f"events arrived {spread:.2f}s apart: the gateway buffered the stream"
