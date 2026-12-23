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


def _gateway(name="tenant", namespace="ingress", routes=None):
    if routes is None:
        routes = [{"name": "custom-route"}]
    return {"name": name, "namespace": namespace, "httpRoutes": routes}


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
        pytest.param(_model(router={"gateways": [_gateway(routes=[]), _gateway("other")]}), id="other-route"),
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


def test_backend_wait_requires_deployment_availability(monkeypatch):
    model = _model()
    deployment = {"status": {"availableReplicas": 0}}
    objects = {
        (helpers.LLMISVC_V1ALPHA2, "model", "models"): model,
        ("deployment", "model-kserve", "models"): deployment,
    }
    monkeypatch.setattr(helpers, "get_json_or_none", lambda *key: objects.get(key))
    now = 0

    def advance(seconds):
        nonlocal now
        now += seconds

    monkeypatch.setattr(helpers, "time", SimpleNamespace(time=lambda: now, sleep=advance))
    with pytest.raises(AssertionError, match="deployment/model-kserve in models"):
        helpers.wait_for_llmisvc_backend_ready("model", "models", "tenant", "ingress")
    assert now >= helpers.MODEL_BACKEND_READY_TIMEOUT

    deployment["status"] = {"availableReplicas": 1, "conditions": [{"type": "Available", "status": "True"}]}
    assert helpers.wait_for_llmisvc_backend_ready("model", "models", "tenant", "ingress") is model


def _readiness_snapshot():
    return json.loads(helpers._llmisvc_readiness_diagnostics("model", "models", "tenant", "ingress", "model-kserve"))


def test_readiness_snapshot_uses_routes_from_the_requested_gateway(monkeypatch):
    gateways = [
        _gateway(namespace="other", routes=[{"name": "wrong-namespace"}]),
        _gateway("other", routes=[{"name": "wrong-gateway"}]),
        _gateway(routes=[{"name": "custom-route"}, {"name": "shared", "namespace": "routes"}, {"name": "gone"}]),
    ]
    parents = [{"conditions": [{"type": "Accepted", "status": "False"}]}]

    def get(kind, name, namespace):
        if kind == helpers.LLMISVC_V1ALPHA2:
            return _model(router={"gateways": gateways})
        if (kind, name, namespace) == ("httproute", "custom-route", "models"):
            return {"status": {"parents": parents}}
        if (kind, name, namespace) == ("httproute", "shared", "routes"):
            raise RuntimeError("access denied")

    monkeypatch.setattr(helpers, "get_json_or_none", get)
    routes = _readiness_snapshot()["httpRoutes"]
    assert set(routes) == {"models/custom-route", "routes/shared", "models/gone"}
    assert routes["models/custom-route"]["parents"] == parents
    assert "access denied" in routes["routes/shared"]["diagnosticError"]
    assert "not found" in routes["models/gone"]["diagnosticError"]


def test_readiness_snapshot_before_kserve_reports_routes(monkeypatch):
    monkeypatch.setattr(helpers, "get_json_or_none", lambda *key: None)
    assert _readiness_snapshot()["httpRoutes"] == {}
