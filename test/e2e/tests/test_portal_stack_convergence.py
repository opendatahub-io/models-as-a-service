"""Consumer portal stack convergence E2E tests — RHAI-31081.

Asserts the portal stack ai-gateway-controller deploys when the portal
enablement is on actually converged: the HTTPRoutes are Accepted with all
references resolved, and the auth proxy Deployment is available. These
assertions sit one level below test_consumer_portal_coexistence (which
exercises the sign-in flow) and would have caught both real wiring failures
observed on a dev cluster: an auth proxy deployed with empty client
configuration, and portal routes rejected by the Gateway.

The portal-to-backend (BFF) data path is deliberately not tested here: the
lane's maas-portal backend is a placeholder that serves nothing, so there is
no real UI/BFF to exchange data with. That coverage belongs with the UI
team's lane once a real portal UI is deployable.

Prerequisites: EXTERNAL_OIDC=true and MAAS_PORTAL=true (the default when
EXTERNAL_OIDC=true; see test/e2e/scripts/deploy-maas-portal.sh).
"""

from __future__ import annotations

import json
import os
import time

import pytest

from multitenancy_helpers import (
    DEFAULT_AITENANT_NAME,
    _oc_run,
    get_json_or_none,
    wait_for_deployment_available,
    wait_for_json,
)
from test_helper import MAAS_API_DEPLOYMENT_NAMESPACE

pytestmark = [
    pytest.mark.nightly,
    pytest.mark.external,
    pytest.mark.full_suite,
    pytest.mark.skipif(
        os.environ.get("EXTERNAL_OIDC", "").lower() != "true",
        reason="EXTERNAL_OIDC is not true",
    ),
    pytest.mark.skipif(
        os.environ.get("MAAS_PORTAL", os.environ.get("EXTERNAL_OIDC", "")).lower() != "true",
        reason="MAAS_PORTAL is not true (consumer portal enablement is off)",
    ),
    pytest.mark.xdist_group("oidc_portal_stack"),
]

PORTAL_ROUTE_NAME = "maas-consumer-portal"
OAUTH2_ROUTE_NAME = "maas-consumer-portal-oauth2"
AUTH_PROXY_DEPLOYMENT_LABEL = "app.kubernetes.io/name=maas-consumer-portal-auth-proxy"


def _route_parent_ready(route: dict) -> bool:
    """True when some parentRef has both Accepted and ResolvedRefs True.

    Both conditions are evaluated on the *same* parent: with multiple
    parentRefs, an Accepted from one parent must not combine with a
    ResolvedRefs from another into a false-positive readiness result.
    Conditions from an older route generation are stale and do not count:
    both must carry an observedGeneration matching metadata.generation, as
    Gateway API requires on route conditions (GEP-1364).
    """
    generation = (route.get("metadata") or {}).get("generation")
    for parent in (route.get("status") or {}).get("parents") or []:
        conditions = {
            condition.get("type"): condition for condition in parent.get("conditions") or []
        }
        ready = True
        for condition_type in ("Accepted", "ResolvedRefs"):
            condition = conditions.get(condition_type)
            if condition is None or condition.get("status") != "True":
                ready = False
                break
            observed = condition.get("observedGeneration")
            # Gateway API requires observedGeneration on route conditions
            # (GEP-1364); a missing or stale value cannot establish
            # freshness, so it does not count as ready.
            if observed is None or observed != generation:
                ready = False
                break
        if ready:
            return True
    return False


def _wait_for_route_accepted(name: str) -> dict:
    """Wait until the route is Accepted with all backend references resolved."""
    return wait_for_json(
        "httproute",
        name,
        MAAS_API_DEPLOYMENT_NAMESPACE,
        predicate=_route_parent_ready,
        timeout=300,
    )


def _list_deployments_by_label(namespace: str) -> list[dict]:
    result = _oc_run(
        ["get", "deployments", "-n", namespace, "-l", AUTH_PROXY_DEPLOYMENT_LABEL, "-o", "json"],
        timeout=60,
    )
    assert result.returncode == 0, (
        f"Failed to list auth proxy deployments in {namespace}: "
        f"{result.stderr.strip() or result.stdout.strip()}"
    )
    return json.loads(result.stdout).get("items") or []


def _wait_for_auth_proxy_deployments(namespaces: list[str], *, timeout: int = 300) -> list[tuple[str, dict]]:
    """Poll the backend namespaces until the labelled auth proxy Deployment
    appears (with the same deadline as the availability wait), so the test
    tolerates the controller not having reconciled the Deployment yet when
    the module runs alone.
    """
    deadline = time.time() + timeout
    while True:
        proxies = [
            (namespace, deployment)
            for namespace in namespaces
            for deployment in _list_deployments_by_label(namespace)
        ]
        if proxies or time.time() >= deadline:
            return proxies
        time.sleep(5)


