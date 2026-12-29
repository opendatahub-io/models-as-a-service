"""E2E coverage for AITenant create/delete bootstrap behavior."""

import json
import os
import shutil
import subprocess
import time
import uuid

import pytest

from multitenancy_helpers import (
    FINALIZER_TENANT_CLEANUP,
    apply_gateway_fixture as apply_https_gateway_fixture,
    remove_gateway_access_label,
    wait_for_finalizer,
    wait_for_gateway_programmed,
)
from test_helper import MAAS_API_DEPLOYMENT_NAMESPACE, _ns

AITENANT_CRD = "aitenants.maas.opendatahub.io"
AITENANT_KIND = "aitenant"
TENANT_CONFIG_CRD = "maastenantconfigs.maas.opendatahub.io"
TENANT_CONFIG_KIND = "maastenantconfig"
LEGACY_TENANT_CRD = "tenants.maas.opendatahub.io"
LEGACY_TENANT_KIND = "tenant"
CONFIG_CRD = "configs.maas.opendatahub.io"
CONFIG_NAME = "default"
DEFAULT_AITENANT_BOOTSTRAPPED_ANNOTATION = "maas.opendatahub.io/default-aitenant-bootstrapped"
ANNOTATION_AITENANT_NAME = "maas.opendatahub.io/aitenant-name"
ANNOTATION_AITENANT_NAMESPACE = "maas.opendatahub.io/aitenant-namespace"
pytestmark = pytest.mark.xdist_group("mt_lc_aitenant")

ANNOTATION_CREATED_BY_AITENANT = "maas.opendatahub.io/created-by-aitenant"
TENANT_NAME = "default-tenant"
DEFAULT_AITENANT_NAME = "models-as-a-service"
AITENANT_NAMESPACE = os.environ.get("AITENANT_NAMESPACE", "ai-tenants")
GATEWAY_NAMESPACE = os.environ.get("GATEWAY_NAMESPACE", "openshift-ingress")
GATEWAY_NAME = os.environ.get("GATEWAY_NAME", "maas-default-gateway")
INFRA_NAMESPACE = MAAS_API_DEPLOYMENT_NAMESPACE
AITENANT_GATEWAY_CLASS_NAME = os.environ.get("AITENANT_GATEWAY_CLASS_NAME", "openshift-default")
OC_TIMEOUT = int(os.environ.get("E2E_OC_TIMEOUT", "60"))
CLEANUP_SERVICEACCOUNT_NAME = "maas-api-cleanup"


def _oc_bin():
    path = shutil.which("oc")
    if not path:
        raise RuntimeError("`oc` binary not found in PATH")
    return path


def _oc_run(args, *, input_text=None, timeout=None):
    return subprocess.run(
        [_oc_bin(), *args],
        input=input_text,
        capture_output=True,
        text=True,
        timeout=OC_TIMEOUT if timeout is None else timeout,
        check=False,
    )


def _oc_output_not_found(result):
    combined = (result.stderr or "") + (result.stdout or "")
    return "(NotFound)" in combined or "not found" in combined.lower()


def _apply(obj):
    result = _oc_run(["apply", "-f", "-"], input_text=json.dumps(obj))
    if result.returncode != 0:
        raise RuntimeError(f"`oc apply` failed: {result.stderr.strip() or result.stdout.strip()}")


def _delete(kind, name, namespace=None, *, timeout="60s"):
    args = ["delete", kind, name, "--ignore-not-found", f"--timeout={timeout}"]
    if namespace:
        args.extend(["-n", namespace])
    process_timeout = OC_TIMEOUT + 30
    if timeout.endswith("s") and timeout[:-1].isdigit():
        process_timeout = max(process_timeout, int(timeout[:-1]) + 30)
    result = _oc_run(args, timeout=process_timeout)
    if result.returncode != 0:
        raise RuntimeError(f"`oc {' '.join(args)}` failed: {result.stderr.strip() or result.stdout.strip()}")


