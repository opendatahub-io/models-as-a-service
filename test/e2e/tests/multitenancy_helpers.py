"""Shared helpers for multi-tenancy Phase 1 E2E tests (S1 / S11 / S6)."""

from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import time
import uuid
from typing import Any, Optional

import pytest
import requests

MULTITENANCY_PHASE_TIMEOUT = int(os.environ.get("E2E_MULTITENANCY_PHASE_TIMEOUT", "120"))
# Parallel workers can create many simulators at once; 180s was flaking on
# MinimumReplicasUnavailable under Konflux group-test load (see PR #1521 run).
MODEL_BACKEND_READY_TIMEOUT = int(os.environ.get("E2E_MODEL_BACKEND_READY_TIMEOUT", "300"))
# Per-tenant Gateway Programmed wait (oc wait); Shepard nightly sets 600 on shared pools.
GATEWAY_PROGRAMMED_TIMEOUT = int(os.environ.get("E2E_GATEWAY_PROGRAMMED_TIMEOUT", "300"))

from test_helper import (
    DEPLOYMENT_NAMESPACE,
    MAAS_API_DEPLOYMENT_NAMESPACE,
    MODEL_NAMESPACE,
    MODEL_REF,
    OC_TIMEOUT,
    SUBSCRIPTION_TRLP_STATUS_TIMEOUT,
    TIMEOUT,
    TLS_VERIFY,
    _apply_cr,
    create_reencrypt_route,
    _delete_cr,
    _is_transient_gateway_response,
    _ns,
    _run_oc,
    create_api_key_at,  # noqa: F401 - re-exported for tenant-scoped maas-api callers
    kubectl_curl,
    wait_for_route_admitted,
)

AUTH_REASON_HEADER = "x-ext-auth-reason"

LLMISVC_V1ALPHA2 = "llminferenceservices.v1alpha2.serving.kserve.io"
AITENANT_CRD = "aitenants.maas.opendatahub.io"
AITENANT_KIND = "aitenant"
TENANT_CONFIG_KIND = "maastenantconfig"
TENANT_CR_NAME = "default-tenant"

LABEL_AI_GATEWAY_TENANT = "ai-gateway.opendatahub.io/tenant"
LABEL_MANAGED_BY_AITENANT = "maas.opendatahub.io/managed-by-aitenant"
LABEL_TENANT_NAME = "maas.opendatahub.io/tenant-name"
LABEL_TENANT_NAMESPACE = "maas.opendatahub.io/tenant-namespace"
LABEL_TENANT_INSTANCE = "maas.opendatahub.io/tenant-instance"
ANNOTATION_AITENANT_NAME = "maas.opendatahub.io/aitenant-name"
ANNOTATION_AITENANT_NAMESPACE = "maas.opendatahub.io/aitenant-namespace"
ANNOTATION_PAYLOAD_PROCESSING_TYPE = "maas.opendatahub.io/payload-processing-type"
ANNOTATION_USE_OIDC_SUB = "maas.opendatahub.io/use-oidc-sub"
CONDITION_OIDC_IDENTITY_MODE = "OIDCIdentityModeDefaulted"
PAYLOAD_PROCESSING_TYPE_PRAXIS = "praxis"
PAYLOAD_PROCESSING_TYPE_IPP = "ipp"

DEFAULT_AITENANT_NAME = "models-as-a-service"

FINALIZER_SUBSCRIPTION = "maas.opendatahub.io/subscription-cleanup"
FINALIZER_AUTHPOLICY = "maas.opendatahub.io/authpolicy-cleanup"
FINALIZER_TENANT_CLEANUP = "maas.opendatahub.io/tenant-cleanup"

GATEWAY_AUTH_POLICY_NAME = "maas-gateway-auth"

AITENANT_NAMESPACE = os.environ.get("AITENANT_NAMESPACE", "ai-tenants")
GATEWAY_NAMESPACE = os.environ.get("GATEWAY_NAMESPACE", "openshift-ingress")
DEFAULT_GATEWAY_NAME = os.environ.get("GATEWAY_NAME", "maas-default-gateway")
AITENANT_GATEWAY_CLASS_NAME = os.environ.get("AITENANT_GATEWAY_CLASS_NAME", "openshift-default")
INFRA_NAMESPACE = MAAS_API_DEPLOYMENT_NAMESPACE

DISCOVERY_ARG = "--enable-tenant-namespace-discovery=true"
SENSITIVE_FIELD_PATTERN = (
    r"password|passwd|pwd|secret|token|api[_-]?key|apikey|key|credential|authorization|cookie|session|dsn|uri|url"
)
SENSITIVE_FIELD_RE = re.compile(
    rf"({SENSITIVE_FIELD_PATTERN})",
    re.IGNORECASE,
)
SENSITIVE_VALUE_PATTERNS = (
    re.compile(r"\bBearer\s+[A-Za-z0-9._~+/=-]+", re.IGNORECASE),
    re.compile(r"\bsk-oai-[A-Za-z0-9._-]+", re.IGNORECASE),
    re.compile(r"\bpostgres(?:ql)?://[^\s\"']+", re.IGNORECASE),
    re.compile(r"\b[a-z][a-z0-9+.-]*://[^/\s:@\"'<>]+(?::[^@\s/\"'<>]+)?@[^\s\"'<>]+", re.IGNORECASE),
)


def _oc_bin() -> str:
    path = shutil.which("oc")
    if not path:
        raise RuntimeError("`oc` binary not found in PATH")
    return path


def _oc_run(args, *, input_text: Optional[str] = None, timeout: Optional[int] = None):
    return _run_oc([_oc_bin(), *args], input_text=input_text, timeout=timeout)


def _oc_output_not_found(result) -> bool:
    combined = (result.stderr or "") + (result.stdout or "")
    return "(NotFound)" in combined or "not found" in combined.lower()


def env_bool(name: str, default: bool = False) -> bool:
    value = os.environ.get(name)
    if value is None:
        return default
    return value.lower() in {"1", "true", "yes", "y", "on"}


def external_oidc_from_env() -> Optional[dict[str, str]]:
    """Return the deployed OIDC config used by the default tenant, when enabled.

    When Shepard gather-maas-test-config exports Konflux parity fields, include the
    same strict audience/purpose contract on every AITenant so worker tenants match
    the config tenant (models-as-a-service on maas-default-gateway).
    """
    issuer = os.environ.get("OIDC_ISSUER_URL", "")
    if not env_bool("EXTERNAL_OIDC") or not issuer:
        return None
    oidc: dict[str, str] = {
        "issuerUrl": issuer,
        "clientId": os.environ.get("OIDC_CLIENT_ID", "test-client"),
    }
    audience = os.environ.get("OIDC_AUDIENCE", "").strip()
    purpose_claim = os.environ.get("OIDC_ACCESS_TOKEN_PURPOSE_CLAIM", "").strip()
    purpose = os.environ.get("OIDC_ACCESS_TOKEN_PURPOSE", "").strip()
    if audience:
        oidc["audience"] = audience
    if purpose_claim:
        oidc["accessTokenPurposeClaim"] = purpose_claim
    if purpose:
        oidc["accessTokenPurpose"] = purpose
    return oidc


def tenant_b_external_oidc_from_env() -> Optional[dict[str, str]]:
    """Return the tenant-b OIDC config used by tenant-isolation tests."""
    if not env_bool("EXTERNAL_OIDC"):
        return None

    issuer = os.environ.get("OIDC_ISSUER_URL_TENANT_B", "")
    if not issuer:
        default_issuer = os.environ.get("OIDC_ISSUER_URL", "")
        if "tenant-a" not in default_issuer:
            raise RuntimeError(
                "Tenant-isolation OIDC requires OIDC_ISSUER_URL_TENANT_B, or an "
                f"OIDC_ISSUER_URL containing 'tenant-a' (got {default_issuer!r})"
            )
        issuer = default_issuer.replace("tenant-a", "tenant-b")

    return {
        "issuerUrl": issuer,
        "clientId": os.environ.get("OIDC_CLIENT_ID_TENANT_B", "test-client"),
    }


def _redact_sensitive_text(text: str) -> str:
    """Apply sensitive-value and JSON/single-quoted field redactions, no truncation."""
    for pattern in SENSITIVE_VALUE_PATTERNS:
        text = pattern.sub("<redacted>", text)
    text = re.sub(
        rf'("(?:[^"]*(?:{SENSITIVE_FIELD_PATTERN})[^"]*)"\s*:\s*)"[^"]*"',
        r'\1"<redacted>"',
        text,
        flags=re.IGNORECASE,
    )
    text = re.sub(
        rf"('(?:[^']*(?:{SENSITIVE_FIELD_PATTERN})[^']*)'\s*:\s*)'[^']*'",
        r"\1'<redacted>'",
        text,
        flags=re.IGNORECASE,
    )
    return text


def redact_sensitive(value: Any, *, max_length: int = 300) -> str:
    """Return a short string safe enough for CI assertion messages."""
    text = _redact_sensitive_text(str(value))
    if len(text) > max_length:
        return f"{text[:max_length]}...<truncated>"
    return text


def redact_mapping(mapping: dict[str, Any]) -> dict[str, Any]:
    return {
        key: "<redacted>" if SENSITIVE_FIELD_RE.search(key) else value
        for key, value in sorted(mapping.items())
    }


def response_summary(response: requests.Response, *, max_body: int = 300) -> str:
    reason = response.headers.get(AUTH_REASON_HEADER)
    return (
        f"status={response.status_code} {AUTH_REASON_HEADER}={reason!r} "
        f"body={redact_sensitive(response.text, max_length=max_body)}"
    )


def is_gateway_auth_denial(response: requests.Response) -> bool:
    """True when a 401/403 is the gateway AuthPolicy's verdict, not a reload gap.

    Authorino's denials carry ``x-ext-auth-reason`` and the wasm-shim forwards it
    even when the body is empty. The header's value varies across Authorino
    versions, so only its presence counts. Without it, empty 401/403 and the
    generic 403 body stay transient (``_is_transient_gateway_response``).
    """
    if response.status_code not in (401, 403):
        return False
    return AUTH_REASON_HEADER in response.headers or not _is_transient_gateway_response(response)


