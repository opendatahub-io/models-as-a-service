"""
Shared helpers and constants for MaaS E2E tests.

This module centralizes common utilities used across multiple test files:
- Environment-based constants (timeouts, model refs, namespaces)
- Cluster authentication (OC tokens, service account tokens)
- API key management (create, revoke)
- Custom Resource management (apply, delete, get, list, snapshot)
- Inference helpers (send requests, poll for expected status)
- Wait/polling utilities (reconciliation, CR readiness, phase checks)
- CR creation helpers (MaaSAuthPolicy, MaaSSubscription)

Environment variables (all optional unless noted):
  - GATEWAY_HOST: Gateway hostname (required)
  - MAAS_API_BASE_URL: MaaS API URL (auto-derived from GATEWAY_HOST if not set)
  - MAAS_SUBSCRIPTION_NAMESPACE: MaaS CRs namespace (default: models-as-a-service)
  - E2E_MAAS_API_DEPLOYMENT_NAMESPACE: Namespace where maas-api workloads run (default: derived INFRA_NAMESPACE)
  - E2E_CURL_POD_NAMESPACE: Namespace for ephemeral kubectl-run curl probes (default: GATEWAY_NAMESPACE)
  - GATEWAY_NAMESPACE: Gateway namespace (default: openshift-ingress)
  - E2E_TEST_TOKEN_SA_NAMESPACE, E2E_TEST_TOKEN_SA_NAME: SA token source for Prow
  - E2E_TIMEOUT: Request timeout in seconds (default: 45)
  - E2E_RECONCILE_WAIT: Baseline for poll timeouts in seconds (default: 8)
  - E2E_SKIP_TLS_VERIFY: Set to "true" to skip TLS verification
  - E2E_CURL_CA_CONFIGMAP: ConfigMap containing CA bundle for curl pod TLS (default: "" = OpenShift service CA, then SA ca.crt fallback)
  - E2E_CURL_CA_CONFIGMAP_KEY: Key within the CA ConfigMap (default: service-ca.crt)
  - E2E_PYTHON_IMAGE: Python image that runs the gzip test provider of the compressed-response quota tests
    (default: a pinned ubi9/python-312 digest; set it to a mirror on clusters that cannot pull from registry.access.redhat.com)
  - E2E_MODEL_PATH: Path to free model (default: /llm/facebook-opt-125m-simulated)
  - E2E_MODEL_NAME: Model name for API requests (default: facebook/opt-125m)
  - E2E_MODEL_REF: Model ref for CRs (default: facebook-opt-125m-simulated)
  - E2E_MODEL_NAMESPACE: Namespace where models live (default: llm)
  - E2E_SIMULATOR_SUBSCRIPTION: Free-tier subscription (default: simulator-subscription)
  - E2E_PREMIUM_MODEL_REF: Premium model ref (default: premium-simulated-simulated-premium)
  - E2E_PREMIUM_MODEL_NAME: Premium served model name (default: facebook/opt-125m-premium)
  - E2E_PREMIUM_MODEL_PATH: Gateway path for premium model (default: /llm/premium-simulated-simulated-premium)
  - E2E_PREMIUM_SIMULATOR_SUBSCRIPTION: Premium subscription (default: premium-simulator-subscription)
  - E2E_SIMULATOR_ACCESS_POLICY: Simulator auth policy name (default: simulator-access)
  - E2E_UNCONFIGURED_MODEL_REF: Unconfigured model ref (default: e2e-unconfigured-facebook-opt-125m-simulated)
  - E2E_UNCONFIGURED_MODEL_PATH: Path to unconfigured model (default: /llm/e2e-unconfigured-facebook-opt-125m-simulated)
  - E2E_UNCONFIGURED_MODEL_NAME: Unconfigured served model name (default: test/e2e-unconfigured-model)
  - E2E_DISTINCT_MODEL_REF: First distinct model ref (default: e2e-distinct-simulated)
  - E2E_DISTINCT_MODEL_ID: Canonical BBR model ID for first distinct model (default: publishers/{MODEL_NAMESPACE}/models/test/e2e-distinct-model)
  - E2E_DISTINCT_MODEL_2_REF: Second distinct model ref (default: e2e-distinct-2-simulated)
  - E2E_DISTINCT_MODEL_2_ID: Canonical BBR model ID for second distinct model (default: publishers/{MODEL_NAMESPACE}/models/test/e2e-distinct-model-2)
  - E2E_TRLP_TEST_MODEL_REF: TRLP test model ref (default: e2e-trlp-test-simulated)                                                                                                   
  - E2E_TRLP_TEST_MODEL_PATH: Path to TRLP test model (default: /llm/e2e-trlp-test-simulated)
  - E2E_TRLP_TEST_MODEL_ID: Model ID for TRLP test model (default: test/e2e-trlp-test-model)
  - E2E_SLOW_STREAM_MODEL_REF: Paced streaming model ref (default: e2e-slow-stream-simulated)
  - E2E_SLOW_STREAM_MODEL_PATH: Path to paced streaming model (default: /llm/e2e-slow-stream-simulated)
  - E2E_SLOW_STREAM_MODEL_ID: Model ID for paced streaming model (default: test/e2e-slow-stream-model)
  - E2E_GATEWAY_AUTH_POLICY_NAME: Gateway Kuadrant AuthPolicy name (default: maas-gateway-auth)
  - E2E_GATEWAY_PROPAGATION_RETRIES: Retries for empty 401/403 / AUTH_FAILURE / proxy 500/503 (default: 6)
  - E2E_GATEWAY_PROPAGATION_DELAY: Delay between gateway retries in seconds (default: 5)
  - E2E_GATEWAY_ENFORCED_TIMEOUT: Wait for AuthPolicy Accepted+Enforced (default: 180)
  - E2E_GATEWAY_ENFORCED_MISSING_GRACE: Fail early if AuthPolicy CR absent this long (default: 30)
  - E2E_AUTHPOLICY_PHASE_TIMEOUT: MaaSAuthPolicy phase wait (default: 120)
  - E2E_MAAS_SUBSCRIPTION_PHASE_TIMEOUT: MaaSSubscription phase wait (default: 120)
  - E2E_SUBSCRIPTION_INFERENCE_READY_TIMEOUT: Discovery + direct/mirrored TRLP wait (default: 300)
  - E2E_SUBSCRIPTION_TRLP_TIMEOUT: MaaSSubscription mirrored TRLP ready wait (default: 180)
  - E2E_REQUIRE_TRLP_ENFORCED: Gate TRLP waits on Kuadrant Enforced=True (default: false;
    Limitador can leave it False long after the limit is programmed)
  - E2E_OC_TIMEOUT: Per-attempt `oc` process timeout in seconds (default: 60)
  - E2E_OC_RETRY_BUDGET: Wall-clock budget for retrying transient `oc` failures in seconds (default: 180)
"""

import base64
import functools
import json
import logging
import os
import re
import shlex
import subprocess
import time
import uuid
from dataclasses import dataclass
from typing import Any, Callable, Optional

import requests
from urllib3.exceptions import NewConnectionError

log = logging.getLogger(__name__)


@dataclass(frozen=True)
class TokenLimitResult:
    """Evidence collected while consuming a response-accounted token budget."""

    status_codes: list[int]
    success_count: int
    successful_usages: list[dict[str, int]]
    first_429_index: Optional[int]


def openai_usage_from_response(response: requests.Response) -> dict[str, int]:
    """Extract and validate the usage contract used by OpenAI chat completions."""
    try:
        usage = response.json()["usage"]
    except (ValueError, KeyError, TypeError) as exc:
        raise AssertionError(
            f"HTTP 200 response did not contain OpenAI usage: {(response.text or '').strip()[:500]!r}"
        ) from exc
    keys = ("prompt_tokens", "completion_tokens", "total_tokens")
    if any(not isinstance(usage.get(key), int) or usage[key] <= 0 for key in keys):
        raise AssertionError(f"HTTP 200 response has non-positive or invalid usage: {usage!r}")
    if usage["total_tokens"] != usage["prompt_tokens"] + usage["completion_tokens"]:
        raise AssertionError(f"HTTP 200 response has inconsistent usage: {usage!r}")
    return {key: usage[key] for key in keys}


def exercise_until_token_limited(
    request_fn: Callable[[], requests.Response],
    *,
    max_attempts: int,
    interval_seconds: float = 0.1,
    usage_extractor: Callable[[requests.Response], dict[str, int]] = openai_usage_from_response,
    enforcement_timeout_seconds: float = 0,
) -> TokenLimitResult:
    """Require successful metered inference followed by an enforced HTTP 429.

    Any status other than 200 or 429 fails the test; an immediate 429 also
    fails, since it signals a stale counter or unready policy, not exhaustion.
    Past `max_attempts`, keeps sending until `enforcement_timeout_seconds`
    elapses if no 429 has appeared yet: a limiter that trails the policy
    status should not fail the test, only a genuine absence of enforcement.
    """
    if max_attempts < 2:
        raise ValueError("max_attempts must permit a success and a later 429")
    statuses: list[int] = []
    usages: list[dict[str, int]] = []
    first_429: Optional[int] = None
    deadline = time.time() + enforcement_timeout_seconds

    index = 0
    pending_confirmation = False
    while pending_confirmation or index < max_attempts or (first_429 is None and time.time() < deadline):
        was_pending = pending_confirmation
        response = request_fn()
        statuses.append(response.status_code)
        if response.status_code == 200:
            if first_429 is not None:
                raise AssertionError(
                    f"HTTP 200 after token-limit 429; status sequence={statuses}; "
                    f"body={(response.text or '').strip()[:500]!r}"
                )
            usages.append(usage_extractor(response))
        elif response.status_code == 429:
            response_text = (response.text or "").lower()
            is_rate_limit_error = any(
                keyword in response_text for keyword in ("rate", "limit", "quota", "too many")
            )
            is_subscription_error = "subscription" in response_text and not is_rate_limit_error
            if is_subscription_error:
                raise AssertionError(
                    "Expected a rate-limit 429, not a subscription failure; "
                    f"status sequence={statuses}; body={(response.text or '').strip()[:500]!r}"
                )
            if first_429 is None:
                first_429 = index
        else:
            raise AssertionError(
                f"Unexpected HTTP {response.status_code} while exercising token limit; "
                f"status sequence={statuses}; body={(response.text or '').strip()[:500]!r}"
            )
        index += 1
        if was_pending:
            break
        if first_429 is not None:
            # Confirm enforcement with exactly one additional request.
            pending_confirmation = True
        if interval_seconds:
            time.sleep(interval_seconds)

    result = TokenLimitResult(statuses, len(usages), usages, first_429)
    log.info("Token-limit exercise statuses=%s successful_usage=%s", statuses, usages)
    if not usages:
        raise AssertionError(f"Received 429 before any successful metered inference; statuses={statuses}")
    if first_429 is None:
        total = sum(usage["total_tokens"] for usage in usages)
        raise AssertionError(
            f"No HTTP 429 within {max_attempts} attempts "
            f"(enforcement_timeout_seconds={enforcement_timeout_seconds}); statuses={statuses}; "
            f"observed_total_tokens={total}"
        )
    return result


def create_reencrypt_route(
    *,
    name: str,
    namespace: str,
    service_name: str,
    target_port: Any,
    hostname: Optional[str] = None,
    require_signing_ca: bool = False,
    labels: Optional[dict[str, str]] = None,
) -> dict:
    """Create a Route that re-encrypts traffic to an HTTPS Service backend.

    ``require_signing_ca`` fails fast instead of falling back to OpenShift's
    default backend validation.
    """
    ca_bundle = _fetch_openshift_service_ca()
    if require_signing_ca and not ca_bundle:
        raise RuntimeError("OpenShift service signing CA bundle is required for this re-encrypt Route")
    spec: dict[str, Any] = {
        "to": {"kind": "Service", "name": service_name, "weight": 100},
        "port": {"targetPort": target_port},
        "tls": {"termination": "reencrypt", "insecureEdgeTerminationPolicy": "Redirect"},
    }
    if hostname:
        spec["host"] = hostname
    if ca_bundle:
        spec["tls"]["destinationCACertificate"] = ca_bundle
    route = {
        "apiVersion": "route.openshift.io/v1",
        "kind": "Route",
        "metadata": {"name": name, "namespace": namespace, "labels": labels or {}},
        "spec": spec,
    }
    _apply_cr(route)
    return route


def wait_for_route_admitted(
    name: str,
    namespace: Optional[str] = None,
    *,
    timeout: int = 60,
    interval: int = 3,
) -> dict:
    """Wait for an OpenShift Route admission and return its admitted object.

    Omitting ``namespace`` preserves the historical multitenancy helper API,
    which watches the gateway namespace.
    """
    namespace = namespace or GATEWAY_NAMESPACE
    deadline = time.time() + timeout
    last_status: Any = None
    while time.time() < deadline:
        route = _get_cr("route", name, namespace)
        if route:
            ingress = (route.get("status") or {}).get("ingress") or []
            for entry in ingress:
                conditions = {c.get("type"): c.get("status") for c in entry.get("conditions") or []}
                if conditions.get("Admitted") == "True":
                    return route
            last_status = route.get("status")
        time.sleep(interval)
    raise TimeoutError(f"Route {namespace}/{name} was not admitted within {timeout}s: {last_status}")


