"""
E2E tests for MaaSSubscription webhook validation (RHAI-149557).
Tests request-count rate limit validation on creation and update.
"""

import pytest
from kubernetes.client.exceptions import ApiException


@pytest.mark.usefixtures("cluster")
class TestWebhookValidationRequestLimits:
    """Test MaaSSubscription webhook validation for request-count rate limits."""

    def test_webhook_accepts_valid_request_limits(self, admin_client, namespace):
        """
        Given a MaaSSubscription with valid request rate limits.
        When the subscription is created.
        Then the webhook accepts it without error.
        """
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-valid-request-limits",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        "requestRateLimits": [
                            {
                                "maxRequests": 100,
                                "windowSeconds": 60,
                            }
                        ],
                    }
                ],
            },
        }

        # Should succeed - webhook allows valid request limits
        result = admin_client.create(sub, namespace=namespace)
        assert result is not None
        assert result["metadata"]["name"] == "test-valid-request-limits"

    def test_webhook_rejects_zero_max_requests(self, admin_client, namespace):
        """
        Given a MaaSSubscription with maxRequests = 0.
        When the subscription is created.
        Then the webhook rejects it with error message.
        """
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-zero-max-requests",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        "requestRateLimits": [
                            {
                                "maxRequests": 0,  # Invalid
                                "windowSeconds": 60,
                            }
                        ],
                    }
                ],
            },
        }

        with pytest.raises(ApiException) as exc_info:
            admin_client.create(sub, namespace=namespace)

        # Webhook should reject with clear error
        assert "maxRequests must be > 0" in str(exc_info.value)

    def test_webhook_rejects_zero_window_seconds(self, admin_client, namespace):
        """
        Given a MaaSSubscription with windowSeconds = 0.
        When the subscription is created.
        Then the webhook rejects it with error message.
        """
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-zero-window",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        "requestRateLimits": [
                            {
                                "maxRequests": 100,
                                "windowSeconds": 0,  # Invalid
                            }
                        ],
                    }
                ],
            },
        }

        with pytest.raises(ApiException) as exc_info:
            admin_client.create(sub, namespace=namespace)

        # Webhook should reject with clear error
        assert "windowSeconds must be > 0" in str(exc_info.value)

    def test_webhook_allows_coexistence_token_and_request(self, admin_client, namespace):
        """
        Given a MaaSSubscription with both tokenRateLimits and requestRateLimits.
        When the subscription is created.
        Then the webhook allows it (independent coexistence).
        """
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-coexistence",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        "tokenRateLimits": [
                            {
                                "maxTokens": 10000,
                            }
                        ],
                        "requestRateLimits": [
                            {
                                "maxRequests": 100,
                                "windowSeconds": 60,
                            }
                        ],
                    }
                ],
            },
        }

        # Should succeed - coexistence allowed
        result = admin_client.create(sub, namespace=namespace)
        assert result is not None
        assert len(result["spec"]["modelRefs"][0]["tokenRateLimits"]) == 1
        assert len(result["spec"]["modelRefs"][0]["requestRateLimits"]) == 1

    def test_webhook_allows_update_with_valid_request_limits(
        self, admin_client, namespace
    ):
        """
        Given an existing MaaSSubscription.
        When updated with valid request rate limits.
        Then the webhook allows the update.
        """
        # Create with token limits only
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-update-request-limits",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        "tokenRateLimits": [
                            {
                                "maxTokens": 10000,
                            }
                        ],
                    }
                ],
            },
        }

        result = admin_client.create(sub, namespace=namespace)
        assert result is not None

        # Update to add request limits
        result["spec"]["modelRefs"][0]["requestRateLimits"] = [
            {
                "maxRequests": 100,
                "windowSeconds": 60,
            }
        ]

        updated = admin_client.apply(result, namespace=namespace)
        assert updated is not None
        assert len(updated["spec"]["modelRefs"][0]["requestRateLimits"]) == 1

    def test_webhook_rejects_update_with_invalid_request_limits(
        self, admin_client, namespace
    ):
        """
        Given an existing MaaSSubscription.
        When updated with invalid request rate limits.
        Then the webhook rejects the update.
        """
        # Create with token limits only
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-update-invalid-request",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        "tokenRateLimits": [
                            {
                                "maxTokens": 10000,
                            }
                        ],
                    }
                ],
            },
        }

        result = admin_client.create(sub, namespace=namespace)
        assert result is not None

        # Try to update with invalid request limits
        result["spec"]["modelRefs"][0]["requestRateLimits"] = [
            {
                "maxRequests": 0,  # Invalid
                "windowSeconds": 60,
            }
        ]

        with pytest.raises(ApiException) as exc_info:
            admin_client.apply(result, namespace=namespace)

        # Webhook should reject
        assert "maxRequests must be > 0" in str(exc_info.value)

    def test_webhook_allows_no_request_limits_regression(
        self, admin_client, namespace
    ):
        """
        Regression test: Verify token-only subscriptions still work.
        Given an existing token-only MaaSSubscription.
        When validated by webhook.
        Then no errors occur.
        """
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-token-only-regression",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        "tokenRateLimits": [
                            {
                                "maxTokens": 50000,
                            }
                        ],
                        # NO requestRateLimits
                    }
                ],
            },
        }

        # Should succeed - token-only still works
        result = admin_client.create(sub, namespace=namespace)
        assert result is not None

    def test_webhook_allows_unlimited_subscription_regression(
        self, admin_client, namespace
    ):
        """
        Regression test: Verify unlimited subscriptions still work.
        Given an unlimited MaaSSubscription (no limits).
        When validated by webhook.
        Then no errors occur.
        """
        sub = {
            "apiVersion": "maas.opendatahub.io/v1alpha1",
            "kind": "MaaSSubscription",
            "metadata": {
                "name": "test-unlimited-regression",
                "namespace": namespace,
            },
            "spec": {
                "modelRefs": [
                    {
                        "name": "test-model",
                        # No tokenRateLimits, no requestRateLimits
                    }
                ],
            },
        }

        # Should succeed - unlimited still works
        result = admin_client.create(sub, namespace=namespace)
        assert result is not None
