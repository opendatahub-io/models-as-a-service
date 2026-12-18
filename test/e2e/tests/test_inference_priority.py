"""E2E tests for subscription request priority (llm-d flow control).

A MaaSSubscription with ``spec.inferencePriority`` makes maas-controller reconcile one
llm-d ``InferenceObjective`` per InferencePool behind the subscription's models, report
it in ``status.flowControlStatuses`` and the ``InferenceObjectivesReady`` condition, and
have the gateway AuthPolicy inject the objective and fairness ID headers the scheduler
reads. Client-supplied copies of those headers are overwritten at the gateway.

The pool model is a test-created simulator LLMInferenceService with ``router.scheduler``,
so KServe gives it an InferencePool and an endpoint picker. The fixture models have no
scheduler and only cover the ``NotApplicable`` path.

Headers are checked in the generated gateway AuthPolicy and by sending traffic with
spoofed values. They are not observed at the backend: that needs ``--log-http``, which
writes live API keys into pod logs.

The module skips when the ``inferenceobjectives.llm-d.ai`` CRD is not installed.
Object reads use ``v1alpha2``, the version the controller writes. The preferred
served version is v1, and an unversioned get drops ``spec.poolRef``.

Environment Variables:
- E2E_EPP_POOL_TIMEOUT: Seconds to wait for the pool backend and for the first
  successful response through it (default: 300)
- E2E_FLOW_CONTROL_TIMEOUT: Seconds to wait for flow-control status and
  InferenceObjective changes (default: 120)
"""

from __future__ import annotations

import json
import logging
import os
import contextlib
import http.client
import re
import socket
import ssl
import subprocess
import time
import uuid
from urllib.parse import urlencode, urlparse

import pytest
import requests
from multitenancy_helpers import (
    DEFAULT_AITENANT_NAME,
    DEFAULT_GATEWAY_NAME,
    GATEWAY_NAMESPACE,
    _oc_run,
    get_gateway_authpolicy,
    get_json_or_none,
    list_json,
    wait_for_llmisvc_backend_ready,
    wait_until,
)
from test_helper import (
    AUTH_CACHE_TIMEOUT,
    MAAS_API_DEPLOYMENT_NAMESPACE,
    MODEL_NAMESPACE,
    MODEL_REF,
    RATE_LIMIT_ENFORCEMENT_TIMEOUT,
    TIMEOUT,
    TLS_VERIFY,
    _apply_cr,
    _create_api_key,
    _create_llmis,
    _create_maas_model_ref,
    _create_sa_token,
    _create_test_auth_policy,
    _create_test_subscription,
    _delete_cr,
    _delete_governance_and_wait,
    _delete_sa,
    _gateway_url,
    _get_cr,
    _ns,
    _poll_status,
    _run_oc,
    _sa_to_user,
    _wait_for_cr_absent,
    _wait_for_token_rate_limit_policy,
    _wait_for_maas_auth_policy_phase,
    _wait_for_maas_subscription_phase,
    _wait_for_model_ready,
    chat,
)

log = logging.getLogger(__name__)

