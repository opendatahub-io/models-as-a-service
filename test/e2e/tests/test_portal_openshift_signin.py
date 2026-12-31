"""Consumer portal OpenShift sign-in E2E tests — RHAI-137306.

When the default AITenant has no spec.oidc and the cluster runs the OpenShift
OAuth server, ai-gateway-controller serves the consumer portal with OpenShift
sign-in instead of removing it (RHAI-51287). This module removes spec.oidc from
the default AITenant, checks the portal switches to OpenShift sign-in, then
restores spec.oidc and checks it switches back to OIDC.

What is checked, without a browser:
  - the portal stack converges in OpenShift mode: ConsumerPortalProxyReady
    names the mode, AITenant status.consumerPortal publishes the URL and
    authMode, maas-api's /v1/tenants returns the same consumerPortal, and the
    OAuthClient carries the gateway callback;
  - /maas-portal without a session redirects to /oauth2/start, which hands the
    browser to the cluster OAuth server with the portal's OAuthClient;
  - an OpenShift OAuth (user) bearer token, minted for a temporary user so no
    identity provider is needed, reaches the portal backend (the CI
    placeholder's 503, or the real portal page), a service
    account token is kept out of the portal (sign-in redirect, or 401 on hosted
    control planes — the portal is for people), and an invalid
    token gets 401;
  - API-key access keeps working;
  - switching to OIDC while its client credentials are not ready turns
    OpenShift sign-in off instead of serving it until OIDC is ready (fail
    closed, reason OIDCClientNotReady; the gateway follows within seconds);
  - after switching from OpenShift back to OIDC the OAuthClient is gone,
    sign-in goes to the OIDC issuer again, and the OIDC credentials are kept.

On a cluster without the OpenShift OAuth server (external OIDC or None) the
only check is that the portal is removed (route gone, /maas-portal 404) with
ConsumerPortalProxyReady=False, reason ClusterAuthUnsupported.

Prerequisites: EXTERNAL_OIDC=true and MAAS_PORTAL=true. Marked serial: it
mutates the shared default AITenant, and the autouse fixture restores the
deployed spec.oidc on teardown.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import secrets
import time
from collections.abc import Iterator
from urllib.parse import parse_qs, urljoin, urlparse

import pytest
import requests
from conftest import TLS_VERIFY
from grid_oidc_helpers import required_grid_env
from multitenancy_helpers import (
    AITENANT_NAMESPACE,
    _oc_run,
    get_json_or_none,
    wait_for_json,
)
from test_helper import (
    MAAS_API_DEPLOYMENT_NAMESPACE,
    TIMEOUT,
    _create_api_key_with_id,
    _gateway_url,
    _get_cluster_token,
    _revoke_api_key,
)

pytestmark = [
    pytest.mark.nightly,
    # The OIDC lane (/group-test-oidc) runs only `nightly and grid_oidc`.
    pytest.mark.grid_oidc,
    pytest.mark.external,
    pytest.mark.full_suite,
    # Mutates the shared default AITenant (cluster-wide state every OIDC module
    # depends on); runs in the serial pass per the PR #1802 convention.
    pytest.mark.serial,
    pytest.mark.skipif(
        os.environ.get("EXTERNAL_OIDC", "").lower() != "true",
        reason="EXTERNAL_OIDC is not true",
    ),
    pytest.mark.skipif(
        os.environ.get("MAAS_PORTAL", os.environ.get("EXTERNAL_OIDC", "")).lower() != "true",
        reason="MAAS_PORTAL is not true (consumer portal enablement is off)",
    ),
    pytest.mark.xdist_group("portal_openshift_signin"),
    pytest.mark.smoke,
]

DEFAULT_AITENANT_NAME = os.environ.get("DEFAULT_AITENANT_NAME", "models-as-a-service")
PORTAL_PATH = "/maas-portal"
PORTAL_ROUTE_NAME = "maas-consumer-portal"
OAUTH2_START_PATH = "/oauth2/start"
PROXY_CONDITION = "ConsumerPortalProxyReady"
OAUTH_CLIENT_NAME = f"maas-consumer-portal-{DEFAULT_AITENANT_NAME}"
OIDC_CREDENTIALS_SECRET = "maas-consumer-portal-auth-proxy-creds"
OPENSHIFT_CREDENTIALS_SECRET = "maas-consumer-portal-auth-proxy-oauth-creds"
# A mode switch rolls the auth proxy; the condition only turns True once the
# new pod is scheduled, pulled and ready, which can be slow on busy CI clusters.
MODE_SWITCH_TIMEOUT = 600
# The session AuthPolicy reaches Authorino a few seconds after the proxy is
# ready (measured ~5-10s), so policy-level checks poll for the new behavior.
POLICY_PROPAGATION_TIMEOUT = 120
# A request that passed the portal auth policy reaches the maas-portal backend.
# In the CI lane that backend is a placeholder with nothing listening, so the
# answer is Envoy's 503 with an "upstream connect error" body; on a cluster with
# the real portal it is the portal page itself. Auth failures are 302/401/403
# and a missing route is 404, so either signature pins "passed authentication
# and was routed to the backend".
PLACEHOLDER_BACKEND = (503, "upstream connect error")
REAL_PORTAL_BACKEND = (200, "<title>MaaS Portal")


def _reached_backend(response: requests.Response) -> bool:
    return any(
        response.status_code == status and marker in response.text
        for status, marker in (PLACEHOLDER_BACKEND, REAL_PORTAL_BACKEND)
    )


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

def _patch_aitenant(patch: list) -> None:
    result = _oc_run(
        [
            "patch", "aitenant", DEFAULT_AITENANT_NAME,
            "-n", AITENANT_NAMESPACE,
            "--type", "json",
            "-p", json.dumps(patch),
        ],
        timeout=60,
    )
    assert result.returncode == 0, (
        f"Failed to patch AITenant {DEFAULT_AITENANT_NAME}: "
        f"{result.stderr.strip() or result.stdout.strip()}"
    )


def _get_aitenant() -> dict:
    aitenant = get_json_or_none("aitenant", DEFAULT_AITENANT_NAME, AITENANT_NAMESPACE)
    assert aitenant is not None, (
        f"Default AITenant {DEFAULT_AITENANT_NAME} not found in {AITENANT_NAMESPACE}"
    )
    return aitenant


def _proxy_condition(aitenant: dict) -> dict | None:
    for condition in (aitenant.get("status") or {}).get("conditions") or []:
        if condition.get("type") == PROXY_CONDITION:
            return condition
    return None


def _wait_for_portal_mode(mode: str) -> dict:
    """Wait until the portal serves in the given sign-in mode; return the AITenant."""

    def _predicate(aitenant: dict) -> bool:
        condition = _proxy_condition(aitenant) or {}
        portal = (aitenant.get("status") or {}).get("consumerPortal") or {}
        return (
            condition.get("status") == "True"
            and f"(sign-in: {mode})" in (condition.get("message") or "")
            and portal.get("authMode") == mode
        )

    return wait_for_json(
        "aitenant", DEFAULT_AITENANT_NAME, AITENANT_NAMESPACE,
        predicate=_predicate, timeout=MODE_SWITCH_TIMEOUT,
    )


def _cluster_auth_type() -> str | None:
    """authentications.config.openshift.io/cluster spec.type; None off OpenShift."""
    try:
        auth = get_json_or_none("authentications.config.openshift.io", "cluster", None)
    except RuntimeError as err:
        # No such resource type: not an OpenShift cluster. Any other failure
        # (connection, permission) is a real error, not "unsupported".
        if "doesn't have a resource type" in str(err):
            return None
        raise
    if auth is None:
        return None
    return (auth.get("spec") or {}).get("type") or ""


def _openshift_oauth_available() -> bool:
    return _cluster_auth_type() in ("", "IntegratedOAuth")


def _oauth_server_origin() -> str:
    """The OpenShift OAuth server's origin (host and, if set, port).

    The authoritative source is the OAuth metadata kube-auth-proxy itself
    discovers the provider with (oc get --raw /.well-known/oauth-authorization-
    server): it exists on every cluster that runs the OAuth server, including
    hosted control planes where the server runs in the management cluster and
    there is no oauth-openshift route. The route is kept as a fallback for
    clusters where the metadata is not readable.

    Fails when neither can be read: the openshift_oauth gate has already
    classified this cluster as running the OAuth server, and kube-auth-proxy
    discovers the provider the same way, so an unreadable endpoint is a real
    failure, not a skip.
    """
    result = _oc_run(["get", "--raw", "/.well-known/oauth-authorization-server"], timeout=60)
    if result.returncode == 0:
        try:
            endpoint = json.loads(result.stdout).get("authorization_endpoint", "")
        except json.JSONDecodeError:
            endpoint = ""
        if endpoint:
            return urlparse(endpoint).netloc
    errors = [
        "oauth-authorization-server metadata: "
        + (result.stderr.strip() or result.stdout.strip() or "no authorization_endpoint")
    ]
    result = _oc_run(
        ["get", "route", "oauth-openshift", "-n", "openshift-authentication",
         "-o", "jsonpath={.spec.host}"],
        timeout=60,
    )
    if result.returncode == 0 and result.stdout.strip():
        return result.stdout.strip()
    errors.append(
        "oauth-openshift route: " + (result.stderr.strip() or result.stdout.strip() or "empty")
    )
    pytest.fail("Cannot find the OpenShift OAuth server endpoint: " + "; ".join(errors), pytrace=False)


def _kubernetes_token() -> str:
    """A short-lived service account token: it is a valid Kubernetes token
    (minted for the cluster's own API audiences) but not an OpenShift OAuth
    token, so the portal must keep it out either way."""
    result = _oc_run(
        ["create", "token", "default", "-n", MAAS_API_DEPLOYMENT_NAMESPACE, "--duration=10m"],
        timeout=60,
    )
    assert result.returncode == 0 and result.stdout.strip(), (
        f"Cannot create a service account token: {result.stderr.strip()}"
    )
    return result.stdout.strip()


def _get_portal(headers: dict | None = None) -> requests.Response:
    return requests.get(
        f"{_gateway_url()}{PORTAL_PATH}/",
        headers=headers or {},
        allow_redirects=False,
        timeout=30,
        verify=TLS_VERIFY,
    )


def _wait_for_portal(headers: dict, accept) -> requests.Response:
    """Poll the portal until accept(response) holds; return the last response.

    Waits on the response itself rather than a fixed delay: the new session
    AuthPolicy takes effect in Authorino shortly after the proxy is ready.
    """
    deadline = time.monotonic() + POLICY_PROPAGATION_TIMEOUT
    response = _get_portal(headers)
    while not accept(response) and time.monotonic() < deadline:
        time.sleep(2)
        response = _get_portal(headers)
    return response


def _oc_create_json(obj: dict) -> None:
    result = _oc_run(["create", "-f", "-", "-o", "name"], input_text=json.dumps(obj), timeout=60)
    assert result.returncode == 0, (
        f"oc create {obj['kind']} failed: {result.stderr.strip() or result.stdout.strip()}"
    )


@pytest.fixture(scope="module")
def openshift_user_token(openshift_oauth: bool) -> Iterator[str]:
    """A real OpenShift OAuth access token for a temporary user.

    CI lanes have OAuth users only when the cluster has an htpasswd identity
    provider, so instead of depending on one this mints the token the way the
    OAuth server stores it: an OAuthAccessToken named sha256~<sha256 of the
    token> for a temporary User, with the user:full scope. A TokenReview then
    reports the OAuth scopes the portal policy requires. Both are deleted on
    teardown; the token also expires on its own.
    """
    if not openshift_oauth:
        pytest.skip("the cluster has no OpenShift OAuth server")
    oauth_server_origin = _oauth_server_origin()
    username = f"e2e-portal-user-{secrets.token_hex(4)}"
    raw = base64.urlsafe_b64encode(secrets.token_bytes(32)).decode().rstrip("=")
    token_name = "sha256~" + base64.urlsafe_b64encode(hashlib.sha256(raw.encode()).digest()).decode().rstrip("=")
    try:
        _oc_create_json({"apiVersion": "user.openshift.io/v1", "kind": "User", "metadata": {"name": username}})
        user = get_json_or_none("users.user.openshift.io", username, None)
        assert user is not None, f"User {username} was not created"
        _oc_create_json({
            "apiVersion": "oauth.openshift.io/v1",
            "kind": "OAuthAccessToken",
            "metadata": {"name": token_name},
            "clientName": "openshift-challenging-client",
            "userName": username,
            "userUID": user["metadata"]["uid"],
            "scopes": ["user:full"],
            "expiresIn": 1800,
            "redirectURI": f"https://{oauth_server_origin}/oauth/token/implicit",
        })
        yield f"sha256~{raw}"
    finally:
        failures = []
        for kind, name in (("oauthaccesstoken", token_name), ("user", username)):
            try:
                result = _oc_run(["delete", kind, name, "--ignore-not-found"], timeout=60)
                if result.returncode != 0:
                    failures.append(f"{kind} {name}: {result.stderr.strip() or result.stdout.strip()}")
            except Exception as err:  # noqa: BLE001 - keep deleting, report below
                failures.append(f"{kind} {name}: {err}")
        assert not failures, f"Could not clean up the temporary OAuth user: {failures}"


def _tenants_consumer_portal(maas_api_base_url: str) -> dict | None:
    """consumerPortal of the tenant returned by maas-api's /v1/tenants."""
    response = requests.get(
        f"{maas_api_base_url}/v1/tenants",
        headers={"Authorization": f"Bearer {_get_cluster_token()}"},
        timeout=TIMEOUT,
        verify=TLS_VERIFY,
    )
    assert response.status_code == 200, f"/v1/tenants returned {response.status_code} {response.text[:200]}"
    tenants = response.json().get("tenants") or []
    tenant = next((t for t in tenants if t.get("name") == DEFAULT_AITENANT_NAME), None)
    assert tenant is not None, (
        f"/v1/tenants did not return {DEFAULT_AITENANT_NAME}: {[t.get('name') for t in tenants]}"
    )
    return tenant.get("consumerPortal")


def _wait_for_tenants_consumer_portal(maas_api_base_url: str, expected: dict | None) -> dict | None:
    """Poll /v1/tenants until its consumerPortal equals expected (None = absent).

    maas-api reads the AITenant per request, but ai-gateway-controller writes
    status.consumerPortal asynchronously after a mode switch.
    """
    deadline = time.monotonic() + POLICY_PROPAGATION_TIMEOUT
    portal = _tenants_consumer_portal(maas_api_base_url)
    while portal != expected and time.monotonic() < deadline:
        time.sleep(2)
        portal = _tenants_consumer_portal(maas_api_base_url)
    return portal


def _expected_gateway_host() -> str:
    """The public gateway host the portal URL must use (port-forward aware)."""
    return os.environ.get("GATEWAY_ROUTE_HOST") or urlparse(_gateway_url()).hostname


def _assert_redirects_to_sign_in(response: requests.Response) -> None:
    """A 302 to /oauth2/start on the gateway itself (relative or absolute)."""
    assert response.status_code == 302, f"Expected 302 to sign-in, got {response.status_code}"
    location = urlparse(urljoin(f"https://{_expected_gateway_host()}{PORTAL_PATH}/", response.headers.get("Location", "")))
    assert location.hostname == _expected_gateway_host() and location.path == OAUTH2_START_PATH, (
        f"Expected a redirect to {OAUTH2_START_PATH} on the gateway, got {location.geturl()!r}"
    )


def _sign_in_location() -> str:
    response = requests.get(
        f"{_gateway_url()}{OAUTH2_START_PATH}",
        allow_redirects=False,
        timeout=30,
        verify=TLS_VERIFY,
    )
    assert response.status_code == 302, (
        f"/oauth2/start must redirect to the identity provider, got {response.status_code}"
    )
    return response.headers.get("Location", "")


@pytest.fixture(scope="module")
def openshift_oauth() -> bool:
    return _openshift_oauth_available()


@pytest.fixture(scope="module")
def oidc_secret_before() -> dict:
    """The OIDC credentials Secret as deployed, read before any mode switch."""
    secret = get_json_or_none("secret", OIDC_CREDENTIALS_SECRET, MAAS_API_DEPLOYMENT_NAMESPACE)
    assert secret is not None, (
        f"{OIDC_CREDENTIALS_SECRET} must exist in {MAAS_API_DEPLOYMENT_NAMESPACE} "
        "(created by deploy-maas-portal.sh)"
    )
    return secret


@pytest.fixture(scope="module", autouse=True)
def deployed_oidc(oidc_secret_before: dict) -> dict:
    """Remove spec.oidc from the default AITenant for the module, then restore it.

    Yields the deployed spec.oidc. The restore always runs, even if the
    removal fails part-way (a JSON patch "add" sets the member whether or not
    it is there), and waits for the portal to be back in OIDC mode, so later
    modules see the deployed state.
    """
    oidc = (_get_aitenant().get("spec") or {}).get("oidc")
    assert oidc is not None, "The default AITenant must have spec.oidc set when EXTERNAL_OIDC=true"
    _wait_for_portal_mode("OIDC")
    try:
        _patch_aitenant([{"op": "remove", "path": "/spec/oidc"}])
        yield oidc
    finally:
        _patch_aitenant([{"op": "add", "path": "/spec/oidc", "value": oidc}])
        _wait_for_portal_mode("OIDC")


# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

class TestPortalOpenShiftSignIn:
    """The default AITenant has no spec.oidc for every test in this class."""

    @pytest.fixture(autouse=True)
    def _require_openshift_oauth(self, openshift_oauth: bool):
        if not openshift_oauth:
            pytest.skip(f"cluster authentication type is {_cluster_auth_type()!r}, not OpenShift OAuth")

    def test_portal_converges_in_openshift_mode(self, maas_api_base_url: str):
        """Condition, published status, /v1/tenants and OAuthClient all reflect OpenShift sign-in."""
        aitenant = _wait_for_portal_mode("OpenShift")
        portal = aitenant["status"]["consumerPortal"]
        assert _wait_for_tenants_consumer_portal(maas_api_base_url, portal) == portal, (
            "maas-api /v1/tenants must return the AITenant's status.consumerPortal"
        )
        host = _expected_gateway_host()
        assert portal["url"] == f"https://{host}{PORTAL_PATH}/", (
            f"status.consumerPortal.url must point at the gateway host {host}, got {portal}"
        )

        oauth_client = get_json_or_none("oauthclients.oauth.openshift.io", OAUTH_CLIENT_NAME, None)
        assert oauth_client is not None, f"OAuthClient {OAUTH_CLIENT_NAME} was not created"
        assert oauth_client.get("redirectURIs") == [f"https://{host}/oauth2/callback"], (
            f"OAuthClient redirectURIs = {oauth_client.get('redirectURIs')}"
        )
        secret = get_json_or_none("secret", OPENSHIFT_CREDENTIALS_SECRET, MAAS_API_DEPLOYMENT_NAMESPACE)
        assert secret is not None, f"{OPENSHIFT_CREDENTIALS_SECRET} was not created"

    def test_portal_redirects_to_openshift_sign_in(self):
        """No session → /oauth2/start → the cluster OAuth server with the portal's client."""
        _wait_for_portal_mode("OpenShift")
        _assert_redirects_to_sign_in(_get_portal())

        oauth_server = urlparse(f"https://{_oauth_server_origin()}/")
        location = urlparse(_sign_in_location())
        assert location.scheme == "https" and location.hostname == oauth_server.hostname and (
            (location.port or 443) == (oauth_server.port or 443)
        ), (
            f"Sign-in must go to the OpenShift OAuth server, got {location.geturl()!r}"
        )
        assert location.path == "/oauth/authorize"
        assert parse_qs(location.query).get("client_id") == [OAUTH_CLIENT_NAME], (
            f"Expected client_id={OAUTH_CLIENT_NAME}, got {location.geturl()!r}"
        )
        assert parse_qs(location.query, keep_blank_values=True).get("redirect_uri") == [
            f"https://{_expected_gateway_host()}/oauth2/callback"
        ], (
            f"The authorization request must carry the portal's registered callback, "
            f"got {location.geturl()!r}"
        )

    def test_openshift_user_token_reaches_the_portal(self, openshift_user_token: str):
        """An OpenShift OAuth access token (a person) passes the portal auth
        policy and is routed to the backend."""
        _wait_for_portal_mode("OpenShift")
        response = _wait_for_portal({"Authorization": f"Bearer {openshift_user_token}"}, _reached_backend)
        assert _reached_backend(response), (
            f"An OpenShift user token must reach the portal backend, got {response.status_code} "
            f"{response.text[:120]!r}"
        )

    def test_service_account_token_is_sent_to_sign_in(self):
        """A service account token must not get into the portal.

        The rejection takes one of two fail-closed forms. When the TokenReview
        accepts the token (its audience matches the cluster's API audiences),
        the OAuth-scopes rule sends it to the sign-in redirect (302). On hosted
        control planes (ROSA HCP / HyperShift) the API audience is the external
        API URL, so a TokenReview pinned to a self-managed cluster's audience
        fails at authentication and the token gets 401 instead (CI run
        maas-group-test-oidc-tj24z) — ai-gateway-controller fixes that by
        discovering the audience from the cluster's service account issuer.
        Either way, reaching the portal backend would be the bug.
        """
        _wait_for_portal_mode("OpenShift")
        response = _wait_for_portal(
            {"Authorization": f"Bearer {_kubernetes_token()}"},
            lambda r: r.status_code in (302, 401),
        )
        assert response.status_code in (302, 401), (
            f"A service account token must not get into the portal, got {response.status_code}"
        )
        assert not _reached_backend(response), (
            "a service account token must never reach the portal backend"
        )
        if response.status_code == 302:
            # The TokenReview passed and the people-only rule redirected.
            _assert_redirects_to_sign_in(response)

    def test_invalid_token_is_rejected(self):
        """The OpenShift policy fails closed on a token the TokenReview rejects.

        A garbage token gets 401 in OIDC mode too, so this guards fail-closed
        behavior, not the mode switch (the service account test proves that).
        """
        _wait_for_portal_mode("OpenShift")
        invalid = _get_portal({"Authorization": "Bearer sha256~not-a-real-token"})
        assert invalid.status_code == 401, f"Expected 401 for an invalid token, got {invalid.status_code}"

    def test_api_keys_keep_working(self, maas_api_base_url: str):
        _wait_for_portal_mode("OpenShift")
        token = _get_cluster_token()
        api_key, key_id = _create_api_key_with_id(token, name=f"e2e-portal-openshift-{os.getpid()}")
        try:
            response = requests.get(
                f"{maas_api_base_url}/v1/models",
                headers={"Authorization": f"Bearer {api_key}"},
                timeout=TIMEOUT,
                verify=TLS_VERIFY,
            )
            assert response.status_code == 200, (
                f"API-key access must keep working in OpenShift sign-in mode, got {response.status_code}"
            )
        finally:
            if key_id:
                _revoke_api_key(token, key_id)

    def test_pending_oidc_turns_openshift_sign_in_off(self, deployed_oidc: dict, maas_api_base_url: str):
        """Selecting OIDC whose client credentials are not ready must stop the
        OpenShift sign-in (fail closed), not leave it serving until OIDC is
        ready. The controller-side state changes in one reconcile; the gateway
        stops serving the portal once the route removal propagates (seconds),
        which the 404 poll allows for."""
        _wait_for_portal_mode("OpenShift")
        pending = dict(deployed_oidc)
        pending["clientSecretRef"] = {"name": f"e2e-missing-portal-client-{os.getpid()}", "key": "client-secret"}
        _patch_aitenant([{"op": "add", "path": "/spec/oidc", "value": pending}])

        def _not_ready(aitenant: dict) -> bool:
            condition = _proxy_condition(aitenant) or {}
            return condition.get("status") == "False" and condition.get("reason") == "OIDCClientNotReady"

        wait_for_json(
            "aitenant", DEFAULT_AITENANT_NAME, AITENANT_NAMESPACE,
            predicate=_not_ready, timeout=MODE_SWITCH_TIMEOUT,
        )
        assert get_json_or_none("oauthclients.oauth.openshift.io", OAUTH_CLIENT_NAME, None) is None, (
            "The OpenShift OAuthClient must be removed while OIDC is pending"
        )
        assert "consumerPortal" not in (_get_aitenant().get("status") or {}), (
            "status.consumerPortal must not advertise a portal while OIDC is pending"
        )
        assert _wait_for_tenants_consumer_portal(maas_api_base_url, None) is None, (
            "maas-api /v1/tenants must omit consumerPortal while the portal is not served"
        )
        # The portal routes are gone: no sign-in redirect, no backend.
        response = _wait_for_portal({}, lambda r: r.status_code == 404)
        assert response.status_code == 404, (
            f"The portal must not be served while OIDC is pending, got {response.status_code}"
        )

    def test_restoring_oidc_switches_the_portal_back(
        self, deployed_oidc: dict, oidc_secret_before: dict, maas_api_base_url: str,
    ):
        """Restoring spec.oidc returns the portal to OIDC and removes the OpenShift client."""
        # Start from OpenShift mode whatever the previous test left (the
        # pending-OIDC test leaves the portal unserved and the OAuthClient
        # already removed), so the OAuthClient removal below is really tested.
        if "oidc" in (_get_aitenant().get("spec") or {}):
            _patch_aitenant([{"op": "remove", "path": "/spec/oidc"}])
        _wait_for_portal_mode("OpenShift")
        assert get_json_or_none("oauthclients.oauth.openshift.io", OAUTH_CLIENT_NAME, None) is not None, (
            f"OAuthClient {OAUTH_CLIENT_NAME} must exist in OpenShift mode"
        )
        _patch_aitenant([{"op": "add", "path": "/spec/oidc", "value": deployed_oidc}])
        aitenant = _wait_for_portal_mode("OIDC")
        portal = aitenant["status"]["consumerPortal"]
        assert _wait_for_tenants_consumer_portal(maas_api_base_url, portal) == portal, (
            "maas-api /v1/tenants must follow the switch back to OIDC"
        )

        assert get_json_or_none("oauthclients.oauth.openshift.io", OAUTH_CLIENT_NAME, None) is None, (
            f"OAuthClient {OAUTH_CLIENT_NAME} must be removed after switching back to OIDC"
        )
        assert get_json_or_none("secret", OPENSHIFT_CREDENTIALS_SECRET, MAAS_API_DEPLOYMENT_NAMESPACE) is None
        issuer = urlparse(required_grid_env("OIDC_ISSUER_URL").rstrip("/"))
        location = urlparse(_sign_in_location())
        assert (location.scheme, location.netloc, location.path) == (
            issuer.scheme, issuer.netloc, f"{issuer.path}/protocol/openid-connect/auth",
        ), f"Sign-in must go back to the OIDC issuer's authorization endpoint, got {location.geturl()!r}"
        oidc_secret_after = get_json_or_none("secret", OIDC_CREDENTIALS_SECRET, MAAS_API_DEPLOYMENT_NAMESPACE)
        assert oidc_secret_after is not None, f"{OIDC_CREDENTIALS_SECRET} is missing after switching back to OIDC"
        before, after = oidc_secret_before.get("data") or {}, oidc_secret_after.get("data") or {}
        if deployed_oidc.get("clientSecretRef"):
            # Built by the controller from spec.oidc.clientSecretRef: removed with
            # the proxy and rebuilt, so only the cookie secret is new.
            changed = [key for key in ("OAUTH2_PROXY_CLIENT_ID", "OAUTH2_PROXY_CLIENT_SECRET")
                       if after.get(key) != before.get(key)]
        else:
            # An administrator's Secret (deploy-maas-portal.sh): never touched.
            changed = sorted(key for key in before.keys() | after.keys() if after.get(key) != before.get(key))
        if changed:
            # pytest.fail with pytrace=False: an assert would print the secret values.
            pytest.fail(f"Switching sign-in modes changed the OIDC credentials Secret keys {changed}", pytrace=False)


class TestPortalWithoutAnySignInMode:
    """Clusters without the OpenShift OAuth server: no portal, and a reason."""

    def test_portal_removed_with_reason(self, openshift_oauth: bool):
        if openshift_oauth:
            pytest.skip("the cluster runs the OpenShift OAuth server")

        def _predicate(aitenant: dict) -> bool:
            condition = _proxy_condition(aitenant) or {}
            return condition.get("status") == "False" and condition.get("reason") == "ClusterAuthUnsupported"

        wait_for_json(
            "aitenant", DEFAULT_AITENANT_NAME, AITENANT_NAMESPACE,
            predicate=_predicate, timeout=MODE_SWITCH_TIMEOUT,
        )
        assert "consumerPortal" not in (_get_aitenant().get("status") or {})
        assert get_json_or_none("httproute", PORTAL_ROUTE_NAME, MAAS_API_DEPLOYMENT_NAMESPACE) is None, (
            f"HTTPRoute {PORTAL_ROUTE_NAME} must be removed when no sign-in mode is available"
        )
        response = _wait_for_portal({}, lambda r: r.status_code == 404)
        assert response.status_code == 404, (
            f"The portal must not be served without a sign-in mode, got {response.status_code}"
        )
