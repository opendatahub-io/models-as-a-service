"""Offline checks for the KServe readiness wait used by tenant fixtures."""

import importlib
import json
import sys
from types import SimpleNamespace
from unittest.mock import Mock, call

import pytest

import multitenancy_helpers as helpers

pytestmark = [pytest.mark.smoke, pytest.mark.xdist_group("readonly")]


@pytest.fixture(scope="module", autouse=True)
def _verify_gateway_dns():
    """All reads are mocked, so these checks need no gateway."""


def _gateway(name="tenant", namespace="ingress", routes=True):
    return {"name": name, "namespace": namespace, "httpRoutes": [{"name": "custom-route"}] if routes else []}


def _model(**status):
    return {
        "metadata": {"generation": 2},
        "status": {
            "observedGeneration": 2,
            "conditions": [{"type": "Ready", "status": "True"}],
            "router": {"gateways": [_gateway()]},
            **status,
        },
    }


@pytest.mark.parametrize(
    "pending",
    [
        pytest.param(None, id="not-created"),
        pytest.param(_model(observedGeneration=None), id="unobserved"),
        pytest.param(_model(observedGeneration=1), id="stale"),
        pytest.param(_model(conditions=[]), id="no-ready-condition"),
        pytest.param(_model(conditions=[{"type": "Ready", "status": "False"}]), id="not-ready"),
        pytest.param(_model(router=None), id="no-router"),
        pytest.param(_model(router={"gateways": [_gateway(namespace="other")]}), id="other-namespace"),
        pytest.param(_model(router={"gateways": [_gateway(routes=False), _gateway("other")]}), id="other-route"),
    ],
)
def test_wait_for_routed_model(monkeypatch, pending):
    ready = _model(router={"gateways": [_gateway("other"), _gateway()]})
    get = Mock(side_effect=[pending, ready])
    monkeypatch.setattr(helpers, "get_json_or_none", get)
    monkeypatch.setattr(helpers.time, "sleep", lambda _: None)

    assert helpers.wait_for_llmisvc_route_ready("model", "models", "tenant", "ingress") is ready
    assert get.call_args_list == [call("llminferenceservices.v1alpha2.serving.kserve.io", "model", "models")] * 2


def test_model_fixture_uses_configured_gateway_namespace(monkeypatch):
    # The default namespace is bound when test_helper is imported.
    monkeypatch.setenv("GATEWAY_NAMESPACE", "custom-ingress")
    monkeypatch.delitem(sys.modules, "test_helper")
    helper = importlib.import_module("test_helper")
    applied = []
    monkeypatch.setattr(helper, "_apply_cr", applied.append)
    helper._create_llmis("model", "models", "tenant")
    [fixture] = applied
    assert fixture["apiVersion"] == "serving.kserve.io/v1alpha2"
    [gateway] = fixture["spec"]["router"]["gateway"]["refs"]
    assert gateway == {"name": "tenant", "namespace": "custom-ingress"}


@pytest.fixture
def clock(monkeypatch):
    now = 0

    def advance(seconds):
        nonlocal now
        now += seconds

    clock = SimpleNamespace(time=lambda: now, sleep=advance)
    monkeypatch.setattr(helpers, "time", clock)
    return clock


def test_backend_wait_requires_deployment_availability(monkeypatch, clock):
    model = _model()
    deployment = {"status": {"availableReplicas": 0}}
    objects = {
        (helpers.LLMISVC_V1ALPHA2, "model", "models"): model,
        ("deployment", "model-kserve", "models"): deployment,
    }
    monkeypatch.setattr(helpers, "get_json_or_none", lambda *key: objects.get(key))
    with pytest.raises(AssertionError, match="deployment/model-kserve in models"):
        helpers.wait_for_llmisvc_backend_ready("model", "models", "tenant", "ingress")
    assert clock.time() >= helpers.MODEL_BACKEND_READY_TIMEOUT

    deployment["status"] = {"availableReplicas": 1, "conditions": [{"type": "Available", "status": "True"}]}
    assert helpers.wait_for_llmisvc_backend_ready("model", "models", "tenant", "ingress") is model


def test_backend_timeout_reports_kserve_rejection_without_reading_routes(monkeypatch, clock):
    ready = {
        "type": "Ready",
        "status": "False",
        "reason": "RouterNotReady",
        "message": "HTTPRoute custom-route is not allowed by the listener",
    }
    routes = {"type": "HTTPRoutesReady", "status": "False", "reason": "NotAllowedByListeners"}
    model = _model(conditions=[routes, ready])

    def get(kind, name, namespace):
        if kind.startswith("httproute"):
            pytest.fail("Model readiness diagnostics must not fetch HTTPRoutes")
        if kind == helpers.LLMISVC_V1ALPHA2:
            return model

    monkeypatch.setattr(helpers, "get_json_or_none", get)
    with pytest.raises(AssertionError) as failure:
        helpers.wait_for_llmisvc_backend_ready("model", "models", "tenant", "ingress")

    timeout, snapshot = str(failure.value).split("\nBackend readiness snapshot: ")
    assert ready["reason"] in timeout
    assert ready["message"] in timeout
    status = json.loads(snapshot)["llminferenceservice"]
    assert status["conditions"] == model["status"]["conditions"]
    assert status["router"] == model["status"]["router"]


@pytest.mark.parametrize(
    "model, detail",
    [(None, "LLMInferenceService not found"), (_model(conditions=[]), "Ready condition missing")],
)
def test_route_timeout_before_kserve_reports_readiness(monkeypatch, clock, model, detail):
    monkeypatch.setattr(helpers, "get_json_or_none", lambda *key: model)
    with pytest.raises(AssertionError, match=detail):
        helpers.wait_for_llmisvc_route_ready("model", "models", "tenant", "ingress")