def _apply(obj: dict) -> None:
    result = _oc_run(["apply", "-f", "-"], input_text=json.dumps(obj))
    if result.returncode != 0:
        raise RuntimeError(f"`oc apply` failed: {result.stderr.strip() or result.stdout.strip()}")


def _create_expect_failure(obj: dict) -> str:
    result = _oc_run(["create", "-f", "-"], input_text=json.dumps(obj))
    combined = (result.stderr or "") + (result.stdout or "")
    if result.returncode == 0:
        raise AssertionError(f"`oc create` unexpectedly succeeded: {combined}")
    return combined


def _delete(kind: str, name: str, namespace: Optional[str] = None, *, timeout: str = "60s") -> None:
    args = ["delete", kind, name, "--ignore-not-found", f"--timeout={timeout}"]
    if namespace:
        args.extend(["-n", namespace])
    process_timeout = OC_TIMEOUT + 30
    if timeout.endswith("s") and timeout[:-1].isdigit():
        process_timeout = max(process_timeout, int(timeout[:-1]) + 30)
    result = _oc_run(args, timeout=process_timeout)
    if result.returncode != 0:
        raise RuntimeError(f"`oc {' '.join(args)}` failed: {result.stderr.strip() or result.stdout.strip()}")


def delete_best_effort(kind: str, name: str, namespace: Optional[str] = None, *, timeout: str = "60s") -> None:
    try:
        _delete(kind, name, namespace, timeout=timeout)
    except Exception as exc:  # noqa: BLE001
        print(f"[cleanup] failed to delete {kind}/{name}: {exc}")


def get_json_or_none(kind: str, name: str, namespace: Optional[str] = None) -> Optional[dict]:
    args = ["get", kind, name, "-o", "json"]
    if namespace:
        args.extend(["-n", namespace])
    result = _oc_run(args)
    if result.returncode == 0:
        return json.loads(result.stdout)
    if _oc_output_not_found(result):
        return None
    raise RuntimeError(f"`oc {' '.join(args)}` failed: {result.stderr.strip() or result.stdout.strip()}")


def list_json(
    kind: str,
    namespace: Optional[str] = None,
    *,
    labels: Optional[str] = None,
    all_namespaces: bool = False,
) -> list[dict]:
    """List ``kind`` as parsed JSON.

    Without ``namespace`` this lists the current context's namespace, not the
    cluster — pass ``all_namespaces=True`` when the objects can live anywhere.
    """
    args = ["get", kind, "-o", "json"]
    if all_namespaces:
        args.append("-A")
    elif namespace:
        args.extend(["-n", namespace])
    if labels:
        args.extend(["-l", labels])
    result = _oc_run(args)
    if result.returncode == 0:
        return json.loads(result.stdout).get("items") or []
    if _oc_output_not_found(result):
        return []
    raise RuntimeError(f"`oc {' '.join(args)}` failed: {result.stderr.strip() or result.stdout.strip()}")


def wait_until(check, timeout: int, what: str, interval: int = 5):
    """Poll check() until it returns a truthy value. Assertion failures and transient
    cluster or HTTP errors count as "not yet"; the last one ends up in the timeout message."""
    deadline = time.time() + timeout
    while True:
        try:
            result = check()
            if result:
                return result
            last = result
        except (AssertionError, subprocess.TimeoutExpired, requests.RequestException) as exc:
            last = exc
        assert time.time() < deadline, f"{what} within {timeout}s; last: {last}"
        time.sleep(interval)


def wait_for_json(
    kind: str,
    name: str,
    namespace: Optional[str] = None,
    *,
    predicate=None,
    timeout: Optional[int] = None,
    interval: int = 5,
) -> dict:
    if timeout is None:
        timeout = int(os.environ.get("E2E_AITENANT_READY_TIMEOUT", "180"))
    deadline = time.time() + timeout
    last_obj = None
    while time.time() < deadline:
        obj = get_json_or_none(kind, name, namespace)
        if obj is not None:
            last_obj = obj
            if predicate is None or predicate(obj):
                return obj
        time.sleep(interval)
    raise AssertionError(
        f"{kind}/{name} in {namespace or '<cluster>'} did not satisfy condition. Last object: {last_obj}"
    )


def wait_for_not_found(
    kind: str,
    name: str,
    namespace: Optional[str] = None,
    *,
    timeout: int = 120,
    interval: int = 5,
) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if get_json_or_none(kind, name, namespace) is None:
            return
        time.sleep(interval)
    raise AssertionError(f"{kind}/{name} in {namespace or '<cluster>'} still exists")


def wait_for_finalizer(
    kind: str,
    name: str,
    namespace: str,
    finalizer: str,
    *,
    present: bool = True,
    timeout: int = 120,
    interval: int = 5,
) -> dict:
    def _predicate(obj: dict) -> bool:
        finalizers = obj.get("metadata", {}).get("finalizers") or []
        return (finalizer in finalizers) if present else (finalizer not in finalizers)

    return wait_for_json(kind, name, namespace, predicate=_predicate, timeout=timeout, interval=interval)


def wait_for_status_phase(
    kind: str,
    name: str,
    namespace: str,
    *,
    expected_phase: Optional[str | tuple[str, ...]] = None,
    timeout: int = MULTITENANCY_PHASE_TIMEOUT,
    interval: int = 5,
) -> dict:
    def _predicate(obj: dict) -> bool:
        phase = (obj.get("status") or {}).get("phase")
        if expected_phase is None:
            return bool(phase)
        if isinstance(expected_phase, tuple):
            return phase in expected_phase
        return phase == expected_phase

    return wait_for_json(kind, name, namespace, predicate=_predicate, timeout=timeout, interval=interval)


def wait_for_status_condition(
    kind: str,
    name: str,
    namespace: str,
    *,
    condition_type: str,
    expected_status: str = "True",
    timeout: int = 120,
    interval: int = 5,
) -> dict:
    def _predicate(obj: dict) -> bool:
        for condition in (obj.get("status") or {}).get("conditions") or []:
            if condition.get("type") == condition_type and condition.get("status") == expected_status:
                return True
        return False

    return wait_for_json(kind, name, namespace, predicate=_predicate, timeout=timeout, interval=interval)


def wait_for_gateway_authpolicy_ready(
    gateway_name: str,
    namespace: str = GATEWAY_NAMESPACE,
    *,
    timeout: int = 120,
) -> dict:
    """Wait for the gateway AuthPolicy to be both Accepted and Enforced."""
    auth_name = per_tenant_gateway_policy_names(gateway_name, gateway_name)["gateway_authpolicy"]

    def _predicate(obj: dict) -> bool:
        conditions = (obj.get("status") or {}).get("conditions") or []
        accepted = False
        enforced = False
        for c in conditions:
            if c.get("type") == "Accepted" and c.get("status") == "True":
                accepted = True
            if c.get("type") == "Enforced" and c.get("status") == "True":
                enforced = True
        return accepted and enforced

    return wait_for_json("authpolicy", auth_name, namespace, predicate=_predicate, timeout=timeout)


def wait_for_route_auth_enforced(
    model_url: str,
    *,
    model_name: str = "facebook/opt-125m",
    what: Optional[str] = None,
    timeout: int = 180,
    stable_for: int = 10,
) -> None:
    """Wait until the gateway rejects an unknown API key on a model route.

    ``model_url`` is the model's OpenAI base URL (ending in ``/v1``). AuthPolicy
    Enforced does not cover a route Kuadrant has not programmed yet: the
    wasm-shim passes unmatched routes through, so any key gets a 200. The real
    rejection of an unknown key is the gateway AuthPolicy's auth-valid rule,
    recognised by ``is_gateway_auth_denial``. Tenant gateways' istio-proxy also
    crashes once on the first Kuadrant wasm load, so rejections must hold across
    ``stable_for`` seconds, not one probe.
    """
    url = f"{model_url}/chat/completions"
    headers = bearer_headers(f"sk-oai-probe-{uuid.uuid4().hex[:16]}")
    body = {"model": model_name, "messages": [{"role": "user", "content": "hello"}]}
    rejected_since: Optional[float] = None

    def _check() -> bool:
        nonlocal rejected_since
        try:
            response = requests.post(url, headers=headers, json=body, timeout=TIMEOUT, verify=TLS_VERIFY)
        except requests.RequestException:
            rejected_since = None
            raise
        if not is_gateway_auth_denial(response):
            rejected_since = None
            raise AssertionError(response_summary(response))
        now = time.time()
        if rejected_since is None:
            rejected_since = now
        if now - rejected_since < stable_for:
            raise AssertionError(
                f"rejected for {now - rejected_since:.0f}s of {stable_for}s: {response_summary(response)}"
            )
        return True

    wait_until(
        _check,
        timeout,
        what or f"{url} did not reject an unknown API key for {stable_for}s",
        interval=2,
    )


def wait_for_deployment_available(name: str, namespace: str = INFRA_NAMESPACE, *, timeout: int = 180) -> dict:
    def _predicate(obj: dict) -> bool:
        status = obj.get("status") or {}
        if status.get("availableReplicas", 0) < 1:
            return False
        for condition in status.get("conditions") or []:
            if condition.get("type") == "Available" and condition.get("status") == "True":
                return True
        return False

    return wait_for_json("deployment", name, namespace, predicate=_predicate, timeout=timeout)


def wait_for_annotation_contains(
    kind: str,
    name: str,
    namespace: str,
    annotation: str,
    expected_values: list[str],
    *,
    timeout: int = 180,
    interval: int = 5,
) -> list[str]:
    last_values: list[str] = []

    def _predicate(obj: dict) -> bool:
        nonlocal last_values
        annotations = obj.get("metadata", {}).get("annotations") or {}
        last_values = parse_annotation_list(annotations.get(annotation, ""))
        return all(value in last_values for value in expected_values)

    wait_for_json(kind, name, namespace, predicate=_predicate, timeout=timeout, interval=interval)
    return last_values


def controller_has_tenant_namespace_discovery() -> bool:
    result = _oc_run(["get", "deployment", "maas-controller", "-n", DEPLOYMENT_NAMESPACE, "-o", "json"])
    if result.returncode != 0:
        return False
    deployment = json.loads(result.stdout)
    containers = deployment.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or []
    if not containers:
        return False
    args = containers[0].get("args") or []
    return DISCOVERY_ARG in args or "--enable-tenant-namespace-discovery" in args