# ---------------------------------------------------------------------------
# Constants (override with env vars)
# ---------------------------------------------------------------------------
TIMEOUT = int(os.environ.get("E2E_TIMEOUT", "45"))
RECONCILE_WAIT = int(os.environ.get("E2E_RECONCILE_WAIT", "8"))
TLS_VERIFY = os.environ.get("E2E_SKIP_TLS_VERIFY", "").lower() != "true"
MODEL_PATH = os.environ.get("E2E_MODEL_PATH", "/llm/facebook-opt-125m-simulated")
MODEL_NAME = os.environ.get("E2E_MODEL_NAME", "facebook/opt-125m")
MODEL_REF = os.environ.get("E2E_MODEL_REF", "facebook-opt-125m-simulated")
MODEL_NAMESPACE = os.environ.get("E2E_MODEL_NAMESPACE", "llm")
# Canonical BBR model ID as returned by GET /v1/models (publishers/{namespace}/models/{spec.model.name}).
# Clients must use this form in the "model" field when targeting the BBR gateway endpoint.
MODEL_CANONICAL_ID = os.environ.get("E2E_MODEL_CANONICAL_ID", f"publishers/{MODEL_NAMESPACE}/models/{MODEL_NAME}")
DEPLOYMENT_NAMESPACE = os.environ.get("DEPLOYMENT_NAMESPACE", "opendatahub")
# Kuadrant gateway AuthPolicy that Authorino enforces for maas-api + model routes.
GATEWAY_AUTH_POLICY_NAME = os.environ.get("E2E_GATEWAY_AUTH_POLICY_NAME", "maas-gateway-auth")
# Empty 401/403 / Authorino AUTH_FAILURE / proxy-style 500/503 while Envoy catches up.
GATEWAY_PROPAGATION_RETRIES = int(os.environ.get("E2E_GATEWAY_PROPAGATION_RETRIES", "6"))
GATEWAY_PROPAGATION_DELAY = int(os.environ.get("E2E_GATEWAY_PROPAGATION_DELAY", "5"))
# Wait for maas-gateway-auth Accepted+Enforced before minting keys / calling maas-api.
# 180s covers AuthConfig backlog after heavy MaaSAuthPolicy churn in Konflux e2e.
GATEWAY_ENFORCED_TIMEOUT = int(os.environ.get("E2E_GATEWAY_ENFORCED_TIMEOUT", "180"))
# If the AuthPolicy CR is missing this long, fail fast (misconfigured name/namespace)
# instead of burning the full GATEWAY_ENFORCED_TIMEOUT.
GATEWAY_ENFORCED_MISSING_GRACE = int(os.environ.get("E2E_GATEWAY_ENFORCED_MISSING_GRACE", "30"))
# Controller reconcile under pytest-xdist load; 120s matches parallel CI (run_e2e_tests.sh).
AUTHPOLICY_PHASE_TIMEOUT = int(os.environ.get("E2E_AUTHPOLICY_PHASE_TIMEOUT", "120"))
MAAS_SUBSCRIPTION_PHASE_TIMEOUT = int(os.environ.get("E2E_MAAS_SUBSCRIPTION_PHASE_TIMEOUT", "120"))
# Parallel group-test can backlog Kuadrant TRLP reconciliation; 180s flaked on worker tenants.
SUBSCRIPTION_INFERENCE_READY_TIMEOUT = int(
    os.environ.get("E2E_SUBSCRIPTION_INFERENCE_READY_TIMEOUT", "300")
)
SUBSCRIPTION_TRLP_STATUS_TIMEOUT = int(os.environ.get("E2E_SUBSCRIPTION_TRLP_TIMEOUT", "180"))
# Limitador can leave a TokenRateLimitPolicy at Enforced=False ("waiting for
# [Limitador]") long after the gateway is serving the limit. Gating waits on
# that condition measures Kuadrant's status writer, not MaaS behaviour, so it is
# off by default. Set E2E_REQUIRE_TRLP_ENFORCED=true to restore the old gate.
REQUIRE_TRLP_ENFORCED = os.environ.get("E2E_REQUIRE_TRLP_ENFORCED", "").lower() == "true"
# Rate-limit tests cannot lean on the Enforced gate above, so they wait for the
# effect instead: keep sending past the planned request count until the limiter
# refuses a request, and only then call it a failure. Covers Limitador lagging
# the policy status by a few seconds.
RATE_LIMIT_ENFORCEMENT_TIMEOUT = int(os.environ.get("E2E_RATE_LIMIT_ENFORCEMENT_TIMEOUT", "60"))
# Authorino caches maas-api lookups for --metadata-cache-ttl (60s by default),
# so access changes can lag for a credential that already passed.
AUTH_CACHE_TIMEOUT = int(os.environ.get("E2E_AUTH_CACHE_TIMEOUT", "90"))
OC_TIMEOUT = int(os.environ.get("E2E_OC_TIMEOUT", "60"))
# An API server blip (TLS handshake timeout, admission webhook unreachable while
# maas-controller restarts) must not fail a test or skip a teardown delete.
OC_RETRY_BUDGET = int(os.environ.get("E2E_OC_RETRY_BUDGET", "180"))


def _derive_infra_namespace(controller_namespace: str) -> str:
    if controller_namespace == "redhat-ods-applications":
        return "redhat-ai-gateway-infra"
    if controller_namespace == "opendatahub":
        return "odh-ai-gateway-infra"
    return controller_namespace


def _resolve_maas_api_deployment_namespace() -> str:
    explicit_namespace = os.environ.get("E2E_MAAS_API_DEPLOYMENT_NAMESPACE")
    if explicit_namespace:
        return explicit_namespace

    infra_namespace = os.environ.get("INFRA_NAMESPACE")
    if infra_namespace is None or infra_namespace == "AUTO":
        return _derive_infra_namespace(DEPLOYMENT_NAMESPACE)
    if infra_namespace == "":
        return DEPLOYMENT_NAMESPACE
    return infra_namespace


# Infrastructure namespace where maas-api workloads run.
MAAS_API_DEPLOYMENT_NAMESPACE = _resolve_maas_api_deployment_namespace()
GATEWAY_NAMESPACE = os.environ.get("GATEWAY_NAMESPACE", "openshift-ingress")
# Ephemeral curl probes run from the deployment namespace (where the UI runs),
# matching the real traffic path for internal endpoints like /v1/tenants.
E2E_CURL_POD_NAMESPACE = os.environ.get("E2E_CURL_POD_NAMESPACE", DEPLOYMENT_NAMESPACE)
E2E_CURL_IMAGE = os.environ.get("E2E_CURL_IMAGE", "registry.access.redhat.com/ubi9/ubi-minimal:9.5")
# Pinned llm-d-inference-sim used by LLMInferenceService fixtures (and the
# tenant external model quota test's dedicated provider): --mode random
# responses carry usage.total_tokens; --mode echo responses do not.
LLM_D_INFERENCE_SIM_IMAGE = (
    "ghcr.io/llm-d/llm-d-inference-sim@"
    "sha256:c6838d8616c9818f4cdb0e9ef7597e483a71c081b869d34c7eafac1481d76c60"
)
# Echo-mode models created by _create_llmis use the tag the echo fixtures pin;
# docs/samples/models/echo-simulator/model.yaml says why random mode can't.
LLM_D_INFERENCE_SIM_ECHO_IMAGE = "ghcr.io/llm-d/llm-d-inference-sim:v0.9.0"
# Runs the standard-library provider the compressed-response quota test deploys
# (tests/gzip_usage_provider.py). Pinned to the multi-arch digest of ubi9/python-312.
E2E_PYTHON_IMAGE = os.environ.get(
    "E2E_PYTHON_IMAGE",
    "registry.access.redhat.com/ubi9/python-312@"
    "sha256:2efa5e6b314025805f2add5ec53922f98872dfa545d5ec330d3e86dd52df63c2",
)
E2E_CURL_CA_CONFIGMAP = os.environ.get("E2E_CURL_CA_CONFIGMAP", "")
E2E_CURL_CA_CONFIGMAP_KEY = os.environ.get("E2E_CURL_CA_CONFIGMAP_KEY", "service-ca.crt")
SIMULATOR_SUBSCRIPTION = os.environ.get("E2E_SIMULATOR_SUBSCRIPTION", "simulator-subscription")
PREMIUM_MODEL_REF = os.environ.get("E2E_PREMIUM_MODEL_REF", "premium-simulated-simulated-premium")
PREMIUM_MODEL_NAME = os.environ.get("E2E_PREMIUM_MODEL_NAME", "facebook/opt-125m-premium")
PREMIUM_MODEL_PATH = os.environ.get("E2E_PREMIUM_MODEL_PATH", "/llm/premium-simulated-simulated-premium")
PREMIUM_MODEL_CANONICAL_ID = os.environ.get(
    "E2E_PREMIUM_MODEL_CANONICAL_ID",
    f"publishers/{MODEL_NAMESPACE}/models/{PREMIUM_MODEL_NAME}",
)
PREMIUM_SIMULATOR_SUBSCRIPTION = os.environ.get("E2E_PREMIUM_SIMULATOR_SUBSCRIPTION", "premium-simulator-subscription")
ECHO_MODEL_REF = os.environ.get("E2E_ECHO_MODEL_REF", "echo-simulator")
ECHO_MODEL_NAME = os.environ.get("E2E_ECHO_MODEL_NAME", "test/e2e-echo-model")
ECHO_MODEL_PATH = os.environ.get("E2E_ECHO_MODEL_PATH", "/llm/echo-simulator")
ECHO_MODEL_CANONICAL_ID = os.environ.get(
    "E2E_ECHO_MODEL_CANONICAL_ID",
    f"publishers/{MODEL_NAMESPACE}/models/{ECHO_MODEL_NAME}",
)
SIMULATOR_ACCESS_POLICY = os.environ.get("E2E_SIMULATOR_ACCESS_POLICY", "simulator-access")
UNCONFIGURED_MODEL_REF = os.environ.get("E2E_UNCONFIGURED_MODEL_REF", "e2e-unconfigured-facebook-opt-125m-simulated")
UNCONFIGURED_MODEL_PATH = os.environ.get("E2E_UNCONFIGURED_MODEL_PATH", "/llm/e2e-unconfigured-facebook-opt-125m-simulated")
UNCONFIGURED_MODEL_NAME = os.environ.get("E2E_UNCONFIGURED_MODEL_NAME", "test/e2e-unconfigured-model")
DISTINCT_MODEL_REF = os.environ.get("E2E_DISTINCT_MODEL_REF", "e2e-distinct-simulated")
# Canonical BBR form: publishers/{namespace}/models/{spec.model.name}
DISTINCT_MODEL_ID = os.environ.get("E2E_DISTINCT_MODEL_ID", f"publishers/{MODEL_NAMESPACE}/models/test/e2e-distinct-model")
DISTINCT_MODEL_2_REF = os.environ.get("E2E_DISTINCT_MODEL_2_REF", "e2e-distinct-2-simulated")
DISTINCT_MODEL_2_ID = os.environ.get("E2E_DISTINCT_MODEL_2_ID", f"publishers/{MODEL_NAMESPACE}/models/test/e2e-distinct-model-2")
TRLP_TEST_MODEL_REF = os.environ.get("E2E_TRLP_TEST_MODEL_REF", "e2e-trlp-test-simulated")
TRLP_TEST_MODEL_PATH = os.environ.get("E2E_TRLP_TEST_MODEL_PATH", "/llm/e2e-trlp-test-simulated")
TRLP_TEST_MODEL_ID = os.environ.get("E2E_TRLP_TEST_MODEL_ID", "test/e2e-trlp-test-model")
EMBEDDING_MODEL_REF = os.environ.get("E2E_EMBEDDING_MODEL_REF", "e2e-embedding-simulated")
EMBEDDING_MODEL_PATH = os.environ.get("E2E_EMBEDDING_MODEL_PATH", "/llm/e2e-embedding-simulated")
EMBEDDING_MODEL_NAME = os.environ.get("E2E_EMBEDDING_MODEL_NAME", "test/e2e-embedding-model")
EMBEDDING_MODEL_CANONICAL_ID = os.environ.get(
    "E2E_EMBEDDING_MODEL_CANONICAL_ID",
    f"publishers/{MODEL_NAMESPACE}/models/{EMBEDDING_MODEL_NAME}",
)
# Paced simulator (fixtures/slow-stream): 2s to first token, then 100ms/token.
SLOW_STREAM_MODEL_REF = os.environ.get("E2E_SLOW_STREAM_MODEL_REF", "e2e-slow-stream-simulated")
SLOW_STREAM_MODEL_PATH = os.environ.get("E2E_SLOW_STREAM_MODEL_PATH", "/llm/e2e-slow-stream-simulated")
SLOW_STREAM_MODEL_ID = os.environ.get("E2E_SLOW_STREAM_MODEL_ID", "test/e2e-slow-stream-model")
JSON_BBR_MODEL_REF = os.environ.get("E2E_JSON_BBR_MODEL_REF", "e2e-rerank-simulated")
JSON_BBR_MODEL_PATH = os.environ.get("E2E_JSON_BBR_MODEL_PATH", "/llm/e2e-rerank-simulated")
JSON_BBR_MODEL_NAME = os.environ.get("E2E_JSON_BBR_MODEL_NAME", "test/e2e-rerank-model")
JSON_BBR_MODEL_CANONICAL_ID = os.environ.get(
    "E2E_JSON_BBR_MODEL_CANONICAL_ID",
    f"publishers/{MODEL_NAMESPACE}/models/{JSON_BBR_MODEL_NAME}",
)
RERANK_MODEL_REF = os.environ.get("E2E_RERANK_MODEL_REF", JSON_BBR_MODEL_REF)
RERANK_MODEL_PATH = os.environ.get("E2E_RERANK_MODEL_PATH", JSON_BBR_MODEL_PATH)
RERANK_MODEL_NAME = os.environ.get("E2E_RERANK_MODEL_NAME", JSON_BBR_MODEL_NAME)
if os.environ.get("E2E_RERANK_MODEL_CANONICAL_ID"):
    RERANK_MODEL_CANONICAL_ID = os.environ["E2E_RERANK_MODEL_CANONICAL_ID"]
elif (
    os.environ.get("E2E_RERANK_MODEL_REF") is not None
    or os.environ.get("E2E_RERANK_MODEL_NAME") is not None
):
    RERANK_MODEL_CANONICAL_ID = (
        f"publishers/{MODEL_NAMESPACE}/models/{RERANK_MODEL_NAME}"
    )
else:
    RERANK_MODEL_CANONICAL_ID = JSON_BBR_MODEL_CANONICAL_ID

# ---------------------------------------------------------------------------
# Environment / URL helpers
# ---------------------------------------------------------------------------

def _ns():
    """Default MaaS subscription namespace."""
    return os.environ.get("MAAS_SUBSCRIPTION_NAMESPACE", "models-as-a-service")


def _gateway_url():
    host = os.environ.get("GATEWAY_HOST", "")
    if not host:
        raise RuntimeError("GATEWAY_HOST env var is required")
    scheme = "http" if os.environ.get("INSECURE_HTTP", "").lower() == "true" else "https"
    return f"{scheme}://{host}"


_SA_CA_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
_CUSTOM_CA_PATH = "/tmp/ca-bundle.crt"


@functools.lru_cache(maxsize=1)
def _fetch_openshift_service_ca() -> Optional[str]:
    return _fetch_openshift_service_ca_before_deadline(None)


def _fetch_openshift_service_ca_before_deadline(deadline: float | None) -> Optional[str]:
    """Try to fetch the OpenShift service-serving CA bundle.

    On OpenShift clusters, service-serving certificates are signed by a
    dedicated CA that differs from the Kubernetes API server CA.  The
    canonical source is the ``signing-cabundle`` ConfigMap in the
    ``openshift-service-ca`` namespace.

    The result is cached for the lifetime of the test session because the
    service-serving CA does not change during a run.
    """
    tpl = '{{index .data "ca-bundle.crt"}}'
    try:
        result = subprocess.run(
            ["kubectl", "get", "configmap", "signing-cabundle",
             "-n", "openshift-service-ca",
             "-o", f"go-template={tpl}"],
            capture_output=True, text=True,
            timeout=_timeout_before_deadline(deadline, 15),
        )
        if result.returncode == 0 and result.stdout.strip():
            return result.stdout
    except (subprocess.TimeoutExpired, TimeoutError):
        log.warning(
            "Timed out fetching signing-cabundle from openshift-service-ca; "
            "will fall back to service-account CA"
        )
    return None


