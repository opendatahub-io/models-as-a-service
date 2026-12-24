"""Opt-in verification of the Prometheus/Loki observability boundary.

Requires tenant discovery, a simulator-capable MaaS deployment, and Limitador
telemetry. Enable with E2E_OBSERVABILITY_IDENTITY=true. Evidence is written under
ARTIFACT_DIR (default: reports/), including on setup or assertion failures.
"""

import json
import os
import re
import socket
import subprocess
import time
from pathlib import Path
from urllib.parse import urlencode

import pytest
import test_helper as helper
from multitenancy_helpers import (
    GATEWAY_NAMESPACE,
    INFRA_NAMESPACE,
    TENANT_CR_NAME,
    response_summary,
    wait_for_gateway_authpolicy_ready,
)
from test_inference_priority import _require_usage_logs, _usage_log_records
from worker_tenant_fixtures import (
    activate_worker_tenant,
    bootstrap_worker_tenant,
    build_worker_tenant_case,
    teardown_worker_tenant,
    xdist_worker_suffix,
)

pytestmark = [
    pytest.mark.full_suite,
    pytest.mark.xdist_group("observability_identity"),
    pytest.mark.skipif(
        os.environ.get("E2E_OBSERVABILITY_IDENTITY", "").lower() != "true",
        reason="Set E2E_OBSERVABILITY_IDENTITY=true to run the telemetry reproduction",
    ),
]

ORG_A = "11111111-1111-4111-8111-111111111111"
ORG_B = "22222222-2222-4222-8222-222222222222"
LEGACY_ORG = "33333333-3333-4333-8333-333333333333"
REQUESTS_PER_SUBSCRIPTION = 3
METRICS_TIMEOUT = 60
_SAMPLE = re.compile(r"^(authorized_(?:hits|calls)(?:_total)?)\{(.*)\}\s+(\S+)")
_LABEL = re.compile(r'([a-zA-Z_][a-zA-Z0-9_]*)="((?:\\.|[^"\\])*)"')
# Shared with test_echo_auth_leak.py, which also redacts stderr before raising.
_oc_json = helper._oc_json


def _resource(kind, name, namespace):
    resource = _oc_json("get", kind, name, "-n", namespace)
    return {
        "kind": resource["kind"],
        "name": resource["metadata"]["name"],
        "namespace": resource["metadata"].get("namespace"),
        "generation": resource["metadata"].get("generation"),
        "spec": resource.get("spec", {}),
        "status": resource.get("status", {}),
    }


def _limitador_source():
    candidates = _oc_json("get", "limitador", "-A")["items"]
    selected = os.environ.get("E2E_IDENTITY_LIMITADOR", "")
    if selected:
        candidates = [
            item
            for item in candidates
            if f"{item['metadata']['namespace']}/{item['metadata']['name']}" == selected
        ]
    assert len(candidates) == 1, (
        "Expected one Limitador; set E2E_IDENTITY_LIMITADOR=namespace/name "
        f"to choose explicitly (found {len(candidates)})"
    )
    metadata = candidates[0]["metadata"]
    namespace = metadata["namespace"]
    service = _oc_json(
        "get", "service", f"limitador-{metadata['name']}", "-n", namespace
    )
    ports = [port for port in service["spec"]["ports"] if port["port"] == 8080]
    assert len(ports) == 1, (
        "Limitador service must expose its metrics endpoint on port 8080"
    )
    return {
        "namespace": namespace,
        "service": service["metadata"]["name"],
        "port": ports[0]["port"],
    }


def _metrics_response(source, endpoint="/metrics"):
    path = (
        f"/api/v1/namespaces/{source['namespace']}/services/"
        f"{source['service']}:{source['port']}/proxy{endpoint}"
    )
    result = helper._run_oc(["oc", "get", "--raw", path])
    assert result.returncode == 0, (
        f"Cannot read metrics from {source}: {result.stderr.strip()}"
    )
    return result.stdout