def patch_controller_tenant_namespace_discovery(*, enabled: bool = True) -> None:
    """Patch maas-controller Deployment to enable or disable tenant namespace discovery."""
    result = _oc_run(["get", "deployment", "maas-controller", "-n", DEPLOYMENT_NAMESPACE, "-o", "json"])
    if result.returncode != 0:
        raise RuntimeError(f"failed to read maas-controller deployment: {result.stderr.strip()}")

    deployment = json.loads(result.stdout)
    containers = deployment["spec"]["template"]["spec"]["containers"]
    args = list(containers[0].get("args") or [])
    args = [a for a in args if not a.startswith("--enable-tenant-namespace-discovery")]
    if enabled:
        args.append(DISCOVERY_ARG)
    containers[0]["args"] = args

    patch = json.dumps(deployment)
    apply_result = _oc_run(["apply", "-f", "-"], input_text=patch)
    if apply_result.returncode != 0:
        raise RuntimeError(
            f"failed to patch maas-controller deployment: {apply_result.stderr.strip() or apply_result.stdout.strip()}"
        )

    rollout = _oc_run(
        ["rollout", "status", f"deployment/maas-controller", "-n", DEPLOYMENT_NAMESPACE, "--timeout=180s"],
        timeout=200,
    )
    if rollout.returncode != 0:
        raise RuntimeError(f"maas-controller rollout failed: {rollout.stderr.strip() or rollout.stdout.strip()}")


def require_tenant_namespace_discovery():
    if env_bool("ENABLE_TENANT_NAMESPACE_DISCOVERY"):
        if not controller_has_tenant_namespace_discovery():
            pytest.fail(
                "ENABLE_TENANT_NAMESPACE_DISCOVERY=true but maas-controller is missing "
                f"{DISCOVERY_ARG}; patch the deployment or run prow with multitenancy setup"
            )
        return
    if not controller_has_tenant_namespace_discovery():
        pytest.skip(
            f"maas-controller does not have {DISCOVERY_ARG}; "
            "set ENABLE_TENANT_NAMESPACE_DISCOVERY=true and patch the deployment to run multi-tenancy E2E"
        )


def require_s27_blocked_story_enabled(story: str) -> None:
    env_name = f"ENABLE_{story.upper()}_E2E"
    if not env_bool(env_name):
        pytest.skip(f"{story} E2E is present but gated until the backing story lands; set {env_name}=true")


def require_aitenant_crd():
    result = _oc_run(["get", "crd", AITENANT_CRD])
    if result.returncode != 0:
        if _oc_output_not_found(result):
            if env_bool("ENABLE_TENANT_NAMESPACE_DISCOVERY"):
                pytest.fail(f"Missing CRD {AITENANT_CRD}; multi-tenancy discovery E2E cannot run")
            pytest.skip(f"Missing CRD {AITENANT_CRD}; AITenant tests are not applicable")
        pytest.fail(f"`oc get crd {AITENANT_CRD}` failed: {result.stderr.strip() or result.stdout.strip()}")


def new_discovery_case(*, use_default_gateway: bool = False) -> dict[str, str]:
    suffix = uuid.uuid4().hex[:8]
    tenant_name = f"e2e-mt-{suffix}"
    return {
        "suffix": suffix,
        "tenant_ns": f"ai-tenant-{tenant_name}",
        "tenant_label_name": tenant_name,
        "gateway_name": DEFAULT_GATEWAY_NAME if use_default_gateway else tenant_name,
        "policy_name": f"e2e-policy-{suffix}",
        "subscription_name": f"e2e-sub-{suffix}",
    }


def new_named_tenant_case(prefix: str) -> dict[str, str]:
    """Create a stable-ish tenant case with a caller-provided DNS-safe prefix."""
    suffix = uuid.uuid4().hex[:6]
    tenant_name = f"{prefix}-{suffix}"
    return {
        "suffix": suffix,
        "tenant_ns": f"ai-tenant-{tenant_name}",
        "tenant_label_name": tenant_name,
        "gateway_name": tenant_name,
        "policy_name": f"{tenant_name}-policy",
        "subscription_name": f"{tenant_name}-sub",
    }


def gateway_access_label_key(gateway_name: str) -> str:
    return f"maas.opendatahub.io/gateway-access-{gateway_name}"


def apply_gateway_access_label(namespace: str, gateway_name: str) -> None:
    ensure_namespace(namespace, labels={gateway_access_label_key(gateway_name): "true"})


def remove_gateway_access_label(namespace: str, gateway_name: str) -> None:
    patch = {"metadata": {"labels": {gateway_access_label_key(gateway_name): None}}}
    result = _oc_run(["patch", "namespace", namespace, "--type=merge", "-p", json.dumps(patch)])
    if result.returncode != 0 and not _oc_output_not_found(result):
        raise RuntimeError(f"failed to remove gateway access label from {namespace}: {result.stderr.strip()}")


def ensure_namespace(name: str, *, labels: Optional[dict[str, str]] = None) -> None:
    result = _oc_run(["create", "namespace", name])
    if result.returncode != 0 and "AlreadyExists" not in (result.stderr or "") and "already exists" not in (result.stderr or "").lower():
        raise RuntimeError(f"failed to create namespace {name}: {result.stderr.strip() or result.stdout.strip()}")
    if labels:
        patch = {"metadata": {"labels": labels}}
        patch_result = _oc_run(["patch", "namespace", name, "--type=merge", "-p", json.dumps(patch)])
        if patch_result.returncode != 0:
            raise RuntimeError(f"failed to label namespace {name}: {patch_result.stderr.strip()}")


def apply_discovery_labels(namespace: str, tenant_label_name: str) -> None:
    ensure_namespace(namespace)
    patch = {
        "metadata": {
            "labels": {
                LABEL_AI_GATEWAY_TENANT: tenant_label_name,
                LABEL_MANAGED_BY_AITENANT: "true",
                LABEL_TENANT_NAME: tenant_label_name,
                LABEL_TENANT_NAMESPACE: namespace,
            }
        }
    }
    result = _oc_run(["patch", "namespace", namespace, "--type=merge", "-p", json.dumps(patch)])
    if result.returncode != 0:
        raise RuntimeError(f"failed to apply discovery labels to {namespace}: {result.stderr.strip()}")


def remove_discovery_labels(namespace: str) -> None:
    patch = {
        "metadata": {
            "labels": {
                LABEL_AI_GATEWAY_TENANT: None,
                LABEL_MANAGED_BY_AITENANT: None,
                LABEL_TENANT_NAME: None,
                LABEL_TENANT_NAMESPACE: None,
            }
        }
    }
    result = _oc_run(["patch", "namespace", namespace, "--type=merge", "-p", json.dumps(patch)])
    if result.returncode != 0:
        raise RuntimeError(f"failed to remove discovery labels from {namespace}: {result.stderr.strip()}")


def apply_tenant_cr(
    namespace: str,
    gateway_name: str,
    *,
    gateway_namespace: str = GATEWAY_NAMESPACE,
    external_oidc: Optional[dict[str, str]] = None,
) -> None:
    # gateway_name/gateway_namespace/external_oidc are kept for older callers.
    # Gateway and OIDC platform context now belongs to AITenant; MaasTenantConfig
    # only enables the namespace for MaaS runtime CRs and carries API key/telemetry config.
    _ = (gateway_name, gateway_namespace, external_oidc)
    _apply(
        {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaasTenantConfig",
            "metadata": {"name": TENANT_CR_NAME, "namespace": namespace},
            "spec": {},
        }
    )


def apply_gateway_fixture(
    gateway_name: str,
    *,
    fixture_label: str,
    dual_http_listener: bool = False,
) -> None:
    gw_options_name = f"{gateway_name}-gw-options"
    service_ca_secret = f"{gateway_name}-gw-service-tls"
    gateway_access_label = gateway_access_label_key(gateway_name)
    namespace_selector = {
        "namespaces": {
            "from": "Selector",
            "selector": {"matchLabels": {gateway_access_label: "true"}},
        }
    }
    listeners = [
        {
            "name": "https",
            "port": 443,
            "protocol": "HTTPS",
            "allowedRoutes": namespace_selector,
            "tls": {
                "mode": "Terminate",
                "certificateRefs": [
                    {"group": "", "kind": "Secret", "name": service_ca_secret}
                ],
            },
        }
    ]
    if dual_http_listener:
        # Both hostnames are unset so the same HTTPRoutes match both listeners.
        listeners.append(
            {
                "name": "http",
                "port": 80,
                "protocol": "HTTP",
                "allowedRoutes": {
                    "namespaces": {
                        "from": "Selector",
                        "selector": {"matchLabels": {gateway_access_label: "true"}},
                    }
                },
            }
        )
    # Apply gateway access label to infra namespace where HTTPRoutes are created
    apply_gateway_access_label(INFRA_NAMESPACE, gateway_name)
    _apply(
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {
                "name": gw_options_name,
                "namespace": GATEWAY_NAMESPACE,
                "labels": {"e2e.maas.opendatahub.io/fixture": fixture_label},
            },
            "data": {
                "service": (
                    "metadata:\n"
                    "  annotations:\n"
                    f"    service.beta.openshift.io/serving-cert-secret-name: \"{service_ca_secret}\"\n"
                    "spec:\n"
                    "  type: ClusterIP\n"
                )
            },
        }
    )
    _apply(
        {
            "apiVersion": "gateway.networking.k8s.io/v1",
            "kind": "Gateway",
            "metadata": {
                "name": gateway_name,
                "namespace": GATEWAY_NAMESPACE,
                "labels": {
                    "app.kubernetes.io/component": "gateway",
                    "app.kubernetes.io/instance": gateway_name,
                    "app.kubernetes.io/name": "maas",
                    "e2e.maas.opendatahub.io/fixture": fixture_label,
                    "opendatahub.io/managed": "false",
                },
                "annotations": {
                    "opendatahub.io/managed": "false",
                    "security.opendatahub.io/authorino-tls-bootstrap": "true",
                },
            },
            "spec": {
                "gatewayClassName": AITENANT_GATEWAY_CLASS_NAME,
                "infrastructure": {
                    "parametersRef": {
                        "group": "",
                        "kind": "ConfigMap",
                        "name": gw_options_name,
                    }
                },
                "listeners": listeners,
            },
        }
    )