def get_curl_ca_bundle(namespace: str, deadline: float | None = None) -> tuple[str, Optional[str]]:
    """Determine the CA cert path and optional content for curl TLS verification.

    Resolution order:
    1. If ``E2E_CURL_CA_CONFIGMAP`` is set, fetch that ConfigMap from *namespace*.
    2. Otherwise, try the OpenShift service-serving CA (``signing-cabundle``
       in ``openshift-service-ca``).
    3. Fall back to the service-account CA already mounted in the pod.

    Returns:
        (ca_cert_path_inside_pod, ca_bundle_content_or_None)
    """
    if E2E_CURL_CA_CONFIGMAP:
        tpl = '{{index .data "' + E2E_CURL_CA_CONFIGMAP_KEY + '"}}'
        try:
            result = subprocess.run(
                ["kubectl", "get", "configmap", E2E_CURL_CA_CONFIGMAP,
                 "-n", namespace, "-o", f"go-template={tpl}"],
                capture_output=True, text=True,
                timeout=_timeout_before_deadline(deadline, 15),
            )
        except (subprocess.TimeoutExpired, TimeoutError):
            log.warning(
                "Timed out fetching E2E_CURL_CA_CONFIGMAP=%s in namespace %s, falling back to SA CA",
                E2E_CURL_CA_CONFIGMAP, namespace,
            )
            return _SA_CA_PATH, None
        if result.returncode == 0 and result.stdout.strip():
            return _CUSTOM_CA_PATH, result.stdout

        log.warning(
            "E2E_CURL_CA_CONFIGMAP=%s not found in namespace %s, falling back to SA CA",
            E2E_CURL_CA_CONFIGMAP, namespace,
        )
        return _SA_CA_PATH, None

    if deadline is None:
        ca_content = _fetch_openshift_service_ca()
    else:
        ca_content = _fetch_openshift_service_ca_before_deadline(deadline)
    if ca_content:
        return _CUSTOM_CA_PATH, ca_content

    log.warning(
        "No service-serving CA found; falling back to service-account CA at %s "
        "(this uses the API-server CA which may not verify service-serving TLS certificates)",
        _SA_CA_PATH,
    )
    return _SA_CA_PATH, None


def _write_ca_to_pod(
    pod_name: str,
    namespace: str,
    ca_content: str,
    deadline: float | None,
) -> None:
    """Write CA bundle content into an ephemeral curl pod at _CUSTOM_CA_PATH."""
    subprocess.run(
        ["kubectl", "exec", "-i", pod_name, "-n", namespace,
         "--", "sh", "-c", f"cat > {_CUSTOM_CA_PATH}"],
        input=ca_content,
        capture_output=True,
        text=True,
        timeout=_timeout_before_deadline(deadline, 15),
        check=True,
    )


def kubectl_curl(
    url: str,
    *,
    method: str = "GET",
    headers: dict = None,
    json_body: dict = None,
    namespace: str = None,
    attempts: int = 2,
    max_duration: float | None = None,
) -> tuple[int, str]:
    """Execute an HTTP request from inside the cluster via kubectl exec.

    The pod is created without credentials in its spec.  Credentials
    (headers, request body) are passed only via stdin to ``kubectl exec -i``
    so that they never appear in the Pod object stored in the Kubernetes API.

    An infrastructure failure (``status_code == 0``) is retried with a fresh
    pod: with several workers probing at once the API server sporadically
    stalls an exec stream past its timeout, and the probes that use this helper
    are reads (validate a key, resolve a subscription) that are safe to repeat.

    Args:
        url: Target URL (must be reachable from within the cluster).
        method: HTTP method (default: GET).
        headers: Optional HTTP headers (e.g. Authorization).
        json_body: Optional JSON body (implicitly switches method to POST
            when *method* is still the default ``GET``).
        namespace: Kubernetes namespace for the ephemeral curl pod
            (default: ``E2E_CURL_POD_NAMESPACE``).
        attempts: How many probe attempts to allow before returning ``0``.
        max_duration: Optional wall-clock duration in seconds for all attempts.
        Pod cleanup has a separate best-effort timeout.

    Returns:
        ``(status_code, response_body)``.  *status_code* is ``0`` when every
        attempt failed for infrastructure reasons.
    """
    namespace = namespace or os.environ.get(
        "E2E_CURL_POD_NAMESPACE", E2E_CURL_POD_NAMESPACE,
    )
    status_code, body = 0, ""
    deadline = time.monotonic() + max_duration if max_duration is not None else None
    for attempt in range(1, attempts + 1):
        if deadline is not None and time.monotonic() >= deadline:
            break
        status_code, body = _kubectl_curl_once(
            url,
            method=method,
            headers=headers,
            json_body=json_body,
            namespace=namespace,
            deadline=deadline,
        )
        if status_code:
            return status_code, body
        if attempt < attempts:
            log.warning(
                "kubectl curl probe of %s failed (attempt %d/%d); retrying with a fresh pod",
                url, attempt, attempts,
            )
            sleep_duration = 2
            if deadline is not None:
                sleep_duration = min(2, deadline - time.monotonic())
                if sleep_duration <= 0:
                    break
            time.sleep(sleep_duration)
    return status_code, body


def _kubectl_curl_once(
    url: str,
    *,
    method: str,
    headers: dict | None,
    json_body: dict | None,
    namespace: str,
    deadline: float | None,
) -> tuple[int, str]:
    """One ephemeral-pod probe for :func:`kubectl_curl`; ``0`` on any failure."""
    pod_name = f"test-curl-{os.getpid()}-{uuid.uuid4().hex[:6]}"
    try:
        ca_cert_path, ca_bundle_content = get_curl_ca_bundle(namespace, deadline)
    except Exception as error:
        log.error("kubectl curl CA lookup failed: %s", error)
        return 0, str(error)

    try:
        # 1. Create an ephemeral pod (no credentials in spec)
        create_timeout = _timeout_before_deadline(deadline, 30)
        create_cmd = [
            "kubectl", "run", pod_name,
            "--restart=Never",
            f"--image={E2E_CURL_IMAGE}",
            "-n", namespace,
            "--labels=maas-api-e2e-probe=true",
            "--command", "--", "sleep", "300",
        ]
        subprocess.run(
            create_cmd,
            capture_output=True,
            text=True,
            timeout=create_timeout,
            check=True,
        )

        # 2. Wait for pod readiness
        wait_timeout = _timeout_before_deadline(deadline, 45)
        wait_cmd = [
            "kubectl", "wait", "--for=condition=Ready",
            f"pod/{pod_name}", "-n", namespace, "--timeout=30s",
        ]
        subprocess.run(
            wait_cmd,
            capture_output=True,
            text=True,
            timeout=wait_timeout,
            check=True,
        )

        # 2.5. Write custom CA bundle into the pod if configured
        if ca_bundle_content:
            _write_ca_to_pod(pod_name, namespace, ca_bundle_content, deadline)

        # 3. Build a shell script that reads credentials from stdin
        script_lines = []
        stdin_lines = []

        if headers:
            for i, (key, value) in enumerate(headers.items()):
                script_lines.append(f"IFS= read -r HDR{i}")
                stdin_lines.append(f"{key}: {value}")

        # If a JSON body is provided, read it from remaining stdin
        if json_body is not None:
            script_lines.append("BODY=$(cat)")

        effective_method = method
        if json_body is not None and effective_method == "GET":
            effective_method = "POST"

        curl_parts = [
            "curl", "-s", "--proto", "=https",
            "--cacert", ca_cert_path, "-m", "10",
        ]
        if effective_method != "GET":
            curl_parts.extend(["-X", effective_method])
        if headers:
            for i in range(len(headers)):
                curl_parts.append(f'-H "$HDR{i}"')
        if json_body is not None:
            has_ct = any(k.lower() == "content-type" for k in (headers or {}))
            if not has_ct:
                curl_parts.append('-H "Content-Type: application/json"')
            curl_parts.append('-d "$BODY"')
        curl_parts.append('-w "\\nHTTP_CODE:%{http_code}"')
        curl_parts.append(shlex.quote(url))

        script_lines.append(" ".join(curl_parts))
        script = "\n".join(script_lines)

        # Compose stdin: header lines followed by JSON body
        if json_body is not None:
            stdin_lines.append(json.dumps(json_body))
        stdin_data = "\n".join(stdin_lines) + "\n" if stdin_lines else None

        # 4. Execute via kubectl exec -i; credentials travel through stdin
        exec_cmd = [
            "kubectl", "exec", "-i", pod_name, "-n", namespace,
            "--", "sh", "-c", script,
        ]
        result = subprocess.run(
            exec_cmd,
            capture_output=True,
            text=True,
            timeout=_timeout_before_deadline(deadline, 60),
            input=stdin_data,
        )

        # 5. Parse status code from output
        output = result.stdout
        if "HTTP_CODE:" in output:
            body, code_line = output.rsplit("HTTP_CODE:", 1)
            match = re.search(r"(\d{3})", code_line)
            if match:
                return int(match.group(1)), body.strip()
            log.error("Could not parse HTTP code from: %s", code_line)
            return 0, body.strip()
        log.error("kubectl exec failed (returncode=%d)", result.returncode)
        log.error("stdout: %s", output[:500])
        log.error("stderr: %s", result.stderr[:500])
        return 0, output
    except Exception as e:
        log.error("kubectl curl failed: %s", e)
        return 0, str(e)
    finally:
        # Best-effort: a slow API server here must not replace the probe result.
        delete_cmd = [
            "kubectl", "delete", "pod", pod_name, "-n", namespace,
            "--grace-period=0", "--force", "--wait=false",
        ]
        try:
            subprocess.run(delete_cmd, capture_output=True, text=True, timeout=15)
        except subprocess.TimeoutExpired:
            log.warning("Timed out deleting curl pod %s/%s; leaving it behind", namespace, pod_name)


def _timeout_before_deadline(deadline: float | None, default_timeout: float) -> float:
    if deadline is None:
        return default_timeout
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError("kubectl curl deadline expired")
    return min(default_timeout, remaining)


def _maas_api_url():
    """Get the MaaS API base URL for API key operations."""
    url = os.environ.get("MAAS_API_BASE_URL", "")
    if not url:
        host = os.environ.get("GATEWAY_HOST", "")
        if not host:
            raise RuntimeError("MAAS_API_BASE_URL or GATEWAY_HOST env var is required")
        scheme = "http" if os.environ.get("INSECURE_HTTP", "").lower() == "true" else "https"
        url = f"{scheme}://{host}/maas-api"
    return url


# ---------------------------------------------------------------------------
# Authentication helpers
# ---------------------------------------------------------------------------

def _decode_jwt_payload(token: str) -> Optional[dict]:
    """Decode JWT payload (no verification, for debugging). Returns claims dict or None."""
    try:
        parts = token.split(".")
        if len(parts) != 3:
            return None
        payload_b64 = parts[1]
        payload_b64 += "=" * (4 - len(payload_b64) % 4)
        payload_bytes = base64.urlsafe_b64decode(payload_b64)
        return json.loads(payload_bytes)
    except Exception:
        return None


def _create_sa_token(sa_name, namespace=None, duration="10m"):
    namespace = namespace or _ns()
    sa_result = subprocess.run(
        ["oc", "create", "sa", sa_name, "-n", namespace], capture_output=True, text=True
    )
    if sa_result.returncode != 0 and "already exists" not in sa_result.stderr:
        raise RuntimeError(f"Failed to create SA {sa_name}: {sa_result.stderr}")
    result = subprocess.run(
        ["oc", "create", "token", sa_name, "-n", namespace, f"--duration={duration}"],
        capture_output=True, text=True,
    )
    token = result.stdout.strip()
    if not token:
        raise RuntimeError(f"Could not create token for SA {sa_name}: {result.stderr}")
    return token


def _delete_sa(sa_name, namespace=None):
    """Delete a service account (best-effort, for cleanup)."""
    namespace = namespace or _ns()
    result = subprocess.run(
        ["oc", "delete", "sa", sa_name, "-n", namespace, "--ignore-not-found"],
        capture_output=True,
        text=True,
        timeout=30,
    )
    if result.returncode != 0:
        log.warning(
            "Failed to delete serviceaccount/%s in %s: %s",
            sa_name,
            namespace,
            result.stderr.strip(),
        )


def _sa_to_user(sa_name, namespace=None):
    """Convert service account name to Kubernetes user principal."""
    namespace = namespace or _ns()
    return f"system:serviceaccount:{namespace}:{sa_name}"


def _get_cluster_token():
    """Get OC token for API key management operations (not for inference).

    Priority:
      1. TOKEN env var (set by prow script for regular user)
      2. E2E_TEST_TOKEN_SA_* env vars (for SA-based tokens)
      3. oc whoami -t (fallback for local testing)
    """
    token = os.environ.get("TOKEN", "")
    if token:
        log.info("Using TOKEN env var for API key operations")
        return token

    sa_ns = os.environ.get("E2E_TEST_TOKEN_SA_NAMESPACE")
    sa_name = os.environ.get("E2E_TEST_TOKEN_SA_NAME")
    if sa_ns and sa_name:
        token = _create_sa_token(sa_name, namespace=sa_ns)
    else:
        token_result = subprocess.run(["oc", "whoami", "-t"], capture_output=True, text=True)
        token = token_result.stdout.strip() if token_result.returncode == 0 else ""
        if not token:
            raise RuntimeError("Could not get cluster token via `oc whoami -t`; run with oc login first")
    claims = _decode_jwt_payload(token)
    if claims:
        safe_keys = {k: v for k, v in claims.items() if k in ("iss", "aud", "exp", "iat")}
        log.debug("Token claims (non-sensitive): %s", json.dumps(safe_keys))
    return token


# ---------------------------------------------------------------------------
# API Key Management
# ---------------------------------------------------------------------------

GATEWAY_GENERIC_DENIAL = {"message": "Access denied", "type": "authorization_error", "code": 403}


def _is_generic_gateway_denial(response) -> bool:
    """True for the gateway AuthPolicy's 403 body when maas-api gave no reason.

    The body is sent for every denial without a subscription selection
    (rejected API key, maas-api unreachable, any denial off a model route),
    which used to get an empty body and was retried. It is also sent for
    model-route denials maas-api gave no reason for, such as
    ``accessAllowed: false``, which already got it and are now retried too.
    """
    if response.status_code != 403:
        return False
    try:
        return response.json() == {"error": GATEWAY_GENERIC_DENIAL}
    except ValueError:
        return False


def _is_transient_gateway_response(response, *, auth_denial_is_transient=True) -> bool:
    """True when the gateway/Authorino response is a known propagation flake.

    Retryable signals:
    - Empty 401/403: Envoy has not loaded the AuthPolicy yet (common after
      MaaSAuthPolicy churn; some gateways return 401 instead of 403).
    - 403 with the generic gateway deny body (``_is_generic_gateway_denial``):
      the tenant's maas-api is not answering yet, or a denial maas-api gave no
      reason for has not caught up with a MaaSAuthPolicy change. Pass
      ``auth_denial_is_transient=False`` for negative tests where a denial is
      the expected answer: retrying there only burns the retry budget and
      pollutes the flake report with denials that were never flaky.
    - 500 with AUTH_FAILURE: Authorino race while AuthConfig is updating.
    - Empty, plain-text, or HTML proxy 500/503 ("Internal Server Error",
      "Service Unavailable", "Application is not available"): Envoy/router
      failure while upstream or auth filters are mid-reload. Distinct from
      maas-api JSON errors like {"error":"Failed to create API key"}.
    - Envoy/Istio route failure text ("upstream connect error", "no healthy
      upstream"): the dataplane has no ready endpoint yet. Always a reload or
      rollout artifact, never a maas-api response.
    """
    body = (response.text or "").strip()
    if response.status_code in (401, 403) and (not body or _is_generic_gateway_denial(response)):
        return auth_denial_is_transient
    if response.status_code not in (500, 502, 503):
        return False
    if "AUTH_FAILURE" in body:
        return True
    if not body or body in (
        "Internal Server Error",
        "Internal Server Error.",
        "Service Unavailable",
        "Service Unavailable.",
        "Bad Gateway",
        "Bad Gateway.",
    ):
        return True
    if body.startswith("<") and any(
        marker in body
        for marker in (
            "Internal Server Error",
            "Service Unavailable",
            "Bad Gateway",
            "Application is not available",
        )
    ):
        return True
    if body.startswith("upstream connect error") or body.startswith("no healthy upstream"):
        return True
    return False