def _source_metrics(source):
    samples = []
    for line in _metrics_response(source).splitlines():
        match = _SAMPLE.match(line)
        if not match:
            continue
        labels = {key: json.loads(f'"{value}"') for key, value in _LABEL.findall(match[2])}
        samples.append({"metric": match[1], "labels": labels, "value": float(match[3])})
    return {"observed_at": time.time(), "samples": samples}


def _exported_sources():
    """Optionally verify both sides of the collector-to-ACM scrape boundary."""
    variables = {
        "collector": "E2E_IDENTITY_COLLECTOR",
        "scrape": "E2E_IDENTITY_PROMETHEUS",
    }
    if not any(os.environ.get(variable) for variable in variables.values()):
        return None
    sources = {}
    for stage, variable in variables.items():
        value = os.environ.get(variable, "")
        match = re.fullmatch(r"([a-z0-9.-]+)/([a-z0-9.-]+):([0-9]+)", value)
        assert match, f"Set {variable}=namespace/service:port for export verification"
        sources[stage] = {
            "namespace": match[1],
            "service": match[2],
            "port": int(match[3]),
        }
    return sources


def _scraped_metrics(source):
    query = (
        '{__name__=~"authorized_(hits|calls)(_total)?"}'
    )
    response = json.loads(
        _metrics_response(
            source,
            "/api/v1/query?" + urlencode({"query": query}),
        )
    )
    assert response["status"] == "success", "Prometheus query failed"
    return {
        "observed_at": time.time(),
        "samples": [
            {
                "metric": item["metric"]["__name__"],
                "labels": {
                    key: value
                    for key, value in item["metric"].items()
                    if key not in {"__name__"}
                },
                "value": float(item["value"][1]),
            }
            for item in response["data"]["result"]
        ],
    }


def _export_snapshot(sources):
    return {
        "collector": _source_metrics(sources["collector"]),
        "scrape": _scraped_metrics(sources["scrape"]),
    }


def _hits(snapshot, expected_labels):
    return sum(
        sample["value"]
        for sample in snapshot["samples"]
        if sample["metric"] in {"authorized_hits", "authorized_hits_total"}
        and all(
            sample["labels"].get(key) == value
            for key, value in expected_labels.items()
        )
    )


def _usage_total(request):
    usage = request.get("usage") or {}
    value = usage.get("total_tokens")
    assert isinstance(value, int) and value > 0, (
        f"successful response did not report total_tokens: {request}"
    )
    return value


def _measured_token_total(measured_requests):
    return sum(
        _usage_total(request)
        for requests in measured_requests.values()
        for request in requests
    )


def _metric_delta(after, before, expected_labels):
    return _hits(after, expected_labels) - _hits(before, expected_labels)


def _assert_metric_labels(snapshot, expected_labels, stage, expected_tenant_id=None):
    fixture_samples = []
    for sample in snapshot["samples"]:
        labels = sample["labels"]
        if (
            sample["metric"] in {"authorized_hits", "authorized_hits_total"}
            and labels.get("tenant_name") == expected_labels["tenant_name"]
            and labels.get("tenant_namespace") == expected_labels["tenant_namespace"]
        ):
            fixture_samples.append(sample)
            assert labels.get("model"), f"{stage}: model label is missing: {labels}"
        for forbidden in ("user", "subscription", "organization_id", "cost_center"):
            assert forbidden not in labels, (
                f"{stage}: {forbidden} must remain Loki-only: {labels}"
            )
    if expected_tenant_id is not None and stage == "scrape":
        assert fixture_samples, (
            f"{stage}: no fixture authorized_hits samples were returned"
        )
        for sample in fixture_samples:
            assert sample["labels"].get("tenant_id") == expected_tenant_id, (
                f"{stage}: tenant_id is missing or mismatched: {sample['labels']}"
            )


def _sleep_until(deadline, seconds):
    remaining = deadline - time.monotonic()
    assert remaining > 0, "observability metrics deadline expired"
    time.sleep(min(seconds, remaining))