def cluster_domain_from_default_route() -> str:
    for route_name in ("maas-gateway-route",):
        route = get_json_or_none("route", route_name, GATEWAY_NAMESPACE)
        host = ((route or {}).get("spec") or {}).get("host", "")
        if host and "." in host:
            return host.split(".", 1)[1]
    gateway_host = os.environ.get("GATEWAY_HOST", "")
    if gateway_host and "." in gateway_host:
        return gateway_host.split(".", 1)[1]
    routes = list_json("route", GATEWAY_NAMESPACE, labels="app.kubernetes.io/name=maas")
    for route in routes:
        host = ((route or {}).get("spec") or {}).get("host", "")
        if host and "." in host:
            return host.split(".", 1)[1]
    raise RuntimeError(f"could not determine cluster apps domain from routes in {GATEWAY_NAMESPACE}")


def wait_for_gateway_programmed(
    gateway_name: str, *, timeout: int | None = None
) -> None:
    if timeout is None:
        timeout = GATEWAY_PROGRAMMED_TIMEOUT
    result = _oc_run(
        [
            "wait",
            "--for=condition=Programmed",
            f"gateway/{gateway_name}",
            "-n",
            GATEWAY_NAMESPACE,
            f"--timeout={timeout}s",
        ],
        timeout=timeout + 30,
    )
    if result.returncode != 0:
        raise RuntimeError(
            f"gateway {GATEWAY_NAMESPACE}/{gateway_name} did not become Programmed: "
            f"{result.stderr.strip() or result.stdout.strip()}"
        )


def _route_admitted(obj: dict) -> bool:
    for ingress in (obj.get("status") or {}).get("ingress") or []:
        for condition in ingress.get("conditions") or []:
            if condition.get("type") == "Admitted" and condition.get("status") == "True":
                return True
    return False


def gateway_route_host(gateway_name: str, *, namespace: str | None = None) -> str:
    """The route hostname exposing a gateway's listener.

    Shared by the tenant gateway helpers and the worker-tenant fixtures so
    both resolve gateway hosts the same way: waits for the route to be
    admitted first, so a just-created gateway's host is usable immediately.
    """
    ns = namespace or GATEWAY_NAMESPACE
    route = wait_for_json("route", f"{gateway_name}-route", ns, predicate=_route_admitted)
    host = (route.get("spec") or {}).get("host")
    if not host:
        raise RuntimeError(f"route {gateway_name}-route in {ns} missing spec.host")
    return host


def wait_for_httproute_accepted(
    route_name: str,
    namespace: str,
    gateway_name: str,
    gateway_namespace: str = GATEWAY_NAMESPACE,
    *,
    timeout: int = 180,
    interval: int = 5,
) -> dict:
    def _predicate(obj: dict) -> bool:
        for parent in (obj.get("status") or {}).get("parents") or []:
            parent_ref = parent.get("parentRef") or {}
            parent_namespace = parent_ref.get("namespace") or gateway_namespace
            if parent_ref.get("name") != gateway_name or parent_namespace != gateway_namespace:
                continue
            if any(
                condition.get("type") == "Accepted" and condition.get("status") == "True"
                for condition in parent.get("conditions") or []
            ):
                return True
        return False

    return wait_for_json("httproute", route_name, namespace, predicate=_predicate, timeout=timeout, interval=interval)


def wait_for_llmisvc_backend_ready(
    name: str,
    namespace: str,
    gateway_name: str,
    gateway_namespace: str = GATEWAY_NAMESPACE,
    *,
    timeout: Optional[int] = None,
) -> dict:
    """Wait until an LLMInferenceService, route, and serving workload are ready."""
    if timeout is None:
        timeout = MODEL_BACKEND_READY_TIMEOUT
    deploy_name = f"{name}-kserve"
    try:
        llmisvc = wait_for_llmisvc_route_ready(
            name,
            namespace,
            gateway_name,
            gateway_namespace,
            timeout=timeout,
        )
        wait_for_deployment_available(deploy_name, namespace=namespace, timeout=timeout)
        return llmisvc
    except AssertionError as exc:
        diagnostics = _llmisvc_readiness_diagnostics(
            name,
            namespace,
            gateway_name,
            gateway_namespace,
            deploy_name,
        )
        raise AssertionError(f"{exc}\nBackend readiness snapshot: {diagnostics}") from None


def _llmisvc_readiness_diagnostics(
    name: str,
    namespace: str,
    gateway_name: str,
    gateway_namespace: str,
    deployment_name: str,
) -> str:
    """Capture KServe, Gateway, namespace, and workload state for readiness failures."""

    def _get(kind: str, resource_name: str, resource_namespace: Optional[str]) -> Optional[dict]:
        try:
            return get_json_or_none(kind, resource_name, resource_namespace)
        except Exception as exc:  # noqa: BLE001 - diagnostics must not hide the readiness failure
            return {"diagnosticError": f"{type(exc).__name__}: {exc}"}

    llmisvc = _get(LLMISVC_V1ALPHA2, name, namespace) or {}
    gateway = _get("gateway", gateway_name, gateway_namespace) or {}
    tenant_namespace = _get("namespace", namespace, None) or {}
    deployment = _get("deployment", deployment_name, namespace) or {}

    llmisvc_status = llmisvc.get("status") or {}
    gateway_status = gateway.get("status") or {}
    snapshot = {
        "llminferenceservice": {
            "conditions": llmisvc_status.get("conditions"),
            "router": llmisvc_status.get("router"),
            "workloads": llmisvc_status.get("workloads"),
            "diagnosticError": llmisvc.get("diagnosticError"),
        },
        "gateway": {
            "listeners": (gateway.get("spec") or {}).get("listeners"),
            "conditions": gateway_status.get("conditions"),
            "listenerStatuses": gateway_status.get("listeners"),
            "diagnosticError": gateway.get("diagnosticError"),
        },
        "namespaceLabels": (tenant_namespace.get("metadata") or {}).get("labels"),
        "namespaceDiagnosticError": tenant_namespace.get("diagnosticError"),
        "deploymentStatus": deployment.get("status"),
        "deploymentDiagnosticError": deployment.get("diagnosticError"),
    }
    return json.dumps(snapshot, sort_keys=True, default=str)


def wait_for_llmisvc_route_ready(
    name: str,
    namespace: str,
    gateway_name: str,
    gateway_namespace: str = GATEWAY_NAMESPACE,
    *,
    timeout: int = MODEL_BACKEND_READY_TIMEOUT,
) -> dict:
    """Wait for KServe to report the current model ready and routed through the requested Gateway."""

    def _routed() -> dict:
        model = get_json_or_none(LLMISVC_V1ALPHA2, name, namespace)
        assert model, "LLMInferenceService not found"
        status = model.get("status") or {}
        generation = model["metadata"]["generation"]
        observed = status.get("observedGeneration")
        assert observed == generation, f"observed generation {observed}, expected {generation}"

        # KServe can list a Gateway even when it rejects the route. Check Ready in the same snapshot.
        conditions = status.get("conditions") or []
        ready = next((c for c in conditions if c.get("type") == "Ready"), {})
        assert ready, "Ready condition missing"
        assert ready.get("status") == "True", (
            f"Ready: {ready.get('status')} {ready.get('reason', '')} {ready.get('message', '')}".rstrip()
        )
        gateways = (status.get("router") or {}).get("gateways") or []
        assert any(
            gateway.get("name") == gateway_name
            and gateway.get("namespace") == gateway_namespace
            and gateway.get("httpRoutes")
            for gateway in gateways
        ), f"no matching route in status.router.gateways: {gateways}"
        return model

    what = f"LLMInferenceService {namespace}/{name} routed by Gateway {gateway_namespace}/{gateway_name}"
    return wait_until(_routed, timeout, what)


def apply_gateway_route_fixture(gateway_name: str, *, fixture_label: str) -> None:
    service_name = f"{gateway_name}-{AITENANT_GATEWAY_CLASS_NAME}"
    route_name = f"{gateway_name}-route"
    hostname = f"{gateway_name}.{cluster_domain_from_default_route()}"
    wait_for_json("service", service_name, GATEWAY_NAMESPACE, timeout=120)

    create_reencrypt_route(
        name=route_name,
        namespace=GATEWAY_NAMESPACE,
        service_name=service_name,
        target_port=443,
        hostname=hostname,
        labels={
            "app.kubernetes.io/component": "gateway",
            "app.kubernetes.io/instance": gateway_name,
            "app.kubernetes.io/name": "maas",
            "e2e.maas.opendatahub.io/fixture": fixture_label,
            "gateway.networking.k8s.io/gateway-name": gateway_name,
        },
    )
    wait_for_route_admitted(route_name)


def payload_processing_type_from_env() -> Optional[str]:
    value = os.environ.get("E2E_PAYLOAD_PROCESSING_TYPE", "").strip()
    if not value:
        return None
    if value not in (PAYLOAD_PROCESSING_TYPE_PRAXIS, PAYLOAD_PROCESSING_TYPE_IPP):
        raise RuntimeError(
            f"Unsupported E2E_PAYLOAD_PROCESSING_TYPE={value!r}; "
            f"expected {PAYLOAD_PROCESSING_TYPE_PRAXIS!r} or {PAYLOAD_PROCESSING_TYPE_IPP!r}"
        )
    return value