# One JSONL line per transient retry, written by whichever xdist worker hit it.
# The session report (conftest.pytest_terminal_summary) aggregates them so each
# CI run yields a flake rate instead of an anecdote.
_TRANSIENT_RETRY_LOG_ENV = "ARTIFACTS_DIR"


def _transient_body_kind(response) -> str:
    """Classify a transient body without recording it.

    These artifacts are uploaded from CI, so the report carries the category
    and never the body: an error page is not where a leaked header or token
    should surface. The categories are the ones the classifier accepts.
    """
    body = (getattr(response, "text", "") or "").strip()
    if not body:
        return "empty"
    if "AUTH_FAILURE" in body:
        return "auth_failure"
    if body.startswith("upstream connect error"):
        return "upstream_connect_error"
    if body.startswith("no healthy upstream"):
        return "no_healthy_upstream"
    if body.startswith("<"):
        return "html_error_page"
    if _is_generic_gateway_denial(response):
        return "generic_denial"
    if "\n" not in body and len(body) <= 64:
        return "plaintext"
    return "other"


def _record_transient_retry(response, attempt: int, retries: int) -> None:
    """Account for a retried transient response, per running test."""
    nodeid = (os.environ.get("PYTEST_CURRENT_TEST") or "<session>").split(" ")[0]
    entry = {
        "test": nodeid,
        "status": getattr(response, "status_code", 0),
        "body_kind": _transient_body_kind(response),
        "attempt": attempt,
        "retries": retries,
        "ts": time.time(),
    }
    log.warning(
        "transient gateway response retried for %s: %s (%s)",
        nodeid,
        entry["status"],
        entry["body_kind"],
    )
    artifacts_dir = os.environ.get(_TRANSIENT_RETRY_LOG_ENV)
    if not artifacts_dir:
        return
    worker = os.environ.get("PYTEST_XDIST_WORKER", "master")
    path = os.path.join(artifacts_dir, f"transient-retries-{worker}.jsonl")
    try:
        with open(path, "a", encoding="utf-8") as fh:
            fh.write(json.dumps(entry) + "\n")
    except OSError as exc:  # telemetry must never fail a test
        log.debug("could not write transient retry log %s: %s", path, exc)


def _is_connect_failure(exc: requests.exceptions.ConnectionError) -> bool:
    """True when DNS resolution or the TCP connect failed, so no request was sent.

    urllib3's NameResolutionError subclasses NewConnectionError. Read timeouts
    and connection resets are excluded: the gateway may already have acted on
    the request, so retrying a POST could repeat it.
    """
    reason = exc.args[0] if exc.args else None
    # requests wraps urllib3's MaxRetryError, which carries the connect error.
    reason = getattr(reason, "reason", reason)
    return isinstance(reason, NewConnectionError)


def _request_with_gateway_retry(
    method, url, retries=None, delay=None, deadline=None, extra_transient_statuses=None, **kwargs
):
    """Make an HTTP request, retrying transient gateway/auth propagation errors.

    See ``_is_transient_gateway_response`` for retryable status/body patterns.
    Connection errors are retried only when the request was never sent
    (``_is_connect_failure``), which is safe for POST.

    Pass ``auth_denial_is_transient=False`` (keyword) for negative tests that
    expect a 401/403: an empty denial is then the answer rather than a flake.

    Pass ``extra_transient_statuses`` (e.g. ``(404,)``) to additionally retry
    those statuses — used by callers that just toggled a gateway route and must
    tolerate a brief propagation 404. Default is empty, so other callers (incl.
    negative tests asserting 404) are unaffected.

    When ``deadline`` is set (Unix timestamp), each request timeout, retry delay,
    and gateway-enforcement wait is clamped to the remaining time so polling loops
    cannot exceed their outer deadline.

    Returns the last response — callers' assertions surface a permanent failure.
    Raises:
        TimeoutError: When ``deadline`` has passed before any response was received.
    """
    retries = GATEWAY_PROPAGATION_RETRIES if retries is None else retries
    delay = GATEWAY_PROPAGATION_DELAY if delay is None else delay
    timeout = kwargs.pop("timeout", TIMEOUT)
    verify = kwargs.pop("verify", TLS_VERIFY)
    auth_denial_is_transient = kwargs.pop("auth_denial_is_transient", True)

    extra_transient_statuses = extra_transient_statuses or ()
    r = None
    for attempt in range(1, retries + 1):
        if deadline is not None:
            remaining = deadline - time.time()
            if remaining <= 0:
                if r is not None:
                    return r
                raise TimeoutError(
                    f"Request deadline exceeded before completing request to {url}"
                )
            request_timeout = min(timeout, max(1, int(remaining)))
        else:
            request_timeout = timeout
        try:
            r = method(url, timeout=request_timeout, verify=verify, **kwargs)
        except requests.exceptions.ConnectionError as exc:
            if attempt >= retries or not _is_connect_failure(exc):
                raise
            retry_delay = delay
            if deadline is not None:
                retry_delay = min(delay, max(0, int(deadline - time.time())))
            log.info(
                "Gateway connection failed before sending (attempt %d/%d: %s), retrying in %ds...",
                attempt,
                retries,
                exc,
                retry_delay,
            )
            if retry_delay > 0:
                time.sleep(retry_delay)
            continue
        if (
            _is_transient_gateway_response(
                r, auth_denial_is_transient=auth_denial_is_transient
            )
            or r.status_code in extra_transient_statuses
        ) and attempt < retries:
            _record_transient_retry(r, attempt, retries)
            log.info(
                "Gateway returned %d (attempt %d/%d, body_kind=%s), retrying in %ds...",
                r.status_code,
                attempt,
                retries,
                _transient_body_kind(r),
                delay,
            )
            # After the first proxy-style 500/503, re-check AuthPolicy Enforced
            # so remaining attempts are less likely to hit a mid-reload window.
            if r.status_code in (500, 502, 503) and attempt == 1:
                enforcement_timeout = min(60, GATEWAY_ENFORCED_TIMEOUT)
                if deadline is not None:
                    enforcement_timeout = min(
                        enforcement_timeout,
                        max(0, int(deadline - time.time())),
                    )
                if enforcement_timeout > 0:
                    try:
                        _wait_for_gateway_auth_enforced(timeout=enforcement_timeout)
                    except TimeoutError:
                        pass
            retry_delay = delay
            if deadline is not None:
                retry_delay = min(delay, max(0, int(deadline - time.time())))
            if retry_delay > 0:
                time.sleep(retry_delay)
            continue
        return r
    return r


def create_api_key_at(
    base_url: str,
    oc_token: str,
    name: str,
    *,
    subscription: str | None = None,
    expires_in: str | None = None,
):
    """Create an API key against a maas-api base URL (any tenant's).

    Shared by the default-tenant helpers and the tenant-scoped maas-api
    callers. Retries empty 403 / Authorino AUTH_FAILURE while gateway
    AuthPolicy enforcement catches up.

    Args:
        expires_in: Optional duration string (e.g. "168h"). A tenant's
            apiKeys.maxExpirationDays is only evaluated when the request
            carries an expiry.
    """
    body = {"name": name}
    if subscription:
        body["subscription"] = subscription
    if expires_in:
        body["expiresIn"] = expires_in

    return _request_with_gateway_retry(
        requests.post,
        f"{base_url}/v1/api-keys",
        headers={
            "Authorization": f"Bearer {oc_token}",
            "Content-Type": "application/json",
        },
        json=body,
        timeout=TIMEOUT,
        verify=TLS_VERIFY,
    )


def _create_api_key_raw(oc_token: str, name: str = None, subscription: str = None):
    """Create an API key and return the raw response (for testing error cases).

    Retries empty 401/403, Authorino AUTH_FAILURE, and proxy-style 500/503s so
    callers see the real API response after gateway AuthPolicy propagation,
    not a transient reject.

    Args:
        oc_token: OC token for authentication with maas-api
        name: Optional name for the key (auto-generated if not provided)
        subscription: Optional MaaSSubscription name to bind (highest-priority auto-bind if omitted)

    Returns:
        requests.Response object
    """
    key_name = name or f"e2e-test-{uuid.uuid4().hex[:8]}"

    return create_api_key_at(_maas_api_url(), oc_token, key_name, subscription=subscription)


def _create_api_key_with_id(
    oc_token: str, name: str | None = None, subscription: str | None = None
) -> tuple[str, str | None]:
    """Create an API key using the MaaS API and return ``(plaintext key, key id)``.

    Single source of truth for default-tenant key creation: retries transient
    gateway/AuthPolicy-propagation errors via ``_create_api_key_raw`` and raises a
    descriptive error otherwise. The id lets callers revoke the key on teardown;
    use ``_create_api_key`` when only the plaintext key is needed.

    Args:
        oc_token: OC token for authentication with maas-api
        name: Optional name for the key (auto-generated if not provided)
        subscription: Optional MaaSSubscription name to bind (highest-priority auto-bind if omitted)

    Returns:
        Tuple of the plaintext API key (sk-oai-xxx format) and its id (may be None
        if the response omits it).
    """
    r = _create_api_key_raw(oc_token, name, subscription)
    if r.status_code not in (200, 201):
        detail = r.text.strip() or (
            "empty body (likely gateway AuthPolicy not yet Enforced / Envoy not loaded; "
            f"check: oc get authpolicy {GATEWAY_AUTH_POLICY_NAME} -n {GATEWAY_NAMESPACE})"
        )
        raise RuntimeError(f"Failed to create API key: {r.status_code} {detail}")

    data = r.json()
    api_key = data.get("key")
    if not api_key:
        raise RuntimeError(f"API key response missing 'key' field: {data}")

    log.info("Created API key '%s' bound to subscription '%s'", name, subscription)
    return api_key, data.get("id")


def _create_api_key(oc_token: str, name: str = None, subscription: str = None) -> str:
    """Create an API key using the MaaS API and return the plaintext key.

    Thin wrapper over ``_create_api_key_with_id`` for callers that do not need the
    key id.

    Args:
        oc_token: OC token for authentication with maas-api
        name: Optional name for the key (auto-generated if not provided)
        subscription: Optional MaaSSubscription name to bind (highest-priority auto-bind if omitted)

    Returns:
        The plaintext API key (sk-oai-xxx format)
    """
    api_key, _ = _create_api_key_with_id(oc_token, name, subscription)
    return api_key


def _revoke_api_key(oc_token: str, key_id: str):
    """Revoke an API key (best-effort, for cleanup)."""
    url = f"{_maas_api_url()}/v1/api-keys/{key_id}"
    try:
        r = requests.delete(
            url,
            headers={"Authorization": f"Bearer {oc_token}"},
            timeout=TIMEOUT,
            verify=TLS_VERIFY,
        )
        if r.status_code not in (200, 204, 404):
            log.warning("Failed to revoke API key %s: %s %s", key_id, r.status_code, r.text[:200])
    except requests.RequestException as e:
        log.warning("Failed to revoke API key %s: %s", key_id, e)


# ---------------------------------------------------------------------------
# CR Management
# ---------------------------------------------------------------------------

def _apply_cr(cr_dict):
    result = _run_oc(["oc", "apply", "-f", "-"], input_text=json.dumps(cr_dict))
    if result.returncode != 0:
        meta = cr_dict.get("metadata", {})
        raise RuntimeError(
            f"`oc apply` failed for {cr_dict.get('kind')} "
            f"{meta.get('namespace', '<cluster>')}/{meta.get('name')}: "
            f"{result.stderr.strip() or result.stdout.strip()}"
        )


def _delete_cr(kind, name, namespace=None):
    namespace = namespace or _ns()
    try:
        result = _run_oc(["oc", "delete", kind, name, "-n", namespace, "--ignore-not-found", "--timeout=30s"])
    except subprocess.TimeoutExpired:
        log.warning("Timed out deleting %s/%s in %s", kind, name, namespace)
        return
    if result.returncode != 0:
        log.warning("Failed to delete %s/%s in %s: %s", kind, name, namespace, result.stderr.strip())


def _is_transient_kubectl_error(stderr):
    """Check if kubectl error is likely transient (network, timeout)."""
    transient_patterns = [
        "TLS handshake timeout",
        "connection refused",
        "connection reset",
        "i/o timeout",
        "dial tcp",
        "EOF",
        "temporary failure",
        "network is unreachable",
        "Unable to connect to the server",
        # Admission webhook backend unreachable, not a webhook denial.
        "failed calling webhook",
    ]
    stderr_lower = stderr.lower()
    return any(pattern.lower() in stderr_lower for pattern in transient_patterns)


def _is_not_found_error(stderr):
    """Check if kubectl error indicates the resource was not found."""
    stderr_lower = stderr.lower()
    return "notfound" in stderr_lower or "not found" in stderr_lower


def _run_oc(cmd, *, input_text=None, timeout=None, retry_budget=None):
    """Run an oc/kubectl command, retrying transient API server and network errors.

    Retries while stderr matches ``_is_transient_kubectl_error`` or the process
    exceeds ``timeout`` (default OC_TIMEOUT), until OC_RETRY_BUDGET is spent.
    Any other outcome, NotFound included, is returned on the first attempt so
    callers keep interpreting ``returncode``/``stderr`` themselves. Once the
    budget is spent, the last result is returned or TimeoutExpired re-raised.

    ``retry_budget`` caps total retry time (seconds) for callers with an outer
    deadline, such as gateway-enforcement probes inside polling loops.
    """
    timeout = OC_TIMEOUT if timeout is None else timeout
    deadline = time.monotonic() + (retry_budget if retry_budget is not None else OC_RETRY_BUDGET)
    what = " ".join([os.path.basename(cmd[0]), *cmd[1:3]])
    attempt = 0
    while True:
        attempt += 1
        delay = min(2 * attempt, 10)
        try:
            result = subprocess.run(cmd, input=input_text, capture_output=True, text=True, timeout=timeout)
        except subprocess.TimeoutExpired:
            if time.monotonic() + delay >= deadline:
                raise
            log.warning("`%s` timed out after %ss (attempt %d), retrying in %ds", what, timeout, attempt, delay)
        else:
            if (
                result.returncode == 0
                or not _is_transient_kubectl_error(result.stderr or "")
                or time.monotonic() + delay >= deadline
            ):
                return result
            log.warning(
                "`%s` hit a transient error (attempt %d), retrying in %ds: %s",
                what,
                attempt,
                delay,
                result.stderr.strip(),
            )
        time.sleep(delay)


def _oc_json(*args):
    """Run `oc <args> -o json` and parse the output; assert failures with redacted stderr.

    Shared so callers stop hand-rolling this (test_observability_identity.py had
    an identical copy); stderr is redacted here since oc error output can echo
    back request data a caller passed in, e.g. a token or key in a failed patch.
    """
    from multitenancy_helpers import redact_sensitive

    result = _run_oc(["oc", *args, "-o", "json"])
    assert result.returncode == 0, redact_sensitive(result.stderr)
    return json.loads(result.stdout)


def _get_cr(kind, name, namespace=None, *, oc_timeout=None, oc_retry_budget=None):
    """Get a CR as dict, or None if not found. Retries on transient errors.

    Returns None only when the resource genuinely does not exist (server NotFound).
    Raises RuntimeError for other failures (RBAC, missing CRD, transport errors
    that persist after retries) so callers can distinguish infrastructure issues
    from true absence.
    """
    namespace = namespace or _ns()
    result = _run_oc(
        ["oc", "get", kind, name, "-n", namespace, "-o", "json"],
        timeout=oc_timeout,
        retry_budget=oc_retry_budget,
    )

    if result.returncode == 0:
        return json.loads(result.stdout)

    if _is_not_found_error(result.stderr):
        return None

    log.error(f"Failed to get {kind}/{name} in namespace '{namespace}': {result.stderr.strip()}")
    raise RuntimeError(
        f"Failed to get {kind}/{name} in namespace '{namespace}': {result.stderr.strip()}"
    )


