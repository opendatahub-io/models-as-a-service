"""
External OIDC E2E Tests — Keycloak Integration
================================================

Tests external OIDC provider (Keycloak) integration with the MaaS platform.
Validates the OIDC token → API key mint → model access flow using Keycloak
test realms (tenant-a and tenant-b).

Prerequisites:
  - Keycloak deployed with test realms (see docs/samples/install/keycloak/test-realms/)
  - MaaS deployed with --external-oidc pointing at Keycloak issuer
  - EXTERNAL_OIDC=true and OIDC_* env vars set (auto-derived by prow_run_smoke_test.sh)

Environment Variables:
  EXTERNAL_OIDC          Enable these tests (default: skip)
  OIDC_ISSUER_URL        Keycloak realm issuer URL (e.g. https://keycloak.example.com/realms/tenant-a)
  OIDC_TOKEN_URL         Token endpoint for password grant
  OIDC_CLIENT_ID         Public client ID (default: test-client)
  OIDC_USERNAME          Default test user (default: alice_lead)
  OIDC_PASSWORD          Default test user password (default: letmein)

Test Realms:
  tenant-a:
    - alice_lead  (groups: Engineering, Project-Alpha)
    - bob_sre     (groups: Site-Reliability)
    - evil_user   (groups: unsafe;group — semicolon triggers oidc-groups-safe rejection)
    - dave_noaccess (groups: none — still sees models granted to system:authenticated)
    - client: test-client (public, direct access grants, groups mapper)
    - client: wrong-client (public, direct access grants, no groups mapper —
      used only to obtain tokens with azp=wrong-client for client-binding tests)

  tenant-b:
    - charlie_sec_lead  (groups: Product-Security, Project-Omega)
    - grace_dev         (groups: Project-Omega)
    - client: test-client (public, direct access grants)
"""

from __future__ import annotations

import base64
import json
import os
import subprocess
import time
import uuid
import logging
from urllib.parse import urlparse

import pytest
import requests

from conftest import TLS_VERIFY
from multitenancy_helpers import deployment_log_snapshot, oidc_username_claim
from test_helper import (
    MODEL_CANONICAL_ID,
    MODEL_NAME as SERVED_MODEL_NAME,
    MODEL_NAMESPACE,
    MODEL_REF,
    assert_inference_response,
)

log = logging.getLogger(__name__)


pytestmark = [
    pytest.mark.nightly,
    pytest.mark.skipif(
        os.environ.get("EXTERNAL_OIDC", "").lower() != "true",
        reason="EXTERNAL_OIDC is not true",
    ),
    pytest.mark.xdist_group("external"),
    pytest.mark.smoke,
]

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

def _required_env(name: str) -> str:
    value = os.environ.get(name, "")
    assert value, f"{name} must be set when EXTERNAL_OIDC=true"
    return value


def _oidc_token_url() -> str:
    return _required_env("OIDC_TOKEN_URL")


def _oidc_client_id() -> str:
    return _required_env("OIDC_CLIENT_ID")


def _request_oidc_token(
    username: str | None = None,
    password: str | None = None,
    token_url: str | None = None,
    client_id: str | None = None,
) -> str:
    """Request an OIDC access token via the Resource Owner Password Grant.

    Args:
        username: Override OIDC_USERNAME env var
        password: Override OIDC_PASSWORD env var
        token_url: Override OIDC_TOKEN_URL env var
        client_id: Override OIDC_CLIENT_ID env var

    Returns:
        The raw access_token string.
    """
    url = token_url or _oidc_token_url()
    cid = client_id or _oidc_client_id()
    user = username or _required_env("OIDC_USERNAME")
    pwd = password or _required_env("OIDC_PASSWORD")

    response = requests.post(
        url,
        data={
            "grant_type": "password",
            "client_id": cid,
            "username": user,
            "password": pwd,
        },
        timeout=30,
        verify=TLS_VERIFY,
    )
    assert response.status_code == 200, (
        f"OIDC token request failed for user={user}: "
        f"{response.status_code} {response.text}"
    )

    token = response.json().get("access_token")
    assert token, "OIDC token response missing access_token"
    return token


def _decode_jwt_payload(token: str) -> dict:
    """Decode the payload of a JWT (no signature verification — TEST ONLY)."""
    parts = token.split(".")
    if len(parts) != 3:
        raise ValueError(f"Invalid JWT format: expected 3 parts, got {len(parts)}")
    padding = "=" * (-len(parts[1]) % 4)
    return json.loads(base64.urlsafe_b64decode(parts[1] + padding))


def _oidc_request_with_retry(method, url, oidc_token, label="OIDC request",
                             retries=12, delay=5, **kwargs):
    """Send an OIDC-authenticated request with retries on transient auth failures.

    The merge-patch CEL expressions for X-MaaS-Username/Group occasionally hit
    a transient window where the header is empty, causing 500 AUTH_FAILURE.
    Retrying resolves these without code changes.
    """
    kwargs.setdefault("timeout", 30)
    kwargs.setdefault("verify", TLS_VERIFY)
    headers = kwargs.pop("headers", {})
    headers.setdefault("Authorization", f"Bearer {oidc_token}")
    headers.setdefault("Content-Type", "application/json")

    for attempt in range(1, retries + 1):
        response = method(url, headers=headers, **kwargs)
        if (response.status_code == 403 and not response.text.strip()) \
                or response.status_code == 401 \
                or (response.status_code == 500 and "AUTH_FAILURE" in response.text):
            if attempt < retries:
                log.info("%s got %d (attempt %d/%d), retrying in %ds...",
                         label, response.status_code, attempt, retries, delay)
                time.sleep(delay)
                continue
        break
    return response


