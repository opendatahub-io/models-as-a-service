"""Offline checks for the KServe readiness wait used by tenant fixtures."""

import importlib
import sys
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


def test_backend_wait_checks_the_deployment_after_routing(monkeypatch):
    model = _model(router={"gateways": [_gateway(namespace=helpers.GATEWAY_NAMESPACE)]})
    get = Mock(side_effect=[model])
    deployment = Mock()
    monkeypatch.setattr(helpers, "get_json_or_none", get)
    monkeypatch.setattr(helpers, "wait_for_deployment_available", deployment)

    assert helpers.wait_for_llmisvc_backend_ready("model", "models", "tenant") is model
    get.assert_called_once_with("llminferenceservices.v1alpha2.serving.kserve.io", "model", "models")
    deployment.assert_called_once_with("model-kserve", namespace="models", timeout=helpers.MODEL_BACKEND_READY_TIMEOUT)