def _snapshot_cr(kind, name, namespace=None):
    """Capture a CR for later restoration (strips runtime metadata)."""
    cr = _get_cr(kind, name, namespace)
    if not cr:
        return None
    meta = cr.get("metadata", {})
    for key in ("resourceVersion", "uid", "creationTimestamp", "generation", "managedFields"):
        meta.pop(key, None)
    annotations = meta.get("annotations", {})
    annotations.pop("kubectl.kubernetes.io/last-applied-configuration", None)
    if not annotations:
        meta.pop("annotations", None)
    cr.pop("status", None)
    return cr


def _list_crs(kind, namespace=None):
    """List all CRs of a given kind.

    Args:
        kind: CR kind (e.g., 'maasmodelref', 'maasauthpolicy')
        namespace: Namespace to search (defaults to _ns())

    Returns:
        List of CR dictionaries

    Raises:
        RuntimeError: If kubectl command fails with contextual error details
    """
    namespace = namespace or _ns()
    plural = {
        "maasmodelref": "maasmodelrefs",
        "maasauthpolicy": "maasauthpolicies",
        "maassubscription": "maassubscriptions",
    }.get(kind, f"{kind}s")

    cmd = ["oc", "get", plural, "-n", namespace, "-o", "json"]

    # Retry transient network errors with exponential backoff
    max_retries = 3
    retry_delay = 2  # seconds

    for attempt in range(max_retries):
        result = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            check=False
        )

        if result.returncode == 0:
            return json.loads(result.stdout).get("items", [])

        # Check if error is transient and we have retries left
        if attempt < max_retries - 1 and _is_transient_kubectl_error(result.stderr):
            log.warning(
                f"Transient kubectl error (attempt {attempt + 1}/{max_retries}): {result.stderr.strip()}"
            )
            time.sleep(retry_delay * (attempt + 1))  # exponential backoff
            continue

        # Final attempt or non-transient error
        raise RuntimeError(
            f"Failed to list {plural} in namespace '{namespace}'.\n"
            f"Command: {' '.join(cmd)}\n"
            f"Exit code: {result.returncode}\n"
            f"Stderr: {result.stderr}\n"
            f"Guidance: Ensure the CRD exists, namespace is correct, and you have permissions."
        )

    # Unreachable: loop always exits via return or raise
    # Included for type checker and defensive programming
    return []


def _get_auth_policies_for_model(model_ref, namespace=None, model_namespace=None):
    """Get all MaaSAuthPolicies that reference a model.

    Args:
        model_ref: Name of the MaaSModelRef
        namespace: Namespace to search for policies (defaults to _ns())
        model_namespace: Expected namespace of the modelRef (defaults to MODEL_NAMESPACE)

    Returns:
        List of auth policy names that reference the model
    """
    namespace = namespace or _ns()
    model_namespace = model_namespace or MODEL_NAMESPACE
    policies = _list_crs("maasauthpolicy", namespace)

    matching = []
    for policy in policies:
        model_refs = policy.get("spec", {}).get("modelRefs", [])
        for ref in model_refs:
            if isinstance(ref, dict):
                ref_name = ref.get("name")
                ref_ns = ref.get("namespace")
            else:
                ref_name = ref
                ref_ns = None
            if ref_name == model_ref and ref_ns == model_namespace:
                matching.append(policy["metadata"]["name"])
                break
    return matching


def _get_auth_policies_authorizing_identity_for_model(
    model_ref,
    username,
    groups,
    namespace=None,
    model_namespace=None,
):
    """Get policy names that authorize an identity for a model.

    A policy authorizes the identity when it references the specified model
    name and namespace, and it matches the username or one of the groups.

    Args:
        model_ref: Name of the MaaSModelRef
        username: Kubernetes username to match
        groups: Kubernetes groups to match
        namespace: Namespace to search for policies (defaults to _ns())
        model_namespace: Expected modelRef namespace (defaults to MODEL_NAMESPACE)

    Returns:
        List of matching MaaSAuthPolicy names
    """
    namespace = namespace or _ns()
    model_namespace = model_namespace or MODEL_NAMESPACE
    username = username.strip()
    groups = {group.strip() for group in groups}

    matching_policies = []
    for policy in _list_crs("maasauthpolicy", namespace):
        spec = policy.get("spec", {})
        policy_models = spec.get("modelRefs", [])
        references_model = any(
            isinstance(ref, dict)
            and ref.get("name") == model_ref
            and ref.get("namespace") == model_namespace
            for ref in policy_models
        )
        if not references_model:
            continue

        subjects = spec.get("subjects", {})
        users = subjects.get("users", [])
        policy_groups = subjects.get("groups", [])
        matches_user = username and any(
            isinstance(user, str) and user.strip() == username for user in users
        )
        matches_group = any(
            isinstance(group, dict) and group.get("name", "").strip() in groups
            for group in policy_groups
        )
        if matches_user or matches_group:
            matching_policies.append(policy["metadata"]["name"])

    return matching_policies


def _get_subscriptions_for_model(model_ref, namespace=None, model_namespace=None):
    """Get all MaaSSubscriptions that reference a model.

    Args:
        model_ref: Name of the MaaSModelRef
        namespace: Namespace to search for subscriptions (defaults to _ns())
        model_namespace: Expected namespace of the modelRef (defaults to MODEL_NAMESPACE)

    Returns:
        List of subscription names that reference the model
    """
    namespace = namespace or _ns()
    model_namespace = model_namespace or MODEL_NAMESPACE
    subs = _list_crs("maassubscription", namespace)

    matching = []
    for sub in subs:
        model_refs = sub.get("spec", {}).get("modelRefs", [])
        for ref in model_refs:
            if isinstance(ref, dict):
                ref_name = ref.get("name")
                ref_ns = ref.get("namespace")
            else:
                ref_name = ref
                ref_ns = None
            if ref_name == model_ref and ref_ns == model_namespace:
                matching.append(sub["metadata"]["name"])
                break
    return matching


# ---------------------------------------------------------------------------
# CR Creation Helpers
# ---------------------------------------------------------------------------

def _create_test_auth_policy(
    name,
    model_refs,
    users=None,
    groups=None,
    namespace=None,
    model_namespace=MODEL_NAMESPACE,
):
    """Create a MaaSAuthPolicy CR for testing.

    Args:
        name: Name of the auth policy
        model_refs: Model ref(s) - can be string or list
        users: List of user principals (e.g., ["system:serviceaccount:ns:sa"])
        groups: List of group names (e.g., ["system:authenticated"])
        namespace: Namespace for the auth policy (defaults to _ns())
        model_namespace: Namespace containing the referenced MaaSModelRefs
    """
    namespace = namespace or _ns()
    if not isinstance(model_refs, list):
        model_refs = [model_refs]

    model_refs_formatted = [{"name": ref, "namespace": model_namespace} for ref in model_refs]
    groups_formatted = [{"name": g} for g in (groups or [])]

    log.info("Creating MaaSAuthPolicy: %s", name)
    _apply_cr({
        "apiVersion": "maas.opendatahub.io/v1alpha1",
        "kind": "MaaSAuthPolicy",
        "metadata": {"name": name, "namespace": namespace},
        "spec": {
            "modelRefs": model_refs_formatted,
            "subjects": {
                "users": users or [],
                "groups": groups_formatted
            }
        }
    })


def _create_test_subscription(
    name,
    model_refs,
    users=None,
    groups=None,
    token_limit=100,
    window="1m",
    namespace=None,
    priority=None,
    model_namespace=MODEL_NAMESPACE,
    unlimited=False,
    inference_priority=None,
    inference_priority_class=None,
    organization_id=None,
    token_metadata_org_id=None,
):
    """Create a MaaSSubscription CR for testing.

    Args:
        name: Name of the subscription
        model_refs: Model ref(s) - can be string or list
        users: List of user principals
        groups: List of group names
        token_limit: Token rate limit (default: 100)
        window: Rate limit window (default: "1m")
        namespace: Namespace for the subscription (defaults to _ns())
        priority: Optional spec.priority (higher wins for default API key binding)
        model_namespace: Namespace containing the referenced MaaSModelRefs
        unlimited: Grant access without a token budget; token_limit and window are ignored
        inference_priority: Optional spec.inferencePriority (llm-d flow-control priority)
        inference_priority_class: Optional spec.inferencePriorityClass (critical or sheddable)
        organization_id: Stable spec.organization.id association
        token_metadata_org_id: Legacy attribution ID, only for migration/precedence tests
    """
    namespace = namespace or _ns()
    if not isinstance(model_refs, list):
        model_refs = [model_refs]

    groups_formatted = [{"name": g} for g in (groups or [])]

    budget = {"unlimited": True} if unlimited else {"tokenRateLimits": [{"limit": token_limit, "window": window}]}
    spec = {
        "owner": {
            "users": users or [],
            "groups": groups_formatted,
        },
        "modelRefs": [
            {
                "name": ref,
                "namespace": model_namespace,
                **budget,
            }
            for ref in model_refs
        ],
    }
    if priority is not None:
        spec["priority"] = int(priority)
    if inference_priority is not None:
        spec["inferencePriority"] = int(inference_priority)
    if inference_priority_class is not None:
        spec["inferencePriorityClass"] = inference_priority_class
    if organization_id is not None:
        spec["organization"] = {"id": organization_id}
    if token_metadata_org_id is not None:
        spec["tokenMetadata"] = {"organizationId": token_metadata_org_id}

    log.info("Creating MaaSSubscription: %s", name)
    _apply_cr(
        {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {"name": name, "namespace": namespace},
            "spec": spec,
        }
    )


# ---------------------------------------------------------------------------
# Inference Helpers
# ---------------------------------------------------------------------------

def _inference(api_key, path=None, extra_headers=None, model_name=None, max_tokens=3):
    """POST completions using an API key only (subscription is bound at mint)."""
    path = path or MODEL_PATH
    if model_name is None:
        if path == PREMIUM_MODEL_PATH:
            model_name = PREMIUM_MODEL_NAME
        elif path == UNCONFIGURED_MODEL_PATH:
            model_name = UNCONFIGURED_MODEL_NAME
        elif path == ECHO_MODEL_PATH:
            model_name = ECHO_MODEL_NAME
        else:
            model_name = MODEL_NAME
    url = f"{_gateway_url()}{path}/v1/completions"
    headers = {"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"}
    if extra_headers:
        headers.update(extra_headers)
    return requests.post(
        url, headers=headers,
        json={"model": model_name, "prompt": "Hello", "max_tokens": max_tokens},
        timeout=TIMEOUT, verify=TLS_VERIFY,
    )


def _poll_status(api_key, expected, path=None, extra_headers=None, model_name=None, timeout=None, poll_interval=2, inference_fn=None):
    """Poll inference endpoint until expected HTTP status or timeout."""
    inference_fn = inference_fn or _inference
    timeout = timeout or max(RECONCILE_WAIT * 3, 60)
    deadline = time.time() + timeout
    last = None
    last_err = None
    last_auth_recheck = 0.0
    while time.time() < deadline:
        try:
            r = inference_fn(api_key, path=path, extra_headers=extra_headers, model_name=model_name)
            last_err = None
            ok = r.status_code == expected if isinstance(expected, int) else r.status_code in expected
            if ok:
                return r
            last = r
            # Parallel workers can churn maas-gateway-auth; empty 401/403,
            # AUTH_FAILURE, or proxy-style 500/503 usually means propagation.
            if _is_transient_gateway_response(r) and time.time() - last_auth_recheck >= 10:
                remaining = max(0, int(deadline - time.time()))
                if remaining > 0:
                    log.info(
                        "Inference poll got transient %d; re-checking gateway AuthPolicy (%ds left)...",
                        r.status_code,
                        remaining,
                    )
                    try:
                        _wait_for_gateway_auth_enforced(timeout=min(60, remaining))
                    except TimeoutError:
                        pass
                    last_auth_recheck = time.time()
        except requests.RequestException as exc:
            last_err = exc
            log.debug(f"Transient request error while polling: {exc}")
        except Exception as exc:
            log.exception(f"Non-transient error while polling, failing fast: {exc}")
            raise
        time.sleep(poll_interval)
    exp_str = expected if isinstance(expected, int) else " or ".join(str(e) for e in expected)
    err_msg = f"Expected {exp_str} within {timeout}s"
    if last is not None:
        err_msg += f", last status: {last.status_code}"
        body_preview = (last.text or "").strip()[:200]
        if body_preview:
            from multitenancy_helpers import redact_sensitive

            err_msg += f", last body: {redact_sensitive(body_preview, max_length=200)}"
    if last_err is not None:
        err_msg += f", last error: {last_err}"
    if last is None and last_err is None:
        err_msg += ", no response (all requests may have raised non-RequestException)"
    raise AssertionError(err_msg)


def _assert_status_holds(api_key, expected, duration, poll_interval=5, **kwargs):
    """Fail unless every inference request answers expected for duration seconds."""
    deadline = time.time() + duration
    while True:
        response = _inference(api_key, **kwargs)
        assert response.status_code == expected, (
            f"Expected {expected} to hold for {duration}s, got {response.status_code}: "
            f"{(response.text or '')[:200]}"
        )
        if time.time() >= deadline:
            return response
        time.sleep(poll_interval)


# ---------------------------------------------------------------------------
# HTTP helpers (used by test_smoke.py)
# ---------------------------------------------------------------------------

def _post(url: str, payload: dict, headers: dict, timeout_sec: int = 45) -> requests.Response:
    return requests.post(
        url,
        headers=headers,
        json=payload,
        timeout=(timeout_sec, timeout_sec),
        verify=TLS_VERIFY,
        stream=False,
    )


def assert_inference_response(response: requests.Response, *, min_bytes: int = 50) -> dict:
    """
    Assert a non-streaming chat/completions HTTP 200 carries parseable JSON with
    non-empty completion text (``choices[0].message.content`` or ``choices[0].text``).
    When ``usage.total_tokens`` is present it must be positive.
    """
    assert response.status_code == 200, (
        f"expected HTTP 200, got {response.status_code}: {(response.text or '')[:500]}"
    )
    raw = response.content or b""
    assert len(raw) >= min_bytes, (
        f"HTTP 200 body shorter than {min_bytes} bytes (len={len(raw)})"
    )
    assert raw.strip(), "HTTP 200 returned an empty response body"
    try:
        data = response.json()
    except json.JSONDecodeError as exc:
        raise AssertionError(
            f"HTTP 200 body is not valid JSON: {exc}; body={(response.text or '')[:500]}"
        ) from exc
    choices = data.get("choices") or []
    assert choices, f"HTTP 200 JSON has no choices: {(response.text or '')[:500]}"
    choice = choices[0]
    text = choice.get("text")
    if text is None:
        message = choice.get("message") or {}
        text = message.get("content")
    assert isinstance(text, str) and text.strip(), (
        f"HTTP 200 completion has empty text/message content: {(response.text or '')[:500]}"
    )
    usage = data.get("usage")
    if isinstance(usage, dict) and "total_tokens" in usage:
        assert usage["total_tokens"] > 0, f"usage.total_tokens must be > 0 when present: {usage}"
    return data