def _create_oidc_api_key(
    maas_api_base_url: str,
    oidc_token: str,
    name: str | None = None,
    subscription: str | None = None,
) -> dict:
    """Mint a MaaS API key using an OIDC bearer token."""
    body: dict = {"name": name or f"e2e-oidc-{uuid.uuid4().hex[:8]}"}
    if subscription:
        body["subscription"] = subscription

    response = _oidc_request_with_retry(
        requests.post,
        f"{maas_api_base_url}/v1/api-keys",
        oidc_token,
        label="OIDC API key mint",
        json=body,
    )

    assert response.status_code in (200, 201), (
        f"OIDC API key mint failed: {response.status_code} {response.text}"
    )

    data = response.json()
    assert data.get("key", "").startswith("sk-oai-"), f"Unexpected API key payload: {data}"
    return data


def _wait_for_api_key_revocation(
    maas_api_base_url: str,
    api_key: str,
    timeout: int = 10,
    poll_interval: float = 0.5,
) -> None:
    """Poll until API key revocation is enforced by the gateway."""
    start = time.time()
    while time.time() - start < timeout:
        try:
            response = requests.get(
                f"{maas_api_base_url}/v1/models",
                headers={"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"},
                timeout=30,
                verify=TLS_VERIFY,
            )
        except requests.RequestException:
            time.sleep(poll_interval)
            continue

        if response.status_code in (401, 403):
            log.info("Revocation enforced after %.1fs (status=%d)", time.time() - start, response.status_code)
            return
        if (
            response.status_code == 500
            and "AUTH_FAILURE" in response.text
            and "valid:false" in response.text
        ):
            log.info("Revocation enforced after %.1fs (status=%d)", time.time() - start, response.status_code)
            return
        time.sleep(poll_interval)
    raise TimeoutError(f"API key revocation not enforced after {timeout}s")


def _tenant_b_token_url() -> str:
    """Return the token endpoint URL for the tenant-b Keycloak realm.

    Resolution order:
    1. OIDC_TOKEN_URL_TENANT_B — explicit override, set by prow_run_smoke_test.sh.
    2. Derive from OIDC_ISSUER_URL by swapping 'tenant-a' → 'tenant-b' (fallback
       for environments where only the tenant-a issuer URL is configured).
    """
    explicit = os.environ.get("OIDC_TOKEN_URL_TENANT_B", "")
    if explicit:
        return explicit
    issuer = _required_env("OIDC_ISSUER_URL")
    assert "tenant-a" in issuer, (
        f"Expected OIDC_ISSUER_URL to contain 'tenant-a' for tenant-b derivation, "
        f"got: {issuer}. Set OIDC_TOKEN_URL_TENANT_B explicitly to avoid this."
    )
    tenant_b_issuer = issuer.replace("tenant-a", "tenant-b")
    return f"{tenant_b_issuer}/protocol/openid-connect/token"


# ---------------------------------------------------------------------------
# Tests — Core OIDC Flow
# ---------------------------------------------------------------------------

class TestOIDCTokenFlow:
    """Basic OIDC token acquisition and API key minting."""

    def test_oidc_token_can_create_api_key(self, maas_api_base_url: str):
        """OIDC token from default user (alice_lead) can mint an API key."""
        token = _request_oidc_token()
        data = _create_oidc_api_key(maas_api_base_url, token)
        log.info(f"Created API key id={data.get('id')} prefix={data.get('key', '')[:18]}...")

        # API key should have a subscription auto-bound
        assert data.get("subscription"), (
            f"Expected API key to have auto-bound subscription, got: {data}"
        )

    def test_invalid_oidc_token_gets_401(self, maas_api_base_url: str):
        """Tampered OIDC token is rejected with 401."""
        token = _request_oidc_token() + "broken"
        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"},
            json={"name": f"e2e-oidc-invalid-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 401, (
            f"Expected 401 for invalid OIDC token, got {response.status_code}: {response.text}"
        )

    def test_empty_bearer_token_gets_401(self, maas_api_base_url: str):
        """Empty bearer token is rejected with 401."""
        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={"Authorization": "Bearer ", "Content-Type": "application/json"},
            json={"name": f"e2e-oidc-empty-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 401, (
            f"Expected 401 for empty bearer token, got {response.status_code}: {response.text}"
        )

    def test_no_auth_header_gets_401(self, maas_api_base_url: str):
        """Missing Authorization header is rejected with 401."""
        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={"Content-Type": "application/json"},
            json={"name": f"e2e-oidc-noauth-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 401, (
            f"Expected 401 for missing auth header, got {response.status_code}: {response.text}"
        )

    def test_tampered_expired_oidc_token_gets_401(self, maas_api_base_url: str):
        """JWT with modified exp claim (and therefore invalid signature) is rejected.

        This test modifies the payload to set exp in the past, which also
        invalidates the signature. It verifies the gateway rejects tampered
        tokens — Authorino checks signature before expiration, so this is
        effectively a signature-tampering test. See the companion slow test
        test_real_expired_oidc_token_gets_401 for true expiration validation.
        """
        token = _request_oidc_token()
        parts = token.split(".")
        assert len(parts) == 3, "Token is not a valid JWT"

        payload = _decode_jwt_payload(token)
        payload["exp"] = int(time.time()) - 3600

        modified_payload = base64.urlsafe_b64encode(
            json.dumps(payload).encode()
        ).rstrip(b"=").decode()
        expired_token = f"{parts[0]}.{modified_payload}.{parts[2]}"

        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={"Authorization": f"Bearer {expired_token}", "Content-Type": "application/json"},
            json={"name": f"e2e-oidc-expired-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 401, (
            f"Expected 401 for tampered/expired OIDC token, got {response.status_code}: {response.text}"
        )


    @pytest.mark.slow
    def test_real_expired_oidc_token_gets_401(self, maas_api_base_url: str):
        """Genuine expired OIDC token (untampered, valid signature) is rejected.

        Requests a token from Keycloak, waits for it to expire naturally,
        then verifies the gateway rejects it. This isolates expiration
        handling from signature validation.

        The tenant-a realm is configured with accessTokenLifespan: 60s,
        so the wait is ~65 seconds.
        """
        token = _request_oidc_token()
        payload = _decode_jwt_payload(token)
        assert "exp" in payload and isinstance(payload["exp"], (int, float)), (
            f"OIDC token missing numeric 'exp' claim — cannot test expiration: {sorted(payload.keys())}"
        )
        exp = payload["exp"]
        wait_seconds = max(0, exp - int(time.time())) + 5

        if wait_seconds > 120:
            pytest.skip(
                f"Token expiry too far out ({wait_seconds}s) — realm accessTokenLifespan may not be set to 60s"
            )

        log.info(f"Waiting {wait_seconds}s for OIDC token to expire naturally...")
        time.sleep(wait_seconds)

        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"},
            json={"name": f"e2e-oidc-realexp-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 401, (
            f"Expected 401 for genuinely expired OIDC token, got {response.status_code}: {response.text}"
        )