def _write_evidence(evidence, directory):
    directory.mkdir(parents=True, exist_ok=True)
    destination = directory / "evidence.json"
    destination.write_text(json.dumps(evidence, indent=2) + "\n")
    return destination


@pytest.fixture(scope="module", autouse=True)
def _verify_gateway_dns(organization_case):
    """Check our newly provisioned route instead of a pre-existing GATEWAY_HOST."""
    context, _, evidence, directory = organization_case
    try:
        socket.getaddrinfo(context.route_host, 443)
    except OSError as exc:
        evidence["outcome"] = "setup_failed"
        evidence["failure"] = str(exc)
        _write_evidence(evidence, directory)
        raise


@pytest.fixture(scope="module")
def organization_case():
    """Own one gateway/model and two explicitly organization-bound subscriptions."""
    context = build_worker_tenant_case(f"oid-{xdist_worker_suffix()}")
    directory = (
        Path(os.environ.get("ARTIFACT_DIR", "reports"))
        / f"observability-identity-{context.suffix}"
    )
    subscriptions = {
        f"identity-a-{context.suffix}": ORG_A,
        f"identity-b-{context.suffix}": ORG_B,
    }
    evidence = {
        "started_at": time.time(),
        "expected_organizations": subscriptions,
        "legacy_decoy": LEGACY_ORG,
        "requests_per_subscription": REQUESTS_PER_SUBSCRIPTION,
        "requests": [],
        "outcome": "setup",
        "verification": {"prometheus": "pending", "loki": "pending"},
        "context": {
            "tenant": context.tenant_name,
            "namespace": context.tenant_namespace,
            "gateway": context.gateway_name,
            "model": context.model_ref,
            "model_namespace": context.model_namespace,
        },
    }
    key_ids = []
    keys = {}
    token = None
    provisioning_started = False
    _write_evidence(evidence, directory)
    print(
        f"[observability_identity] evidence: {(directory / 'evidence.json').resolve()}"
    )
    try:
        source = _limitador_source()
        evidence["metrics_source"] = source
        exported_sources = _exported_sources()
        if exported_sources:
            evidence["exported_metrics"] = {
                "sources": exported_sources,
                "expected_tenant_id": os.environ.get("E2E_IDENTITY_TENANT_ID"),
            }
        server = helper._run_oc(["oc", "whoami", "--show-server"])
        evidence["cluster"] = server.stdout.strip()
        revision = subprocess.run(
            ["git", "rev-parse", "HEAD"],
            capture_output=True,
            text=True,
            check=True,
        )
        evidence["checkout_revision"] = revision.stdout.strip()
        provisioning_started = True
        context = bootstrap_worker_tenant(context, baseline=False)
        evidence["context"]["gateway_host"] = context.route_host
        with activate_worker_tenant(context):
            tenant = _resource(
                "maastenantconfig", TENANT_CR_NAME, context.tenant_namespace
            )
            tenant["spec"].setdefault("telemetry", {}).update(
                {
                    "enabled": True,
                    "metrics": {
                        "captureOrganization": True,
                        "captureModelUsage": True,
                        "captureUser": False,
                        "captureGroup": False,
                    },
                    "logs": {
                        "captureUser": True,
                        "captureOrganization": True,
                    },
                }
            )
            helper._apply_cr(
                {
                    "apiVersion": "maas.opendatahub.io/v1alpha1",
                    "kind": "MaasTenantConfig",
                    "metadata": {
                        "name": TENANT_CR_NAME,
                        "namespace": context.tenant_namespace,
                    },
                    "spec": tenant["spec"],
                }
            )
            helper._create_test_auth_policy(
                context.policy_name,
                model_refs=[context.model_ref],
                model_namespace=context.model_namespace,
                groups=["system:authenticated"],
            )
            for name, organization_id in subscriptions.items():
                helper._create_test_subscription(
                    name,
                    [context.model_ref],
                    model_namespace=context.model_namespace,
                    groups=["system:authenticated"],
                    token_limit=10000,
                    organization_id=organization_id,
                    token_metadata_org_id=LEGACY_ORG
                    if organization_id == ORG_A
                    else None,
                )
                helper._wait_for_subscription_inference_ready(
                    name,
                    context.model_ref,
                    model_namespace=context.model_namespace,
                )
            wait_for_gateway_authpolicy_ready(context.gateway_name)
            evidence["subscriptions"] = [
                _resource("maassubscription", name, context.tenant_namespace)
                for name in subscriptions
            ]
            evidence["gateway"] = _resource(
                "gateway", context.gateway_name, GATEWAY_NAMESPACE
            )
            evidence["model_ref"] = _resource(
                "maasmodelref", context.model_ref, context.model_namespace
            )
            evidence["simulator"] = _resource(
                "llminferenceservice", context.model_ref, context.model_namespace
            )
            policies = _oc_json("get", "telemetrypolicy", "-n", GATEWAY_NAMESPACE)[
                "items"
            ]
            evidence["telemetry_policies"] = [
                {
                    "name": item["metadata"]["name"],
                    "spec": item["spec"],
                    "status": item.get("status", {}),
                }
                for item in policies
                if item.get("spec", {}).get("targetRef", {}).get("name")
                == context.gateway_name
            ]
            deployments = _oc_json("get", "deployment", "-A")["items"]
            evidence["images"] = [
                {
                    "namespace": item["metadata"]["namespace"],
                    "deployment": item["metadata"]["name"],
                    "containers": [
                        {"name": c["name"], "image": c["image"]}
                        for c in item["spec"]["template"]["spec"]["containers"]
                    ],
                }
                for item in deployments
                if (
                    item["metadata"]["namespace"]
                    in {context.model_namespace, GATEWAY_NAMESPACE, source["namespace"]}
                    or "maas-controller" in item["metadata"]["name"]
                    or (
                        item["metadata"]["namespace"] == INFRA_NAMESPACE
                        and item["metadata"]["name"] == context.api_deployment_name
                    )
                )
            ]
            image_namespaces = {item["namespace"] for item in evidence["images"]}
            evidence["resolved_images"] = [
                {
                    "namespace": item["metadata"]["namespace"],
                    "pod": item["metadata"]["name"],
                    "containers": [
                        {
                            "name": c["name"],
                            "image": c["image"],
                            "image_id": c.get("imageID"),
                        }
                        for c in item.get("status", {}).get("containerStatuses", [])
                    ],
                }
                for item in _oc_json("get", "pods", "-A")["items"]
                if item["metadata"]["namespace"] in image_namespaces
            ]
            token = helper._get_cluster_token()
            for name in subscriptions:
                response = helper._create_api_key_raw(
                    token, name=name, subscription=name
                )
                assert response.status_code in (200, 201), (
                    f"Key creation failed: {response_summary(response)}"
                )
                data = response.json()
                key_ids.append(data["id"])
                keys[name] = data["key"]
            evidence["outcome"] = "ready"
            _write_evidence(evidence, directory)
            yield context, keys, evidence, directory
    except Exception as exc:
        if evidence["outcome"] in {"setup", "ready"}:
            evidence["outcome"] = "setup_failed"
            evidence["failure"] = str(exc)
        raise
    finally:
        # activate_worker_tenant restores the outer environment when setup/test fails.
        # Re-enter it so cleanup always revokes keys against their issuing API.
        try:
            if provisioning_started:
                with activate_worker_tenant(context):
                    for key_id in key_ids:
                        helper._revoke_api_key(token, key_id)
                    helper._delete_governance_and_wait(
                        subscriptions=[
                            (name, context.tenant_namespace) for name in subscriptions
                        ],
                        auth_policies=[(context.policy_name, context.tenant_namespace)],
                    )
                    # Finalize the model reference while its backend and tenant
                    # still exist; namespace-first deletion can strand it.
                    for kind in ("maasmodelref", "llminferenceservice"):
                        helper._delete_cr(
                            kind, context.model_ref, context.model_namespace
                        )
                        helper._wait_for_cr_absent(
                            kind, context.model_ref, context.model_namespace, timeout=90
                        )
                    evidence["model_resources_deleted"] = True
        finally:
            try:
                if provisioning_started:
                    teardown_worker_tenant(context)
            finally:
                evidence["finished_at"] = time.time()
                _write_evidence(evidence, directory)