def _delete_best_effort(kind, name, namespace=None, *, timeout="60s"):
    try:
        _delete(kind, name, namespace, timeout=timeout)
    except Exception as exc:  # noqa: BLE001 - cleanup must not mask the test failure
        print(f"[cleanup] failed to delete {kind}/{name}: {exc}")


def _delete_async(kind, name, namespace=None):
    args = ["delete", kind, name, "--wait=false", "--ignore-not-found"]
    if namespace:
        args.extend(["-n", namespace])
    result = _oc_run(args)
    if result.returncode != 0:
        raise RuntimeError(
            f"`oc {' '.join(args)}` failed: {result.stderr.strip() or result.stdout.strip()}"
        )


def _wait_for_cleanup_serviceaccount(*, timeout=180, interval=5):
    _wait_for_json(
        "serviceaccount",
        CLEANUP_SERVICEACCOUNT_NAME,
        INFRA_NAMESPACE,
        timeout=timeout,
        interval=interval,
    )


def _aitenant_deletion_blocked(obj):
    for cond in (obj.get("status") or {}).get("conditions") or []:
        if cond.get("type") == "Ready" and cond.get("reason") == "DeletionBlocked":
            return cond.get("message") or "DeletionBlocked"
    return None


def _wait_for_aitenant_removed_after_revocation_operand_loss(case, *, timeout=360, interval=5):
    """Fail if AITenant stays DeletionBlocked too long after the cleanup SA is removed."""
    deadline = time.time() + timeout
    blocked_since = None
    while time.time() < deadline:
        obj = _get_json_or_none(AITENANT_KIND, case["aitenant_name"], AITENANT_NAMESPACE)
        if obj is None:
            return
        blocked_message = _aitenant_deletion_blocked(obj)
        if blocked_message:
            if blocked_since is None:
                blocked_since = time.time()
            elif time.time() - blocked_since > 120:
                raise AssertionError(
                    "AITenant remained DeletionBlocked >120s after removing "
                    f"{CLEANUP_SERVICEACCOUNT_NAME}: {blocked_message}"
                )
        else:
            blocked_since = None
        time.sleep(interval)
    raise AssertionError(
        f"AITenant {case['aitenant_name']} still exists after {timeout}s "
        f"(last object: {_get_json_or_none(AITENANT_KIND, case['aitenant_name'], AITENANT_NAMESPACE)})"
    )


def _get_json_or_none(kind, name, namespace=None):
    args = ["get", kind, name, "-o", "json"]
    if namespace:
        args.extend(["-n", namespace])
    result = _oc_run(args)
    if result.returncode == 0:
        return json.loads(result.stdout)
    if _oc_output_not_found(result):
        return None
    raise RuntimeError(f"`oc {' '.join(args)}` failed: {result.stderr.strip() or result.stdout.strip()}")


def _wait_for_json(kind, name, namespace=None, *, predicate=None, timeout=180, interval=5):
    deadline = time.time() + timeout
    last_obj = None
    while time.time() < deadline:
        obj = _get_json_or_none(kind, name, namespace)
        if obj is not None:
            last_obj = obj
            if predicate is None or predicate(obj):
                return obj
        time.sleep(interval)
    raise AssertionError(f"{kind}/{name} in {namespace or '<cluster>'} did not satisfy condition. Last object: {last_obj}")


def _wait_for_not_found(kind, name, namespace=None, *, timeout=120, interval=5):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if _get_json_or_none(kind, name, namespace) is None:
            return
        time.sleep(interval)
    raise AssertionError(f"{kind}/{name} in {namespace or '<cluster>'} still exists")


def _aitenant_ready(obj):
    status = obj.get("status") or {}
    if status.get("phase") != "Active":
        return False
    return any(
        cond.get("type") == "Ready" and cond.get("status") == "True"
        for cond in status.get("conditions") or []
    )


def _maas_tenant_config_ready(obj):
    return any(
        cond.get("type") == "Ready" and cond.get("status") == "True"
        for cond in (obj.get("status") or {}).get("conditions") or []
    )