# ---------------------------------------------------------------------------
# Tests — OIDC Token Claims
# ---------------------------------------------------------------------------

class TestOIDCTokenClaims:
    """Verify OIDC token structure and claims from Keycloak."""

    def test_token_contains_groups_claim(self):
        """alice_lead's token should contain the 'groups' claim with her groups."""
        token = _request_oidc_token()
        payload = _decode_jwt_payload(token)

        assert "groups" in payload, (
            f"Expected 'groups' claim in token, got claims: {list(payload.keys())}"
        )
        groups = payload["groups"]
        assert isinstance(groups, list), f"Expected groups to be a list, got: {type(groups)}"

        assert "Engineering" in groups or "/Engineering" in groups, (
            f"Expected alice_lead to be in 'Engineering' group, got: {groups}"
        )

    def test_token_contains_sub(self):
        """Token should contain the sub claim, which identifies the user."""
        token = _request_oidc_token()
        payload = _decode_jwt_payload(token)

        assert payload.get("sub"), f"Expected a sub claim in token, got claims: {sorted(payload)}"
        # The login name is a separate claim, so tests can tell the two apart.
        assert payload["sub"] != payload.get("preferred_username")

    def test_different_users_have_different_groups(self):
        """alice_lead and bob_sre should have different group memberships."""
        alice_token = _request_oidc_token(username="alice_lead", password="letmein")
        bob_token = _request_oidc_token(username="bob_sre", password="letmein")

        alice_groups = set(_decode_jwt_payload(alice_token).get("groups", []))
        bob_groups = set(_decode_jwt_payload(bob_token).get("groups", []))

        log.info(f"alice_lead groups: {alice_groups}")
        log.info(f"bob_sre groups: {bob_groups}")

        assert alice_groups != bob_groups, (
            f"Expected different groups for alice and bob, both got: {alice_groups}"
        )


# ---------------------------------------------------------------------------
# Tests — Multi-User API Key Minting
# ---------------------------------------------------------------------------

class TestOIDCMultiUser:
    """Verify OIDC user authentication boundaries and independent key minting."""

    def test_bob_sre_can_mint_api_key(self, maas_api_base_url: str):
        """bob_sre (Site-Reliability group) can also mint an API key."""
        token = _request_oidc_token(username="bob_sre", password="letmein")
        data = _create_oidc_api_key(
            maas_api_base_url, token, name=f"e2e-bob-{uuid.uuid4().hex[:8]}"
        )
        log.info(f"bob_sre created API key id={data.get('id')}")

        assert data.get("key"), "bob_sre API key missing 'key' field"

    def test_wrong_password_gets_rejected(self):
        """Invalid password for a valid user should fail at Keycloak."""
        with pytest.raises(AssertionError, match="OIDC token request failed"):
            _request_oidc_token(username="alice_lead", password="wrongpassword")

    def test_nonexistent_user_gets_rejected(self):
        """Non-existent user should fail at Keycloak."""
        with pytest.raises(AssertionError, match="OIDC token request failed"):
            _request_oidc_token(username="nonexistent_user", password="letmein")