def chat(prompt: str, model_v1: str, headers: dict, model_name: str, *,
         stream: bool = False, max_tokens: Optional[int] = None, timeout: int = 30):
    url = f"{model_v1}/chat/completions"
    body = {"model": model_name, "messages": [{"role": "user", "content": prompt}]}
    if max_tokens is not None:
        body["max_tokens"] = max_tokens
    if stream:
        body["stream"] = True
    return requests.post(url, headers=headers, json=body, timeout=timeout, verify=TLS_VERIFY, stream=stream)


OPENAI_SSE_DONE_LINE = "data: [DONE]"


def assert_openai_sse_chat_stream(
    response: requests.Response,
    *,
    min_inter_chunk_gap_sec: Optional[float] = None,
    min_first_data_sec: Optional[float] = None,
    started_at: Optional[float] = None,
) -> list[str]:
    """
    Given a streaming chat/completions Response (stream=True), assert OpenAI-style SSE:
    HTTP 200, text/event-stream, multiple parseable data: JSON chunks, and data: [DONE].
    Returns non-empty event lines (including the terminal [DONE] line).

    Timings are measured per line as it is read off the socket, so they reflect when
    the client could act on each token -- not when the model finished.

    min_inter_chunk_gap_sec:
        Assert the response body is delivered incrementally: the *largest* gap between
        consecutive ``data:`` chunks must be at least this long, meaning the client had
        to wait for the next chunk at least once instead of receiving everything at
        completion. A proxy that buffers the whole response (ext_proc
        ``response_body_mode: BUFFERED``) delivers every chunk in one burst, so every
        gap collapses to ~0 no matter how long generation took -- that is what
        distinguishes real streaming from a stream-shaped single burst.

        The largest gap rather than the first-to-last span, so the assertion does not
        depend on how many tokens the backend produces or on how fast it generates
        when tokens are batched: intermediaries coalesce writes, so some gaps are ~0
        even while the body is streamed. A buffered body has no gap at all. Requires at
        least 3 chunks to be meaningful; pass ``None`` (default) to skip, which is what
        every caller on a fast backend must do -- see ``min_first_data_sec``.

    min_first_data_sec:
        Assert the first ``data:`` chunk did not arrive earlier than this, measured from
        ``started_at`` when given. Only useful alongside ``min_inter_chunk_gap_sec``, to
        prove the backend really is paced: without it a backend that generates
        instantly fails the gap assertion and looks like a buffering regression.

    started_at:
        ``time.monotonic()`` from before the request was issued, used as the zero point
        for the timings. Pass it whenever ``min_first_data_sec`` is set: the gateway
        holds the response headers until the first body bytes arrive, so ``stream=True``
        does not return until TTFT and the first chunk then reads at ~0s against this
        function's own start.
    """
    start = started_at if started_at is not None else time.monotonic()
    assert response.status_code == 200, (
        f"expected streaming HTTP 200, got {response.status_code}: {(response.text or '')[:500]}"
    )
    content_type = response.headers.get("content-type", "")
    assert "text/event-stream" in content_type, (
        f"expected text/event-stream, got content-type={content_type!r}"
    )
    events: list[str] = []
    data_times: list[float] = []
    for line in response.iter_lines(decode_unicode=True):
        if not line:
            continue
        if line.startswith("data: {"):
            data_times.append(time.monotonic() - start)
        events.append(line)
    assert events, "streaming response contained no SSE lines"
    assert events[-1] == OPENAI_SSE_DONE_LINE, f"stream did not end with [DONE]: {events[-3:]}"
    data_chunks = [e for e in events[:-1] if e.startswith("data: {")]
    assert data_chunks, f"stream carried no JSON data chunks: {events[:5]}"
    aggregated: list[str] = []
    for chunk in data_chunks:
        payload = chunk[len("data: ") :]
        parsed = json.loads(payload)
        for choice in parsed.get("choices") or []:
            delta = choice.get("delta") or {}
            if delta.get("content"):
                aggregated.append(delta["content"])
            if choice.get("text"):
                aggregated.append(choice["text"])
    assert "".join(aggregated).strip(), (
        "streaming response carried no non-empty content in SSE data chunks"
    )

    if min_first_data_sec is not None:
        assert data_times, "stream carried no timed data chunks"
        assert data_times[0] >= min_first_data_sec, (
            f"first SSE data chunk arrived after {data_times[0]:.3f}s, expected "
            f">= {min_first_data_sec:.3f}s. The backend is not paced, so this test "
            "cannot tell streaming from buffering -- check the simulator args of the "
            "paced fixture (fixtures/slow-stream) before reading the gap assertion."
        )

    if min_inter_chunk_gap_sec is not None:
        assert len(data_times) >= 3, (
            f"stream carried only {len(data_times)} data chunk(s), cannot measure "
            "inter-chunk delivery gaps"
        )
        gaps = [b - a for a, b in zip(data_times, data_times[1:])]
        largest_gap = max(gaps)
        log.info(
            "[sse] %d data chunks over %.3fs (first at %.3fs), largest gap %.3fs",
            len(data_times),
            data_times[-1] - data_times[0],
            data_times[0],
            largest_gap,
        )
        assert largest_gap >= min_inter_chunk_gap_sec, (
            f"SSE response was delivered in a single burst: the largest gap between "
            f"{len(data_times)} data chunks was {largest_gap:.3f}s, expected "
            f">= {min_inter_chunk_gap_sec:.3f}s (chunks arrived at "
            f"{[round(t, 3) for t in data_times][:8]}...). The client could not act on "
            "a token until generation completed, so something in front of the model is "
            "buffering the response body. Check response_body_mode on the "
            "payload-processing ext_proc filter (BUFFERED holds the body until the "
            "whole response exists; STREAMED forwards it as it is generated)."
        )

    return events


def completions(prompt: str, model_v1: str, headers: dict, model_name: str):
    url = f"{model_v1}/completions"
    body = {"model": model_name, "prompt": prompt, "max_tokens": 16}
    return requests.post(url, headers=headers, json=body, timeout=30, verify=TLS_VERIFY)


def embeddings(text: str, model_v1: str, headers: dict, model_name: str):
    url = f"{model_v1}/embeddings"
    body = {"model": model_name, "input": text}
    return requests.post(url, headers=headers, json=body, timeout=30, verify=TLS_VERIFY)


def _embedding_inference(api_key, path=None, extra_headers=None, model_name=None):
    """POST embeddings using an API key only (subscription is bound at mint)."""
    path = path or MODEL_PATH
    if model_name is None:
        model_name = MODEL_NAME
    url = f"{_gateway_url()}{path}/v1/embeddings"
    headers = {"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"}
    if extra_headers:
        headers.update(extra_headers)
    return requests.post(
        url, headers=headers,
        json={"model": model_name, "input": "Hello world"},
        timeout=TIMEOUT, verify=TLS_VERIFY,
    )


def _json_bbr_post(api_key, path_suffix, body, bbr=True, path=None):
    """POST a JSON BBR path with API key at {gateway}/v1/{suffix} or path-prefixed URL."""
    path_suffix = path_suffix.lstrip("/")
    if bbr:
        url = f"{_gateway_url()}/{path_suffix}"
    else:
        path = path or JSON_BBR_MODEL_PATH
        url = f"{_gateway_url()}{path}/{path_suffix}"
    headers = {"Authorization": f"Bearer {api_key}", "Content-Type": "application/json"}
    return requests.post(url, headers=headers, json=body, timeout=TIMEOUT, verify=TLS_VERIFY)


def _rerank_inference(api_key, path=None, model_name=None, bbr=False):
    """POST /v1/rerank with API key (path-based or BBR at gateway root)."""
    model_name = model_name or RERANK_MODEL_NAME
    if not bbr and path is None:
        path = RERANK_MODEL_PATH
    body = {
        "model": model_name,
        "query": "what is a vector database?",
        "documents": ["A vector DB stores embeddings.", "Unrelated text."],
    }
    return _json_bbr_post(api_key, "v1/rerank", body, bbr=bbr, path=path)


# ---------------------------------------------------------------------------
# IPP (Payload Processing) Helpers
# ---------------------------------------------------------------------------

def _ipp_resource_name(base_name: str, tenant_name: Optional[str] = None) -> str:
    """Return IPP resource name for default (legacy) or suffixed AITenant stacks."""
    if not tenant_name or tenant_name == "models-as-a-service":
        return base_name
    return f"{base_name}-{tenant_name}"


def _check_ipp_pods_deployed(tenant_name: Optional[str] = None):
    """Check if payload-processing (IPP) pods are deployed in the gateway namespace."""
    for base_name in ("payload-pre-processing", "payload-processing"):
        name = _ipp_resource_name(base_name, tenant_name)
        result = subprocess.run(
            ["oc", "get", "deployment", name, "-n", GATEWAY_NAMESPACE,
             "-o", "jsonpath={.status.readyReplicas}"],
            capture_output=True, text=True,
        )
        if result.returncode != 0:
            log.debug("oc check for %s failed: %s", name, result.stderr.strip())
            return False
        ready = result.stdout.strip()
        if not ready or ready == "0":
            log.debug("Deployment %s has no ready replicas", name)
            return False
    return True


# ---------------------------------------------------------------------------
# Wait / Polling Helpers
# ---------------------------------------------------------------------------

def _authpolicy_conditions(cr, *types):
    """Return {type: (status, reason, message)} for requested condition types (single pass)."""
    wanted = set(types)
    result = {t: (None, None, None) for t in wanted}
    for condition in (cr or {}).get("status", {}).get("conditions", []):
        ctype = condition.get("type")
        if ctype in wanted:
            result[ctype] = (
                condition.get("status"),
                condition.get("reason"),
                condition.get("message"),
            )
    return result


def _authpolicy_condition(cr, condition_type: str):
    """Return (status, reason, message) for an AuthPolicy condition type, or (None, None, None)."""
    return _authpolicy_conditions(cr, condition_type)[condition_type]


def _truncate_auth_message(message: Optional[str], limit: int = 240) -> str:
    """Shrink Kuadrant Enforced messages that list dozens of pending AuthConfigs."""
    if not message:
        return ""
    if len(message) <= limit:
        return message
    # Prefer a compact count when Kuadrant dumps AuthConfig hashes.
    authconfig_count = message.count("AuthConfig (")
    if authconfig_count:
        return f"{message[:limit]}… ({authconfig_count} AuthConfigs pending sync)"
    return message[:limit] + "…"


def _wait_for_gateway_auth_enforced(
    name: Optional[str] = None,
    namespace: Optional[str] = None,
    timeout: Optional[int] = None,
):
    """Wait until the gateway Kuadrant AuthPolicy is Accepted and Enforced.

    MaaSAuthPolicy phase Active only means the controller reconciled CRs.
    HTTP calls through the gateway still need Kuadrant's AuthPolicy
    (typically maas-gateway-auth) to report Enforced=True; otherwise Envoy
    often returns an empty 403.

    Default timeout is GATEWAY_ENFORCED_TIMEOUT (env E2E_GATEWAY_ENFORCED_TIMEOUT).
    If the AuthPolicy CR is absent for GATEWAY_ENFORCED_MISSING_GRACE seconds,
    fail early — that usually means a wrong name/namespace, not slow enforcement.

    Raises:
        TimeoutError: with Accepted/Enforced snapshot so failures are actionable
    """
    name = name or GATEWAY_AUTH_POLICY_NAME
    namespace = namespace or GATEWAY_NAMESPACE
    timeout = GATEWAY_ENFORCED_TIMEOUT if timeout is None else timeout
    deadline = time.time() + timeout
    last_snapshot = "AuthPolicy not found"
    missing_since = None
    warned_missing = False
    log.info(
        "Waiting for gateway AuthPolicy %s/%s Accepted+Enforced (timeout: %ds)...",
        namespace,
        name,
        timeout,
    )

    while time.time() < deadline:
        remaining = max(0, int(deadline - time.time()))
        if remaining <= 0:
            break
        cr = _get_cr(
            "authpolicy",
            name,
            namespace,
            oc_timeout=min(OC_TIMEOUT, remaining),
            oc_retry_budget=remaining,
        )
        if cr is None:
            last_snapshot = "AuthPolicy not found"
            now = time.time()
            if missing_since is None:
                missing_since = now
                if not warned_missing:
                    log.warning(
                        "Gateway AuthPolicy %s/%s not found yet; will fail after %ds if it never appears "
                        "(check E2E_GATEWAY_AUTH_POLICY_NAME / GATEWAY_NAMESPACE)",
                        namespace,
                        name,
                        GATEWAY_ENFORCED_MISSING_GRACE,
                    )
                    warned_missing = True
            elif now - missing_since >= GATEWAY_ENFORCED_MISSING_GRACE:
                raise TimeoutError(
                    f"Gateway AuthPolicy {namespace}/{name} was not found within "
                    f"{GATEWAY_ENFORCED_MISSING_GRACE}s (misconfigured name/namespace?). "
                    f"Empty HTTP 403 from maas-api usually means Kuadrant has not finished "
                    f"enforcing auth on the gateway after MaaSAuthPolicy changes."
                )
        else:
            missing_since = None
            conds = _authpolicy_conditions(cr, "Accepted", "Enforced")
            accepted, a_reason, a_msg = conds["Accepted"]
            enforced, e_reason, e_msg = conds["Enforced"]
            last_snapshot = (
                f"Accepted={accepted} reason={a_reason!r} message={_truncate_auth_message(a_msg)!r}; "
                f"Enforced={enforced} reason={e_reason!r} message={_truncate_auth_message(e_msg)!r}"
            )
            if accepted == "True" and enforced == "True":
                log.info("Gateway AuthPolicy %s/%s is Accepted and Enforced", namespace, name)
                return cr
            log.debug("Gateway AuthPolicy %s/%s not ready: %s", namespace, name, last_snapshot)
        sleep_for = min(2, max(0, int(deadline - time.time())))
        if sleep_for > 0:
            time.sleep(sleep_for)

    raise TimeoutError(
        f"Gateway AuthPolicy {namespace}/{name} was not Accepted+Enforced within {timeout}s "
        f"(last status: {last_snapshot}). Empty HTTP 403 from maas-api usually means Kuadrant "
        f"has not finished enforcing auth on the gateway after MaaSAuthPolicy changes."
    )