def _crd_exists(crd):
    result = _oc_run(["get", "crd", crd])
    if result.returncode == 0:
        return True
    if _oc_output_not_found(result):
        return False
    pytest.fail(f"`oc get crd {crd}` failed: {result.stderr.strip() or result.stdout.strip()}")


@pytest.fixture(scope="module", autouse=True)
def require_aitenant_crd():
    if not _crd_exists(AITENANT_CRD):
        pytest.skip(f"Missing CRD {AITENANT_CRD}; AITenant lifecycle test is not applicable")


@pytest.fixture(scope="module", autouse=True)
def require_tenant_config_crd():
    if not _crd_exists(TENANT_CONFIG_CRD):
        pytest.skip(f"Missing CRD {TENANT_CONFIG_CRD}; AITenant lifecycle test is not applicable")


@pytest.fixture(scope="module", autouse=True)
def require_aitenant_namespace():
    _wait_for_json("namespace", AITENANT_NAMESPACE, timeout=180, interval=5)


def _new_aitenant_case():
    suffix = uuid.uuid4().hex[:8]
    aitenant_name = f"e2e-ait-{suffix}"
    return {
        "tenant_ns": f"ai-tenant-e2e-ait-{suffix}",
        "aitenant_name": aitenant_name,
        "gateway_name": aitenant_name,
        "tenant_admin_role": f"aitenant-{aitenant_name}-tenant-admin",
        "object_admin_role": f"aitenant-{aitenant_name}-object-admin",
        "user_secret": f"{aitenant_name}-user-secret",
        "user_rolebinding": f"{aitenant_name}-user-binding",
    }


def _apply_gateway_fixture(case):
    apply_https_gateway_fixture(
        case["gateway_name"],
        fixture_label=case["aitenant_name"],
    )
    wait_for_gateway_programmed(case["gateway_name"])


def _apply_aitenant(case):
    _apply(
        {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "AITenant",
            "metadata": {
                "name": case["aitenant_name"],
                "namespace": AITENANT_NAMESPACE,
            },
            "spec": {},
        }
    )


def _assert_aitenant_bootstrap_resources(case):
    aitenant = _wait_for_json(
        AITENANT_KIND,
        case["aitenant_name"],
        AITENANT_NAMESPACE,
        predicate=_aitenant_ready,
    )
    assert aitenant["status"]["tenantNamespace"] == case["tenant_ns"]
    assert aitenant["status"]["gatewayRef"] == {
        "namespace": GATEWAY_NAMESPACE,
        "name": case["gateway_name"],
    }

    gateway = _wait_for_json("gateway", case["gateway_name"], GATEWAY_NAMESPACE)
    assert gateway["metadata"]["labels"]["e2e.maas.opendatahub.io/fixture"] == case["aitenant_name"]
    assert gateway["metadata"]["labels"].get("ai-gateway.opendatahub.io/tenant") is None
    assert gateway["metadata"]["labels"].get("maas.opendatahub.io/managed-by-aitenant") is None
    assert (gateway["metadata"].get("annotations") or {}).get("maas.opendatahub.io/aitenant-name") is None
    assert (gateway["metadata"].get("annotations") or {}).get("maas.opendatahub.io/aitenant-namespace") is None
    assert gateway["spec"]["gatewayClassName"] == AITENANT_GATEWAY_CLASS_NAME

    namespace = _wait_for_json("namespace", case["tenant_ns"])
    assert namespace["metadata"]["labels"]["maas.opendatahub.io/managed-by-aitenant"] == "true"
    assert namespace["metadata"]["labels"]["ai-gateway.opendatahub.io/tenant"] == case["aitenant_name"]

    tenant_config = _wait_for_json(
        TENANT_CONFIG_KIND,
        TENANT_NAME,
        case["tenant_ns"],
        predicate=_maas_tenant_config_ready,
        timeout=300,
    )
    labels = tenant_config["metadata"].get("labels") or {}
    annotations = tenant_config["metadata"].get("annotations") or {}
    assert labels["maas.opendatahub.io/managed-by-aitenant"] == "true"
    assert labels["ai-gateway.opendatahub.io/tenant"] == case["aitenant_name"]
    assert labels["maas.opendatahub.io/tenant-name"] == case["aitenant_name"]
    assert labels["maas.opendatahub.io/tenant-namespace"] == case["tenant_ns"]
    assert annotations[ANNOTATION_AITENANT_NAME] == case["aitenant_name"]
    assert annotations[ANNOTATION_AITENANT_NAMESPACE] == AITENANT_NAMESPACE

    assert _get_json_or_none("role", case["tenant_admin_role"], case["tenant_ns"]) is not None
    assert _get_json_or_none("rolebinding", case["tenant_admin_role"], case["tenant_ns"]) is None
    assert _get_json_or_none("role", case["object_admin_role"], AITENANT_NAMESPACE) is not None
    assert _get_json_or_none("rolebinding", case["object_admin_role"], AITENANT_NAMESPACE) is None


