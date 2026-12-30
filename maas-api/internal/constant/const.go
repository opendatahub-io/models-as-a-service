package constant

import "time"

const (
	DefaultNamespace                 = "maas-api"
	DefaultGatewayName               = "maas-default-gateway"
	DefaultGatewayNamespace          = "openshift-ingress"
	DefaultMaaSSubscriptionNamespace = "models-as-a-service"

	DefaultResyncPeriod = 8 * time.Hour

	DefaultMetricsPort = 9090

	// DefaultMetricsCertDir is where OpenShift service-ca mounts metrics TLS material.
	DefaultMetricsCertDir = "/tmp/k8s-metrics-server/metrics-certs"

	// Header configuration constants.
	HeaderUsername       = "X-MaaS-Username"
	HeaderGroup          = "X-MaaS-Group"
	HeaderIdentity       = "X-MaaS-Identity"
	HeaderOrganizationID = "X-MaaS-Organization-Id"
	HeaderDisplayName    = "X-MaaS-Display-Name"
	HeaderIssuer         = "X-MaaS-Issuer"

	// API Key configuration defaults.
	// APIKeyPrefix is the recognizable prefix for inference API keys.
	APIKeyPrefix = "sk-oai-"

	// DefaultAPIKeyMaxExpirationDays is the default maximum allowed expiration for API keys.
	DefaultAPIKeyMaxExpirationDays = 90

	// DefaultEphemeralKeyMaxExpiration is the maximum allowed expiration for ephemeral API keys.
	DefaultEphemeralKeyMaxExpiration = 1 * time.Hour

	// DefaultSARCacheMaxSize is the maximum number of entries in the SAR admin-check cache.
	DefaultSARCacheMaxSize = 8192

	// LLMInferenceService annotation keys for model metadata.
	AnnotationGenAIUseCase      = "opendatahub.io/genai-use-case"
	AnnotationDescription       = "openshift.io/description"
	AnnotationDisplayName       = "openshift.io/display-name"
	AnnotationContextWindow     = "opendatahub.io/context-window"
	AnnotationModelCapabilities = "opendatahub.io/model-capabilities"

	// RateLimitIdentity* values for status.rateLimitIdentity / spec.rateLimitIdentity.
	// Must stay in sync with maas-controller RateLimitIdentity*.
	// "short" → maas-api returns rateLimitId; omitted / "legacy" keeps
	// selected_subscription_key matching for pre-upgrade subscriptions.
	RateLimitIdentityShort  = "short"
	RateLimitIdentityLegacy = "legacy"

	// AnnotationRateLimitIdentity is a legacy stamp from early short-ID builds.
	// Prefer status.rateLimitIdentity; still read as a migration fallback.
	AnnotationRateLimitIdentity = "maas.opendatahub.io/rate-limit-identity"

	// AnnotationSubscriptionHeaders configures experimental x-grid-* headers
	// injected by the Gateway for requests resolved to an annotated MaaSSubscription.
	AnnotationSubscriptionHeaders = "experimental.maas.opendatahub.io/headers"

	// DefaultSubscriptionObservationMaxAgeSeconds is the fallback freshness
	// window for subscription observers when configuration is unavailable.
	DefaultSubscriptionObservationMaxAgeSeconds = 180

	// DefaultSubscriptionObserverStaleRetirementSeconds is the default safety
	// barrier before an observer that stopped heartbeating can be retired.
	DefaultSubscriptionObserverStaleRetirementSeconds = 7 * 24 * 60 * 60

	// MaxLabelsEntries is the maximum number of label key-value pairs per API key (prevent abuse).
	MaxLabelsEntries    = 50
	MaxLabelKeyLength   = 128
	MaxLabelValueLength = 1024

	// Rejection reason constants for metrics.
	RejectionRateLimited   = "rate-limited"
	RejectionUnauthorized  = "unauthorized"
	RejectionNoCapacity    = "no-capacity"
	RejectionQuotaExceeded = "quota-exceeded"
	// RejectionGuardrailUnavailable covers authorized requests whose effective guardrails could not be resolved.
	RejectionGuardrailUnavailable = "guardrail-unavailable"
)
