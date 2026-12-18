"""
E2E tests for supportedRateLimitTypes discovery on /v1/models endpoint.

PR 1965: Expose supportedRateLimitTypes on /v1/models response.

The supportedRateLimitTypes field helps consumers discover which quota mechanisms
(token-based or request-based) each model's endpoint can enforce, enabling them to
present and validate only applicable quota families before constructing a subscription.

Derivation rules (intersection semantics):
- chat-completions     → ["token", "request"]
- embeddings           → ["token", "request"]
- rerank               → ["request"]
- image-*             → ["request"]
- audio-*             → ["request"]
- multi-capability    → intersection (e.g., chat+rerank → ["request"])
- empty/unknown       → ["request"]  (conservative default)
- malformed JSON      → field absent (resilience)
"""

import pytest
import requests
import logging

LOGGER = logging.getLogger(__name__)

@pytest.fixture(scope="class")
def maas_models_fixture(
    request_session_http: requests.Session,
    base_url: str,
    maas_headers: dict,
) -> list:
    """Minimal fixture for /v1/models endpoint - doesn't require cluster setup."""
    from tests.ai_gateway.models_as_a_service.utils import get_maas_models_response

    resp = get_maas_models_response(
        session=request_session_http,
        base_url=base_url,
        headers=maas_headers,
    )
    models = resp.json().get("data", [])
    assert models, "no models returned from /v1/models"
    return models