def _delete_aitenant(case):
    _delete(AITENANT_KIND, case["aitenant_name"], AITENANT_NAMESPACE, timeout="180s")
    _wait_for_not_found(AITENANT_KIND, case["aitenant_name"], AITENANT_NAMESPACE, timeout=180)


def _cleanup_aitenant_fixture(aitenant_name, gateway_name):
    """Delete test CRs while intentionally retaining the tenant namespace."""
    _delete_best_effort(AITENANT_KIND, aitenant_name, AITENANT_NAMESPACE, timeout="180s")
    _delete_best_effort("gateway", gateway_name, GATEWAY_NAMESPACE)
    _delete_best_effort("configmap", f"{gateway_name}-gw-options", GATEWAY_NAMESPACE)
    try:
        remove_gateway_access_label(INFRA_NAMESPACE, gateway_name)
    except Exception as exc:  # noqa: BLE001 - cleanup must not mask the test failure
        print(f"[cleanup] failed to remove gateway access label for {gateway_name}: {exc}")


def _namespace_released_from_aitenant(obj):
    metadata = obj.get("metadata") or {}
    labels = metadata.get("labels") or {}
    annotations = metadata.get("annotations") or {}
    return all(
        key not in labels
        for key in (
            "app.kubernetes.io/managed-by",
            "app.kubernetes.io/part-of",
            "maas.opendatahub.io/managed-by-aitenant",
            "ai-gateway.opendatahub.io/tenant",
            "maas.opendatahub.io/tenant-name",
            "maas.opendatahub.io/tenant-namespace",
            "opendatahub.io/generated-namespace",
        )
    ) and all(
        key not in annotations
        for key in (
            ANNOTATION_AITENANT_NAME,
            ANNOTATION_AITENANT_NAMESPACE,
            ANNOTATION_CREATED_BY_AITENANT,
        )
    )