# The CRD's preferred version is v1, whose schema has poolRefs and no poolRef.
# maas-controller stores poolRef on v1alpha2, and conversion is None, so an
# unversioned get hides it. The CRD name itself stays unversioned.
INFERENCE_OBJECTIVE_CRD = "inferenceobjectives.llm-d.ai"
INFERENCE_OBJECTIVE = "inferenceobjectives.v1alpha2.llm-d.ai"
POOL_READY_TIMEOUT = int(os.environ.get("E2E_EPP_POOL_TIMEOUT", "300"))
FLOW_CONTROL_TIMEOUT = int(os.environ.get("E2E_FLOW_CONTROL_TIMEOUT", "120"))
CONDITION = "InferenceObjectivesReady"
BILLING_WARNING_CONDITION = "BillingAttributionWarning"
SUBSCRIPTION_UID_LABEL = "maas.opendatahub.io/subscription-uid"
EPP_RESPONSE_HEADER = "x-went-into-resp-headers"
FAIRNESS_METRIC = "llm_d_epp_fairness_id_resolved_total"
USAGE_LOG_TIMEOUT = 120
LIMITADOR_METRIC_TIMEOUT = 60
# Canonical and legacy llm-d flow-control headers, mapped to the subscription-info field
# each one is set from.
FLOW_CONTROL_HEADERS = {
    "x-llm-d-inference-objective": "objective",
    "x-gateway-inference-objective": "objective",
    "x-llm-d-inference-fairness-id": "fairnessId",
    "x-gateway-inference-fairness-id": "fairnessId",
}
INFERENCE_IDENTITY_HEADERS = {
    "x-llm-d-inference-fairness-id": ("fairnessId", "unattributed"),
    "x-gateway-inference-fairness-id": ("fairnessId", "unattributed"),
    "x-llm-d-inference-priority-class": ("priorityClass", "critical"),
    "x-maas-identity-resolution-outcome": ("identityResolutionOutcome", "unattributed"),
}
_METRIC_LABEL_RE = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:\\.|[^"\\])*)"')


def _crd_installed(crd_name):
    """Check if a CRD is installed; False when the cluster cannot be reached (collect-only)."""
    try:
        result = subprocess.run(["oc", "get", "crd", crd_name], check=False, capture_output=True, text=True, timeout=30)
    except (OSError, subprocess.TimeoutExpired):
        return False
    return result.returncode == 0


# Own xdist group, and serial because creating the MaaSAuthPolicy regenerates the shared
# gateway AuthPolicy and the pool model lives on the shared default gateway.
pytestmark = [
    pytest.mark.full_suite,
    pytest.mark.skipif(not _crd_installed(INFERENCE_OBJECTIVE_CRD),
                       reason=f"{INFERENCE_OBJECTIVE_CRD} CRD not installed"),
    pytest.mark.xdist_group("inference_priority"),
    pytest.mark.serial,
]


def _patch(kind, name, namespace, patch, patch_type="merge"):
    result = _oc_run(["patch", kind, name, "-n", namespace, "--type", patch_type, "-p", json.dumps(patch)])
    assert result.returncode == 0, f"oc patch {kind}/{name} failed: {result.stderr.strip()}"


def _flow_control_status(subscription, model):
    """The subscription's flowControlStatuses entry for model, or None."""
    cr = _get_cr("maassubscription", subscription) or {}
    for entry in (cr.get("status") or {}).get("flowControlStatuses") or []:
        if entry.get("name") == model and entry.get("namespace") == MODEL_NAMESPACE:
            return entry
    return None


def _condition(subscription, condition_type=CONDITION):
    cr = _get_cr("maassubscription", subscription) or {}
    for cond in (cr.get("status") or {}).get("conditions") or []:
        if cond.get("type") == condition_type:
            return cond
    return None


def _wait_for_flow_control_reason(subscription, model, reason):
    def reached():
        entry = _flow_control_status(subscription, model)
        assert entry and entry.get("reason") == reason, f"flowControlStatuses entry for {model}: {entry}"
        return entry

    return wait_until(reached, FLOW_CONTROL_TIMEOUT,
                      f"{subscription} never reported {reason} for {model}", interval=2)


def _wait_for_objective_priority(name, priority):
    def reached():
        objective = get_json_or_none(INFERENCE_OBJECTIVE, name, MODEL_NAMESPACE)
        assert objective, f"InferenceObjective {MODEL_NAMESPACE}/{name} not found"
        actual = (objective.get("spec") or {}).get("priority")
        assert actual == priority, f"InferenceObjective {name} priority {actual}, expected {priority}"
        return objective

    return wait_until(reached, FLOW_CONTROL_TIMEOUT,
                      f"InferenceObjective {name} never reached priority {priority}", interval=2)


def _owned_objectives(subscription_uid):
    return list_json(INFERENCE_OBJECTIVE, MODEL_NAMESPACE, labels=f"{SUBSCRIPTION_UID_LABEL}={subscription_uid}")


def _picker_deployment(llmis):
    return f"{llmis}-kserve-router-scheduler"


def _picker_selector(llmis):
    deployment = get_json_or_none("deployment", _picker_deployment(llmis), MODEL_NAMESPACE) or {}
    labels = ((deployment.get("spec") or {}).get("selector") or {}).get("matchLabels") or {}
    assert labels, f"no endpoint picker deployment for {llmis}"
    return ",".join(f"{key}={value}" for key, value in labels.items())


def _picker_log_request(llmis, request_id):
    result = _oc_run([
        "logs", "-n", MODEL_NAMESPACE, "-l", _picker_selector(llmis),
        "--since=10m", "--tail=500",
    ], timeout=120)
    assert result.returncode == 0, f"endpoint picker logs: {result.stderr}"
    for line in result.stdout.splitlines():
        if request_id in line and "EPP received request" in line:
            return line
    return ""


def _maas_api_identity_log(request_id):
    pods = list_json("pods", MAAS_API_DEPLOYMENT_NAMESPACE,
                     labels="app.kubernetes.io/name=maas-api")
    running = [
        pod["metadata"]["name"] for pod in pods
        if pod.get("status", {}).get("phase") == "Running"
        and not pod["metadata"].get("deletionTimestamp")
    ]
    for pod in running:
        result = _oc_run([
            "logs", f"pod/{pod}", "-n", MAAS_API_DEPLOYMENT_NAMESPACE,
            "--since=10m", "--tail=500",
        ], timeout=120)
        if result.returncode != 0:
            log.warning("Could not read maas-api logs from %s: %s", pod, result.stderr.strip())
            continue
        for line in result.stdout.splitlines():
            if (
                request_id in line
                and "request completed" in line
                and "priority_class" in line
            ):
                return line
    return ""


def _assert_identity_log(line, request_id, priority_class):
    assert line, "request ID not found in maas-api access logs yet"
    try:
        record = json.loads(line)
    except json.JSONDecodeError as exc:
        raise AssertionError(f"maas-api access log is not JSON: {line}") from exc
    assert record.get("request_id") == request_id, (
        f"access log does not record request_id={request_id}: {line}"
    )
    assert record.get("priority_class") == priority_class, (
        f"access log does not record priority_class={priority_class}: {line}"
    )
    assert record.get("fairness_id") == DEFAULT_AITENANT_NAME, (
        f"access log does not record the AITenant fairness ID: {line}"
    )
    assert record.get("identity_resolution_outcome") == "subscription", (
        f"access log does not record identity resolution: {line}"
    )
    return record


def _wait_for_identity_log(request_id, priority_class):
    def found():
        return _assert_identity_log(
            _maas_api_identity_log(request_id), request_id, priority_class
        )

    return wait_until(found, AUTH_CACHE_TIMEOUT, (
        f"maas-api never logged the updated inference identity for request {request_id}; "
        "the Authorino metadata cache may not have expired"
    ), interval=5)


def _wait_for_identity_after_cache_ttl(api_key, model, priority_class):
    """Issue fresh requests until Authorino's cached selection expires."""
    def fresh_request_matches():
        response = _assert_served(api_key, model)
        request_id = _response_request_id(response)
        line = _maas_api_identity_log(request_id)
        _assert_identity_log(line, request_id, priority_class)
        return request_id

    return wait_until(
        fresh_request_matches,
        AUTH_CACHE_TIMEOUT,
        "Authorino never returned the updated inference identity after its cache TTL",
        interval=5,
    )


def _loki_remaining(deadline):
    if deadline is None:
        return None
    remaining = deadline - time.monotonic()
    assert remaining > 0, "Loki usage-log deadline expired"
    return remaining


def _usage_logs_monitoring_namespace(*, deadline=None) -> str:
    if override := os.environ.get("MONITORING_NAMESPACE"):
        return override
    deployment_namespace = os.environ.get("DEPLOYMENT_NAMESPACE", "opendatahub")
    remaining = _loki_remaining(deadline)
    configmap = get_json_or_none(
        "configmap",
        "maas-parameters",
        deployment_namespace,
        timeout=remaining,
        retry_budget=remaining,
    )
    return ((configmap or {}).get("data") or {}).get("monitoring-namespace") or "opendatahub"


def _loki_service_name(*, deadline=None) -> str:
    remaining = _loki_remaining(deadline)
    configs = list_json(
        "configs.maas.opendatahub.io",
        all_namespaces=True,
        timeout=remaining,
        retry_budget=remaining,
    )
    assert configs, "Config/default must exist to resolve the usage-log LokiStack"
    usage_logging = bool((configs[0].get("spec") or {}).get("usageLogging"))
    return "usage-gateway-http" if usage_logging else "data-science-usage-logs-lokistack-gateway-http"


def _usage_log_records(
    request_id=None,
    *,
    model=None,
    response_code=None,
    subscription=None,
    organization_id=None,
    not_before=None,
    deadline=None,
):
    """Query the exported OTel access-log record by request ID or stable request fields."""
    service_name = _loki_service_name(deadline=deadline)
    namespace = _usage_logs_monitoring_namespace(deadline=deadline)
    filters = []
    if request_id is not None:
        filters.append(f'request_id="{request_id}"')
    if model is not None:
        filters.append(f'model="{model}"')
    if response_code is not None:
        filters.append(f'response_code="{response_code}"')
    if subscription is not None:
        filters.append(f'subscription="{subscription}"')
    if organization_id is not None:
        filters.append(f'organization_id="{organization_id}"')
    assert filters, "usage-log query needs at least one filter"
    filter_query = " | ".join(filters)
    query = (
        '{service_name="models-as-a-service"} '
        f'| {filter_query} '
        '| label_format request_id="{{.request_id}}" '
        '| label_format response_code="{{.response_code}}" '
        '| label_format response_type="{{.response_type}}" '
        '| label_format subscription="{{.subscription}}" '
        '| label_format organization_id="{{.organization_id}}" '
        '| label_format user_id="{{.user_id}}" '
        '| label_format key_name="{{.key_name}}" '
        '| label_format tokens_total="{{.tokens_total}}" '
        '| label_format tokens_prompt="{{.tokens_prompt}}" '
        '| label_format tokens_completion="{{.tokens_completion}}" '
        '| label_format tokens_cached="{{.tokens_cached}}" '
        '| label_format fairness_id="{{.fairness_id}}" '
        '| label_format priority_class="{{.priority_class}}" '
        '| label_format identity_resolution_outcome="{{.identity_resolution_outcome}}"'
    )
    now = int(time.time())
    start = not_before if not_before is not None else now - 300
    path = (
        f"/api/v1/namespaces/{namespace}/services/https:{service_name}:8080/proxy"
        "/api/logs/v1/application/loki/api/v1/query_range"
    )
    params = urlencode({
        "query": query,
        "start": start,
        "end": now + 60,
        "limit": 100,
        "direction": "forward",
    })
    remaining = _loki_remaining(deadline)
    result = _oc_run(
        ["get", "--raw", f"{path}?{params}"],
        timeout=remaining if remaining is not None else 120,
        retry_budget=remaining,
    )
    assert result.returncode == 0, f"Loki usage-log query failed: {result.stderr}"
    payload = json.loads(result.stdout)
    return (payload.get("data") or {}).get("result") or []


def _wait_for_denied_usage_record(model, response_code, not_before):
    """Find the auth-rejected record without trusting a client-supplied request ID."""
    def found():
        records = _usage_log_records(
            model=model, response_code=response_code, not_before=not_before
        )
        assert records, (
            f"maas-usage-log has no record for model {model} "
            f"with response {response_code}"
        )
        record = records[0].get("stream") or {}
        assert record.get("request_id"), f"usage log has no request ID: {record}"
        assert record.get("priority_class") == "critical", f"wrong priority class: {record}"
        assert record.get("fairness_id") == "unattributed", f"wrong fairness ID: {record}"
        assert record.get("identity_resolution_outcome") == "unattributed", (
            f"wrong identity-resolution outcome: {record}"
        )
        assert (record.get("subscription") or "") == "", (
            f"unauthenticated request was attributed to a subscription: {record}"
        )
        assert record.get("response_type") == "error", f"wrong request outcome: {record}"
        return record

    return wait_until(
        found, USAGE_LOG_TIMEOUT,
        f"maas-usage-log never exported a valid denied record for {model}",
        interval=5,
    )


def _wait_for_rate_limited_usage_record(model, subscription, not_before):
    """Find a rate-limited record when the 429 omits its response request ID."""
    def found():
        records = _usage_log_records(
            model=model, response_code=429, not_before=not_before
        )
        assert records, (
            f"maas-usage-log has no rate-limit record for model {model}"
        )
        record = records[0].get("stream") or {}
        assert record.get("request_id"), f"usage log has no request ID: {record}"
        assert record.get("response_code") == "429", f"wrong response code: {record}"
        assert record.get("response_type") == "rate_limit", (
            f"wrong request outcome: {record}"
        )
        assert record.get("priority_class") == "critical", f"wrong priority class: {record}"
        assert record.get("identity_resolution_outcome") == "subscription", (
            f"wrong identity-resolution outcome: {record}"
        )
        assert record.get("fairness_id") == DEFAULT_AITENANT_NAME, (
            f"wrong fairness ID: {record}"
        )
        assert (record.get("subscription") or "") == subscription, (
            f"wrong subscription attribution: {record}"
        )
        return record

    return wait_until(
        found, USAGE_LOG_TIMEOUT,
        f"maas-usage-log never exported a valid rate-limit record for {model}",
        interval=5,
    )


def _wait_for_usage_log_record(
    request_id,
    *,
    priority_class,
    identity_resolution_outcome,
    response_code,
    response_type,
    subscription=None,
    fairness_id=None,
):
    def found():
        records = _usage_log_records(request_id)
        assert records, f"maas-usage-log has no record for request {request_id}"
        record = records[0].get("stream") or {}
        assert record.get("request_id") == request_id, f"wrong request ID in usage log: {record}"
        assert record.get("priority_class") == priority_class, f"wrong priority class: {record}"
        assert record.get("identity_resolution_outcome") == identity_resolution_outcome, (
            f"wrong identity-resolution outcome: {record}"
        )
        assert record.get("response_code") == str(response_code), f"wrong response code: {record}"
        assert record.get("response_type") == response_type, f"wrong request outcome: {record}"
        assert (record.get("subscription") or "") == (subscription or ""), (
            f"wrong subscription attribution: {record}"
        )
        if fairness_id is not None:
            assert record.get("fairness_id") == fairness_id, f"wrong fairness ID: {record}"
        return record

    return wait_until(
        found, USAGE_LOG_TIMEOUT,
        f"maas-usage-log never exported a valid record for request {request_id}",
        interval=5,
    )


def _response_request_id(response):
    request_id = response.headers.get("x-request-id")
    assert request_id, f"gateway response has no x-request-id: {dict(response.headers)}"
    return request_id


def _require_usage_logs():
    service_name = _loki_service_name()
    namespace = _usage_logs_monitoring_namespace()
    service = get_json_or_none("service", service_name, namespace)
    if service is None:
        pytest.skip(
            f"Usage-log LokiStack Service {namespace}/{service_name} is not installed"
        )


def _token_rate_limit_policy_enforced(llmis):
    trlp_name = f"maas-trlp-{llmis}"
    trlp = get_json_or_none("tokenratelimitpolicy", trlp_name, MODEL_NAMESPACE) or {}
    conditions = (trlp.get("status") or {}).get("conditions") or []
    enforced = next((c for c in conditions if c.get("type") == "Enforced"), None)
    return bool(enforced and enforced.get("status") == "True")


def _limitador_source():
    """Resolve the cluster's single Limitador metrics Service."""
    selected = os.environ.get("E2E_IDENTITY_LIMITADOR", "")
    limitadores = list_json("limitador", all_namespaces=True)
    assert limitadores, "Limitador CR not found; priority-class telemetry cannot be verified"
    if selected:
        limitadores = [
            item for item in limitadores
            if f"{item['metadata']['namespace']}/{item['metadata']['name']}" == selected
        ]
    limitador_names = [
        f"{item['metadata']['namespace']}/{item['metadata']['name']}" for item in limitadores
    ]
    assert len(limitadores) == 1, (
        f"Expected one Limitador; set E2E_IDENTITY_LIMITADOR=namespace/name to choose explicitly "
        f"(found {limitador_names})"
    )
    metadata = limitadores[0]["metadata"]
    namespace = metadata["namespace"]
    service_name = f"limitador-{metadata['name']}"
    service = get_json_or_none("service", service_name, namespace) or {}
    ports = [port for port in service.get("spec", {}).get("ports", []) if port.get("port") == 8080]
    assert len(ports) == 1, f"Limitador metrics port 8080 not found on {namespace}/{service_name}"
    return {"namespace": namespace, "service": service_name, "port": 8080}


def _limitador_identity_samples(source, expected_labels):
    """Read the expected model/tenant authorized_hits with bounded identity labels."""
    path = (
        f"/api/v1/namespaces/{source['namespace']}/services/"
        f"{source['service']}:{source['port']}/proxy/metrics"
    )
    result = _oc_run(["get", "--raw", path], timeout=120)
    assert result.returncode == 0, f"Limitador metrics query failed: {result.stderr}"
    samples = []
    for line in result.stdout.splitlines():
        if not line.startswith("authorized_hits{"):
            continue
        labels = dict(_METRIC_LABEL_RE.findall(line.split("}", 1)[0]))
        if "model" not in labels:
            continue
        if any(labels.get(key) != value for key, value in expected_labels.items()):
            continue
        assert not (
            {"user", "subscription", "organization_id", "cost_center"} & labels.keys()
        ), f"identity label leaked into Prometheus metrics: {labels}"
        samples.append({"labels": labels, "value": float(line.split("}", 1)[1].strip().split()[0])})
    return samples


def _chat(api_key, path=None, extra_headers=None, model_name=None):
    """Body-routed chat completion: the model is only named in the body, so path is unused.

    The signature matches the inference_fn contract of _poll_status.
    """
    headers = {"Content-Type": "application/json", "Authorization": f"Bearer {api_key}"}
    headers.update(extra_headers or {})
    return chat("Hello", f"{_gateway_url()}/v1", headers, model_name, max_tokens=5)


def _chat_raw_duplicate_headers(api_key, model_name, raw_headers):
    """Send an HTTP request with repeated and case-variant headers."""
    parsed = urlparse(_gateway_url())
    body = json.dumps({
        "model": model_name,
        "messages": [{"role": "user", "content": "Hello"}],
        "max_tokens": 5,
    })
    body_bytes = body.encode("utf-8")
    headers = [
        ("Content-Type", "application/json"),
        ("Content-Length", str(len(body_bytes))),
        ("Authorization", f"Bearer {api_key}"),
        *raw_headers,
    ]
    if parsed.scheme == "https":
        context = ssl.create_default_context() if TLS_VERIFY else ssl._create_unverified_context()
        connection = http.client.HTTPSConnection(
            parsed.hostname, parsed.port or 443, context=context, timeout=TIMEOUT
        )
    else:
        connection = http.client.HTTPConnection(parsed.hostname, parsed.port or 80, timeout=TIMEOUT)
    try:
        connection.putrequest("POST", f"{parsed.path.rstrip('/')}/v1/chat/completions")
        for name, value in headers:
            connection.putheader(name, value)
        connection.endheaders(body_bytes)
        response = connection.getresponse()
        payload = response.read()
        return response.status, response.getheaders(), payload
    finally:
        connection.close()


def _assert_served(api_key, model, extra_headers=None, timeout=None):
    """Poll until a body-routed completion for model succeeds, and check it has choices."""
    response = _poll_status(api_key, 200, extra_headers=extra_headers, model_name=model,
                            timeout=timeout, inference_fn=_chat)
    assert response.json().get("choices"), f"completion without choices: {response.text[:200]}"
    assert response.headers.get(EPP_RESPONSE_HEADER) == "true", (
        f"completion skipped the endpoint picker: {dict(response.headers)}"
    )
    return response


def _assert_raw_headers_replaced(api_key, model, raw_headers):
    status, response_headers, payload = _chat_raw_duplicate_headers(api_key, model, raw_headers)
    assert status == 200, f"completion with repeated headers failed: {payload[:200]!r}"
    headers = {key.lower(): value for key, value in response_headers}
    assert headers.get(EPP_RESPONSE_HEADER) == "true", (
        f"completion with repeated headers skipped the endpoint picker: {headers}"
    )
    request_id = headers.get("x-request-id")
    assert request_id, f"gateway response has no x-request-id: {headers}"
    return request_id


@contextlib.contextmanager
def _scrape_pod_metrics(namespace, pod, token, remote_port=9090):
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        local_port = listener.getsockname()[1]
    process = subprocess.Popen(
        ["oc", "port-forward", "-n", namespace, pod, f"{local_port}:{remote_port}"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )
    headers = {"Authorization": f"Bearer {token}"}
    try:
        deadline = time.monotonic() + 15
        while True:
            if process.poll() is not None:
                output = process.stdout.read() if process.stdout else ""
                raise RuntimeError(f"port-forward to {pod} exited: {output.strip()}")
            for scheme in ("https", "http"):
                try:
                    response = requests.get(
                        f"{scheme}://127.0.0.1:{local_port}/metrics",
                        headers=headers,
                        verify=TLS_VERIFY,
                        timeout=2,
                    )
                except requests.RequestException:
                    continue
                if response.status_code == 200:
                    yield response.text
                    return
            if time.monotonic() >= deadline:
                raise RuntimeError(f"timed out scraping metrics from {pod}")
    finally:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)


def _epp_pods(llmis):
    pods = list_json("pods", MODEL_NAMESPACE, labels=_picker_selector(llmis))
    running = [
        pod["metadata"]["name"] for pod in pods
        if pod.get("status", {}).get("phase") == "Running"
        and not pod["metadata"].get("deletionTimestamp")
    ]
    assert running, f"no Running endpoint picker pods for {llmis}"
    return running


def _epp_fairness_samples(llmis, token, pool=None):
    samples = []
    for pod in _epp_pods(llmis):
        with _scrape_pod_metrics(MODEL_NAMESPACE, pod, token) as metrics:
            for line in metrics.splitlines():
                if not line.startswith(f"{FAIRNESS_METRIC}{{"):
                    continue
                labels = dict(_METRIC_LABEL_RE.findall(line.split("}", 1)[0]))
                if pool is None or labels.get("inference_pool") == pool:
                    value = float(line.split("}", 1)[1].strip().split()[0])
                    samples.append({**labels, "value": value})
    return samples


def _epp_fairness_counter(samples, fairness_id):
    return sum(
        sample["value"] for sample in samples
        if sample.get("fairness_id") == fairness_id
        and sample.get("source") == "header"
    )


@pytest.fixture(scope="class")
def epp_metrics_token(pool_model):
    """A service account that can read the endpoint picker's authenticated metrics endpoint."""
    service_account = f"{pool_model['llmis']}-metrics-{uuid.uuid4().hex[:4]}"
    cluster_role = f"{service_account}-metrics"
    _apply_cr({
        "apiVersion": "v1",
        "kind": "ServiceAccount",
        "metadata": {"name": service_account, "namespace": MODEL_NAMESPACE},
    })
    _apply_cr({
        "apiVersion": "rbac.authorization.k8s.io/v1",
        "kind": "ClusterRole",
        "metadata": {"name": cluster_role},
        "rules": [{"nonResourceURLs": ["/metrics"], "verbs": ["get"]}],
    })
    _apply_cr({
        "apiVersion": "rbac.authorization.k8s.io/v1",
        "kind": "ClusterRoleBinding",
        "metadata": {"name": cluster_role},
        "roleRef": {
            "apiGroup": "rbac.authorization.k8s.io",
            "kind": "ClusterRole",
            "name": cluster_role,
        },
        "subjects": [{
            "kind": "ServiceAccount",
            "name": service_account,
            "namespace": MODEL_NAMESPACE,
        }],
    })
    try:
        result = _run_oc([
            "oc", "create", "token", service_account,
            "-n", MODEL_NAMESPACE, "--duration=30m",
        ])
        assert result.returncode == 0, result.stderr
        token = result.stdout.strip()
        assert token, "oc created an empty service-account token"
        yield token
    finally:
        for kind, name in (
            ("clusterrolebinding", cluster_role),
            ("clusterrole", cluster_role),
        ):
            result = _run_oc(["oc", "delete", kind, name, "--ignore-not-found", "--timeout=30s"])
            assert result.returncode == 0, (
                f"failed to delete {kind}/{name}: {result.stderr.strip()}"
            )
        result = _run_oc([
            "oc", "delete", "serviceaccount", service_account,
            "-n", MODEL_NAMESPACE, "--ignore-not-found", "--timeout=30s",
        ])
        assert result.returncode == 0, (
            f"failed to delete serviceaccount/{service_account}: {result.stderr.strip()}"
        )


def _log_diagnostics(llmis, subscription):
    """Log the pool and subscription state before cleanup deletes them."""
    obj = get_json_or_none("llminferenceservice", llmis, MODEL_NAMESPACE) or {}
    log.error("LLMInferenceService %s status: %s", llmis, obj.get("status"))
    sub = _get_cr("maassubscription", subscription) or {}
    log.error("MaaSSubscription %s status: %s", subscription, sub.get("status"))
    for objective in list_json(INFERENCE_OBJECTIVE, MODEL_NAMESPACE):
        if objective["metadata"]["name"].startswith("maas-"):
            log.error("InferenceObjective %s: spec=%s labels=%s", objective["metadata"]["name"],
                      objective.get("spec"), objective["metadata"].get("labels"))


@pytest.fixture(scope="class")
def pool_model():
    """A scheduler-backed model with an auth policy and a subscription at inferencePriority 10.

    Access is granted to a dedicated service account only, so no other caller sees the
    new subscription.
    """
    suffix = uuid.uuid4().hex[:8]
    llmis = f"e2e-prio-pool-{suffix}"
    policy = f"e2e-prio-access-{suffix}"
    subscription = f"e2e-prio-sub-{suffix}"
    sa_name = f"e2e-prio-{suffix}"
    served_id = f"test/e2e-prio-pool-{suffix}"

    try:
        log.info("Creating InferencePool model %s/%s", MODEL_NAMESPACE, llmis)
        _create_llmis(llmis, MODEL_NAMESPACE, DEFAULT_GATEWAY_NAME, GATEWAY_NAMESPACE,
                      model_name=served_id, scheduler=True)
        wait_for_llmisvc_backend_ready(llmis, MODEL_NAMESPACE, DEFAULT_GATEWAY_NAME, timeout=POOL_READY_TIMEOUT)

        def pool_name():
            obj = get_json_or_none("llminferenceservice", llmis, MODEL_NAMESPACE) or {}
            pool = ((((obj.get("status") or {}).get("router") or {}).get("scheduler") or {})
                    .get("inferencePool") or {})
            return pool.get("name")

        pool = wait_until(pool_name, POOL_READY_TIMEOUT, f"{llmis} never reported its InferencePool")
        _create_maas_model_ref(llmis, MODEL_NAMESPACE, llmis)

        sa_token = _create_sa_token(sa_name, duration="30m")
        sa_user = _sa_to_user(sa_name)
        _create_test_auth_policy(policy, llmis, users=[sa_user])
        _create_test_subscription(subscription, llmis, users=[sa_user], token_limit=100000, inference_priority=10)
        _wait_for_maas_auth_policy_phase(policy)
        _wait_for_maas_subscription_phase(subscription)
        _wait_for_model_ready(llmis, namespace=MODEL_NAMESPACE)

        # Auth needs to propagate and the pool needs its picker, so wait for the first success.
        model = f"publishers/{MODEL_NAMESPACE}/models/{served_id}"
        api_key = _create_api_key(sa_token, name=f"e2e-prio-{suffix}", subscription=subscription)
        _assert_served(api_key, model, timeout=POOL_READY_TIMEOUT)

        # PR-new CI can select only the new tests in this class. Resolve the shared
        # objective and owner here so those tests do not depend on ordering.
        entry = _wait_for_flow_control_reason(subscription, llmis, "ObjectiveReconciled")
        objective_name = entry.get("objectiveName")
        assert objective_name, f"no objectiveName for {subscription}: {entry}"
        _wait_for_objective_priority(objective_name, 10)
        sub = _get_cr("maassubscription", subscription)
        uid = sub["metadata"]["uid"]

        yield {
            "llmis": llmis,
            "pool": pool,
            "subscription": subscription,
            "api_key": api_key,
            "model": model,
            "response_model": served_id,
            "objective": objective_name,
            "uid": uid,
        }
    except Exception:
        _log_diagnostics(llmis, subscription)
        raise
    finally:
        _delete_cr("maassubscription", subscription)
        _delete_cr("maasauthpolicy", policy)
        _delete_cr("maasmodelref", llmis, namespace=MODEL_NAMESPACE)
        _delete_cr("llminferenceservice", llmis, namespace=MODEL_NAMESPACE)
        _delete_sa(sa_name)
        _wait_for_cr_absent("maassubscription", subscription)
        _wait_for_cr_absent("maasauthpolicy", policy)
        _wait_for_cr_absent("maasmodelref", llmis, namespace=MODEL_NAMESPACE)
        # LLMIS teardown can lag the default 30s CR-absent wait under parallel load.
        _wait_for_cr_absent("llminferenceservice", llmis, namespace=MODEL_NAMESPACE, timeout=180)


@pytest.mark.models
class TestInferencePriority:
    """InferenceObjective lifecycle, status and gateway headers for a pool-backed model.

    Tests run in order and share the subscription: each one starts from the state the
    previous one left.
    """

    def test_objective_created_and_status_ready(self, pool_model):
        llmis, pool, subscription = pool_model["llmis"], pool_model["pool"], pool_model["subscription"]
        try:
            entry = _wait_for_flow_control_reason(subscription, llmis, "ObjectiveReconciled")
            assert entry.get("ready") is True, f"flow-control entry not ready: {entry}"
            assert (entry.get("inferencePool") or {}).get("name") == pool, f"wrong pool in status: {entry}"
            objective_name = entry.get("objectiveName")
            assert objective_name, f"no objectiveName in status: {entry}"

            cond = wait_until(lambda: _condition(subscription), FLOW_CONTROL_TIMEOUT,
                              f"{subscription} has no {CONDITION} condition", interval=2)
            assert cond.get("status") == "True" and cond.get("reason") == "Reconciled", f"{CONDITION}: {cond}"

            sub = _get_cr("maassubscription", subscription)
            assert sub["status"].get("phase") == "Active", f"phase {sub['status'].get('phase')}"

            objective = _wait_for_objective_priority(objective_name, 10)
            spec, meta = objective["spec"], objective["metadata"]
            assert (spec.get("poolRef") or {}).get("name") == pool, f"objective poolRef: {spec.get('poolRef')}"
            labels, annotations = meta.get("labels") or {}, meta.get("annotations") or {}
            assert labels.get("app.kubernetes.io/managed-by") == "maas-controller", labels
            assert labels.get("app.kubernetes.io/component") == "inference-objective", labels
            assert labels.get(SUBSCRIPTION_UID_LABEL) == sub["metadata"]["uid"], labels
            assert labels.get("maas.opendatahub.io/subscription-namespace") == _ns(), labels
            assert annotations.get("maas.opendatahub.io/subscription-name") == subscription, annotations
        except Exception:
            _log_diagnostics(llmis, subscription)
            raise
        pool_model["objective"] = objective_name
        pool_model["uid"] = sub["metadata"]["uid"]
        _assert_served(pool_model["api_key"], pool_model["model"])

    def test_priority_update_propagates(self, pool_model):
        _patch("maassubscription", pool_model["subscription"], _ns(), {"spec": {"inferencePriority": -5}})
        _wait_for_objective_priority(pool_model["objective"], -5)
        entry = _wait_for_flow_control_reason(pool_model["subscription"], pool_model["llmis"], "ObjectiveReconciled")
        assert entry.get("objectiveName") == pool_model["objective"], f"objective renamed on update: {entry}"
        _assert_served(pool_model["api_key"], pool_model["model"])

    def test_priority_class_defaults_and_billing_warning(self, pool_model):
        subscription = pool_model["subscription"]
        sub = _get_cr("maassubscription", subscription)
        assert (sub.get("spec") or {}).get("inferencePriorityClass") == "critical", (
            f"omitted inferencePriorityClass did not default to critical: {sub.get('spec')}"
        )
        warning = _condition(subscription, BILLING_WARNING_CONDITION)
        assert warning and warning.get("status") == "True" and warning.get("reason") == "NoOrganization", (
            f"BillingAttributionWarning condition: {warning}"
        )

    def test_priority_class_update_propagates_after_cache_ttl(self, pool_model):
        subscription = pool_model["subscription"]
        _patch("maassubscription", subscription, _ns(), {
            "spec": {"inferencePriorityClass": "sheddable"}
        })
        sub = _get_cr("maassubscription", subscription)
        assert (sub.get("spec") or {}).get("inferencePriorityClass") == "sheddable"

        objective_priority = (sub.get("spec") or {}).get("inferencePriority", 10)
        objective = _wait_for_objective_priority(pool_model["objective"], objective_priority)
        assert objective["metadata"]["name"] == pool_model["objective"], (
            "inferencePriorityClass changed the InferenceObjective; it must remain independent"
        )

        request_id = _wait_for_identity_after_cache_ttl(
            pool_model["api_key"], pool_model["model"], "sheddable"
        )
        assert wait_until(
            lambda: _picker_log_request(pool_model["llmis"], request_id), 60,
            f"endpoint picker never logged request {request_id}", interval=2,
        ), "request ID was not correlated in endpoint picker logs"

        _patch("maassubscription", subscription, _ns(), {
            "spec": {"inferencePriorityClass": "critical"}
        })
        sub = _get_cr("maassubscription", subscription)
        assert (sub.get("spec") or {}).get("inferencePriorityClass") == "critical"
        _wait_for_identity_after_cache_ttl(
            pool_model["api_key"], pool_model["model"], "critical"
        )

    def test_priority_class_rejects_unknown_value(self, pool_model):
        result = _oc_run([
            "patch", "maassubscription", pool_model["subscription"], "-n", _ns(),
            "--type=merge", "-p", json.dumps({
                "spec": {"inferencePriorityClass": "urgent"}
            }),
        ])
        output = f"{result.stdout}\n{result.stderr}"
        assert result.returncode != 0, f"unknown priority class was accepted: {output}"
        assert "inferencePriorityClass" in output or "Unsupported value" in output, output

    def test_manual_edit_is_reverted(self, pool_model):
        _patch(INFERENCE_OBJECTIVE, pool_model["objective"], MODEL_NAMESPACE, {"spec": {"priority": 999}})
        _wait_for_objective_priority(pool_model["objective"], -5)
        _assert_served(pool_model["api_key"], pool_model["model"])

    def test_gateway_authpolicy_sets_flow_control_headers(self, pool_model):
        policy = get_gateway_authpolicy()
        assert policy, "gateway AuthPolicy not found"
        headers = ((((policy.get("spec") or {}).get("defaults") or {}).get("rules") or {})
                   .get("response", {}).get("success", {}).get("headers") or {})
        for header, field in FLOW_CONTROL_HEADERS.items():
            assert header in headers, f"gateway AuthPolicy does not set {header}: {sorted(headers)}"
            expression = (headers[header].get("plain") or {}).get("expression") or ""
            assert f'auth.metadata["subscription-info"].{field}' in expression, (
                f"{header} is not set from subscription-info {field}: {expression!r}"
            )

    def test_gateway_authpolicy_sets_inference_identity_with_fallback(self, pool_model):
        policy = get_gateway_authpolicy()
        assert policy, "gateway AuthPolicy not found"
        headers = ((((policy.get("spec") or {}).get("defaults") or {}).get("rules") or {})
                   .get("response", {}).get("success", {}).get("headers") or {})
        for header, (field, fallback) in INFERENCE_IDENTITY_HEADERS.items():
            assert header in headers, f"gateway AuthPolicy does not set {header}: {sorted(headers)}"
            config = headers[header]
            assert "when" not in config, f"{header} is conditional; allowlisted unmapped traffic needs the fallback"
            expression = (config.get("plain") or {}).get("expression") or ""
            assert f'auth.metadata["subscription-info"].{field}' in expression, (
                f"{header} is not set from subscription-info {field}: {expression!r}"
            )
            assert f'"{fallback}"' in expression, (
                f"{header} does not fall back to {fallback}: {expression!r}"
            )

    def test_inference_with_spoofed_headers_succeeds(self, pool_model):
        """Spoofed flow-control headers are overwritten at the gateway and do not break routing."""
        spoofed = {
            "X-LLM-D-Inference-Objective": "e2e-spoofed-objective",
            "X-Gateway-Inference-Objective": "e2e-spoofed-objective",
            "X-LLM-D-Inference-Fairness-Id": "e2e-spoofed-tenant",
            "X-Gateway-Inference-Fairness-Id": "e2e-spoofed-tenant",
        }
        _assert_served(pool_model["api_key"], pool_model["model"], extra_headers=spoofed)
        _assert_served(pool_model["api_key"], pool_model["model"])

    def test_inference_with_duplicate_and_case_variant_headers_reaches_epp(self, pool_model):
        client_request_id = f"maas-dup-{uuid.uuid4().hex}"
        raw_headers = [
            ("X-LLM-D-Inference-Fairness-Id", "e2e-spoofed-a"),
            ("x-llm-d-inference-fairness-id", "e2e-spoofed-b"),
            ("X-LLM-D-Inference-Fairness-Id", "e2e-spoofed-c"),
            ("X-Gateway-Inference-Fairness-Id", "e2e-spoofed-a"),
            ("x-gateway-inference-fairness-id", "e2e-spoofed-b"),
            ("X-LLM-D-Inference-Priority-Class", "urgent"),
            ("x-llm-d-inference-priority-class", "spoofed"),
            ("X-MaaS-Identity-Resolution-Outcome", "spoofed"),
            ("x-maas-identity-resolution-outcome", "spoofed"),
            ("X-Request-ID", client_request_id),
            ("x-request-id", f"e2e-spoofed-{client_request_id}"),
        ]
        request_id = _assert_raw_headers_replaced(
            pool_model["api_key"], pool_model["model"], raw_headers
        )
        epp_line = wait_until(
            lambda: _picker_log_request(pool_model["llmis"], request_id), 60,
            f"endpoint picker never logged request {request_id}", interval=2,
        )
        assert request_id in epp_line and "e2e-spoofed" not in epp_line, (
            f"endpoint picker did not use the normalized request ID: {epp_line}"
        )
        _require_usage_logs()
        _wait_for_usage_log_record(
            request_id,
            priority_class="critical",
            identity_resolution_outcome="subscription",
            response_code=200,
            response_type="hit",
            subscription=pool_model["subscription"],
        )

    def test_denied_request_is_exported_with_unattributed_usage_identity(self, pool_model):
        # Envoy replaces client-supplied request IDs at the edge, and a 401 does
        # not expose the generated ID in its response headers. Recover it from
        # the access log using the request's unique model and rejection code.
        request_started_at = time.time()
        response = requests.post(
            f"{_gateway_url()}/v1/chat/completions",
            headers={"Content-Type": "application/json"},
            json={
                "model": pool_model["model"],
                "messages": [{"role": "user", "content": "Hello"}],
                "max_tokens": 5,
            },
            timeout=TIMEOUT,
            verify=TLS_VERIFY,
        )
        assert response.status_code in (401, 403), (
            f"default-deny route unexpectedly served an unauthenticated request: "
            f"{response.status_code} {response.text[:200]!r}"
        )
        assert response.headers.get(EPP_RESPONSE_HEADER) != "true", (
            "denied request reached the endpoint picker"
        )
        _require_usage_logs()
        _wait_for_denied_usage_record(
            pool_model["model"], response.status_code, request_started_at
        )

    def test_access_log_epp_and_limitador_metrics_agree(self, pool_model, epp_metrics_token):
        # The pool fixture already sends one request, so a router that supports
        # llm-d-router#3518 exposes the fairness counter before this test
        # begins. Absence therefore identifies an old EPP image, not a cold
        # metric registry.
        baseline_all_samples = _epp_fairness_samples(
            pool_model["llmis"], epp_metrics_token
        )
        # The pool fixture has already served a request, so a supported router
        # exposes this counter even before the request made below.
        if not baseline_all_samples:
            pytest.skip(
                f"Endpoint picker does not expose {FAIRNESS_METRIC}; the deployed "
                "llm-d router predates llm-d-router#3518"
            )
        _wait_for_token_rate_limit_policy(
            pool_model["llmis"],
            subscription_name=pool_model["subscription"],
        )
        limitador_enforced = _token_rate_limit_policy_enforced(pool_model["llmis"])
        limitador_source = _limitador_source() if limitador_enforced else None
        # Keep capability detection separate from pool-label validation: an
        # unsupported image has no samples at all, while a supported image with
        # a wrong pool label must still fail the later assertions.
        baseline_samples = [
            sample for sample in baseline_all_samples
            if sample.get("inference_pool") == pool_model["pool"]
        ]
        baseline_counter = _epp_fairness_counter(baseline_samples, DEFAULT_AITENANT_NAME)
        if limitador_enforced:
            expected_limitador_labels = {
                "tenant_name": DEFAULT_AITENANT_NAME,
                "model": pool_model["response_model"],
            }
            baseline_limitador_samples = _limitador_identity_samples(
                limitador_source, expected_limitador_labels
            )
            baseline_limitador_matching = [
                sample for sample in baseline_limitador_samples
                if sample.get("labels", {}).get("priority_class") == "critical"
                and sample.get("labels", {}).get("identity_resolution_outcome") == "subscription"
            ]
            baseline_limitador_counter = sum(
                sample["value"] for sample in baseline_limitador_matching
            )
        response = _assert_served(pool_model["api_key"], pool_model["model"])
        request_id = _response_request_id(response)
        assert wait_until(
            lambda: _picker_log_request(pool_model["llmis"], request_id), 60,
            f"endpoint picker never logged request {request_id}", interval=2,
        ), "request ID was not correlated in endpoint picker logs"

        def metric_agrees():
            samples = _epp_fairness_samples(
                pool_model["llmis"], epp_metrics_token, pool_model["pool"]
            )
            matching = [
                sample for sample in samples
                if sample.get("fairness_id") == DEFAULT_AITENANT_NAME
                and sample.get("source") == "header"
            ]
            spoofed = [
                sample for sample in samples
                if sample.get("fairness_id", "").startswith("e2e-spoofed")
            ]
            assert matching, (
                f"endpoint picker did not record fairness ID {DEFAULT_AITENANT_NAME}: {samples}"
            )
            assert not spoofed, f"client-supplied fairness IDs reached EPP metrics: {spoofed}"
            counter = _epp_fairness_counter(samples, DEFAULT_AITENANT_NAME)
            assert counter >= baseline_counter + 1, (
                f"EPP fairness counter did not increase from {baseline_counter} to {counter}: {samples}"
            )
            return matching

        wait_until(metric_agrees, 60, "EPP fairness metric never agreed with maas-api", interval=5)

        if not limitador_enforced:
            pytest.skip(
                f"Limitador is not enforcing TokenRateLimitPolicy maas-trlp-{pool_model['llmis']}"
            )

        def limitador_metric_agrees():
            samples = _limitador_identity_samples(
                limitador_source, expected_limitador_labels
            )
            matching = [
                sample for sample in samples
                if sample.get("labels", {}).get("priority_class") == "critical"
                and sample.get("labels", {}).get("identity_resolution_outcome") == "subscription"
            ]
            assert matching, (
                f"Limitador did not record priority_class=critical and "
                f"identity_resolution_outcome=subscription for {pool_model['subscription']}: {samples}"
            )
            counter = sum(sample["value"] for sample in matching)
            assert counter >= baseline_limitador_counter + 1, (
                f"Limitador authorized_hits did not increase from {baseline_limitador_counter} "
                f"to {counter}: {samples}"
            )
            return matching

        wait_until(
            limitador_metric_agrees,
            LIMITADOR_METRIC_TIMEOUT,
            "Limitador identity metric never agreed with maas-api",
            interval=5,
        )

    def test_rate_limited_usage_record_keeps_identity(self, pool_model):
        """A local Limitador 429 still exports the identity Authorino resolved."""
        subscription = pool_model["subscription"]
        json_patch = [{"op": "replace", "path": "/spec/modelRefs/0/tokenRateLimits/0/limit", "value": 1}]
        _patch("maassubscription", subscription, _ns(), json_patch, patch_type="json")
        try:
            _wait_for_token_rate_limit_policy(
                pool_model["llmis"],
                subscription_name=subscription,
            )

            rate_limited = None
            probe_started_at = time.time()
            # Limitador can trail the TRLP status while it reloads the generated
            # limits; probe for the observable data-plane 429 instead of trusting
            # the Enforced condition immediately after the patch.
            deadline = time.time() + RATE_LIMIT_ENFORCEMENT_TIMEOUT
            while time.time() < deadline:
                response = _chat(
                    pool_model["api_key"],
                    model_name=pool_model["model"],
                )
                if response.status_code == 429:
                    rate_limited = response
                    break
                assert response.status_code == 200, (
                    f"unexpected inference status while waiting for rate limit: "
                    f"{response.status_code} {response.text[:200]!r}"
                )
                time.sleep(1)

            if rate_limited is None and not _token_rate_limit_policy_enforced(
                pool_model["llmis"]
            ):
                pytest.skip(
                    f"Limitador is not enforcing TokenRateLimitPolicy maas-trlp-{pool_model['llmis']}"
                )
            assert rate_limited is not None and rate_limited.status_code == 429, (
                f"subscription never returned a local rate-limit 429 within "
                f"{RATE_LIMIT_ENFORCEMENT_TIMEOUT}s"
            )
            assert rate_limited.headers.get(EPP_RESPONSE_HEADER) != "true", (
                "rate-limited request reached the endpoint picker"
            )

            _require_usage_logs()
            # The local 429 does not echo Envoy's generated request ID; the
            # access log captures it from the request side.
            _wait_for_rate_limited_usage_record(
                pool_model["model"], subscription, probe_started_at
            )
        finally:
            restore = [{"op": "replace", "path": "/spec/modelRefs/0/tokenRateLimits/0/limit", "value": 100000}]
            _patch("maassubscription", subscription, _ns(), restore, patch_type="json")
            _wait_for_token_rate_limit_policy(
                pool_model["llmis"],
                subscription_name=subscription,
            )

    def test_clearing_priority_deletes_objective(self, pool_model):
        subscription = pool_model["subscription"]
        _patch("maassubscription", subscription, _ns(),
               [{"op": "remove", "path": "/spec/inferencePriority"}], patch_type="json")
        _wait_for_cr_absent(INFERENCE_OBJECTIVE, pool_model["objective"], namespace=MODEL_NAMESPACE,
                            timeout=FLOW_CONTROL_TIMEOUT)

        entry = _wait_for_flow_control_reason(subscription, pool_model["llmis"], "PriorityUnset")
        assert entry.get("ready") is True, f"flow-control entry not ready: {entry}"
        wait_until(lambda: _condition(subscription) is None, FLOW_CONTROL_TIMEOUT,
                   f"{CONDITION} still set after clearing inferencePriority", interval=2)
        assert not _owned_objectives(pool_model["uid"]), "objectives left after clearing inferencePriority"
        _assert_served(pool_model["api_key"], pool_model["model"])

    def test_subscription_delete_removes_objective(self, pool_model):
        subscription = pool_model["subscription"]
        _patch("maassubscription", subscription, _ns(), {"spec": {"inferencePriority": 7}})
        _wait_for_objective_priority(pool_model["objective"], 7)

        _delete_cr("maassubscription", subscription)
        _wait_for_cr_absent("maassubscription", subscription, timeout=FLOW_CONTROL_TIMEOUT)
        remaining = _owned_objectives(pool_model["uid"])
        assert not remaining, f"objectives left after deleting {subscription}: {[o['metadata']['name'] for o in remaining]}"

        # The key is still valid but its subscription is gone, so the gateway rejects it.
        _poll_status(pool_model["api_key"], (401, 403), model_name=pool_model["model"], inference_fn=_chat)


@pytest.mark.models
class TestInferencePriorityWithoutScheduler:
    """A model without an inference scheduler reports NotApplicable and gets no objective."""

    def test_model_without_pool_is_not_applicable(self):
        suffix = uuid.uuid4().hex[:8]
        policy = f"e2e-prio-noscheduler-access-{suffix}"
        subscription = f"e2e-prio-noscheduler-{suffix}"
        sa_name = f"e2e-prio-noscheduler-{suffix}"
        try:
            sa_token = _create_sa_token(sa_name, duration="10m")
            sa_user = _sa_to_user(sa_name)
            _create_test_auth_policy(policy, MODEL_REF, users=[sa_user])
            _create_test_subscription(subscription, MODEL_REF, users=[sa_user],
                                      token_limit=100, inference_priority=10,
                                      inference_priority_class="critical",
                                      organization_id=f"e2e-prio-org-{suffix}")
            _wait_for_maas_auth_policy_phase(policy)
            sub = _get_cr("maassubscription", subscription)
            assert (sub.get("spec") or {}).get("inferencePriorityClass") == "critical"
            assert _condition(subscription, BILLING_WARNING_CONDITION) is None, (
                "organization-backed subscription should not warn about billing attribution"
            )
            entry = _wait_for_flow_control_reason(subscription, MODEL_REF, "NotApplicable")
            assert entry.get("ready") is True, f"flow-control entry not ready: {entry}"
            assert not entry.get("objectiveName"), f"objectiveName set without a pool: {entry}"

            cond = wait_until(lambda: _condition(subscription), FLOW_CONTROL_TIMEOUT,
                              f"{subscription} has no {CONDITION} condition", interval=2)
            assert cond.get("status") == "True", f"{CONDITION}: {cond}"

            uid = _get_cr("maassubscription", subscription)["metadata"]["uid"]
            assert not _owned_objectives(uid), "objective created for a model without a pool"

            api_key = _create_api_key(sa_token, name=f"e2e-prio-noscheduler-{suffix}", subscription=subscription)
            _poll_status(api_key, 200, timeout=120)
        finally:
            _delete_governance_and_wait(subscriptions=[(subscription, _ns())], auth_policies=[(policy, _ns())])
            _delete_sa(sa_name)