class TestOIDCModelAccess:
    """Full flow: OIDC token → API key mint → list models → inference."""

    def test_minted_api_key_can_list_models_and_infer(self, maas_api_base_url: str):
        """Complete happy path: OIDC token → API key → model list → inference.

        Also verifies the `X-MaaS-Identity` header never reaches the backend's received-request
        logs. This check targets the simulator model instrumented with --log-http directly.
        """
        token = _request_oidc_token()
        api_key = _create_oidc_api_key(maas_api_base_url, token)["key"]

        # List models
        models_response = _oidc_request_with_retry(
            requests.get,
            f"{maas_api_base_url}/v1/models",
            api_key,
            label="OIDC list models",
            timeout=45,
        )
        assert models_response.status_code == 200, (
            f"OIDC-minted API key failed to list models: "
            f"{models_response.status_code} {models_response.text}"
        )

        items = models_response.json().get("data") or models_response.json().get("models") or []
        assert items, f"Expected at least one model from /v1/models, got: {models_response.text}"

        # Inference — use GATEWAY_HOST to build the URL so this works from
        # outside the cluster (the "url" field contains an in-cluster address).
        model_id = items[0]["id"]
        raw_url = items[0]["url"].rstrip("/")
        model_path = urlparse(raw_url).path
        gateway_host = os.environ.get("GATEWAY_HOST", "")
        scheme = "http" if os.environ.get("INSECURE_HTTP", "").lower() == "true" else "https"
        model_url = f"{scheme}://{gateway_host}{model_path}" if gateway_host else raw_url
        inference_response = _oidc_request_with_retry(
            requests.post,
            f"{model_url}/v1/chat/completions",
            api_key,
            label="OIDC inference",
            json={
                "model": model_id,
                "messages": [{"role": "user", "content": "Hello from external OIDC e2e"}],
                "max_tokens": 16,
            },
            timeout=45,
        )
        assert inference_response.status_code == 200, (
            f"OIDC-minted API key inference failed: "
            f"{inference_response.status_code} {inference_response.text}"
        )
        assert_inference_response(inference_response)
        log.info(f"Inference succeeded for {model_id}")

        # Deterministic X-MaaS-Identity leak check: always hit the known instrumented model
        # directly, independent of the catalog-driven inference above.
        # Route and log source both use MODEL_REF / MODEL_NAMESPACE (--log-http on {MODEL_REF}-kserve).
        # SERVED_MODEL_NAME is the body "model" field and contains a slash, so it is not a path.
        identity_route = f"/{MODEL_NAMESPACE}/{MODEL_REF}"
        identity_check_url = f"{scheme}://{gateway_host}{identity_route}/v1/chat/completions"
        identity_check_response = _oidc_request_with_retry(
            requests.post,
            identity_check_url,
            api_key,
            label="OIDC identity-header leak check",
            json={
                "model": SERVED_MODEL_NAME,
                "messages": [{"role": "user", "content": "Hello from external OIDC e2e"}],
                "max_tokens": 16,
            },
            timeout=45,
        )
        assert identity_check_response.status_code == 200, (
            f"OIDC inference against {identity_route} failed (needed to verify the "
            f"X-MaaS-Identity header isn't leaked): {identity_check_response.status_code} "
            f"{identity_check_response.text}"
        )

        logs = deployment_log_snapshot(f"{MODEL_REF}-kserve", namespace=MODEL_NAMESPACE)
        assert logs.strip(), (
            "No logs captured from the backend deployment; cannot verify header "
            "stripping (--log-http may be disabled or unsupported on this build)"
        )
        # Content-Type is never stripped - its presence confirms --log-http actually
        # captured request headers, so the absence check below is meaningful rather
        # than a vacuous pass from an empty-of-headers log.
        assert "content-type" in logs.lower(), (
            "Backend logs don't show request headers were captured; --log-http may "
            "not be in effect on this build"
        )
        assert "x-maas-identity" not in logs.lower(), (
            "X-MaaS-Identity header leaked into the backend's "
            "received-request logs"
        )

    def test_revoked_api_key_cannot_access_models(self, maas_api_base_url: str):
        """API key minted via OIDC can be revoked and then rejected."""
        token = _request_oidc_token()
        key_data = _create_oidc_api_key(maas_api_base_url, token)
        api_key = key_data["key"]
        key_id = key_data["id"]

        # Revoke the key using the OIDC token
        revoke_response = _oidc_request_with_retry(
            requests.delete,
            f"{maas_api_base_url}/v1/api-keys/{key_id}",
            token,
            label="OIDC API key revoke",
        )
        assert revoke_response.status_code in (200, 204), (
            f"API key revocation failed: {revoke_response.status_code} {revoke_response.text}"
        )

        # Wait for revocation to propagate through gateway
        _wait_for_api_key_revocation(maas_api_base_url, api_key, timeout=10)

        # Attempt to use the revoked key
        response = requests.get(
            f"{maas_api_base_url}/v1/models",
            headers={"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        # 401/403 = gateway rejects the revoked key directly
        # 500 = Authorino returns AUTH_FAILURE when the apiKeyValidation metadata
        #   callback reports valid:false for a revoked key (upstream Authorino issue)
        assert response.status_code in (401, 403, 500), (
            f"Expected 401/403/500 for revoked API key, got {response.status_code}: {response.text}"
        )
        log.info(f"Revoked API key correctly rejected with {response.status_code}")

    def test_oidc_user_without_idp_groups_sees_only_public_models(self, maas_api_base_url: str):
        """A user with no IdP groups sees only models granted to system:authenticated.

        maas-api adds system:authenticated to every verified caller, and the free
        simulator subscription is owned by that group. Group-scoped models stay hidden.
        """
        username_no_access = os.environ.get("OIDC_USERNAME_NO_ACCESS", "")
        password_no_access = os.environ.get("OIDC_PASSWORD_NO_ACCESS", "")

        if not username_no_access or not password_no_access:
            pytest.skip("OIDC_USERNAME_NO_ACCESS and OIDC_PASSWORD_NO_ACCESS not configured")

        token_url = _required_env("OIDC_TOKEN_URL")
        client_id = _required_env("OIDC_CLIENT_ID")

        response = requests.post(
            token_url,
            data={
                "grant_type": "password",
                "client_id": client_id,
                "username": username_no_access,
                "password": password_no_access,
            },
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 200, (
            f"OIDC token request failed: {response.status_code} {response.text}"
        )

        token = response.json().get("access_token")
        assert token, "OIDC token response missing access_token"

        models_response = _oidc_request_with_retry(
            requests.get,
            f"{maas_api_base_url}/v1/models",
            token,
            label="OIDC list models (no-access user)",
            timeout=45,
        )

        assert models_response.status_code == 200, (
            f"Expected 200 for user without access, got {models_response.status_code}: {models_response.text}"
        )

        response_json = models_response.json()
        assert response_json.get("object") == "list", f"Expected object=list, got: {response_json}"

        items = response_json.get("data", [])
        assert isinstance(items, list), f"Expected data to be a list, got {type(items)}"
        ids = [item.get("id") for item in items]
        assert ids == [MODEL_CANONICAL_ID], (
            "A caller with no IdP groups still matches subscriptions owned by "
            "system:authenticated. The free simulator is that subscription, and "
            f"group-scoped models must stay hidden. Got {ids}"
        )

        log.info("User without IdP groups saw only the system:authenticated model")


# ---------------------------------------------------------------------------
# Tests — Multi-Tenant (tenant-a vs tenant-b)
# ---------------------------------------------------------------------------

class TestOIDCMultiTenant:
    """Cross-realm tests using tenant-a and tenant-b Keycloak realms.

    The MaaS platform is configured with tenant-a as the OIDC issuer.
    Tokens from tenant-b should be rejected because they come from an
    untrusted issuer.
    """

    def test_tenant_b_token_rejected_by_maas(self, maas_api_base_url: str):
        """Token from tenant-b realm should be rejected since MaaS trusts tenant-a only.

        MaaS is deployed with OIDC_ISSUER_URL pointing at tenant-a.
        A token from tenant-b has a different issuer claim and should fail
        Authorino's OIDC verification.
        """
        tenant_b_url = _tenant_b_token_url()

        # Get a valid token from tenant-b
        tenant_b_token = _request_oidc_token(
            username="charlie_sec_lead",
            password="letmein",
            token_url=tenant_b_url,
            client_id="test-client",
        )

        # Try to use the tenant-b token against MaaS (configured for tenant-a)
        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={"Authorization": f"Bearer {tenant_b_token}", "Content-Type": "application/json"},
            json={"name": f"e2e-oidc-tenant-b-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 401, (
            f"Expected 401 for tenant-b token (untrusted issuer), "
            f"got {response.status_code}: {response.text}"
        )
        log.info("tenant-b token correctly rejected by MaaS (untrusted issuer)")

    def test_tenant_a_users_are_isolated(self, maas_api_base_url: str):
        """Different tenant-a users can each mint their own API keys independently."""
        alice_token = _request_oidc_token(username="alice_lead", password="letmein")
        bob_token = _request_oidc_token(username="bob_sre", password="letmein")

        alice_key = _create_oidc_api_key(
            maas_api_base_url, alice_token, name=f"e2e-alice-iso-{uuid.uuid4().hex[:8]}"
        )
        bob_key = _create_oidc_api_key(
            maas_api_base_url, bob_token, name=f"e2e-bob-iso-{uuid.uuid4().hex[:8]}"
        )

        # Both should get distinct keys
        assert alice_key["id"] != bob_key["id"], "Expected different API key IDs for different users"
        assert alice_key["key"] != bob_key["key"], "Expected different API key values for different users"

        log.info(f"alice_lead key={alice_key['id']}, bob_sre key={bob_key['id']}")


# ---------------------------------------------------------------------------
# Tests — API Key Lifecycle with OIDC
# ---------------------------------------------------------------------------

class TestOIDCAPIKeyLifecycle:
    """API key management operations authenticated via OIDC tokens."""

    def test_api_key_owner_matches_oidc_identity(self, maas_api_base_url: str):
        """API key's owner field reflects the claim that identifies the tenant's users.

        This is sub in a new tenant and the login name in one that was upgraded.
        The key also stores the display name and, for a sub, the issuer, and the
        owner finds it with the identityFormat filter.
        """
        token = _request_oidc_token()
        claims = _decode_jwt_payload(token)
        claim = oidc_username_claim()
        uses_sub = claim == "sub"
        expected_username = claims.get(claim)
        assert expected_username, f"OIDC token is missing {claim} claim"

        key_data = _create_oidc_api_key(
            maas_api_base_url, token,
            name=f"e2e-owner-{uuid.uuid4().hex[:8]}"
        )
        key_id = key_data["id"]

        try:
            response = _oidc_request_with_retry(
                requests.get,
                f"{maas_api_base_url}/v1/api-keys/{key_id}",
                token,
                label="OIDC API key GET",
            )
            assert response.status_code == 200, (
                f"GET /v1/api-keys/{key_id} failed: "
                f"{response.status_code} {response.text}"
            )
            data = response.json()
            assert data["username"] == expected_username, (
                f"Expected API key owner to be '{expected_username}' "
                f"({claim} from OIDC token), got '{data['username']}'. "
                f"Full response: {data}"
            )
            assert data.get("issuer", "") == (claims["iss"] if uses_sub else "")
            assert data["displayName"] == (claims.get("name") or claims["preferred_username"])

            for identity_format, listed in (("sub", uses_sub), ("name", not uses_sub)):
                search = _oidc_request_with_retry(
                    requests.post,
                    f"{maas_api_base_url}/v1/api-keys/search",
                    token,
                    label=f"OIDC API key search for identityFormat {identity_format}",
                    json={"filters": {"identityFormat": identity_format}},
                )
                assert search.status_code == 200, f"Search failed: {search.status_code} {search.text}"
                ids = [item["id"] for item in search.json()["data"]]
                assert (key_id in ids) is listed, (
                    f"identityFormat={identity_format}: expected listed={listed}, got {ids}"
                )
        finally:
            _oidc_request_with_retry(
                requests.delete,
                f"{maas_api_base_url}/v1/api-keys/{key_id}",
                token,
                label="OIDC cleanup owner test key",
            )


# ---------------------------------------------------------------------------
# Tests — Header Injection (Security)
# ---------------------------------------------------------------------------

class TestOIDCHeaderInjection:
    """Verify the gateway rejects client-supplied X-MaaS identity headers.

    Authorino injects X-MaaS-Username / X-MaaS-Group after auth. Clients must
    not be able to supply those headers or X-MaaS-KeyName themselves
    (deny-client-identity-headers). X-MaaS-Subscription spoofing is covered
    separately (overwrite/ignore).
    """

    def test_injected_username_header_rejected(self, maas_api_base_url: str):
        """Client-supplied X-MaaS-Username is rejected by the gateway.

        Mint an API key as alice_lead, then call /v1/models with a spoofed
        X-MaaS-Username header. deny-client-identity-headers must deny.
        """
        token = _request_oidc_token(username="alice_lead", password="letmein")
        api_key = _create_oidc_api_key(maas_api_base_url, token)["key"]

        # Unspoofed control: same credential must succeed before the deny check.
        control = requests.get(
            f"{maas_api_base_url}/v1/models",
            headers={"Authorization": f"Bearer {api_key}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert control.status_code == 200, (
            f"Control /v1/models without forged headers failed: "
            f"{control.status_code} body_bytes={len(control.content)}"
        )

        response = requests.get(
            f"{maas_api_base_url}/v1/models",
            headers={
                "Authorization": f"Bearer {api_key}",
                "X-MaaS-Username": "evil_hacker",
            },
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code in (401, 403), (
            f"Expected 401/403 (injected header denied), "
            f"got {response.status_code} body_bytes={len(response.content)}"
        )
        log.info("X-MaaS-Username injection correctly denied by gateway")

    def test_injected_group_header_rejected(self, maas_api_base_url: str):
        """Client-supplied X-MaaS-Group is rejected by the gateway.

        Mint an API key as alice_lead, then call /v1/models with a spoofed
        X-MaaS-Group header. deny-client-identity-headers must deny.
        """
        token = _request_oidc_token(username="alice_lead", password="letmein")
        api_key = _create_oidc_api_key(maas_api_base_url, token)["key"]

        # Unspoofed control: same credential must succeed before the deny check.
        control = requests.get(
            f"{maas_api_base_url}/v1/models",
            headers={"Authorization": f"Bearer {api_key}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert control.status_code == 200, (
            f"Control /v1/models without forged headers failed: "
            f"{control.status_code} body_bytes={len(control.content)}"
        )

        # Raw GET — empty 403 is the expected Authorino deny and must not be
        # retried away by _oidc_request_with_retry.
        response = requests.get(
            f"{maas_api_base_url}/v1/models",
            headers={
                "Authorization": f"Bearer {api_key}",
                "X-MaaS-Group": '["system:cluster-admins","cluster-admin"]',
            },
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code in (401, 403), (
            f"Expected 401/403 (injected header denied), "
            f"got {response.status_code} body_bytes={len(response.content)}"
        )
        log.info("X-MaaS-Group injection correctly denied by gateway")

    def test_injected_keyname_header_rejected(self, maas_api_base_url: str):
        """Client-supplied X-MaaS-KeyName is rejected by the gateway.

        Mint an API key as alice_lead, then call /v1/models with a spoofed
        X-MaaS-KeyName header. deny-client-identity-headers must deny so the
        value cannot poison usage-log attribution.
        """
        token = _request_oidc_token(username="alice_lead", password="letmein")
        api_key = _create_oidc_api_key(maas_api_base_url, token)["key"]

        # Unspoofed control: same credential must succeed before the deny check.
        control = requests.get(
            f"{maas_api_base_url}/v1/models",
            headers={"Authorization": f"Bearer {api_key}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert control.status_code == 200, (
            f"Control /v1/models without forged headers failed: "
            f"{control.status_code} body_bytes={len(control.content)}"
        )

        response = requests.get(
            f"{maas_api_base_url}/v1/models",
            headers={
                "Authorization": f"Bearer {api_key}",
                "X-MaaS-KeyName": "forged-prod-key",
            },
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code in (401, 403), (
            f"Expected 401/403 (injected header denied), "
            f"got {response.status_code} body_bytes={len(response.content)}"
        )
        log.info("X-MaaS-KeyName injection correctly denied by gateway")

    def test_injected_subscription_header_ignored(self, maas_api_base_url: str):
        """Client-supplied X-MaaS-Subscription must not let a user access another subscription.

        Inject a fabricated subscription ID and verify the response is
        consistent with the real subscription bound to the API key (i.e.
        the injected header is overwritten or ignored).
        """
        token = _request_oidc_token(username="alice_lead", password="letmein")
        key_data = _create_oidc_api_key(maas_api_base_url, token)
        api_key = key_data["key"]
        real_subscription = key_data.get("subscription", "")

        # Request with spoofed subscription
        response = _oidc_request_with_retry(
            requests.get,
            f"{maas_api_base_url}/v1/models",
            api_key,
            label="OIDC inject X-MaaS-Subscription",
            headers={"X-MaaS-Subscription": "fake-subscription-id-12345"},
        )
        assert response.status_code == 200, (
            f"Expected 200 (injected subscription header ignored), "
            f"got {response.status_code}: {response.text}"
        )

        # Also request without injection to compare
        baseline_response = _oidc_request_with_retry(
            requests.get,
            f"{maas_api_base_url}/v1/models",
            api_key,
            label="OIDC baseline (subscription injection test)",
        )
        assert baseline_response.status_code == 200

        # Both should return the same models — injection should have no effect
        injected_models = response.json().get("data") or response.json().get("models") or []
        baseline_models = baseline_response.json().get("data") or baseline_response.json().get("models") or []
        injected_ids = sorted(m["id"] for m in injected_models)
        baseline_ids = sorted(m["id"] for m in baseline_models)
        assert injected_ids == baseline_ids, (
            f"Injected X-MaaS-Subscription changed model list! "
            f"Baseline models: {baseline_ids}, injected models: {injected_ids}"
        )
        log.info(
            f"X-MaaS-Subscription injection correctly ignored "
            f"(real subscription={real_subscription})"
        )

    def test_injected_username_on_oidc_token_rejected(self, maas_api_base_url: str):
        """Client-supplied X-MaaS-Username with a raw OIDC token is rejected on mint.

        Use a raw OIDC bearer token (not an API key) and inject a spoofed
        username. deny-client-identity-headers must deny before maas-api mints
        a key, so no key material is returned.
        """
        token = _request_oidc_token(username="alice_lead", password="letmein")

        # Unspoofed control: same OIDC token must mint successfully first.
        control_key_id = None
        try:
            control = requests.post(
                f"{maas_api_base_url}/v1/api-keys",
                headers={
                    "Authorization": f"Bearer {token}",
                    "Content-Type": "application/json",
                },
                json={"name": f"e2e-oidc-control-{uuid.uuid4().hex[:8]}"},
                timeout=30,
                verify=TLS_VERIFY,
            )
            assert control.status_code in (200, 201), (
                f"Control OIDC mint without forged headers failed: "
                f"{control.status_code} body_bytes={len(control.content)}"
            )
            control_body = control.json()
            control_key_id = control_body.get("id")
            assert control_body.get("key", "").startswith("sk-oai-"), (
                "Control mint missing sk-oai- key prefix"
            )
        finally:
            if control_key_id:
                _oidc_request_with_retry(
                    requests.delete,
                    f"{maas_api_base_url}/v1/api-keys/{control_key_id}",
                    token,
                    label="OIDC cleanup control mint key",
                )

        # Raw POST — empty 403 is the expected Authorino deny and must not be
        # retried away by _oidc_request_with_retry.
        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={
                "Authorization": f"Bearer {token}",
                "Content-Type": "application/json",
                "X-MaaS-Username": "bob_sre",
            },
            json={"name": f"e2e-oidc-inject-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        # Avoid dumping response bodies: a regression could return a live key.
        assert response.status_code in (401, 403), (
            f"Expected 401/403 denying forged X-MaaS-Username on key mint, "
            f"got {response.status_code} body_bytes={len(response.content)}"
        )
        assert "sk-oai-" not in response.text, (
            "Denied mint response must not contain API key material"
        )
        log.info(
            "OIDC key mint with injected X-MaaS-Username correctly denied "
            "(status=%s body_bytes=%d)",
            response.status_code,
            len(response.content),
        )


@pytest.mark.skipif(
    os.environ.get("EXTERNAL_OIDC", "").lower() != "true",
    reason="EXTERNAL_OIDC not enabled",
)
class TestOIDCClientBinding:
    """Verify that oidc-client-bound rejects tokens from the wrong OAuth client.

    MaaS is configured with OIDC_CLIENT_ID (e.g. test-client). The tenant-a
    realm also contains wrong-client — a second public client with no groups
    mapper. Tokens obtained via wrong-client carry azp=wrong-client. Because
    the issuer is valid, authentication succeeds and Authorino verifies the
    signature. The oidc-client-bound authorization rule then rejects the token
    with 403 because auth.identity.azp != configured clientId.

    A 401 (authentication failure) would mean the issuer check failed, which
    would indicate wrong-client is on a different realm — that is not what this
    test is checking. The assertion specifically requires 403.
    """

    def test_wrong_oauth_client_token_is_rejected(self, maas_api_base_url: str):
        """Token from wrong OAuth client (azp mismatch) is rejected with 403.

        The token has a valid signature and the correct issuer, so it passes
        Authorino OIDC authentication. The oidc-client-bound authorization rule
        then checks auth.identity.azp and denies with 403.
        """
        token = _request_oidc_token(client_id="wrong-client")

        payload = _decode_jwt_payload(token)
        assert payload.get("azp") == "wrong-client", (
            f"Expected azp=wrong-client in token but got: {payload.get('azp')}. "
            "Ensure wrong-client is configured in the tenant-a realm."
        )

        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={
                "Authorization": f"Bearer {token}",
                "Content-Type": "application/json",
            },
            json={"name": f"e2e-wrong-client-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 403, (
            f"Expected 403 for wrong OAuth client token (azp=wrong-client, "
            f"configured clientId={_oidc_client_id()}), "
            f"got {response.status_code}: {response.text}"
        )
        log.info(
            "wrong-client token correctly rejected with 403 "
            "(oidc-client-bound azp enforcement working)"
        )


@pytest.mark.skipif(
    os.environ.get("EXTERNAL_OIDC", "").lower() != "true",
    reason="EXTERNAL_OIDC not enabled",
)
class TestOIDCGroupSafety:
    """Verify that oidc-groups-safe rejects tokens containing unsafe group names.

    evil_user belongs to 'unsafe;group'. The semicolon is outside
    safeGroupNamePattern (^[A-Za-z0-9:#._/ -]+$), so the OPA rule denies
    the request with 403 even though the token is otherwise fully valid
    (correct issuer, correct azp, valid signature).

    A 401 would mean authentication failed — that is not what this test checks.
    403 is required: authentication passes, authorization denies.
    """

    def test_unsafe_group_name_is_rejected(self, maas_api_base_url: str):
        """Token with unsafe group name (semicolon) is rejected with 403.

        The oidc-groups-safe OPA rule fires because count(unsafe_group) != 0,
        where unsafe_group is any group whose name does not match
        ^[A-Za-z0-9:#._/ -]+$.
        """
        token = _request_oidc_token(username="evil_user", password="letmein")

        payload = _decode_jwt_payload(token)
        groups = payload.get("groups", [])
        assert any(";" in g for g in groups), (
            f"Expected token to contain a group with ';' but got: {groups}. "
            "Ensure evil_user is a member of 'unsafe;group' in the tenant-a realm."
        )

        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={
                "Authorization": f"Bearer {token}",
                "Content-Type": "application/json",
            },
            json={"name": f"e2e-unsafe-group-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 403, (
            f"Expected 403 for token with unsafe group name 'unsafe;group' "
            f"(oidc-groups-safe enforcement), "
            f"got {response.status_code}: {response.text}"
        )
        log.info(
            "unsafe group name correctly rejected with 403 "
            "(oidc-groups-safe OPA rule working)"
        )

    def test_mixed_safe_and_unsafe_groups_is_rejected(self, maas_api_base_url: str):
        """Token with one safe group AND one unsafe group is still rejected with 403.

        The oidc-groups-safe OPA rule uses count(unsafe_group) == 0 — even a
        single unsafe group in an otherwise-valid groups list causes denial.
        mixed_user belongs to ['Engineering', 'unsafe;group']; the safe group
        must not be sufficient to bypass the rule.
        """
        token = _request_oidc_token(username="mixed_user", password="letmein")

        payload = _decode_jwt_payload(token)
        groups = payload.get("groups", [])
        has_safe = any(";" not in g for g in groups)
        has_unsafe = any(";" in g for g in groups)
        assert has_safe and has_unsafe, (
            f"Expected mixed_user token to contain both safe and unsafe groups, "
            f"got: {groups}. Ensure mixed_user is a member of both Engineering "
            f"and 'unsafe;group' in the tenant-a realm."
        )

        response = requests.post(
            f"{maas_api_base_url}/v1/api-keys",
            headers={
                "Authorization": f"Bearer {token}",
                "Content-Type": "application/json",
            },
            json={"name": f"e2e-mixed-group-{uuid.uuid4().hex[:8]}"},
            timeout=30,
            verify=TLS_VERIFY,
        )
        assert response.status_code == 403, (
            f"Expected 403 for token with mixed safe+unsafe groups "
            f"(oidc-groups-safe must reject if ANY group is unsafe), "
            f"got {response.status_code}: {response.text}"
        )
        log.info(
            "mixed safe+unsafe groups correctly rejected with 403 "
            "(oidc-groups-safe rejects on any unsafe group, not all)"
        )


@pytest.mark.skipif(
    os.environ.get("EXTERNAL_OIDC", "").lower() != "true",
    reason="EXTERNAL_OIDC not enabled",
)
class TestOIDCDirectModelAccess:
    """Verify that an OIDC token can call GET /v1/models directly.

    This mirrors the verification step in the official Red Hat docs (section
    1.15.2): 'Use the OIDC token to list available models.' All other model
    listing tests in this suite use a minted API key; this class ensures the
    raw JWT bearer path through the gateway also works.
    """

    def test_oidc_token_can_list_models_directly(self, maas_api_base_url: str):
        """OIDC bearer token is accepted by GET /v1/models without minting an API key first."""
        token = _request_oidc_token()

        response = _oidc_request_with_retry(
            requests.get,
            f"{maas_api_base_url}/v1/models",
            token,
            label="OIDC direct model list",
        )
        assert response.status_code == 200, (
            f"Expected 200 when listing models with OIDC bearer token, "
            f"got {response.status_code}: {response.text}"
        )
        data = response.json()
        assert data.get("object") == "list", (
            f"Expected object=list in response, got: {data.get('object')}"
        )
        assert isinstance(data.get("data"), list), (
            f"Expected data array in response, got: {type(data.get('data'))}"
        )
        log.info(
            f"OIDC token can list models directly — {len(data.get('data', []))} model(s) returned"
        )


@pytest.mark.skipif(
    os.environ.get("EXTERNAL_OIDC", "").lower() != "true",
    reason="EXTERNAL_OIDC not enabled",
)
class TestOIDCAlertingInfra:
    """Verify that the Authorino authentication alerting infrastructure exists."""

    def test_authorino_prometheusrule_exists(self):
        """PrometheusRule authorino-maas-authentication-alerts is present."""
        # The rule is installed by scripts/observability/install-observability.sh,
        # so retain this as a conditional deployment/observability regression guard.
        namespace = os.environ.get("AUTHORINO_NAMESPACE", "kuadrant-system")
        rule_name = "authorino-maas-authentication-alerts"
        result = subprocess.run(
            [
                "kubectl", "get", "prometheusrule", rule_name,
                "-n", namespace,
                "--ignore-not-found",
                "-o", "jsonpath={.metadata.name}",
            ],
            capture_output=True,
            text=True,
            timeout=30,
        )
        assert result.returncode == 0, (
            f"kubectl get prometheusrule failed (exit {result.returncode}): {result.stderr}"
        )
        assert result.stdout.strip() == rule_name, (
            f"PrometheusRule '{rule_name}' not found in namespace '{namespace}'."
        )
        log.info(f"PrometheusRule {rule_name} present in namespace '{namespace}'")