class TestAITenantLifecycle:
    # TODO: Add e2e coverage that Policies, Subscriptions, Models, and inference requests
    # work end-to-end in a newly created AITenant tenant namespace.
    @pytest.mark.smoke
    def test_default_aitenant_bootstraps_maas_tenant_config_without_gateway_mutation(self):
        aitenant = _wait_for_json(
            AITENANT_KIND,
            DEFAULT_AITENANT_NAME,
            AITENANT_NAMESPACE,
            predicate=_aitenant_ready,
            timeout=240,
        )
        assert aitenant["status"]["tenantNamespace"] == _ns()
        assert aitenant["status"]["gatewayRef"] == {
            "namespace": GATEWAY_NAMESPACE,
            "name": GATEWAY_NAME,
        }
        _wait_for_json(
            CONFIG_CRD,
            CONFIG_NAME,
            predicate=lambda obj: (
                (obj.get("metadata", {}).get("annotations") or {}).get(DEFAULT_AITENANT_BOOTSTRAPPED_ANNOTATION)
                == "true"
            ),
            timeout=180,
        )

        gateway = _wait_for_json("gateway", GATEWAY_NAME, GATEWAY_NAMESPACE, timeout=180)
        gateway_labels = gateway["metadata"].get("labels") or {}
        gateway_annotations = gateway["metadata"].get("annotations") or {}
        assert gateway_labels.get("ai-gateway.opendatahub.io/tenant") is None
        assert gateway_labels.get("maas.opendatahub.io/managed-by-aitenant") is None
        assert gateway_annotations.get("maas.opendatahub.io/aitenant-name") is None
        assert gateway_annotations.get("maas.opendatahub.io/aitenant-namespace") is None

        namespace = _wait_for_json("namespace", _ns(), timeout=180)
        namespace_labels = namespace["metadata"].get("labels") or {}
        assert namespace_labels["maas.opendatahub.io/managed-by-aitenant"] == "true"
        assert namespace_labels["ai-gateway.opendatahub.io/tenant"] == DEFAULT_AITENANT_NAME
        assert namespace_labels["maas.opendatahub.io/tenant-name"] == DEFAULT_AITENANT_NAME
        assert namespace_labels["maas.opendatahub.io/tenant-namespace"] == _ns()

        tenant_config = _wait_for_json(
            TENANT_CONFIG_KIND,
            TENANT_NAME,
            _ns(),
            predicate=_maas_tenant_config_ready,
            timeout=180,
        )
        assert tenant_config["metadata"]["labels"]["maas.opendatahub.io/managed-by-aitenant"] == "true"
        assert tenant_config["metadata"]["labels"]["ai-gateway.opendatahub.io/tenant"] == DEFAULT_AITENANT_NAME
        assert tenant_config["metadata"]["labels"]["maas.opendatahub.io/tenant-name"] == DEFAULT_AITENANT_NAME
        tenant_config_annotations = tenant_config["metadata"].get("annotations") or {}
        assert tenant_config_annotations[ANNOTATION_AITENANT_NAME] == DEFAULT_AITENANT_NAME
        assert tenant_config_annotations[ANNOTATION_AITENANT_NAMESPACE] == AITENANT_NAMESPACE

        assert _wait_for_json("deployment", "maas-api", INFRA_NAMESPACE, timeout=180) is not None
        assert _wait_for_json("service", "maas-api", INFRA_NAMESPACE, timeout=180) is not None
        assert _wait_for_json("httproute", "maas-api-route", INFRA_NAMESPACE, timeout=180) is not None
        assert _get_json_or_none("deployment", "maas-api-models-as-a-service", INFRA_NAMESPACE) is None
        assert _get_json_or_none("service", "maas-api-models-as-a-service", INFRA_NAMESPACE) is None
        assert _get_json_or_none("httproute", "maas-api-route-models-as-a-service", INFRA_NAMESPACE) is None

        if os.environ.get("EXTERNAL_OIDC") == "true" and os.environ.get("OIDC_ISSUER_URL"):
            expected_issuer = os.environ["OIDC_ISSUER_URL"]
            expected_client_id = os.environ.get("OIDC_CLIENT_ID")

            def aitenant_oidc_converged(obj):
                oidc = obj.get("spec", {}).get("oidc") or {}
                return oidc.get("issuerUrl") == expected_issuer and (
                    not expected_client_id or oidc.get("clientId") == expected_client_id
                )

            _wait_for_json(
                AITENANT_KIND,
                DEFAULT_AITENANT_NAME,
                AITENANT_NAMESPACE,
                predicate=aitenant_oidc_converged,
                timeout=180,
            )

    @pytest.mark.smoke
    def test_aitenant_rejected_outside_ai_tenants_namespace(self):
        suffix = uuid.uuid4().hex[:8]
        wrong_ns = f"e2e-ait-wrong-{suffix}"
        tenant_ns = f"e2e-ait-wrong-tenant-{suffix}"
        aitenant_name = f"e2e-ait-wrong-{suffix}"

        try:
            result = _oc_run(["create", "namespace", wrong_ns])
            assert result.returncode == 0, f"Failed to create namespace: {result.stderr.strip() or result.stdout.strip()}"

            result = _oc_run(
                ["apply", "-f", "-"],
                input_text=json.dumps(
                    {
                        "apiVersion": "maas.opendatahub.io/v1alpha1",
                        "kind": "AITenant",
                        "metadata": {
                            "name": aitenant_name,
                            "namespace": wrong_ns,
                        },
                        "spec": {
                            "tenantNamespace": {
                                "name": tenant_ns,
                            },
                        },
                    }
                ),
            )

            assert result.returncode != 0, "Expected webhook to reject AITenant outside the configured infra namespace"
            combined = f"{result.stderr or ''}\n{result.stdout or ''}"
            assert "admission webhook" in combined.lower(), \
                f"Expected webhook rejection, got: {combined}"
            assert "configured AITenant infrastructure namespace" in combined, \
                f"Expected namespace placement error, got: {combined}"
            assert AITENANT_NAMESPACE in combined, \
                f"Expected configured infra namespace in error, got: {combined}"

            assert _get_json_or_none(AITENANT_KIND, aitenant_name, wrong_ns) is None

        finally:
            _delete_best_effort(AITENANT_KIND, aitenant_name, wrong_ns)
            _delete_best_effort("namespace", wrong_ns, timeout="90s")

    def test_aitenant_create_bootstrap_resources(self):
        case = _new_aitenant_case()

        try:
            _apply_gateway_fixture(case)
            _apply_aitenant(case)
            _assert_aitenant_bootstrap_resources(case)
        finally:
            _cleanup_aitenant_fixture(case["aitenant_name"], case["gateway_name"])

    def test_aitenant_migrates_and_removes_legacy_tenant(self):
        if not _crd_exists(LEGACY_TENANT_CRD):
            pytest.skip(f"Missing CRD {LEGACY_TENANT_CRD}; legacy Tenant migration test is not applicable")

        suffix = uuid.uuid4().hex[:8]
        aitenant_name = f"e2e-migrate-{suffix}"
        tenant_ns = f"ai-tenant-{aitenant_name}"
        gateway_name = f"{aitenant_name}-gw"
        max_expiration_days = 37

        try:
            _apply({"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": tenant_ns}})
            _apply_gateway_fixture({"gateway_name": gateway_name, "aitenant_name": aitenant_name})
            _apply(
                {
                    "apiVersion": "maas.opendatahub.io/v1alpha1",
                    "kind": "Tenant",
                    "metadata": {
                        "name": TENANT_NAME,
                        "namespace": tenant_ns,
                    },
                    "spec": {
                        "gatewayRef": {
                            "namespace": GATEWAY_NAMESPACE,
                            "name": gateway_name,
                        },
                        "apiKeys": {
                            "maxExpirationDays": max_expiration_days,
                        },
                        "externalOIDC": {
                            "issuerUrl": "https://issuer.example.com/realms/e2e",
                            "clientId": "e2e-client",
                            "ttl": 600,
                        },
                        "telemetry": {
                            "enabled": False,
                            "metrics": {
                                "captureOrganization": False,
                                "captureUser": True,
                                "captureGroup": True,
                                "captureModelUsage": False,
                            },
                        },
                    },
                }
            )
            _apply_aitenant(
                {
                    "aitenant_name": aitenant_name,
                    "tenant_ns": tenant_ns,
                    "gateway_name": gateway_name,
                }
            )

            aitenant = _wait_for_json(
                AITENANT_KIND,
                aitenant_name,
                AITENANT_NAMESPACE,
                predicate=_aitenant_ready,
                timeout=240,
            )
            assert aitenant["spec"]["gateway"]["name"] == gateway_name
            assert aitenant["spec"]["oidc"]["issuerUrl"] == "https://issuer.example.com/realms/e2e"
            assert aitenant["spec"]["oidc"]["clientId"] == "e2e-client"
            # The tenant existed before, so its OIDC users keep their login name.
            assert aitenant["metadata"]["annotations"]["maas.opendatahub.io/use-oidc-sub"] == "false"
            assert aitenant["status"]["gatewayRef"] == {
                "namespace": GATEWAY_NAMESPACE,
                "name": gateway_name,
            }

            def migrated_config(obj):
                labels = obj.get("metadata", {}).get("labels") or {}
                annotations = obj.get("metadata", {}).get("annotations") or {}
                spec = obj.get("spec") or {}
                telemetry = spec.get("telemetry") or {}
                metrics = telemetry.get("metrics") or {}
                return (
                    _maas_tenant_config_ready(obj)
                    and labels.get("maas.opendatahub.io/managed-by-aitenant") == "true"
                    and labels.get("ai-gateway.opendatahub.io/tenant") == aitenant_name
                    and labels.get("maas.opendatahub.io/tenant-name") == aitenant_name
                    and labels.get("maas.opendatahub.io/tenant-namespace") == tenant_ns
                    and annotations.get(ANNOTATION_AITENANT_NAME) == aitenant_name
                    and annotations.get(ANNOTATION_AITENANT_NAMESPACE) == AITENANT_NAMESPACE
                    and (spec.get("apiKeys") or {}).get("maxExpirationDays") == max_expiration_days
                    and telemetry.get("enabled") is False
                    and metrics.get("captureOrganization") is False
                    and metrics.get("captureUser") is True
                    and metrics.get("captureGroup") is True
                    and metrics.get("captureModelUsage") is False
                )

            tenant_config = _wait_for_json(
                TENANT_CONFIG_KIND,
                TENANT_NAME,
                tenant_ns,
                predicate=migrated_config,
                timeout=180,
            )
            assert "gatewayRef" not in (tenant_config.get("spec") or {})
            assert "externalOIDC" not in (tenant_config.get("spec") or {})

            _wait_for_not_found(
                LEGACY_TENANT_KIND,
                TENANT_NAME,
                tenant_ns,
                timeout=180,
            )
        finally:
            _cleanup_aitenant_fixture(aitenant_name, gateway_name)

    def test_aitenant_delete_cleans_maas_resources_and_preserves_user_objects(self):
        case = _new_aitenant_case()

        try:
            _apply_gateway_fixture(case)
            _apply_aitenant(case)
            _assert_aitenant_bootstrap_resources(case)

            _apply(
                {
                    "apiVersion": "v1",
                    "kind": "Secret",
                    "metadata": {"name": case["user_secret"], "namespace": case["tenant_ns"]},
                    "type": "Opaque",
                    "stringData": {"purpose": "unrelated-user-content"},
                }
            )
            _apply(
                {
                    "apiVersion": "rbac.authorization.k8s.io/v1",
                    "kind": "RoleBinding",
                    "metadata": {"name": case["user_rolebinding"], "namespace": case["tenant_ns"]},
                    "roleRef": {
                        "apiGroup": "rbac.authorization.k8s.io",
                        "kind": "Role",
                        "name": case["tenant_admin_role"],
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

            _delete_aitenant(case)
            _wait_for_not_found(TENANT_CONFIG_KIND, TENANT_NAME, case["tenant_ns"])
            _wait_for_not_found("role", case["tenant_admin_role"], case["tenant_ns"])
            _wait_for_not_found("role", case["object_admin_role"], AITENANT_NAMESPACE)
            _wait_for_json(
                "namespace",
                case["tenant_ns"],
                predicate=_namespace_released_from_aitenant,
                timeout=180,
            )
            assert _get_json_or_none("secret", case["user_secret"], case["tenant_ns"]) is not None
            assert _get_json_or_none("rolebinding", case["user_rolebinding"], case["tenant_ns"]) is not None

            gateway = _get_json_or_none("gateway", case["gateway_name"], GATEWAY_NAMESPACE)
            assert gateway is not None
            assert gateway["metadata"]["labels"]["e2e.maas.opendatahub.io/fixture"] == case["aitenant_name"]
        finally:
            _cleanup_aitenant_fixture(case["aitenant_name"], case["gateway_name"])

    def test_aitenant_delete_releases_tenantconfig_finalizer(self):
        """RHOAIENG-101737: AITenant-managed MaasTenantConfig carries the tenant-cleanup finalizer and releases it on delete."""
        case = _new_aitenant_case()

        try:
            _apply_gateway_fixture(case)
            _apply_aitenant(case)
            _assert_aitenant_bootstrap_resources(case)

            wait_for_finalizer(
                TENANT_CONFIG_KIND,
                TENANT_NAME,
                case["tenant_ns"],
                FINALIZER_TENANT_CLEANUP,
            )

            
            _delete_aitenant(case)
            _wait_for_not_found(TENANT_CONFIG_KIND, TENANT_NAME, case["tenant_ns"], timeout=240)
        finally:
            _cleanup_aitenant_fixture(case["aitenant_name"], case["gateway_name"])

    def test_aitenant_derives_non_default_tenant_namespace(self):
        """RHOAIENG-66836: non-default AITenant must not use models-as-a-service tenant namespace."""
        suffix = uuid.uuid4().hex[:8]
        aitenant_name = f"e2e-derive-{suffix}"
        reserved_ns = _ns()
        expected_ns = f"ai-tenant-{aitenant_name}"
        gateway_name = aitenant_name

        try:
            _apply_gateway_fixture({"gateway_name": gateway_name, "aitenant_name": aitenant_name})
            _apply(
                {
                    "apiVersion": "maas.opendatahub.io/v1alpha1",
                    "kind": "AITenant",
                    "metadata": {"name": aitenant_name, "namespace": AITENANT_NAMESPACE},
                    "spec": {},
                }
            )
            aitenant = _wait_for_json(
                AITENANT_KIND,
                aitenant_name,
                AITENANT_NAMESPACE,
                predicate=_aitenant_ready,
                timeout=120,
            )
            assert aitenant["status"]["tenantNamespace"] == expected_ns
            assert aitenant["status"]["tenantNamespace"] != reserved_ns
            _wait_for_json(
                TENANT_CONFIG_KIND,
                TENANT_NAME,
                expected_ns,
                predicate=_maas_tenant_config_ready,
                timeout=300,
            )
        finally:
            _cleanup_aitenant_fixture(aitenant_name, gateway_name)


class TestAITenantRevocationOperandsSerial:
    """Serial cluster mutators for API-key revocation operand recovery (RHAI-10848)."""

    @pytest.mark.serial
    def test_aitenant_delete_completes_after_cleanup_serviceaccount_removed(self):
        """Simulates operand loss while AITenant is terminating.

        The controller must recover operands or skip revocation explicitly; deletion
        must not wedge with endless APIKeyCleanupFailed / DeletionBlocked.
        """
        case = _new_aitenant_case()
        sa_removed = False
        try:
            _apply_gateway_fixture(case)
            _apply_aitenant(case)
            _assert_aitenant_bootstrap_resources(case)
            _wait_for_cleanup_serviceaccount(timeout=180)

            _delete_async(AITENANT_KIND, case["aitenant_name"], AITENANT_NAMESPACE)
            _delete_async("serviceaccount", CLEANUP_SERVICEACCOUNT_NAME, INFRA_NAMESPACE)
            sa_removed = True

            _wait_for_aitenant_removed_after_revocation_operand_loss(case, timeout=360)
            _wait_for_not_found(TENANT_CONFIG_KIND, TENANT_NAME, case["tenant_ns"], timeout=240)
        finally:
            if sa_removed:
                try:
                    _wait_for_cleanup_serviceaccount(timeout=300)
                except Exception as exc:  # noqa: BLE001 - best-effort cluster repair
                    print(f"[cleanup] maas-api-cleanup SA not restored after serial test: {exc}")
            _cleanup_aitenant_fixture(case["aitenant_name"], case["gateway_name"])