def ensure_payload_processing_type_on_tenant_config(
    tenant_namespace: str, payload_type: Optional[str] = None
) -> None:
    """Patch MaasTenantConfig when nightly (or local) opts tenants into a payload backend."""
    if payload_type is None:
        payload_type = payload_processing_type_from_env()
    if not payload_type:
        return
    current = _oc_run(
        [
            "get",
            TENANT_CONFIG_KIND,
            TENANT_CR_NAME,
            "-n",
            tenant_namespace,
            "-o",
            f"jsonpath={{.metadata.annotations['{ANNOTATION_PAYLOAD_PROCESSING_TYPE}']}}",
        ],
        timeout=60,
    )
    if current.returncode == 0 and (current.stdout or "").strip() == payload_type:
        return
    patch_body = json.dumps(
        {"metadata": {"annotations": {ANNOTATION_PAYLOAD_PROCESSING_TYPE: payload_type}}}
    )
    result = _oc_run(
        ["patch", TENANT_CONFIG_KIND, TENANT_CR_NAME, "-n", tenant_namespace, "--type=merge", "-p", patch_body],
        timeout=60,
    )
    if result.returncode != 0:
        raise RuntimeError(
            f"Failed to set {ANNOTATION_PAYLOAD_PROCESSING_TYPE}={payload_type} on "
            f"{TENANT_CR_NAME}/{tenant_namespace}: {(result.stderr or result.stdout or '').strip()}"
        )


def apply_aitenant(
    case: dict[str, str], external_oidc: Optional[dict[str, str]] = None
) -> None:
    spec: dict[str, Any] = {
        "gateway": {"name": case["gateway_name"]},
    }
    oidc = external_oidc if external_oidc is not None else external_oidc_from_env()
    if oidc:
        spec["oidc"] = oidc

    metadata: dict[str, Any] = {"name": case["tenant_label_name"], "namespace": AITENANT_NAMESPACE}
    payload_type = payload_processing_type_from_env()
    if payload_type:
        metadata["annotations"] = {ANNOTATION_PAYLOAD_PROCESSING_TYPE: payload_type}

    _apply(
        {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "AITenant",
            "metadata": metadata,
            "spec": spec,
        }
    )


def aitenant_ready(obj: dict) -> bool:
    status = obj.get("status") or {}
    if status.get("phase") != "Active":
        return False
    return any(
        cond.get("type") == "Ready" and cond.get("status") == "True"
        for cond in status.get("conditions") or []
    )


def bridge_tenant_owned_by_aitenant(case: dict[str, str]):
    def _predicate(obj: dict) -> bool:
        metadata = obj.get("metadata") or {}
        labels = metadata.get("labels") or {}
        annotations = metadata.get("annotations") or {}
        return (
            labels.get(LABEL_MANAGED_BY_AITENANT) == "true"
            and labels.get(LABEL_TENANT_NAME) == case["tenant_label_name"]
            and labels.get(LABEL_TENANT_NAMESPACE) == case["tenant_ns"]
            and annotations.get(ANNOTATION_AITENANT_NAME) == case["tenant_label_name"]
            and annotations.get(ANNOTATION_AITENANT_NAMESPACE) == AITENANT_NAMESPACE
        )

    return _predicate


def _diagnostic_get(kind: str, name: str, namespace: Optional[str]) -> dict:
    """Best-effort get for failure snapshots; never raises into the caller."""
    try:
        return get_json_or_none(kind, name, namespace) or {}
    except Exception as exc:  # noqa: BLE001 - diagnostics must not hide the readiness failure
        return {"diagnosticError": f"{type(exc).__name__}: {exc}"}


def _diagnostic_deployment_logs(deployment: str, namespace: str, tail: int = 200) -> str:
    """Best-effort tail of a deployment's pod logs, redacted; never raises."""
    try:
        result = _oc_run(["logs", f"deployment/{deployment}", "-n", namespace, f"--tail={tail}"], timeout=30)
        if result.returncode == 0:
            return _redact_sensitive_text(result.stdout)
        return f"diagnosticError: {_redact_sensitive_text(result.stderr.strip() or result.stdout.strip())}"
    except Exception as exc:  # noqa: BLE001 - diagnostics must not hide the readiness failure
        return f"diagnosticError: {type(exc).__name__}: {exc}"


def _event_timestamp(ev: dict) -> str:
    """Best timestamp for ordering: lastTimestamp, then eventTime, then series.lastObservedTime."""
    return (
        ev.get("lastTimestamp")
        or ev.get("eventTime")
        or ((ev.get("series") or {}).get("lastObservedTime"))
        or ""
    )


def _diagnostic_events(namespace: str, limit: int = 20) -> list[dict] | dict:
    """Best-effort most recent events in *namespace*, oldest first, redacted."""
    try:
        result = _oc_run(
            ["get", "events", "-n", namespace, "-o", "json"],
            timeout=30,
        )
        if result.returncode != 0:
            return {"diagnosticError": _redact_sensitive_text(result.stderr.strip() or result.stdout.strip())}
        items = json.loads(result.stdout).get("items") or []
        # Sort client-side: events with no lastTimestamp (e.g. series-only
        # events) sort arbitrarily under --sort-by and would drop newer items.
        items.sort(key=_event_timestamp)
        compact = [
            {
                "lastTimestamp": _event_timestamp(ev) or None,
                "type": ev.get("type"),
                "reason": ev.get("reason"),
                "object": (ev.get("involvedObject") or {}).get("name"),
                "message": _redact_sensitive_text(ev.get("message") or ""),
            }
            for ev in items[-limit:]
        ]
        return compact
    except Exception as exc:  # noqa: BLE001 - diagnostics must not hide the readiness failure
        return {"diagnosticError": f"{type(exc).__name__}: {exc}"}


def _write_aitenant_bootstrap_failure_crs(
    case: dict[str, str],
    *,
    aitenant: dict,
    tenant_cfg: dict,
    snapshot: dict,
    deployment_logs: Optional[str] = None,
    events: Optional[dict[str, Any]] = None,
) -> Optional[str]:
    """Persist companion CRs under ARTIFACTS_DIR before fixture cleanup deletes them.

    Returns the output directory path when written, else None.
    """
    artifacts_dir = os.environ.get("ARTIFACTS_DIR")
    if not artifacts_dir:
        return None
    out_dir = os.path.join(artifacts_dir, "failure-crs", case["tenant_label_name"])
    try:
        os.makedirs(out_dir, exist_ok=True)

        def _write_redacted(filename: str, payload: Any) -> None:
            with open(os.path.join(out_dir, filename), "w", encoding="utf-8") as handle:
                handle.write(_redact_sensitive_text(json.dumps(payload, indent=2, sort_keys=True, default=str)))

        _write_redacted("bootstrap-snapshot.json", snapshot)
        if aitenant and "diagnosticError" not in aitenant:
            _write_redacted("aitenant.json", aitenant)
        if tenant_cfg and "diagnosticError" not in tenant_cfg:
            _write_redacted("maastenantconfig.json", tenant_cfg)
        if deployment_logs is not None:
            with open(os.path.join(out_dir, "maas-api-logs.txt"), "w", encoding="utf-8") as handle:
                handle.write(deployment_logs)
        for ns, ns_events in (events or {}).items():
            _write_redacted(f"events-{ns}.json", ns_events)
    except OSError as exc:
        print(f"[diagnostics] failed to write AITenant bootstrap CRs to {out_dir}: {exc}")
        return None
    print(f"[diagnostics] AITenant bootstrap failure CRs written to {out_dir}")
    return out_dir


def _aitenant_bootstrap_diagnostics(case: dict[str, str]) -> str:
    """Capture AITenant + MaasTenantConfig (+ maas-api) state for bootstrap waits.

    Also writes full CR JSON under ``$ARTIFACTS_DIR/failure-crs/<tenant>/`` when
    ARTIFACTS_DIR is set, so EXIT-trap must-gather still has the objects after
    fixture cleanup deletes them.
    """
    names = per_tenant_maas_api_names(case["tenant_label_name"])
    aitenant = _diagnostic_get(AITENANT_KIND, case["tenant_label_name"], AITENANT_NAMESPACE)
    tenant_cfg = _diagnostic_get(TENANT_CONFIG_KIND, TENANT_CR_NAME, case["tenant_ns"])
    deploy = _diagnostic_get("deployment", names["deployment"], INFRA_NAMESPACE)
    route = _diagnostic_get("httproute", names["httproute"], INFRA_NAMESPACE)
    tenant_ns = _diagnostic_get("namespace", case["tenant_ns"], None)

    aitenant_status = aitenant.get("status") or {}
    tenant_cfg_status = tenant_cfg.get("status") or {}
    route_status = route.get("status") or {}
    snapshot = {
        "aitenant": {
            "name": case["tenant_label_name"],
            "namespace": AITENANT_NAMESPACE,
            "phase": aitenant_status.get("phase"),
            "conditions": aitenant_status.get("conditions"),
            "gatewayRef": aitenant_status.get("gatewayRef"),
            "tenantNamespace": aitenant_status.get("tenantNamespace"),
            "diagnosticError": aitenant.get("diagnosticError"),
        },
        "maasTenantConfig": {
            "name": TENANT_CR_NAME,
            "namespace": case["tenant_ns"],
            "phase": tenant_cfg_status.get("phase"),
            "conditions": tenant_cfg_status.get("conditions"),
            "labels": (tenant_cfg.get("metadata") or {}).get("labels"),
            "diagnosticError": tenant_cfg.get("diagnosticError"),
        },
        "tenantNamespace": {
            "labels": (tenant_ns.get("metadata") or {}).get("labels"),
            "diagnosticError": tenant_ns.get("diagnosticError"),
        },
        "maasApiDeployment": {
            "name": names["deployment"],
            "namespace": INFRA_NAMESPACE,
            "status": deploy.get("status"),
            "diagnosticError": deploy.get("diagnosticError"),
        },
        "maasApiHttpRoute": {
            "name": names["httproute"],
            "namespace": INFRA_NAMESPACE,
            "parents": route_status.get("parents"),
            "diagnosticError": route.get("diagnosticError"),
        },
        "maasApiDeploymentLogs": _diagnostic_deployment_logs(names["deployment"], INFRA_NAMESPACE),
        "recentEvents": {
            case["tenant_ns"]: _diagnostic_events(case["tenant_ns"]),
            INFRA_NAMESPACE: _diagnostic_events(INFRA_NAMESPACE),
        },
    }
    artifact_dir = _write_aitenant_bootstrap_failure_crs(
        case,
        aitenant=aitenant,
        tenant_cfg=tenant_cfg,
        snapshot=snapshot,
        deployment_logs=snapshot["maasApiDeploymentLogs"],
        events=snapshot["recentEvents"],
    )
    if artifact_dir:
        snapshot["artifactDir"] = artifact_dir
    return _redact_sensitive_text(json.dumps(snapshot, sort_keys=True, default=str))