def _wait_for_token_rate_limit_policy(
    model_ref, model_namespace=MODEL_NAMESPACE, timeout=180, *, subscription_name=None, subscription_namespace=None
):
    """Wait for the current TokenRateLimitPolicy generation to be observed.

    Waits until the policy exists, its observedGeneration matches the current
    generation, and (when a subscription is supplied) its spec includes that
    subscription. This prevents accepting the old policy before the controller
    updates its spec.

    The Enforced condition is not required by default: Limitador can leave it
    at False ("waiting for [Limitador]") long after the limit is programmed.
    Set E2E_REQUIRE_TRLP_ENFORCED=true to gate on it again once that is fixed.

    Args:
        model_ref: Name of the model (e.g., "e2e-distinct-simulated")
        model_namespace: Namespace where the TRLP should be created (default: MODEL_NAMESPACE)
        timeout: Maximum wait time in seconds (default: 180)
        subscription_name: Subscription that the policy must include, if supplied
        subscription_namespace: Subscription namespace (defaults to _ns())

    Raises:
        TimeoutError: If TRLP isn't created and observed within timeout
    """
    trlp_name = f"maas-trlp-{model_ref}"
    expected_subscription = (
        f"{subscription_namespace or _ns()}/{subscription_name}" if subscription_name else None
    )
    last_snapshot = "not found"
    deadline = time.time() + timeout
    log.info(f"Waiting for TokenRateLimitPolicy {trlp_name} in {model_namespace} (timeout: {timeout}s)...")

    while time.time() < deadline:
        result = subprocess.run(
            ["oc", "get", "tokenratelimitpolicy", trlp_name, "-n", model_namespace, "-o", "json"],
            capture_output=True,
            text=True,
            timeout=30,
        )
        if result.returncode == 0:
            try:
                trlp = json.loads(result.stdout)
                metadata = trlp.get("metadata", {})
                status = trlp.get("status", {})
                generation = metadata.get("generation")
                observed = status.get("observedGeneration")
                conditions = status.get("conditions", [])
                enforced = next((c for c in conditions if c.get("type") == "Enforced"), None)
                subscriptions = {
                    name.strip()
                    for name in metadata.get("annotations", {}).get(
                        "maas.opendatahub.io/subscriptions", ""
                    ).split(",")
                }
                includes_subscription = expected_subscription is None or expected_subscription in subscriptions
                enforced_ok = enforced is not None and enforced.get("status") == "True"
                last_snapshot = (
                    f"generation={generation}, observedGeneration={observed}, "
                    f"Enforced={enforced}, includes_subscription={includes_subscription}"
                )
                if (
                    (enforced_ok or not REQUIRE_TRLP_ENFORCED)
                    and generation is not None and observed == generation
                    and includes_subscription
                ):
                    if enforced_ok:
                        log.info(f"TokenRateLimitPolicy {trlp_name} generation {generation} is enforced")
                    else:
                        log.info(
                            f"TokenRateLimitPolicy {trlp_name} generation {generation} is observed; "
                            "not gating on Enforced (known Limitador issue)"
                        )
                    return
                log.debug(f"TokenRateLimitPolicy {trlp_name} is not ready: {last_snapshot}")
            except (json.JSONDecodeError, KeyError) as e:
                log.debug(f"Failed to parse TRLP status: {e}")
        elif _is_not_found_error(result.stderr):
            log.debug(f"TokenRateLimitPolicy {trlp_name} not found yet...")
        elif _is_transient_kubectl_error(result.stderr):
            log.debug(
                f"Transient error while reading TokenRateLimitPolicy {trlp_name}: {result.stderr.strip()}"
            )
        else:
            raise RuntimeError(
                f"Failed to get TokenRateLimitPolicy {trlp_name} in namespace '{model_namespace}': "
                f"{result.stderr.strip()}"
            )
        time.sleep(3)

    raise TimeoutError(
        f"TokenRateLimitPolicy {trlp_name} was not created and enforced in {model_namespace} within {timeout}s: {last_snapshot}"
    )


def _wait_for_maas_subscription_phase(name, expected_phase="Active", namespace=None, timeout=MAAS_SUBSCRIPTION_PHASE_TIMEOUT, require_model_statuses=False):
    """Wait for MaaSSubscription to reach a specific phase.

    Args:
        name: Name of the MaaSSubscription
        expected_phase: Phase to wait for (default: "Active")
        namespace: Namespace (defaults to _ns())
        timeout: Maximum wait time in seconds (default: 60)
        require_model_statuses: If True, also requires modelRefStatuses to be populated
                                (default: False). Set to True for status reporting tests.

    Returns:
        The subscription CR dict when the expected phase is reached

    Raises:
        TimeoutError: If MaaSSubscription doesn't reach expected phase within timeout
    """
    namespace = namespace or _ns()
    deadline = time.time() + timeout
    log.info(f"Waiting for MaaSSubscription {name} to reach phase '{expected_phase}' (timeout: {timeout}s)...")

    while time.time() < deadline:
        cr = _get_cr("maassubscription", name, namespace)
        if cr:
            status = cr.get("status", {})
            phase = status.get("phase")
            model_statuses = status.get("modelRefStatuses", [])

            if phase == expected_phase:
                if require_model_statuses:
                    expected_count = len(cr.get("spec", {}).get("modelRefs", []))
                    if len(model_statuses) >= expected_count:
                        log.info(f"MaaSSubscription {name} reached phase '{expected_phase}' with {len(model_statuses)}/{expected_count} modelRefStatuses")
                        return cr
                else:
                    log.info(f"MaaSSubscription {name} reached phase '{expected_phase}'")
                    return cr
            log.debug(f"MaaSSubscription {name}: phase={phase}, modelRefStatuses={len(model_statuses)}")
        time.sleep(2)

    # Timeout - return current state for debugging
    cr = _get_cr("maassubscription", name, namespace)
    status = cr.get("status", {}) if cr else {}
    raise TimeoutError(
        f"MaaSSubscription {namespace}/{name} did not reach {expected_phase!r} within {timeout}s: "
        f"phase={status.get('phase')}, "
        f"conditions={status.get('conditions', [])}, "
        f"modelRefStatuses={status.get('modelRefStatuses', [])}, "
        f"tokenRateLimitStatuses={status.get('tokenRateLimitStatuses', [])}"
    )


def _wait_for_subscription_discovery_ready(name, namespace=None, timeout=120):
    """Wait until a subscription can support discovery and management APIs.

    A subscription may remain Degraded while its model-wide TRLP is being
    rebuilt. Discovery and API-key management only require every referenced
    model to exist and be ready; they do not require rate-limit enforcement.
    """
    namespace = namespace or _ns()
    deadline = time.time() + timeout
    last_status = {}

    while time.time() < deadline:
        cr = _get_cr("maassubscription", name, namespace)
        if cr:
            status = cr.get("status", {})
            last_status = status
            expected_refs = {
                (model_ref.get("name"), model_ref.get("namespace"))
                for model_ref in cr.get("spec", {}).get("modelRefs", [])
                if isinstance(model_ref, dict)
            }
            model_statuses = status.get("modelRefStatuses", [])
            statuses_by_ref = {}
            for model_status in model_statuses:
                model_ref = (
                    model_status.get("name"),
                    model_status.get("namespace"),
                )
                statuses_by_ref.setdefault(model_ref, []).append(model_status)
            models_valid = all(
                bool(statuses_by_ref.get(model_ref))
                and all(
                    model_status.get("ready") is True
                    for model_status in statuses_by_ref[model_ref]
                )
                for model_ref in expected_refs
            )
            if status.get("phase") in ("Active", "Degraded") and models_valid:
                log.info(
                    "MaaSSubscription %s/%s is discovery-ready in phase %s",
                    namespace,
                    name,
                    status.get("phase"),
                )
                return cr
        time.sleep(2)

    raise TimeoutError(
        f"MaaSSubscription {namespace}/{name} was not discovery-ready within {timeout}s: "
        f"phase={last_status.get('phase')}, "
        f"conditions={last_status.get('conditions', [])}, "
        f"modelRefStatuses={last_status.get('modelRefStatuses', [])}, "
        f"tokenRateLimitStatuses={last_status.get('tokenRateLimitStatuses', [])}"
    )


def _wait_for_subscription_generation_observed(name, generation, namespace=None, timeout=120):
    """Wait until the controller has reconciled a MaaSSubscription at ``generation``.

    The controller writes the Ready condition's observedGeneration at the end of
    every reconcile, after the TRLP step, on success and failure paths alike. A
    matching value means the controller processed that spec, not that the TRLP
    step succeeded: callers that need that must check phase and modelRefStatuses
    on the returned CR. Unlike phase or TRLP readiness, this does not depend on
    Kuadrant.
    """
    namespace = namespace or _ns()
    deadline = time.time() + timeout
    cr = None
    ready = {}
    observed = None

    while time.time() < deadline:
        cr = _get_cr("maassubscription", name, namespace)
        if cr:
            ready = next(
                (
                    c for c in cr.get("status", {}).get("conditions", [])
                    if c.get("type") == "Ready"
                ),
                {},
            )
            observed = ready.get("observedGeneration")
            if observed is not None and observed >= generation:
                log.info(
                    "MaaSSubscription %s/%s reconciled at generation %s",
                    namespace,
                    name,
                    observed,
                )
                return cr
        time.sleep(2)

    raise TimeoutError(
        f"MaaSSubscription {namespace}/{name} was not reconciled at generation "
        f"{generation} within {timeout}s: "
        f"current generation={(cr or {}).get('metadata', {}).get('generation')}, "
        f"Ready observedGeneration={observed}, "
        f"status={ready.get('status')}, reason={ready.get('reason')}, "
        f"message={ready.get('message')}"
    )


def _wait_for_subscription_trlp_status(
    name,
    expected_ready=True,
    namespace=None,
    timeout=SUBSCRIPTION_TRLP_STATUS_TIMEOUT,
    model=None,
):
    """Wait for MaaSSubscription's TokenRateLimitPolicy status to reach expected ready state.

    Args:
        name: Name of the MaaSSubscription
        expected_ready: Expected ready state for all TRLPs (True or False)
        namespace: Namespace (defaults to _ns())
        timeout: Maximum wait time in seconds (default: 60)
        model: Optional model name. When set, only that model's mirrored TRLP
            status is considered.

    Returns:
        The subscription CR dict when all TRLPs reach the expected ready state

    Raises:
        TimeoutError: If TRLPs don't reach expected state within timeout
    """
    namespace = namespace or _ns()
    deadline = time.time() + timeout
    log.info(f"Waiting for MaaSSubscription {name} TRLP ready={expected_ready} (timeout: {timeout}s)...")

    while time.time() < deadline:
        cr = _get_cr("maassubscription", name, namespace)
        if cr:
            status = cr.get("status", {})
            trlp_statuses = status.get("tokenRateLimitStatuses", [])
            if model is not None:
                trlp_statuses = [
                    trlp for trlp in trlp_statuses if trlp.get("model") == model
                ]

            # If we expect ready and there are no TRLPs yet, keep waiting
            if expected_ready and len(trlp_statuses) == 0:
                log.debug(f"MaaSSubscription {name}: waiting for TRLP statuses to appear")
                time.sleep(2)
                continue

            # Check if all TRLPs match expected ready state
            if len(trlp_statuses) > 0:
                all_match = all(trlp.get("ready") == expected_ready for trlp in trlp_statuses)
                if all_match:
                    log.info(f"✅ MaaSSubscription {name} has {len(trlp_statuses)} TRLP(s) with ready={expected_ready}")
                    return cr
                log.debug(f"MaaSSubscription {name}: TRLP statuses={trlp_statuses}")

        time.sleep(2)

    # Timeout - return current state for debugging
    cr = _get_cr("maassubscription", name, namespace)
    status = cr.get("status", {}) if cr else {}
    trlp_statuses = status.get("tokenRateLimitStatuses", [])
    if model is not None:
        trlp_statuses = [
            trlp for trlp in trlp_statuses if trlp.get("model") == model
        ]
    raise TimeoutError(
        f"MaaSSubscription {namespace}/{name} TRLPs"
        f"{f' for model {model}' if model else ''} did not reach ready={expected_ready} "
        f"within {timeout}s (current TRLPs: {trlp_statuses})"
    )


def _wait_for_subscription_inference_ready(
    subscription_name,
    model_name,
    *,
    namespace=None,
    model_namespace=MODEL_NAMESPACE,
    timeout=SUBSCRIPTION_INFERENCE_READY_TIMEOUT,
    require_enforced_trlp=True,
):
    """Wait for model discovery plus direct and mirrored TRLP enforcement.

    Args:
        require_enforced_trlp: Wait for the TRLP to reach the subscription's
            current generation. The Enforced condition itself is not gated on
            by default (see REQUIRE_TRLP_ENFORCED): Limitador can leave it
            False long after the limit is programmed, so waiting on it measures
            Kuadrant's status writer rather than MaaS behaviour. Pass False for
            access-matrix tests whose assertions are proven by the inference
            request itself and do not need to wait for the policy at all.
    """
    namespace = namespace or _ns()
    _wait_for_subscription_discovery_ready(
        subscription_name,
        namespace=namespace,
        timeout=timeout,
    )
    if require_enforced_trlp:
        _wait_for_token_rate_limit_policy(
            model_name,
            model_namespace=model_namespace,
            timeout=timeout,
            subscription_name=subscription_name,
            subscription_namespace=namespace,
        )
    return _wait_for_subscription_trlp_status(
        subscription_name,
        model=model_name,
        expected_ready=True,
        namespace=namespace,
        timeout=timeout,
    )


def _wait_for_maas_auth_policy_phase(name, expected_phase="Active", namespace=None, timeout=AUTHPOLICY_PHASE_TIMEOUT,
                                require_auth_policies=False, require_enforced=True):
    """Wait for MaaSAuthPolicy to reach a specific phase.

    Args:
        name: Name of the MaaSAuthPolicy
        expected_phase: Phase to wait for (default: "Active")
        namespace: Namespace (defaults to _ns())
        timeout: Maximum wait time in seconds (default: 60)
        require_auth_policies: If True, requires authPolicies to be populated (default: False).
                               Keep False for gateway-only AuthPolicy reconciliation.
        require_enforced: If True (default):
            - with require_auth_policies=True: all status.authPolicies entries must be ready
            - with require_auth_policies=False and expected_phase Active: also wait for the
              gateway Kuadrant AuthPolicy (maas-gateway-auth) to be Accepted+Enforced

    Returns:
        The auth policy CR dict when the expected phase is reached

    Raises:
        TimeoutError: If MaaSAuthPolicy doesn't reach expected phase within timeout
    """
    namespace = namespace or _ns()
    deadline = time.time() + timeout
    log.info(f"Waiting for MaaSAuthPolicy {name} to reach phase '{expected_phase}' (timeout: {timeout}s)...")
    last_snapshot = "not found"

    while time.time() < deadline:
        cr = _get_cr("maasauthpolicy", name, namespace)
        if cr is None:
            last_snapshot = "not found"
        else:
            status = cr.get("status", {})
            phase = status.get("phase")
            auth_policies = status.get("authPolicies", [])
            ready_count = sum(1 for ap in auth_policies if ap.get("ready") is True)
            last_snapshot = f"phase={phase}, authPolicies={len(auth_policies)} (ready={ready_count})"

            if phase == expected_phase:
                # No per-model auth policies required — phase match is sufficient for the CR,
                # but gateway-only mode still needs Kuadrant Enforced before HTTP calls.
                # Callers that intentionally stop Kuadrant (e.g. TRLP degraded tests) must
                # pass require_enforced=False — Enforced cannot become True while Kuadrant is down.
                if not require_auth_policies:
                    if require_enforced and expected_phase == "Active":
                        # Keep a floor so a slow phase wait does not starve Kuadrant Enforced.
                        # AuthConfig backlog after policy churn often needs the full enforced timeout.
                        remaining = max(GATEWAY_ENFORCED_TIMEOUT, int(deadline - time.time()))
                        _wait_for_gateway_auth_enforced(timeout=remaining)
                    log.info(f"MaaSAuthPolicy {name} reached phase '{expected_phase}'")
                    return cr

                # Auth policies required — check they exist
                if len(auth_policies) > 0:
                    if require_enforced:
                        all_enforced = all(
                            ap.get("ready") is True
                            for ap in auth_policies
                        )
                        if all_enforced:
                            log.info(f"MaaSAuthPolicy {name} reached phase '{expected_phase}' and all enforced")
                            return cr
                    else:
                        log.info(f"MaaSAuthPolicy {name} reached phase '{expected_phase}' with {len(auth_policies)} auth policy status(es)")
                        return cr

            log.debug(f"MaaSAuthPolicy {name}: {last_snapshot}")
        time.sleep(2)

    # Report what the loop last saw: a re-read after the deadline can show a
    # state the loop never evaluated.
    raise TimeoutError(
        f"MaaSAuthPolicy {name} did not reach phase '{expected_phase}' within {timeout}s "
        f"(last seen: {last_snapshot})"
    )