def test_prometheus_omits_identity_dimensions(organization_case):
    """Prometheus keeps model metrics while identity attribution remains in Loki."""
    context, keys, evidence, directory = organization_case
    source = evidence["metrics_source"]
    expected_metric_labels = {
        "tenant_name": context.tenant_name,
        "tenant_namespace": context.tenant_namespace,
        "model": f"e2e/{context.model_ref}",
    }

    def inference(api_key, *, subscription, phase):
        response = helper._inference(
            api_key,
            path=f"/{context.model_namespace}/{context.model_ref}",
            model_name=f"e2e/{context.model_ref}",
            max_tokens=3,
        )
        request = {
            "at": time.time(),
            "subscription": subscription,
            "phase": phase,
            "status": response.status_code,
        }
        if response.status_code == 200:
            body = response.json()
            request["usage"] = body.get("usage") or {}
            request["request_id"] = response.headers.get("x-request-id")
        evidence["requests"].append(request)
        _write_evidence(evidence, directory)
        return response

    try:
        # Warm-up retries are recorded separately from the exact measured batch.
        for name, key in keys.items():
            helper._poll_status(
                key,
                200,
                timeout=90,
                inference_fn=lambda api_key, subscription=name, **kwargs: inference(
                    api_key,
                    subscription=subscription,
                    phase="warmup",
                ),
            )
        exported = evidence.get("exported_metrics")
        # HTTP readiness can precede propagation of TelemetryPolicy to Envoy.
        # Require warm-up traffic to reach the source and every enabled export
        # stage before recording any measured baseline.
        deadline = time.monotonic() + 90
        while True:
            evidence["before"] = _source_metrics(source)
            warmup_hits = _hits(evidence["before"], expected_metric_labels)
            warmup_exported = (
                _export_snapshot(exported["sources"]) if exported else None
            )
            export_hits = (
                {
                    stage: _hits(snapshot, expected_metric_labels)
                    for stage, snapshot in warmup_exported.items()
                }
                if warmup_exported
                else {}
            )
            if warmup_hits > 0 and all(
                value == warmup_hits for value in export_hits.values()
            ):
                break
            assert time.monotonic() < deadline, (
                "Warm-up requests did not reach the source and enabled export stages"
            )
            if warmup_hits == 0:
                for name in keys:
                    inference(keys[name], subscription=name, phase="warmup")
            _sleep_until(deadline, 2)

        capture_not_before = int(time.time())
        capture_subscription = next(
            iter(evidence["expected_organizations"].items())
        )[0]
        before_capture = _source_metrics(source)
        before_capture_exported = (
            _export_snapshot(exported["sources"]) if exported else None
        )
        capture_request_start = len(evidence["requests"])
        capture_response = _inference_for_evidence(
            evidence,
            context,
            keys[capture_subscription],
            capture_subscription,
            "capture",
            METRICS_TIMEOUT,
        )
        assert capture_response.status_code == 200, (
            f"Capture probe returned HTTP {capture_response.status_code}"
        )
        try:
            _require_usage_logs()
        except pytest.skip.Exception:
            loki_available = False
        else:
            loki_available = True
        evidence["loki_available"] = loki_available
        if loki_available:
            evidence["loki_capture"] = _wait_for_loki_user_identity(
                context,
                capture_subscription,
                evidence["expected_organizations"][capture_subscription],
                capture_not_before,
                probe=lambda timeout: _inference_for_evidence(
                    evidence,
                    context,
                    keys[capture_subscription],
                    capture_subscription,
                    "capture",
                    timeout,
                ),
            )
        capture_requests = evidence["requests"][capture_request_start:]
        assert capture_requests, "Capture readiness did not send a probe request"
        capture_tokens = sum(_usage_total(request) for request in capture_requests)
        capture_deadline = time.monotonic() + METRICS_TIMEOUT
        while True:
            after_capture = _source_metrics(source)
            after_capture_exported = (
                _export_snapshot(exported["sources"]) if exported else None
            )
            source_delta = _metric_delta(
                after_capture, before_capture, expected_metric_labels
            )
            export_deltas = {
                stage: _metric_delta(
                    after_capture_exported[stage],
                    before_capture_exported[stage],
                    expected_metric_labels,
                )
                for stage in ("collector", "scrape")
            } if exported else {}
            if source_delta == capture_tokens and all(
                delta == capture_tokens for delta in export_deltas.values()
            ):
                break
            assert source_delta <= capture_tokens, (
                f"Capture probe changed source authorized_hits by {source_delta}, "
                f"expected {capture_tokens}"
            )
            assert all(delta <= capture_tokens for delta in export_deltas.values()), (
                f"Capture probe changed exported authorized_hits by {export_deltas}, "
                f"expected {capture_tokens}"
            )
            assert time.monotonic() < capture_deadline, (
                "Capture probe did not settle at the source and enabled export stages"
            )
            _sleep_until(capture_deadline, 2)

        # This is deliberately a second baseline. The capture probe must already
        # be visible at every enabled metrics stage so it cannot satisfy the
        # measured-request token delta below.
        evidence["before_capture"] = before_capture
        evidence["before"] = after_capture
        evidence["capture_not_before"] = capture_not_before
        if exported:
            exported["before_capture"] = before_capture_exported
            exported["before"] = after_capture_exported

        loki_not_before = int(time.time())
        measured_requests = {}
        for name, key in keys.items():
            for _ in range(REQUESTS_PER_SUBSCRIPTION):
                response = inference(key, subscription=name, phase="measured")
                assert response.status_code == 200, (
                    f"Inference for {name} returned HTTP {response.status_code}"
                )
                measured_requests.setdefault(name, []).append(evidence["requests"][-1])
        assert sum(len(requests) for requests in measured_requests.values()) == (
            len(evidence["expected_organizations"]) * REQUESTS_PER_SUBSCRIPTION
        ), f"Measured response batch was incomplete: {measured_requests}"
        evidence["measured_requests"] = measured_requests
        evidence["loki_not_before"] = loki_not_before
        expected_tokens = _measured_token_total(measured_requests)
        deadline = time.monotonic() + METRICS_TIMEOUT
        while True:
            evidence["after"] = _source_metrics(source)
            source_delta = _metric_delta(
                evidence["after"], evidence["before"], expected_metric_labels
            )
            if exported:
                exported["after"] = _export_snapshot(exported["sources"])
                export_deltas = {
                    stage: _metric_delta(
                        exported["after"][stage],
                        exported["before"][stage],
                        expected_metric_labels,
                    )
                    for stage in ("collector", "scrape")
                }
            else:
                export_deltas = {}
            _write_evidence(evidence, directory)
            if source_delta == expected_tokens and all(
                delta == expected_tokens for delta in export_deltas.values()
            ):
                break
            assert source_delta <= expected_tokens, (
                f"Limitador authorized_hits delta was {source_delta}, "
                f"expected {expected_tokens}"
            )
            assert all(delta <= expected_tokens for delta in export_deltas.values()), (
                f"Exported authorized_hits deltas were {export_deltas}, "
                f"expected {expected_tokens}"
            )
            assert time.monotonic() < deadline, (
                "Authorized token counters did not settle at the source and "
                "enabled export stages"
            )
            _sleep_until(deadline, 2)

        _assert_metric_labels(evidence["after"], expected_metric_labels, "source")
        if exported:
            expected_tenant_id = exported["expected_tenant_id"]
            for stage, snapshot in exported["after"].items():
                _assert_metric_labels(
                    snapshot,
                    expected_metric_labels,
                    stage,
                    expected_tenant_id=expected_tenant_id,
                )
        evidence["verification"]["prometheus"] = "passed"
        evidence["outcome"] = "passed"
    except Exception as exc:
        evidence["verification"]["prometheus"] = "failed"
        evidence["outcome"] = "failed"
        evidence["failure"] = str(exc)
        raise
    finally:
        _write_evidence(evidence, directory)