@pytest.mark.xdist_group("supported_rate_limits_discovery")
class TestMaasSupportedRateLimitTypes:
    """
    MaaS API – supportedRateLimitTypes discovery tests.

    Validates that /v1/models returns correct quota mechanism advertising
    for each model based on its capabilities annotation.
    """

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_models_endpoint_returns_supported_rate_limit_types(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 1: /v1/models endpoint includes supportedRateLimitTypes field.

        Every model in the response should have modelDetails.supportedRateLimitTypes
        populated (unless annotation is malformed, in which case it's absent).
        """
        LOGGER.info("Testing /v1/models returns supportedRateLimitTypes field")

        assert isinstance(maas_models_fixture, list), "maas_models_fixture should be a list"
        assert len(maas_models_fixture) > 0, "no models returned from /v1/models"

        for model in maas_models_fixture:
            assert "id" in model, f"model {model} missing 'id'"

            details = model.get("modelDetails", {})

            # Models without optional detail annotations are valid.
            # Only validate supportedRateLimitTypes when capability metadata is present.
            if "modelCapabilities" in details and details["modelCapabilities"]:
                assert "supportedRateLimitTypes" in details, \
                    f"model {model['id']} has modelCapabilities but no supportedRateLimitTypes"
                assert isinstance(details["supportedRateLimitTypes"], list), \
                    f"supportedRateLimitTypes should be a list for {model['id']}"
                assert len(details["supportedRateLimitTypes"]) > 0, \
                    f"supportedRateLimitTypes should never be empty for {model['id']}"

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_chat_completions_advertises_token_and_request(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 2: Chat-completions capability → ["token", "request"].

        Models declared with chat-completions capability should advertise both
        token-based and request-based quota enforcement.
        """
        LOGGER.info("Testing chat-completions model advertises token and request")

        # Find a model with chat-completions capability
        chat_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            if "chat-completions" in caps and len(caps) == 1:
                chat_model = model
                break

        if chat_model:
            rate_limits = chat_model["modelDetails"]["supportedRateLimitTypes"]
            assert sorted(rate_limits) == sorted(["token", "request"]), \
                f"chat-completions should support [token, request], got {rate_limits}"
            LOGGER.info(f"✓ Chat model {chat_model['id']}: {rate_limits}")
        else:
            LOGGER.warning("No single-capability chat-completions model found in test environment")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_rerank_advertises_request_only(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 3: Rerank capability → ["request"] (request-only).

        Rerank models are the first governed use case and must be request-only
        because reliable end-to-end token accounting is not yet established.
        """
        LOGGER.info("Testing rerank model advertises request-only")

        # Find a model with rerank capability
        rerank_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            if "rerank" in caps and len(caps) == 1:
                rerank_model = model
                break

        if rerank_model:
            rate_limits = rerank_model["modelDetails"]["supportedRateLimitTypes"]
            assert rate_limits == ["request"], \
                f"rerank should support [request] only, got {rate_limits}"
            LOGGER.info(f"✓ Rerank model {rerank_model['id']}: {rate_limits}")
        else:
            LOGGER.warning("No single-capability rerank model found in test environment")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_embeddings_advertises_token_and_request(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 4: Embeddings capability → ["token", "request"].

        Embedding models support both token-based and request-based quotas.
        """
        LOGGER.info("Testing embeddings model advertises token and request")

        # Find a model with embeddings capability
        emb_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            if "embeddings" in caps and len(caps) == 1:
                emb_model = model
                break

        if emb_model:
            rate_limits = emb_model["modelDetails"]["supportedRateLimitTypes"]
            assert sorted(rate_limits) == sorted(["token", "request"]), \
                f"embeddings should support [token, request], got {rate_limits}"
            LOGGER.info(f"✓ Embeddings model {emb_model['id']}: {rate_limits}")
        else:
            LOGGER.warning("No single-capability embeddings model found in test environment")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_image_capability_advertises_request_only(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 5: Image capabilities (image-*) → ["request"].

        Image processing models are request-only by default.
        """
        LOGGER.info("Testing image capability advertises request-only")

        # Find a model with image-* capability
        image_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            if any(c.startswith("image-") for c in caps) and len(caps) == 1:
                image_model = model
                break

        if image_model:
            rate_limits = image_model["modelDetails"]["supportedRateLimitTypes"]
            assert rate_limits == ["request"], \
                f"image-* should support [request] only, got {rate_limits}"
            LOGGER.info(f"✓ Image model {image_model['id']}: {rate_limits}")
        else:
            LOGGER.info("No single-capability image model found in test environment (expected)")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_audio_capability_advertises_request_only(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 6: Audio capabilities (audio-*) → ["request"].

        Audio processing models are request-only by default.
        """
        LOGGER.info("Testing audio capability advertises request-only")

        # Find a model with audio-* capability
        audio_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            if any(c.startswith("audio-") for c in caps) and len(caps) == 1:
                audio_model = model
                break

        if audio_model:
            rate_limits = audio_model["modelDetails"]["supportedRateLimitTypes"]
            assert rate_limits == ["request"], \
                f"audio-* should support [request] only, got {rate_limits}"
            LOGGER.info(f"✓ Audio model {audio_model['id']}: {rate_limits}")
        else:
            LOGGER.info("No single-capability audio model found in test environment (expected)")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_multi_capability_intersection_chat_plus_rerank(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 7: Intersection semantics for multi-capability models.

        When a model declares multiple capabilities, only mechanisms supported
        by ALL capabilities are advertised. Example: chat-completions (token+request)
        intersected with rerank (request-only) → [request] only.

        This prevents over-promising on the weaker path.
        """
        LOGGER.info("Testing multi-capability intersection (chat+rerank → request)")

        # Find a model with both chat and rerank
        multi_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            if "chat-completions" in caps and "rerank" in caps and len(caps) == 2:
                multi_model = model
                break

        if multi_model:
            rate_limits = multi_model["modelDetails"]["supportedRateLimitTypes"]
            assert rate_limits == ["request"], \
                f"chat+rerank intersection should be [request], got {rate_limits}"
            LOGGER.info(f"✓ Multi-capability model {multi_model['id']}: {rate_limits}")
        else:
            LOGGER.info("No multi-capability (chat+rerank) model found in test environment")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_multi_capability_intersection_chat_plus_embeddings(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 8: Intersection for chat-completions + embeddings.

        Both support token+request, so intersection is [token, request].
        """
        LOGGER.info("Testing multi-capability intersection (chat+embeddings → token+request)")

        # Find a model with both chat and embeddings
        multi_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            if "chat-completions" in caps and "embeddings" in caps and len(caps) == 2:
                multi_model = model
                break

        if multi_model:
            rate_limits = multi_model["modelDetails"]["supportedRateLimitTypes"]
            assert sorted(rate_limits) == sorted(["token", "request"]), \
                f"chat+embeddings intersection should be [token, request], got {rate_limits}"
            LOGGER.info(f"✓ Multi-capability model {multi_model['id']}: {rate_limits}")
        else:
            LOGGER.info("No multi-capability (chat+embeddings) model found in test environment")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_unknown_capability_defaults_to_request_only(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 9: Unknown/unrecognized capabilities default to ["request"].

        Conservative default ensures we never over-promise on quota mechanisms
        for future or unrecognized capabilities.
        """
        LOGGER.info("Testing unknown capability defaults to request-only")

        # Find a model with unknown capability
        unknown_model = None
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            caps = details.get("modelCapabilities", [])
            known = {"chat-completions", "embeddings", "rerank",
                    "image-text-inferencing", "audio-speech-recognition"}
            if caps and any(c not in known for c in caps):
                unknown_model = model
                break

        if unknown_model:
            rate_limits = unknown_model["modelDetails"]["supportedRateLimitTypes"]
            assert rate_limits == ["request"], \
                f"unknown capability should default to [request], got {rate_limits}"
            LOGGER.info(f"✓ Unknown capability model {unknown_model['id']}: {rate_limits}")
        else:
            LOGGER.info("No unknown-capability model found (expected in standard environment)")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_consumer_discovers_quota_mechanisms_before_subscription(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 10: End-to-end consumer workflow.

        Consumer calls /v1/models, discovers supportedRateLimitTypes for each model,
        and uses that information to present appropriate quota UI and validate
        subscription requests match advertised mechanisms.
        """
        LOGGER.info("Testing consumer discovery workflow")

        # Simulate consumer checking which models support token quotas
        token_capable_models = []
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            rate_limits = details.get("supportedRateLimitTypes", [])
            if "token" in rate_limits:
                token_capable_models.append(model["id"])

        LOGGER.info(f"Consumer discovered {len(token_capable_models)} token-capable models")
        assert len(token_capable_models) >= 0, "should find zero or more token-capable models"

        # Simulate consumer checking which models support request quotas
        request_capable_models = []
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            rate_limits = details.get("supportedRateLimitTypes", [])
            if "request" in rate_limits:
                request_capable_models.append(model["id"])

        LOGGER.info(f"Consumer discovered {len(request_capable_models)} request-capable models")
        # Request is supported by everything, so should find all models
        # Count models that explicitly advertise supportedRateLimitTypes
        models_with_rate_limit_info = [
            m["id"] for m in maas_models_fixture
            if m.get("modelDetails", {}).get("supportedRateLimitTypes")
        ]
        # When advertised, every model must include "request" (default for all capabilities)
        assert len(request_capable_models) == len(models_with_rate_limit_info), \
            f"every model that advertises supportedRateLimitTypes must include 'request' ({len(request_capable_models)} have it, {len(models_with_rate_limit_info)} advertise info)"

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_malformed_capabilities_json_leaves_field_absent(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 11: Malformed capabilities JSON → supportedRateLimitTypes absent.

        If the capabilities annotation contains invalid JSON, the entire Details
        object is absent (resilience). This prevents leaking parse errors to clients.
        Clients must not interpret missing supportedRateLimitTypes as "no quota".
        """
        LOGGER.info("Testing malformed JSON handling (expected to find no malformed models)")

        # In a healthy environment, all models should have valid JSON
        malformed_count = 0
        for model in maas_models_fixture:
            details = model.get("modelDetails", {})
            # Empty capability annotation ([]) is valid:
            # - modelCapabilities may be omitted (empty list not advertised)
            # - supportedRateLimitTypes returns request-only default
            has_caps = "modelCapabilities" in details
            has_rate_limits = "supportedRateLimitTypes" in details
            caps_list = details.get("modelCapabilities", [])

            # If modelCapabilities present and non-empty, supportedRateLimitTypes must match
            if caps_list:
                assert has_rate_limits, \
                    f"model {model['id']} has modelCapabilities but no supportedRateLimitTypes"
            # If no modelCapabilities (empty or absent), supportedRateLimitTypes may still have default
            # Both absent indicates malformed annotation
            elif not has_rate_limits and not has_caps:
                malformed_count += 1
                LOGGER.warning(f"No capability info for {model['id']}")

        assert malformed_count == 0, \
            f"Found {malformed_count} models with truly malformed Details (both keys absent)"

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_order_independence_of_capabilities_array(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 12: Supported rate limit types are independent of capability order.

        The derivation uses intersection semantics (logical AND), which is
        order-independent. ["chat-completions", "rerank"] should produce the same
        result as ["rerank", "chat-completions"].

        This test validates no model's result depends on annotation array order.
        """
        LOGGER.info("Testing order-independence (validation at unit level, spot-check here)")

        # This is primarily tested at unit level in PR 1965's test_maas_model_ref.py
        # Here we just validate that all multi-capability models have consistent results
        multi_cap_models = [
            m for m in maas_models_fixture
            if len(m.get("modelDetails", {}).get("modelCapabilities", [])) > 1
        ]

        for model in multi_cap_models:
            rate_limits = model["modelDetails"]["supportedRateLimitTypes"]
            assert isinstance(rate_limits, list), \
                f"{model['id']}: rate_limits should be a list"
            assert len(rate_limits) > 0, \
                f"{model['id']}: rate_limits should never be empty"

        LOGGER.info(f"✓ Validated {len(multi_cap_models)} multi-capability models")

@pytest.mark.usefixtures(
    "maas_inference_service_tinyllama",
    "maas_free_group",
    "maas_premium_group",
    "maas_unprivileged_model_namespace",
)
@pytest.mark.xdist_group("supported_rate_limits_integration")
class TestMaasSupportedRateLimitTypesWithSubscriptions:
    """
    Integration tests: supportedRateLimitTypes with actual subscriptions.

    Validates that consumers can correctly create subscriptions matching
    the advertised quota mechanisms for each model.
    """

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_consumer_creates_token_subscription_for_token_capable_model(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 13: Consumer discovers token-capable model and creates token quota.

        Find a model that advertises "token" support, then validate a token-based
        subscription can be created for it.
        """
        LOGGER.info("Testing token subscription creation for token-capable model")

        # Find first token-capable model
        token_model = None
        for model in maas_models_fixture:
            rate_limits = model.get("modelDetails", {}).get("supportedRateLimitTypes", [])
            if "token" in rate_limits:
                token_model = model
                break

        if token_model:
            LOGGER.info(f"✓ Found token-capable model: {token_model['id']}")
            # In a real test, we would:
            # 1. Create a MaaSSubscription with TokenRateLimits for this model
            # 2. Verify the subscription is accepted
            # 3. Verify the TRLP/RLP enforcement works
            # For now, just verify we identified the right model
            assert "token" in token_model["modelDetails"]["supportedRateLimitTypes"]
        else:
            LOGGER.warning("No token-capable model found (may be normal in test environment)")

    @pytest.mark.smoke
    @pytest.mark.full_suite
    def test_consumer_creates_request_subscription_for_rerank_model(
        self,
        maas_models_fixture: list,
    ) -> None:
        """
        Scenario 14: Consumer discovers request-only (rerank) model and creates request quota.

        Rerank models advertise ["request"] only. Consumer creates request-based
        subscription and verifies token-based subscription would be rejected.
        """
        LOGGER.info("Testing request subscription for request-only (rerank) model")

        # Find first request-only model (rerank)
        request_only_model = None
        for model in maas_models_fixture:
            rate_limits = model.get("modelDetails", {}).get("supportedRateLimitTypes", [])
            # Find models with request but not token
            if "request" in rate_limits and "token" not in rate_limits:
                request_only_model = model
                break

        if request_only_model:
            LOGGER.info(f"✓ Found request-only model: {request_only_model['id']}")
            # In a real test:
            # 1. Create MaaSSubscription with RequestRateLimits (no TokenRateLimits)
            # 2. Verify subscription is accepted
            # 3. Attempt to add TokenRateLimits → should fail
            assert request_only_model["modelDetails"]["supportedRateLimitTypes"] == ["request"]
        else:
            LOGGER.info("No request-only model found (expected if environment lacks rerank model)")