def _wait_for_model_ready(model_ref, namespace=MODEL_NAMESPACE, timeout=120):
    """Wait for MaaSModelRef to reach Ready phase.

    Args:
        model_ref: Name of the MaaSModelRef
        namespace: Namespace (default: MODEL_NAMESPACE)
        timeout: Maximum wait time in seconds (default: 120)

    Returns:
        The MaaSModelRef CR dict when Ready

    Raises:
        TimeoutError: If MaaSModelRef doesn't reach Ready within timeout
    """
    deadline = time.time() + timeout
    log.info(f"Waiting for MaaSModelRef {namespace}/{model_ref} to reach phase 'Ready' (timeout: {timeout}s)...")

    while time.time() < deadline:
        cr = _get_cr("maasmodelref", model_ref, namespace)
        if cr:
            status = cr.get("status", {})
            phase = status.get("phase")
            endpoint = status.get("endpoint")

            if phase == "Ready" and endpoint:
                log.info(f"MaaSModelRef {namespace}/{model_ref} is Ready with endpoint: {endpoint}")
                return cr

            log.debug(f"MaaSModelRef {namespace}/{model_ref}: phase={phase}, endpoint={endpoint or 'none'}")
        time.sleep(2)

    # Timeout - return current state for debugging
    cr = _get_cr("maasmodelref", model_ref, namespace)
    status = cr.get("status", {}) if cr else {}
    conditions = status.get("conditions", [])
    raise TimeoutError(
        f"MaaSModelRef {namespace}/{model_ref} did not reach Ready within {timeout}s "
        f"(current: phase={status.get('phase')}, endpoint={status.get('endpoint')}, "
        f"conditions={[c.get('type') + '=' + str(c.get('status')) for c in conditions]})"
    )


def _wait_for_httproute_accepted(name, namespace=MODEL_NAMESPACE, timeout=60):
    """Wait for an HTTPRoute to be Accepted by at least one parent Gateway.

    The HTTPRoute object existing in the API server only proves the
    reconciler created it — the Gateway controller still needs to program it
    into the data plane before real HTTP traffic will match it. Requests
    sent before that happens race the gateway and get a plain 404 ("no
    route"), which is easy to mistake for an auth failure since callers
    usually assert on 401/403. Waiting on the gateway-level AuthPolicy
    Enforced condition does NOT prove this route is ready — that policy is
    a fixed-size singleton unrelated to any single HTTPRoute.

    Args:
        name: Name of the HTTPRoute
        namespace: Namespace (default: MODEL_NAMESPACE)
        timeout: Maximum wait time in seconds (default: 60)

    Returns:
        The HTTPRoute CR dict once Accepted

    Raises:
        TimeoutError: If no parent reports Accepted=True within timeout
    """
    deadline = time.time() + timeout
    log.info(f"Waiting for HTTPRoute {namespace}/{name} to be Accepted (timeout: {timeout}s)...")

    while time.time() < deadline:
        cr = _get_cr("httproute", name, namespace)
        if cr:
            parents = (cr.get("status") or {}).get("parents") or []
            for parent in parents:
                if any(
                    c.get("type") == "Accepted" and c.get("status") == "True"
                    for c in parent.get("conditions") or []
                ):
                    log.info(f"HTTPRoute {namespace}/{name} is Accepted")
                    return cr
            log.debug(f"HTTPRoute {namespace}/{name}: no parent Accepted=True yet ({len(parents)} parent(s))")
        time.sleep(2)

    cr = _get_cr("httproute", name, namespace)
    parents = (cr.get("status") or {}).get("parents") if cr else None
    raise TimeoutError(
        f"HTTPRoute {namespace}/{name} did not report Accepted=True within {timeout}s "
        f"(parents={parents!r})"
    )


def _wait_for_cr_absent(kind, name, namespace=None, timeout=30, poll_interval=2):
    """Wait until a CR is deleted (no longer found by the API server)."""
    namespace = namespace or _ns()
    deadline = time.time() + timeout
    while time.time() < deadline:
        if _get_cr(kind, name, namespace) is None:
            return
        time.sleep(poll_interval)
    raise TimeoutError(
        f"{kind}/{name} in {namespace} still exists after {timeout}s"
    )


def _delete_crs_and_wait(resources, timeout=60):
    """Delete a set of CRs, then wait until every deletion is complete."""
    resources = list(resources)
    for kind, name, namespace in resources:
        _delete_cr(kind, name, namespace=namespace)
    for kind, name, namespace in resources:
        _wait_for_cr_absent(kind, name, namespace=namespace, timeout=timeout)


def _delete_governance_and_wait(*, subscriptions=(), auth_policies=(), timeout=60):
    """Delete subscriptions before auth policies and wait for all finalizers."""
    resources = [
        ("maassubscription", name, namespace)
        for name, namespace in subscriptions
    ]
    resources.extend(
        ("maasauthpolicy", name, namespace)
        for name, namespace in auth_policies
    )
    _delete_crs_and_wait(resources, timeout=timeout)


# ---------------------------------------------------------------------------
# Controller scaling utilities
# ---------------------------------------------------------------------------

def _scale_controller(replicas, namespace=None, timeout=60):
    """
    Scale the maas-controller deployment.

    Args:
        replicas: Target replica count (0 to disable, 1+ to enable)
        namespace: Deployment namespace (defaults to DEPLOYMENT_NAMESPACE env or 'opendatahub')
        timeout: Max seconds to wait for scaling operation (default: 60)

    Raises:
        subprocess.CalledProcessError: If kubectl scale fails
        TimeoutError: If pods don't reach desired state within timeout
    """
    namespace = namespace or os.environ.get("DEPLOYMENT_NAMESPACE", "opendatahub")

    log.info(f"Scaling maas-controller to {replicas} replicas in namespace {namespace}...")

    # Scale the deployment
    subprocess.run(
        ["oc", "scale", "deployment", "maas-controller",
         f"--replicas={replicas}", "-n", namespace],
        check=True,
        capture_output=True,
        text=True,
        timeout=timeout
    )

    # Wait for pods to reach desired state
    if replicas == 0:
        # Wait for all pods to terminate
        log.debug(f"Waiting for maas-controller pods to terminate (timeout: {timeout}s)...")
        subprocess.run(
            ["oc", "wait", "--for=delete", "pod",
             "-l", "app=maas-controller", "-n", namespace,
             f"--timeout={timeout}s"],
            check=False,  # Don't fail if no pods exist
            capture_output=True,
            text=True
        )
        log.info("✓ maas-controller scaled down to 0 replicas")
    else:
        # Wait for pods to become ready
        log.debug(f"Waiting for maas-controller pods to become ready (timeout: {timeout}s)...")
        try:
            subprocess.run(
                ["oc", "wait", "--for=condition=ready", "pod",
                 "-l", "app=maas-controller", "-n", namespace,
                 f"--timeout={timeout}s"],
                check=True,
                capture_output=True,
                text=True
            )
            log.info(f"✓ maas-controller scaled to {replicas} replica(s)")
        except subprocess.CalledProcessError as e:
            # Log but don't fail - sometimes pods need extra time
            log.warning(f"Pods may not be ready yet: {e.stderr}")
            time.sleep(5)  # Give it a bit more time


def _scale_controller_down(namespace=None, timeout=60):
    """Scale maas-controller to 0 replicas (convenience wrapper)."""
    _scale_controller(0, namespace, timeout)


def _scale_controller_up(namespace=None, timeout=60):
    """Scale maas-controller to 1 replica (convenience wrapper)."""
    _scale_controller(1, namespace, timeout)


def _scale_kuadrant_controller(replicas, namespace="kuadrant-system", timeout=60):
    """
    Scale the kuadrant-operator deployment.

    Args:
        replicas: Target replica count (0 to disable, 1+ to enable)
        namespace: Deployment namespace (default: kuadrant-system)
        timeout: Max seconds to wait for scaling operation (default: 60)

    Raises:
        subprocess.CalledProcessError: If kubectl scale fails
        TimeoutError: If pods don't reach desired state within timeout
    """
    log.info(f"Scaling kuadrant-operator to {replicas} replicas in namespace {namespace}...")

    # Scale the deployment
    subprocess.run(
        ["oc", "scale", "deployment", "kuadrant-operator-controller-manager",
         f"--replicas={replicas}", "-n", namespace],
        check=True,
        capture_output=True,
        text=True,
        timeout=timeout
    )

    # Wait for pods to reach desired state
    if replicas == 0:
        # Wait for all pods to terminate
        log.debug(f"Waiting for kuadrant-operator pods to terminate (timeout: {timeout}s)...")
        subprocess.run(
            ["oc", "wait", "--for=delete", "pod",
             "-l", "control-plane=controller-manager", "-n", namespace,
             f"--timeout={timeout}s"],
            check=False,  # Don't fail if no pods exist
            capture_output=True,
            text=True
        )
        log.info("✓ kuadrant-operator scaled down to 0 replicas")
    else:
        # Wait for pods to become ready
        log.debug(f"Waiting for kuadrant-operator pods to become ready (timeout: {timeout}s)...")
        try:
            subprocess.run(
                ["oc", "wait", "--for=condition=ready", "pod",
                 "-l", "control-plane=controller-manager", "-n", namespace,
                 f"--timeout={timeout}s"],
                check=True,
                capture_output=True,
                text=True
            )
            log.info(f"✓ kuadrant-operator scaled to {replicas} replica(s)")
        except subprocess.CalledProcessError:
            log.warning(f"Pods may not be ready yet (timeout: {timeout}s)")
            raise


def _scale_kuadrant_controller_down(namespace="kuadrant-system", timeout=60):
    """Scale kuadrant-operator to 0 replicas (convenience wrapper)."""
    _scale_kuadrant_controller(0, namespace, timeout)


def _scale_kuadrant_controller_up(namespace="kuadrant-system", timeout=60):
    """Scale kuadrant-operator to 1 replica (convenience wrapper)."""
    _scale_kuadrant_controller(1, namespace, timeout)


# ---------------------------------------------------------------------------
# Multi-tenant model helpers
# ---------------------------------------------------------------------------

def _create_llmis(
    name: str,
    namespace: str,
    gateway_name: str,
    gateway_namespace: str = "openshift-ingress",
    model_name: str = "facebook/opt-125m",
    scheduler: bool = False,
    *,
    echo: bool = False,
    spec_annotations: Optional[dict] = None,
):
    """Create a simulated LLMInferenceService pointing to a specific gateway.

    Args:
        name: LLMIS name
        namespace: Namespace to create LLMIS in
        gateway_name: Gateway name to route through
        gateway_namespace: Gateway namespace (default: openshift-ingress)
        model_name: spec.model.name (the model identity used for BBR/ResolvedModelAlias).
            Defaults to "facebook/opt-125m"; override to test model-identity-collision
            scenarios where two LLMISs intentionally share a model name.
        scheduler: Serve the model through an InferencePool and its endpoint picker
            instead of a plain Service.
        echo: Run the simulator in echo mode: the completion repeats the last user
            message, so a test sizes the response with its prompt and can compare
            them. Needs a model_name that does not resolve on HuggingFace
            (test/e2e/fixtures/README.md).
        spec_annotations: spec.annotations, which KServe reads for per-service
            settings such as serving.kserve.io/route-rule-naming.
    """
    if echo and model_name == "facebook/opt-125m":
        raise ValueError(
            "echo=True needs a made-up model_name: on the echo simulator image "
            "facebook/opt-125m takes the real-tokenizer path"
        )
    if echo:
        image = LLM_D_INFERENCE_SIM_ECHO_IMAGE
        # The simulator rejects a prompt over --max-model-len (default 1024 tokens)
        # with a 400, and in echo mode the prompt is the payload under test.
        mode_args = ["--mode", "echo", "--max-model-len", "131072"]
        ready_path = "/ready"
    else:
        image = LLM_D_INFERENCE_SIM_IMAGE
        mode_args = ["--mode", "random"]
        ready_path = "/health/ready"
    llmis = {
        "apiVersion": "serving.kserve.io/v1alpha2",
        "kind": "LLMInferenceService",
        "metadata": {
            "name": name,
            "namespace": namespace,
        },
        "spec": {
            "model": {
                "name": model_name,
                # uri is required by the LLMIS schema but not used by llm-d-inference-sim.
                "uri": "hf://placeholder/no-model",
            },
            # Skip storage-initializer; simulator generates responses without model weights.
            "storageInitializer": {
                "enabled": False,
            },
            "replicas": 1,
            "router": {
                "gateway": {
                    "refs": [
                        {
                            "name": gateway_name,
                            "namespace": gateway_namespace,
                        }
                    ]
                },
                "route": {},  # Required for KServe to create HTTPRoute
            },
            "template": {
                "containers": [
                    {
                        "name": "main",
                        "image": image,
                        "command": ["/app/llm-d-inference-sim"],
                        "args": [
                            "--port", "8000",
                            "--model", model_name,
                            *mode_args,
                            "--no-mm-encoder-only",
                            "--ssl-certfile", "/var/run/kserve/tls/tls.crt",
                            "--ssl-keyfile", "/var/run/kserve/tls/tls.key",
                        ],
                        "ports": [
                            {
                                "containerPort": 8000,
                                "name": "https",
                                "protocol": "TCP",
                            }
                        ],
                        "livenessProbe": {
                            "httpGet": {
                                "path": "/health",
                                "port": "https",
                                "scheme": "HTTPS",
                            }
                        },
                        "readinessProbe": {
                            "httpGet": {
                                "path": ready_path,
                                "port": "https",
                                "scheme": "HTTPS",
                            }
                        },
                    }
                ]
            },
        },
    }
    if scheduler:
        llmis["spec"]["router"]["scheduler"] = {}
    if echo:
        # The simulator was OOMKilled at 1Gi after a few hundred 470 KB echoes.
        llmis["spec"]["template"]["containers"][0]["resources"] = {
            "requests": {"cpu": "100m", "memory": "512Mi"},
            "limits": {"cpu": "1", "memory": "2Gi"},
        }
    if spec_annotations:
        llmis["spec"]["annotations"] = dict(spec_annotations)
    _apply_cr(llmis)


def _create_maas_model_ref(name: str, namespace: str, llmis_name: str, *, tenant_ref: Optional[str] = None):
    """Create a MaaSModelRef pointing to an LLMInferenceService.

    Args:
        name: MaaSModelRef name
        namespace: Namespace to create MaaSModelRef in
        llmis_name: LLMInferenceService name to reference
    """
    spec = {
        "modelRef": {
            "kind": "LLMInferenceService",
            "name": llmis_name,
        }
    }
    if tenant_ref:
        spec["tenantRef"] = tenant_ref

    _apply_cr({
        "apiVersion": "maas.opendatahub.io/v1alpha1",
        "kind": "MaaSModelRef",
        "metadata": {
            "name": name,
            "namespace": namespace,
        },
        "spec": spec,
    })