def test_loki_preserves_identity_and_tokens(organization_case):
    """Loki retains request identity and exact response token usage."""
    context, keys, evidence, directory = organization_case
    if "measured_requests" not in evidence:
        evidence["verification"]["loki"] = "skipped"
        evidence["loki"] = {
            "status": "skipped",
            "reason": "Prometheus verification did not produce measured requests",
        }
        _write_evidence(evidence, directory)
        pytest.skip("Prometheus verification did not produce measured requests")

    capture_subscription = next(iter(evidence["expected_organizations"]))
    try:
        try:
            _require_usage_logs()
        except pytest.skip.Exception as exc:
            evidence["verification"]["loki"] = "skipped"
            evidence["loki"] = {"status": "skipped", "reason": str(exc)}
            _write_evidence(evidence, directory)
            raise
        evidence["loki"] = _wait_for_loki_identity_records(
            context,
            evidence["expected_organizations"],
            evidence["loki_not_before"],
            evidence["measured_requests"],
        )
        evidence["verification"]["loki"] = "passed"
    except pytest.skip.Exception:
        raise
    except Exception as exc:
        evidence["verification"]["loki"] = "failed"
        evidence["outcome"] = "failed"
        evidence["failure"] = str(exc)
        raise
    finally:
        _write_evidence(evidence, directory)