def bootstrap_aitenant_tenant(
    case: dict[str, str],
    *,
    use_default_gateway: bool = False,
    payload_processing_type: Optional[str] = None,
    dual_http_listener: bool = False,
    external_oidc: Optional[dict[str, str]] = None,
) -> None:
    if not use_default_gateway:
        apply_gateway_fixture(
            case["gateway_name"],
            fixture_label=case["tenant_label_name"],
            dual_http_listener=dual_http_listener,
        )
        wait_for_gateway_programmed(case["gateway_name"])
        apply_gateway_route_fixture(case["gateway_name"], fixture_label=case["tenant_label_name"])
    apply_aitenant(case, external_oidc=external_oidc)
    try:
        wait_for_json(AITENANT_KIND, case["tenant_label_name"], AITENANT_NAMESPACE, predicate=aitenant_ready)
        wait_for_json(
            TENANT_CONFIG_KIND,
            TENANT_CR_NAME,
            case["tenant_ns"],
            predicate=bridge_tenant_owned_by_aitenant(case),
        )
        ensure_payload_processing_type_on_tenant_config(
            case["tenant_ns"], payload_type=payload_processing_type
        )
        if not use_default_gateway:
            apply_gateway_access_label(case["tenant_ns"], case["gateway_name"])
            wait_for_httproute_accepted(
                per_tenant_maas_api_names(case["tenant_label_name"])["httproute"],
                INFRA_NAMESPACE,
                case["gateway_name"],
            )
    except AssertionError as exc:
        raise AssertionError(
            f"{exc}\nAITenant bootstrap snapshot: {_aitenant_bootstrap_diagnostics(case)}"
        ) from None


def apply_maas_auth_policy(name: str, namespace: str, model_ref: str = MODEL_REF, model_namespace: str = MODEL_NAMESPACE) -> None:
    _apply_cr(
        {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSAuthPolicy",
            "metadata": {"name": name, "namespace": namespace},
            "spec": {
                "modelRefs": [{"name": model_ref, "namespace": model_namespace}],
                "subjects": {"groups": [{"name": "system:authenticated"}]},
            },
        }
    )


def apply_maas_subscription(
    name: str,
    namespace: str,
    model_ref: str = MODEL_REF,
    model_namespace: str = MODEL_NAMESPACE,
    *,
    token_limit: int = 100,
    window: str = "1m",
    groups: Optional[list[str]] = None,
    users: Optional[list[str]] = None,
    priority: Optional[int] = None,
) -> None:
    owner: dict[str, Any] = {}
    if users:
        owner["users"] = users
    owner["groups"] = [{"name": group} for group in (groups or ["system:authenticated"])]
    spec: dict[str, Any] = {
        "owner": owner,
        "modelRefs": [
            {
                "name": model_ref,
                "namespace": model_namespace,
                "tokenRateLimits": [{"limit": token_limit, "window": window}],
            }
        ],
    }
    if priority is not None:
        spec["priority"] = int(priority)
    _apply_cr(
        {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {"name": name, "namespace": namespace},
            "spec": spec,
        }
    )


def apply_unrelated_tenant_objects(case: dict[str, str]) -> dict[str, str]:
    """Create user-owned objects that must survive AITenant teardown."""
    names = {
        "secret": f"{case['tenant_label_name']}-user-secret",
        "rolebinding": f"{case['tenant_label_name']}-user-binding",
    }
    _apply(
        {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": names["secret"], "namespace": case["tenant_ns"]},
            "type": "Opaque",
            "stringData": {"purpose": "unrelated-user-content"},
        }
    )
    _apply(
        {
            "apiVersion": "rbac.authorization.k8s.io/v1",
            "kind": "RoleBinding",
            "metadata": {"name": names["rolebinding"], "namespace": case["tenant_ns"]},
            "roleRef": {
                "apiGroup": "rbac.authorization.k8s.io",
                "kind": "Role",
                "name": f"aitenant-{case['tenant_label_name']}-tenant-admin",
            },
            "subjects": [
                {
                    "apiGroup": "rbac.authorization.k8s.io",
                    "kind": "User",
                    "name": "e2e-preserved-user",
                }
            ],
        }
    )
    return names


def provision_tenant_model(
    model_name: str,
    tenant_namespace: str,
    gateway_name: str,
    *,
    ready_timeout: int = MODEL_BACKEND_READY_TIMEOUT,
) -> None:
    """Deploy a model in a tenant namespace per ADR MS-0003 (model deployer role).

    Creates LLMInferenceService + MaaSModelRef and waits for backend readiness.
    The model is not Ready or accessible for inference or /v1/models until
    MaasAuthPolicy and MaaSSubscription are created in the tenant admin namespace.
    """
    from test_helper import _create_llmis, _create_maas_model_ref

    _create_llmis(model_name, tenant_namespace, gateway_name, GATEWAY_NAMESPACE)
    wait_for_llmisvc_backend_ready(
        model_name,
        tenant_namespace,
        gateway_name,
        timeout=ready_timeout,
    )
    _create_maas_model_ref(model_name, tenant_namespace, model_name)
    wait_for_status_condition(
        "maasmodelref",
        model_name,
        tenant_namespace,
        condition_type="RuntimeReady",
        timeout=ready_timeout,
    )


def make_tenant_model_accessible(
    model_name: str,
    tenant_namespace: str,
    auth_policy_name: str,
    subscription_name: str,
    *,
    token_limit: int = 100,
    window: str = "1m",
    priority: Optional[int] = None,
    trlp_timeout: int = SUBSCRIPTION_TRLP_STATUS_TIMEOUT,
    require_trlp_ready: bool = True,
    gateway_name: str | None = None,
    gateway_namespace: str = GATEWAY_NAMESPACE,
    model_namespace: Optional[str] = None,
    require_model_ready: bool = True,
    model_ready_timeout: int = 180,
) -> None:
    """Make a deployed tenant model accessible per ADR MS-0003 (tenant admin role).

    Creates MaasAuthPolicy + MaasSubscription in the tenant namespace and waits
    for controller reconciliation. Inference callers retain the default strict
    mirrored TRLP wait; management-only callers may disable that wait.

    ``model_namespace`` points the policy/subscription modelRefs at a model
    living outside the tenant namespace (e.g. a user-namespace ExternalModel)
    and scopes the MaaSModelRef readiness wait to that namespace; it defaults
    to the tenant namespace (tenant-local models).
    """
    from test_helper import _wait_for_subscription_trlp_status

    model_namespace = model_namespace or tenant_namespace
    apply_maas_auth_policy(
        auth_policy_name,
        tenant_namespace,
        model_ref=model_name,
        model_namespace=model_namespace,
    )
    wait_for_status_phase(
        "maasauthpolicy",
        auth_policy_name,
        tenant_namespace,
        expected_phase="Active",
    )
    if gateway_name is not None:
        wait_for_gateway_authpolicy_ready(gateway_name, namespace=gateway_namespace)
    apply_maas_subscription(
        subscription_name,
        tenant_namespace,
        model_ref=model_name,
        model_namespace=model_namespace,
        token_limit=token_limit,
        window=window,
        priority=priority,
    )
    wait_for_status_phase(
        "maassubscription",
        subscription_name,
        tenant_namespace,
        expected_phase=("Active", "Degraded"),
    )
    if require_trlp_ready:
        _wait_for_subscription_trlp_status(
            subscription_name,
            expected_ready=True,
            namespace=tenant_namespace,
            timeout=trlp_timeout,
        )
    if require_model_ready:
        wait_for_status_phase(
            "maasmodelref",
            model_name,
            model_namespace,
            expected_phase="Ready",
            timeout=model_ready_timeout,
        )


def delete_maas_auth_policy(name: str, namespace: str) -> None:
    _delete_cr("MaaSAuthPolicy", name, namespace)


def delete_maas_subscription(name: str, namespace: str) -> None:
    _delete_cr("MaaSSubscription", name, namespace)


def delete_namespace_best_effort(name: str) -> None:
    delete_best_effort("namespace", name, timeout="90s")


def get_cr_annotation(kind: str, name: str, namespace: str, key: str) -> str:
    obj = get_json_or_none(kind, name, namespace)
    if not obj:
        return ""
    annotations = obj.get("metadata", {}).get("annotations") or {}
    return annotations.get(key, "") or ""


def oidc_username_claim(aitenant_name: str = DEFAULT_AITENANT_NAME) -> str:
    """Return the token claim that identifies OIDC users of an AITenant.

    New tenants use `sub`. Tenants that existed before that default, or replaced a
    legacy Tenant, have the annotation set to "false" and use the login name. So does
    a tenant without a recorded identity mode.
    """
    tenant = get_json_or_none(AITENANT_KIND, aitenant_name, AITENANT_NAMESPACE) or {}
    annotations = tenant.get("metadata", {}).get("annotations") or {}
    conditions = tenant.get("status", {}).get("conditions") or []
    recorded = any(c.get("type") == CONDITION_OIDC_IDENTITY_MODE for c in conditions)
    uses_sub = recorded and annotations.get(ANNOTATION_USE_OIDC_SUB) != "false"
    return "sub" if uses_sub else "preferred_username"


def parse_annotation_list(value: str) -> list[str]:
    return [item.strip() for item in (value or "").split(",") if item.strip()]


def deployment_env(name: str, namespace: str = INFRA_NAMESPACE, *, container_name: str = "maas-api") -> dict[str, str]:
    deployment = get_json_or_none("deployment", name, namespace)
    if not deployment:
        return {}
    containers = deployment.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or []
    container = next((c for c in containers if c.get("name") == container_name), containers[0] if containers else {})
    return {entry.get("name"): entry.get("value") for entry in container.get("env") or [] if entry.get("name")}


def http_route_parent_refs(name: str, namespace: str = INFRA_NAMESPACE) -> list[dict]:
    route = get_json_or_none("httproute", name, namespace)
    if not route:
        return []
    return ((route.get("spec") or {}).get("parentRefs") or [])


