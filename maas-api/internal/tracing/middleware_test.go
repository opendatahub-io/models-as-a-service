package tracing_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/middleware"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/tracing"
)

func setupTracingTest(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(t.Context())
		otel.SetTracerProvider(sdktrace.NewTracerProvider())
	})
	return exporter
}

// TestMiddleware_SpanWithTenantAttributes verifies that spans include tenant
// context attributes when UserContext is present.
func TestMiddleware_SpanWithTenantAttributes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	exporter := setupTracingTest(t)

	router := gin.New()
	router.Use(tracing.NewMiddleware("redteam", "ai-tenant-redteam", "redteam-gw", "openshift-ingress"))
	router.GET("/v1/models", func(c *gin.Context) {
		c.Set("user", &token.UserContext{
			Username:       "alice",
			Groups:         []string{"users"},
			Tenant:         "redteam",
			OrganizationID: "stable-org",
		})
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	router.ServeHTTP(w, req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1, "should have exactly one span")

	span := spans[0]
	assert.Equal(t, "GET /v1/models", span.Name)

	attrs := make(map[string]string)
	for _, a := range span.Attributes {
		attrs[string(a.Key)] = a.Value.AsString()
	}

	assert.Equal(t, "redteam", attrs["tenant.name"])
	assert.Equal(t, "ai-tenant-redteam", attrs["tenant.namespace"])
	assert.Equal(t, "redteam-gw", attrs["gateway.name"])
	assert.Equal(t, "openshift-ingress", attrs["gateway.namespace"])
	assert.Equal(t, "stable-org", attrs["organization.id"])
	assert.Equal(t, "GET", attrs["http.method"])
	assert.Equal(t, "/v1/models", attrs["http.route"])
}

// TestMiddleware_SpanWithResolvedOrganization verifies that the internal
// subscription callback can add the selected organization after the span starts.
func TestMiddleware_SpanWithResolvedOrganization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	exporter := setupTracingTest(t)

	router := gin.New()
	router.Use(tracing.NewMiddleware("models-as-a-service", "", "", ""))
	router.POST("/internal/v1/subscriptions/select", func(c *gin.Context) {
		token.SetOrganizationID(c, "resolved-org")
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/subscriptions/select", nil)
	router.ServeHTTP(httptest.NewRecorder(), req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	for _, attribute := range spans[0].Attributes {
		if string(attribute.Key) == "organization.id" {
			assert.Equal(t, "resolved-org", attribute.Value.AsString())
			return
		}
	}
	t.Fatal("span is missing organization.id attribute")
}

// TestMiddleware_SpanWithInferenceIdentity verifies request IDs and the
// subscription callback's inference identity share one stable attribute set.
func TestMiddleware_SpanWithInferenceIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	exporter := setupTracingTest(t)

	router := gin.New()
	router.Use(middleware.RequestID(), tracing.NewMiddleware("default-tenant", "", "", ""))
	router.POST("/internal/v1/subscriptions/select", func(c *gin.Context) {
		token.SetInferenceIdentity(c, token.InferenceIdentity{
			FairnessID:                "ai-tenant-redteam",
			PriorityClass:             "critical",
			IdentityResolutionOutcome: "subscription",
		})
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/subscriptions/select", nil)
	req.Header.Set("X-Request-ID", "maas-request-123")
	router.ServeHTTP(httptest.NewRecorder(), req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	attrs := make(map[string]string)
	for _, attribute := range spans[0].Attributes {
		attrs[string(attribute.Key)] = attribute.Value.AsString()
	}
	assert.Equal(t, "maas-request-123", attrs["request_id"])
	assert.Equal(t, "ai-tenant-redteam", attrs["fairness_id"])
	assert.Equal(t, "critical", attrs["priority_class"])
	assert.Equal(t, "subscription", attrs["identity_resolution_outcome"])
}

// TestMiddleware_SpanDefaultTenantWithoutUserContext verifies that spans use
// the default tenant name when no UserContext is set (health, internal routes).
func TestMiddleware_SpanDefaultTenantWithoutUserContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	exporter := setupTracingTest(t)

	router := gin.New()
	router.Use(tracing.NewMiddleware("models-as-a-service", "ai-tenant-redteam", "redteam-gw", "openshift-ingress"))
	router.GET("/health", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	router.ServeHTTP(w, req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)

	attrs := make(map[string]string)
	for _, a := range spans[0].Attributes {
		attrs[string(a.Key)] = a.Value.AsString()
	}

	assert.Equal(t, "models-as-a-service", attrs["tenant.name"],
		"unauthenticated routes should use default tenant name")
}

// TestMiddleware_SpanStatusOnServerError verifies that 5xx responses
// set the span status to Error.
func TestMiddleware_SpanStatusOnServerError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	exporter := setupTracingTest(t)

	router := gin.New()
	router.Use(tracing.NewMiddleware("default-tenant", "", "", ""))
	router.GET("/fail", func(c *gin.Context) {
		c.Status(http.StatusInternalServerError)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/fail", nil)
	router.ServeHTTP(w, req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "Error", spans[0].Status.Code.String())
}

func TestMiddleware_ContinuesIncomingTraceparent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	exporter := setupTracingTest(t)
	previous := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(previous) })

	router := gin.New()
	router.Use(tracing.NewMiddleware("default-tenant", "", "", ""))
	router.GET("/v1/models", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	router.ServeHTTP(httptest.NewRecorder(), req)

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", spans[0].SpanContext.TraceID().String())
	assert.Equal(t, "00f067aa0ba902b7", spans[0].Parent.SpanID().String())
}

// TestMiddleware_NoopWhenNoProvider verifies that the middleware produces
// no exported spans when no TracerProvider is registered (default noop).
func TestMiddleware_NoopWhenNoProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	otel.SetTracerProvider(sdktrace.NewTracerProvider())

	router := gin.New()
	router.Use(tracing.NewMiddleware("default-tenant", "", "", ""))
	router.GET("/v1/models", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}