def _inference_for_evidence(
    evidence, context, api_key, subscription, phase, timeout
):
    response = helper._inference(
        api_key,
        path=f"/{context.model_namespace}/{context.model_ref}",
        model_name=f"e2e/{context.model_ref}",
        max_tokens=3,
        timeout=timeout,
    )
    request = {
        "at": time.time(),
        "subscription": subscription,
        "phase": phase,
        "status": response.status_code,
    }
    if response.status_code == 200:
        body = response.json()
        request["usage"] = body.get("usage") or {}
        request["request_id"] = response.headers.get("x-request-id")
    evidence["requests"].append(request)
    return response


def _wait_for_loki_user_identity(
    context,
    subscription,
    organization_id,
    not_before,
    *,
    probe,
):
    """Wait until the active usage-log configuration records user identity."""
    deadline = time.monotonic() + METRICS_TIMEOUT
    model_name = f"e2e/{context.model_ref}"
    while True:
        records = _usage_log_records(
            model=model_name,
            response_code=200,
            subscription=subscription,
            organization_id=organization_id,
            not_before=not_before,
            deadline=deadline,
        )
        for item in reversed(records):
            record = item.get("stream") or {}
            if record.get("user_id") not in (None, "", "-"):
                assert time.monotonic() < deadline, (
                    "Usage-log identity record arrived after the polling deadline"
                )
                return record
        remaining = deadline - time.monotonic()
        assert remaining > 0, (
            "Usage logs did not include user_id after enabling logs.captureUser"
        )
        response = probe(remaining)
        assert time.monotonic() < deadline, (
            "Capture probe completed after the polling deadline"
        )
        assert response.status_code == 200, (
            f"Capture probe returned HTTP {response.status_code}"
        )
        remaining = deadline - time.monotonic()
        assert remaining > 0, (
            "Usage logs did not include user_id after enabling logs.captureUser"
        )
        time.sleep(min(2, remaining))