class TestPortalStackConvergence:
    def test_portal_routes_accepted(self):
        """Both portal HTTPRoutes attach to the gateway with resolved backends."""
        for name in (PORTAL_ROUTE_NAME, OAUTH2_ROUTE_NAME):
            route = _wait_for_route_accepted(name)
            assert route is not None, f"HTTPRoute {name} did not become Accepted"

    def test_portal_route_sets_tenant_headers(self, gateway_host):
        """The portal route sets x-maas-tenant and x-maas-api-url for the BFF.

        The BFF reads x-maas-tenant to know which tenant it serves and
        x-maas-api-url for that tenant's maas-api endpoint. Only the
        /maas-portal PathPrefix rule carries them — the bare-path redirect
        rule and the oauth2 route must not.
        """
        route = _wait_for_route_accepted(PORTAL_ROUTE_NAME)
        assert route is not None, f"HTTPRoute {PORTAL_ROUTE_NAME} not found"

        def header_sets(rule: dict) -> dict:
            values = {}
            for rule_filter in rule.get("filters") or []:
                if rule_filter.get("type") == "RequestHeaderModifier":
                    for entry in (rule_filter.get("requestHeaderModifier") or {}).get("set") or []:
                        values[entry.get("name")] = entry.get("value")
            return values

        want = {
            "x-maas-tenant": DEFAULT_AITENANT_NAME,
            "x-maas-api-url": f"https://{gateway_host}/maas-api",
        }
        saw_portal_rule = False
        for rule in route.get("spec", {}).get("rules", []):
            match = (rule.get("matches") or [{}])[0].get("path") or {}
            if match.get("type") == "PathPrefix" and match.get("value") == "/maas-portal":
                saw_portal_rule = True
                sets = header_sets(rule)
                for name, value in want.items():
                    assert sets.get(name) == value, (
                        f"Portal rule does not set {name} to {value}: {rule}"
                    )
            else:
                for name in want:
                    assert name not in header_sets(rule), (
                        f"Non-portal rule must not set {name}: {rule}"
                    )
        assert saw_portal_rule, (
            f"HTTPRoute {PORTAL_ROUTE_NAME} has no /maas-portal PathPrefix rule: {route['spec']}"
        )

        # The oauth2 route must not carry the headers either.
        oauth2 = _wait_for_route_accepted(OAUTH2_ROUTE_NAME)
        assert oauth2 is not None, f"HTTPRoute {OAUTH2_ROUTE_NAME} not found"
        for rule in oauth2.get("spec", {}).get("rules", []):
            sets = header_sets(rule)
            for name in want:
                assert name not in sets, (
                    f"oauth2 rule must not set {name}: {rule}"
                )

    def test_auth_proxy_deployment_available(self):
        """The auth proxy Deployment the routes point at is running.

        The proxy namespace is discovered from the oauth2 route's backendRefs
        (the per-tenant infra namespace, only known at runtime) instead of
        being hardcoded.
        """
        # Wait for the route (creation + readiness) instead of a one-shot
        # lookup, so an isolated run tolerates the controller not having
        # created it yet; an already-ready route proceeds immediately.
        route = _wait_for_route_accepted(OAUTH2_ROUTE_NAME)
        assert route is not None, f"HTTPRoute {OAUTH2_ROUTE_NAME} not found"

        namespaces = []
        for rule in route.get("spec", {}).get("rules", []):
            for backend in rule.get("backendRefs", []):
                if backend.get("kind") in (None, "Service"):
                    namespace = backend.get("namespace") or MAAS_API_DEPLOYMENT_NAMESPACE
                    if namespace not in namespaces:
                        namespaces.append(namespace)
        assert namespaces, f"No service backendRefs on {OAUTH2_ROUTE_NAME}: {route['spec']}"

        proxies = _wait_for_auth_proxy_deployments(namespaces)
        assert proxies, (
            f"No Deployment labelled {AUTH_PROXY_DEPLOYMENT_LABEL!r} found in {namespaces} "
            f"within 300s"
        )
        assert len(proxies) == 1, (
            "Expected exactly one auth proxy Deployment, got "
            f"{[(ns, d['metadata']['name']) for ns, d in proxies]}"
        )

        namespace, deployment = proxies[0]

        # The route's backend Services must actually select the auth proxy
        # pods: a same-labelled Deployment elsewhere in the namespace must
        # not satisfy the test through an unrelated Service.
        pod_labels = (
            (deployment.get("spec") or {}).get("template", {}).get("metadata", {}) or {}
        ).get("labels") or {}
        for rule in route.get("spec", {}).get("rules", []):
            for backend in rule.get("backendRefs", []):
                if backend.get("kind") not in (None, "Service"):
                    continue
                service_namespace = backend.get("namespace") or MAAS_API_DEPLOYMENT_NAMESPACE
                service = get_json_or_none("service", backend.get("name"), service_namespace)
                assert service is not None, (
                    f"Backend Service {service_namespace}/{backend.get('name')} not found"
                )
                selector = (service.get("spec") or {}).get("selector") or {}
                assert selector, f"Service {service_namespace}/{backend.get('name')} has no selector"
                unmatched = {k: v for k, v in selector.items() if pod_labels.get(k) != v}
                assert not unmatched, (
                    f"Service {service_namespace}/{backend.get('name')} selector {selector} "
                    f"does not match the auth proxy pod labels {pod_labels} "
                    f"(unmatched: {unmatched})"
                )
        wait_for_deployment_available(
            deployment["metadata"]["name"],
            namespace=namespace,
            timeout=300,
        )