def http_route_backend_refs(name: str, namespace: str = INFRA_NAMESPACE) -> list[dict]:
    route = get_json_or_none("httproute", name, namespace)
    if not route:
        return []
    refs: list[dict] = []
    for rule in (route.get("spec") or {}).get("rules") or []:
        refs.extend(rule.get("backendRefs") or [])
    return refs


def per_tenant_resource_name(base_name: str, tenant_name: str) -> str:
    if not tenant_name:
        return base_name
    return f"{base_name}-{tenant_name}"


def ipp_tenant_id(tenant_name: str) -> str:
    """Return the tenant ID used for IPP resource suffixes (empty for default tenant)."""
    if not tenant_name or tenant_name == DEFAULT_AITENANT_NAME:
        return ""
    return tenant_name


def per_tenant_ipp_names(tenant_name: str) -> dict[str, str]:
    """Return per-tenant IPP resource names in the gateway namespace."""
    tenant_id = ipp_tenant_id(tenant_name)
    return {
        "processing_deployment": per_tenant_resource_name("payload-processing", tenant_id),
        "pre_processing_deployment": per_tenant_resource_name("payload-pre-processing", tenant_id),
        "processing_service": per_tenant_resource_name("payload-processing", tenant_id),
        "pre_processing_service": per_tenant_resource_name("payload-pre-processing", tenant_id),
        "envoyfilter": per_tenant_resource_name("payload-processing", tenant_id),
        "plugins_configmap": per_tenant_resource_name("payload-processing-plugins", tenant_id),
        "serviceaccount": per_tenant_resource_name("payload-processing", tenant_id),
        "networkpolicy": per_tenant_resource_name("payload-processing", tenant_id),
        "clusterrolebinding": per_tenant_resource_name("payload-processing-reader", tenant_id),
    }


def wait_for_per_tenant_ipp_ready(case: dict[str, str], *, timeout: int = 240) -> dict[str, str]:
    """Wait until tenant-scoped IPP Deployments and EnvoyFilter exist in the gateway namespace."""
    names = per_tenant_ipp_names(case["tenant_label_name"])
    wait_for_deployment_available(names["processing_deployment"], GATEWAY_NAMESPACE, timeout=timeout)
    wait_for_deployment_available(names["pre_processing_deployment"], GATEWAY_NAMESPACE, timeout=timeout)
    wait_for_json("envoyfilter", names["envoyfilter"], GATEWAY_NAMESPACE, timeout=timeout)
    return names


def get_ipp_deployment_env(deployment_name: str, namespace: str = GATEWAY_NAMESPACE) -> dict[str, str]:
    return deployment_env(deployment_name, namespace)


def envoyfilter_target_gateway(name: str, namespace: str = GATEWAY_NAMESPACE) -> str:
    """Return the gateway this IPP EnvoyFilter selects via workloadSelector."""
    envoyfilter = get_json_or_none("envoyfilter", name, namespace)
    if not envoyfilter:
        return ""
    ws_labels = ((envoyfilter.get("spec") or {}).get("workloadSelector") or {}).get("labels") or {}
    return ws_labels.get("gateway.networking.k8s.io/gateway-name") or ""


def envoyfilter_grpc_cluster_names(envoyfilter: dict) -> list[str]:
    names: list[str] = []

    def walk(obj):
        if isinstance(obj, dict):
            cluster_name = obj.get("cluster_name")
            if isinstance(cluster_name, str):
                names.append(cluster_name)
            for value in obj.values():
                walk(value)
        elif isinstance(obj, list):
            for item in obj:
                walk(item)

    walk(envoyfilter)
    return names


def deployment_log_snapshot(
    deployment_name: str,
    *,
    namespace: str = GATEWAY_NAMESPACE,
    since: str = "30s",
) -> str:
    for args in (
        ["logs", f"deployment/{deployment_name}", "-n", namespace, f"--since={since}"],
        ["logs", f"deployment/{deployment_name}", "-n", namespace, f"--since={since}", "--tail=300"],
    ):
        proc = subprocess.run(
            [_oc_bin(), *args],
            capture_output=True,
            timeout=120,
            check=False,
        )
        if proc.returncode != 0:
            continue
        raw = (proc.stdout or b"").decode("utf-8", errors="replace")
        if raw.strip():
            return raw
    return ""


def _extproc_deployment_praxis_decision(
    deployment_name: str,
    namespace: str = GATEWAY_NAMESPACE,
) -> bool | None:
    """True when the deployment is praxis, False when legacy IPP, None when lookup failed."""
    image_result = _oc_run(
        [
            "get",
            "deployment",
            deployment_name,
            "-n",
            namespace,
            "-o",
            "jsonpath={.spec.template.spec.containers[0].image}",
        ],
        timeout=60,
    )
    args_result = _oc_run(
        [
            "get",
            "deployment",
            deployment_name,
            "-n",
            namespace,
            "-o",
            "jsonpath={.spec.template.spec.containers[0].args}",
        ],
        timeout=60,
    )
    if image_result.returncode != 0 and args_result.returncode != 0:
        return None
    image = (image_result.stdout or "").strip() if image_result.returncode == 0 else ""
    args = (args_result.stdout or "").strip() if args_result.returncode == 0 else ""
    return (
        "odh-praxis-extproc" in image
        or "praxis-extproc" in image
        or "/etc/praxis/extproc.yaml" in args
    )


def extproc_deployment_uses_praxis(
    deployment_name: str,
    namespace: str = GATEWAY_NAMESPACE,
) -> bool:
    """True when the deployment runs odh-praxis-extproc (not legacy Go IPP)."""
    decision = _extproc_deployment_praxis_decision(deployment_name, namespace)
    return bool(decision)


def ipp_logs_show_recent_activity(log_text: str) -> bool:
    """Detect legacy Go IPP per-request log lines (praxis-extproc is quiet at INFO).

    praxis-extproc (Rust) does not emit per-request lines at default log levels;
    :9090/metrics was also empty/unhelpful in e2e probes. Tests that opt the
    default tenant into praxis skip this check and use body-model rejection.
    """
    markers = ("x-request-id", "handlers/server.go", "processing request headers")
    return any(marker in log_text for marker in markers)


def per_tenant_maas_api_names(tenant_name: str) -> dict[str, str]:
    return {
        "deployment": per_tenant_resource_name("maas-api", tenant_name),
        "service": per_tenant_resource_name("maas-api", tenant_name),
        "httproute": per_tenant_resource_name("maas-api-route", tenant_name),
        "cronjob": per_tenant_resource_name("maas-api-key-cleanup", tenant_name),
        "authpolicy": per_tenant_resource_name("maas-api-auth-policy", tenant_name),
    }


def per_tenant_gateway_policy_names(tenant_name: str, gateway_name: str) -> dict[str, str]:
    return {
        "gateway_authpolicy": f"{gateway_name}-maas-auth",
        "default_deny": per_tenant_resource_name("gateway-default-deny", tenant_name),
        "destinationrule": per_tenant_resource_name("maas-api-backend-tls", tenant_name),
    }


def aitenant_cleanup_resource_refs(case: dict[str, str]) -> list[tuple[str, str, str]]:
    maas_api_names = per_tenant_maas_api_names(case["tenant_label_name"])
    gateway_policy_names = per_tenant_gateway_policy_names(case["tenant_label_name"], case["gateway_name"])
    ipp_names = per_tenant_ipp_names(case["tenant_label_name"])
    refs = [
        ("deployment", maas_api_names["deployment"], INFRA_NAMESPACE),
        ("service", maas_api_names["service"], INFRA_NAMESPACE),
        ("httproute", maas_api_names["httproute"], INFRA_NAMESPACE),
        ("cronjob", maas_api_names["cronjob"], INFRA_NAMESPACE),
        ("authpolicy", gateway_policy_names["gateway_authpolicy"], GATEWAY_NAMESPACE),
        ("tokenratelimitpolicy", gateway_policy_names["default_deny"], GATEWAY_NAMESPACE),
        ("destinationrule", gateway_policy_names["destinationrule"], GATEWAY_NAMESPACE),
    ]
    if ipp_tenant_id(case["tenant_label_name"]):
        refs.extend(
            [
                ("deployment", ipp_names["processing_deployment"], GATEWAY_NAMESPACE),
                ("deployment", ipp_names["pre_processing_deployment"], GATEWAY_NAMESPACE),
                ("service", ipp_names["processing_service"], GATEWAY_NAMESPACE),
                ("service", ipp_names["pre_processing_service"], GATEWAY_NAMESPACE),
                ("envoyfilter", ipp_names["envoyfilter"], GATEWAY_NAMESPACE),
                ("serviceaccount", ipp_names["serviceaccount"], GATEWAY_NAMESPACE),
                ("configmap", ipp_names["plugins_configmap"], GATEWAY_NAMESPACE),
                ("clusterrolebinding", ipp_names["clusterrolebinding"], ""),
                ("networkpolicy", ipp_names["networkpolicy"], GATEWAY_NAMESPACE),
            ]
        )
    return refs


def wait_for_aitenant_cleanup_resources(case: dict[str, str], *, timeout: int = 180) -> None:
    """Wait until the tenant's platform objects exist.

    ``payload-processing-reader`` is the legacy IPP ClusterRoleBinding.
    A praxis deployment at the same payload-processing name does not get one:
    maas-controller omits it and deletes any leftover when SkipIPP is set.
    The delete wait still requires the binding to be gone.
    """
    names = per_tenant_ipp_names(case["tenant_label_name"])
    for kind, name, namespace in aitenant_cleanup_resource_refs(case):
        if kind == "clusterrolebinding" and name == names["clusterrolebinding"]:
            def _praxis_decision_resolved():
                decision = _extproc_deployment_praxis_decision(names["processing_deployment"])
                if decision is None:
                    return False
                return (decision,)

            is_praxis = wait_until(
                _praxis_decision_resolved,
                timeout,
                f"praxis detection for {names['processing_deployment']}",
            )[0]
            if is_praxis:
                continue
        wait_for_json(kind, name, namespace, timeout=timeout)