def _wait_for_loki_identity_records(
    context, expected_organizations, not_before, measured_requests
):
    """Wait for measured records and verify identity and split token fields."""
    deadline = time.monotonic() + METRICS_TIMEOUT
    model_name = f"e2e/{context.model_ref}"
    invalid_ids = []
    valid_requests = []
    expected_request_count = len(expected_organizations) * REQUESTS_PER_SUBSCRIPTION
    actual_request_count = sum(
        len(measured_requests.get(subscription, []))
        for subscription in expected_organizations
    )
    if actual_request_count != expected_request_count:
        invalid_ids.append(
            f"expected {expected_request_count} measured requests, "
            f"found {actual_request_count}"
        )
    for subscription in expected_organizations:
        seen = set()
        requests = measured_requests.get(subscription, [])
        for index, request in enumerate(requests):
            request_id = request.get("request_id")
            if not request_id:
                invalid_ids.append(f"{subscription}[{index}] has no request ID")
                continue
            if request_id in seen:
                invalid_ids.append(
                    f"{subscription}[{index}] duplicates request ID {request_id}"
                )
                continue
            seen.add(request_id)
            valid_requests.append((subscription, request))
    assert not invalid_ids, (
        "Measured response request IDs are missing or duplicated; "
        f"Loki lookups skipped: {invalid_ids}"
    )

    while True:
        observed = {subscription: [] for subscription in expected_organizations}
        missing = []
        for subscription, request in valid_requests:
            if time.monotonic() >= deadline:
                missing.append("polling deadline expired")
                break
            request_id = request["request_id"]
            records = _usage_log_records(
                request_id=request_id,
                not_before=not_before,
                deadline=deadline,
            )
            if time.monotonic() >= deadline:
                missing.append(f"{request_id} (polling deadline expired)")
                break
            if not records:
                missing.append(request_id)
                continue
            observed[subscription].append(
                (records[-1].get("stream") or {}, request.get("usage") or {})
            )
        if not missing and time.monotonic() < deadline:
            for subscription, organization_id in expected_organizations.items():
                assert observed[subscription], (
                    f"no measured usage records for {subscription}"
                )
                for record, usage in observed[subscription]:
                    assert record.get("model") == model_name, (
                        f"wrong model attribution for {subscription}: {record}"
                    )
                    assert record.get("subscription") == subscription, (
                        f"wrong subscription attribution: {record}"
                    )
                    assert record.get("organization_id") == organization_id, (
                        f"wrong organization attribution: {record}"
                    )
                    assert record.get("user_id") not in (None, "", "-"), (
                        f"user identity was not preserved in Loki: {record}"
                    )
                    assert record.get("key_name") == subscription, (
                        f"API key name was not preserved in Loki: {record}"
                    )
                    _assert_usage_log_tokens(record, usage)
            return observed
        remaining = deadline - time.monotonic()
        assert remaining > 0, (
            f"Loki usage records were not exported for subscriptions: {missing}"
        )
        time.sleep(min(2, remaining))


def _assert_usage_log_tokens(record, usage):
    """Require usage-log token fields to match the successful response usage."""
    values = {}
    for field in (
        "tokens_total",
        "tokens_prompt",
        "tokens_completion",
        "tokens_cached",
    ):
        value = record.get(field)
        assert value not in (None, "", "-"), (
            f"{field} was not preserved in Loki: {record}"
        )
        assert value.isdigit(), f"{field} is not numeric: {record}"
        values[field] = int(value)

    expected = {
        "tokens_total": usage.get("total_tokens"),
        "tokens_prompt": usage.get("prompt_tokens"),
        "tokens_completion": usage.get("completion_tokens"),
    }
    for field, response_value in expected.items():
        assert isinstance(response_value, int) and response_value > 0, (
            f"successful response did not report consumed {field}: {usage}"
        )
        assert values[field] == response_value, (
            f"{field} does not match successful response usage: "
            f"log={values[field]}, response={response_value}, record={record}"
        )
    assert values["tokens_total"] == (
        values["tokens_prompt"] + values["tokens_completion"]
    ), f"usage-log total does not equal prompt plus completion: {record}"