def wait_for_aitenant_cleanup_resources_deleted(case: dict[str, str], *, timeout: int = 180) -> None:
    for kind, name, namespace in aitenant_cleanup_resource_refs(case):
        wait_for_not_found(kind, name, namespace, timeout=timeout)

    # The route-level maas-api AuthPolicy is no longer rendered, but the delete
    # path still removes stale instances left by older deployments.
    maas_api_names = per_tenant_maas_api_names(case["tenant_label_name"])
    wait_for_not_found("authpolicy", maas_api_names["authpolicy"], INFRA_NAMESPACE, timeout=timeout)


def get_gateway_authpolicy(namespace: str = GATEWAY_NAMESPACE, name: str = GATEWAY_AUTH_POLICY_NAME) -> Optional[dict]:
    return get_json_or_none("authpolicy", name, namespace)


def get_gateway_authpolicy_issuer(namespace: str = GATEWAY_NAMESPACE, name: str = GATEWAY_AUTH_POLICY_NAME) -> str:
    """Return OIDC issuerUrl from the gateway-scoped maas-gateway-auth policy (#912)."""
    ap = get_gateway_authpolicy(namespace, name)
    if not ap:
        return ""
    auth_rules = ((ap.get("spec") or {}).get("defaults") or {}).get("rules", {}).get("authentication") or {}
    oidc = auth_rules.get("oidc-identities") or {}
    jwt = oidc.get("jwt") or {}
    return jwt.get("issuerUrl") or ""


def get_gateway_authpolicy_target_ref(namespace: str = GATEWAY_NAMESPACE, name: str = GATEWAY_AUTH_POLICY_NAME) -> dict:
    ap = get_gateway_authpolicy(namespace, name)
    if not ap:
        return {}
    return (ap.get("spec") or {}).get("targetRef") or {}


def assert_no_per_model_authpolicy(model_ref: str, model_namespace: str = MODEL_NAMESPACE) -> None:
    """Gateway-only mode (#912) must not create maas-auth-{model} policies."""
    ap = get_json_or_none("authpolicy", f"maas-auth-{model_ref}", model_namespace)
    assert ap is None, f"legacy per-model AuthPolicy maas-auth-{model_ref} should not exist in gateway-only mode"


def get_kuadrant_authpolicy_issuer(model_ref: str, model_namespace: str = MODEL_NAMESPACE) -> str:
    """Deprecated alias: OIDC now lives on maas-gateway-auth, not per-model policies."""
    _ = (model_ref, model_namespace)
    return get_gateway_authpolicy_issuer()


def auth_can_create_maassubscription(subject: str, namespace: str) -> bool:
    result = _oc_run(
        [
            "auth",
            "can-i",
            "create",
            "maassubscriptions",
            "-n",
            namespace,
            f"--as={subject}",
        ]
    )
    return result.returncode == 0 and result.stdout.strip() == "yes"


def wait_for_tenant_model_refs_gone(tenant_name: str, *, timeout: int = 120, interval: int = 2) -> bool:
    """Wait until no MaaSModelRef anywhere in the cluster pins AITenant ``tenant_name``.

    The refs are not necessarily in the tenant namespace: worker tenants deploy
    models into ``e2e-models-<tenant>``, so a namespaced list there finds nothing
    and the wait would pass instantly.

    Removing the MaaSModelRef finalizer is an UPDATE that the validating webhook
    re-checks against ``spec.tenantRef``. If the AITenant is deleted first, every
    such update is denied ("references AITenant that does not exist"), the
    finalizer never goes away, and the namespace hangs in Terminating while
    maas-controller retries the denial. Returns False on timeout so callers can
    report the leak instead of turning it into a teardown error.
    """
    deadline = time.time() + timeout
    remaining: list[str] = []
    while time.time() < deadline:
        remaining = [
            f"{(ref.get('metadata') or {}).get('namespace', '')}/{(ref.get('metadata') or {}).get('name')}"
            for ref in list_json("maasmodelref", all_namespaces=True)
            if ((ref.get("spec") or {}).get("tenantRef") or "") == tenant_name
        ]
        if not remaining:
            return True
        time.sleep(interval)
    print(
        f"[cleanup] MaaSModelRefs still reference AITenant/{tenant_name} "
        f"after {timeout}s: {remaining}"
    )
    return False


def cleanup_discovery_case(case: dict[str, str], *, delete_gateway: bool = True) -> None:
    delete_maas_auth_policy(case["policy_name"], case["tenant_ns"])
    delete_maas_subscription(case["subscription_name"], case["tenant_ns"])
    # Tear down the tenant namespace before its AITenant, and only delete the
    # AITenant once the MaaSModelRefs pinned to it are gone. Namespace deletion
    # is the force that removes those refs, but some callers (worker tenant
    # teardown) submit it with --wait=false, so the drain has to be explicit
    # here. It lists cluster-wide because the refs can live outside tenant_ns
    # (worker models live in e2e-models-<tenant>). Ordering this way avoids the
    # finalizer deadlock described on wait_for_tenant_model_refs_gone and costs
    # nothing when nothing is left.
    delete_namespace_best_effort(case["tenant_ns"])
    wait_for_tenant_model_refs_gone(case["tenant_label_name"])
    delete_best_effort(AITENANT_KIND, case["tenant_label_name"], AITENANT_NAMESPACE, timeout="180s")
    if delete_gateway and case["gateway_name"] != DEFAULT_GATEWAY_NAME:
        delete_best_effort("route", f"{case['gateway_name']}-route", GATEWAY_NAMESPACE)
        delete_best_effort("gateway", case["gateway_name"], GATEWAY_NAMESPACE)
        delete_best_effort("configmap", f"{case['gateway_name']}-gw-options", GATEWAY_NAMESPACE)
        try:
            remove_gateway_access_label(INFRA_NAMESPACE, case["gateway_name"])
        except Exception as exc:  # noqa: BLE001
            print(f"[cleanup] failed to remove gateway access label for {case['gateway_name']}: {exc}")


def legacy_default_namespace() -> str:
    return _ns()


def tenant_api_base_url(slot: str) -> str:
    """Return a tenant maas-api base URL from explicit E2E env vars.

    Accepted env names for slot "TENANT_A":
    - MAAS_API_BASE_URL_TENANT_A
    - GATEWAY_HOST_TENANT_A (converted to https://host/maas-api unless INSECURE_HTTP=true)
    """
    normalized = slot.upper().replace("-", "_")
    explicit = os.environ.get(f"MAAS_API_BASE_URL_{normalized}")
    if explicit:
        return explicit.rstrip("/")
    host = os.environ.get(f"GATEWAY_HOST_{normalized}")
    if host:
        scheme = "http" if env_bool("INSECURE_HTTP") else "https"
        return f"{scheme}://{host}/maas-api"
    return ""


def require_tenant_api_base_urls(*slots: str) -> dict[str, str]:
    urls = {slot: tenant_api_base_url(slot) for slot in slots}
    missing = [slot for slot, url in urls.items() if not url]
    if missing:
        needed = ", ".join(f"MAAS_API_BASE_URL_{slot.upper().replace('-', '_')}" for slot in missing)
        pytest.fail(f"tenant maas-api URLs not configured; set {needed}")
    return urls


def bearer_headers(token: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}


def get_api_key_at(base_url: str, oc_token: str, key_id: str) -> requests.Response:
    return requests.get(
        f"{base_url}/v1/api-keys/{key_id}",
        headers=bearer_headers(oc_token),
        timeout=TIMEOUT,
        verify=TLS_VERIFY,
    )


def search_api_keys_at(
    base_url: str,
    oc_token: str,
    *,
    subscription: Optional[str] = None,
    status: Optional[list[str]] = None,
) -> requests.Response:
    filters: dict[str, Any] = {"status": status or ["active"]}
    if subscription:
        filters["subscription"] = subscription
    return requests.post(
        f"{base_url}/v1/api-keys/search",
        headers=bearer_headers(oc_token),
        json={
            "filters": filters,
            "sort": {"by": "created_at", "order": "desc"},
            "pagination": {"limit": 50, "offset": 0},
        },
        timeout=TIMEOUT,
        verify=TLS_VERIFY,
    )


class _InternalResponse:
    """Minimal response wrapper for kubectl curl results (internal endpoints)."""

    def __init__(self, status_code: int, body: str):
        self.status_code = status_code
        self.text = body
        self.content = body.encode()

    def json(self):
        return json.loads(self.text)


def _kubectl_curl_post(
    url: str, *, headers: dict = None, json_body: dict = None,
) -> _InternalResponse:
    """POST to an in-cluster URL via kubectl exec (for internal endpoints)."""
    status_code, body = kubectl_curl(
        url, method="POST", headers=headers, json_body=json_body,
    )
    return _InternalResponse(status_code, body)


def tenant_internal_url(tenant_name: str) -> str:
    """Return the in-cluster Service URL for a tenant's maas-api."""
    service_name = per_tenant_resource_name("maas-api", tenant_name)
    port = os.environ.get("MAAS_API_SERVICE_PORT", "8443")
    return f"https://{service_name}.{INFRA_NAMESPACE}.svc.cluster.local:{port}"


def validate_api_key_at(service_url: str, api_key: str) -> _InternalResponse:
    """Validate an API key via the internal endpoint (in-cluster call)."""
    return _kubectl_curl_post(
        f"{service_url}/internal/v1/api-keys/validate",
        json_body={"key": api_key},
    )


def select_subscription_at(
    service_url: str,
    api_key: str,
    username: str,
    groups: list[str],
    *,
    requested_subscription: Optional[str] = None,
    requested_model: Optional[str] = None,
) -> _InternalResponse:
    """Select a subscription via the internal endpoint (in-cluster call)."""
    payload: dict[str, Any] = {"username": username, "groups": groups}
    if requested_subscription:
        payload["requestedSubscription"] = requested_subscription
    if requested_model:
        payload["requestedModel"] = requested_model
    return _kubectl_curl_post(
        f"{service_url}/internal/v1/subscriptions/select",
        headers={"Authorization": f"Bearer {api_key}"},
        json_body=payload,
    )


def list_subscriptions_at(base_url: str, api_key: str) -> requests.Response:
    return requests.get(
        f"{base_url}/v1/subscriptions",
        headers=bearer_headers(api_key),
        timeout=TIMEOUT,
        verify=TLS_VERIFY,
    )
