package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/auth"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/config"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/handlers"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/lokiproxy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/metrics"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/middleware"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/models"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/tenant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/tlsprofile"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/tracing"
)

func main() {
	if err := serve(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

const (
	tlsProfileFetchMaxRetries = 3
	tlsProfileFetchTimeout    = 10 * time.Second
	tlsProfileFetchRetryDelay = 2 * time.Second
)

var (
	fetchClusterTLSSettings = tlsprofile.FetchTLSSettings
	configAPIAvailable      = tlsprofile.ConfigAPIAvailable
	tlsProfileRetryDelay    = tlsProfileFetchRetryDelay
	newTLSProfileWatcher    = func(restConfig *rest.Config, initial tlsprofile.Settings, onChange func(oldSettings, newSettings tlsprofile.Settings)) (tlsProfileWatcher, error) {
		return tlsprofile.NewWatcher(restConfig, initial, onChange)
	}
)

type tlsProfileWatcher interface {
	Start(stopCh <-chan struct{}) error
}

func serve() error {
	cfg := config.Load()
	flag.Parse()

	log := logger.NewWithFormat(cfg.DebugMode, cfg.LogFormat)
	defer func() {
		if err := log.Sync(); err != nil {
			// Can't use logger if sync failed
			fmt.Fprintf(os.Stderr, "failed to sync logger: %v\n", err)
		}
	}()

	cfg.PrintDeprecationWarnings(log)

	// Create cluster config early to load database URL from secret
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	metricsRegistry := prometheus.NewRegistry()

	cluster, err := config.NewClusterConfig(cfg.AITenantNamespace, cfg.MaaSSubscriptionNamespace, constant.DefaultResyncPeriod, cfg.SARCacheMaxSize, metricsRegistry, log)
	if err != nil {
		return fmt.Errorf("failed to create cluster config: %w", err)
	}

	// Load database connection URLs from Kubernetes secret
	log.Info("Loading database connection URLs from secret...")
	if err := cfg.LoadDatabaseURLs(ctx, cluster.ClientSet); err != nil {
		return fmt.Errorf("failed to load database URLs: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("configuration validation failed: %w", err)
	}

	gin.SetMode(gin.ReleaseMode)
	if cfg.DebugMode {
		gin.SetMode(gin.DebugMode)
	}

	// Initialize OTEL tracing (noop if endpoint not configured)
	tracingShutdown, err := tracing.InitTracer(
		ctx, cfg.OTELEndpoint, cfg.OTELInsecure, cfg.OTELSampleRate,
		logger.ServiceName("maas-api"), cfg.Namespace,
	)
	if err != nil {
		return fmt.Errorf("failed to initialize tracing: %w", err)
	}
	defer tracingShutdown(ctx)
	if cfg.OTELEndpoint != "" {
		log.Info("OTEL tracing enabled", "endpoint", cfg.OTELEndpoint)
	}

	// Use gin.New() instead of gin.Default() to control middleware order
	router := gin.New()

	// Recovery must be first to catch panics from subsequent middleware
	router.Use(gin.Recovery())
	router.Use(middleware.BodyLimit())
	accessLogCfg := middleware.TenantLoggerConfig{
		DefaultTenant:   cfg.TenantName,
		TenantNamespace: cfg.MaaSSubscriptionNamespace,
		GatewayName:     cfg.GatewayName,
	}

	router.Use(middleware.RequestID())
	router.Use(middleware.AccessLogger(log, accessLogCfg))
	router.Use(tracing.NewMiddleware(cfg.TenantName, cfg.MaaSSubscriptionNamespace, cfg.GatewayName, cfg.GatewayNamespace))

	// Add metrics middleware
	metricsRecorder, err := metrics.NewPrometheusRecorder(metricsRegistry)
	if err != nil {
		return fmt.Errorf("failed to create metrics recorder: %w", err)
	}
	router.Use(metrics.NewMiddleware(metricsRecorder, cfg.TenantName))

	profileMinVersion, profileCipherSuites, tlsErr := setupTLSProfile(ctx, log, cfg, cluster.RESTConfig(), cancel)
	if tlsErr != nil {
		return fmt.Errorf("failed to set up TLS profile: %w", tlsErr)
	}

	// Start metrics server (HTTPS + authn/authz when METRICS_SECURE=true)
	metricsSrv, err := metrics.NewMetricsServer(metrics.ServerOptions{
		Addr:                cfg.MetricsAddress(),
		Reg:                 metricsRegistry,
		Secure:              cfg.MetricsSecure,
		CertDir:             cfg.MetricsCertDir,
		RESTConfig:          cluster.RESTConfig(),
		ProfileMinVersion:   profileMinVersion,
		ProfileCipherSuites: profileCipherSuites,
	})
	if err != nil {
		return fmt.Errorf("failed to create metrics server: %w", err)
	}
	metricsErr := make(chan error, 1)
	go func() {
		log.Info("Metrics server starting", "address", cfg.MetricsAddress(), "secure", cfg.MetricsSecure)
		metricsErr <- metrics.ListenAndServe(metricsSrv)
	}()

	if cfg.DebugMode {
		log.Warn("Debug CORS policy active: allowing localhost origins only")
		router.Use(cors.New(debugCORSConfig()))
	}

	router.OPTIONS("/*path", func(c *gin.Context) { c.Status(204) })

	store, err := initStore(ctx, log, cfg)
	if err != nil {
		return fmt.Errorf("failed to initialize token store: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Error("Failed to close token store", "error", err)
		}
	}()
	// The store implements a custom Prometheus collector so database metrics share the
	// lifecycle of the pools they measure. Registering it after successful construction
	// avoids exposing counters for a store whose startup validation has already failed.
	if collector, ok := store.(prometheus.Collector); ok {
		if err := metricsRegistry.Register(collector); err != nil {
			return fmt.Errorf("failed to register database metrics: %w", err)
		}
	}

	if err = registerHandlers(ctx, log, router, cfg, cluster, store, metricsRecorder, profileMinVersion, profileCipherSuites); err != nil {
		return fmt.Errorf("failed to register handlers: %w", err)
	}

	srv, err := newServer(cfg, router, profileMinVersion, profileCipherSuites)
	if err != nil {
		return fmt.Errorf("failed to create server: %w", err)
	}

	// Channel to capture server startup errors from the goroutine
	serverErr := make(chan error, 1)
	go func() {
		log.Info("Server starting", "address", cfg.Address, "secure", cfg.Secure)
		serverErr <- listenAndServe(srv)
		close(serverErr)
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("server failed to start: %w", err)
		}
	case err := <-metricsErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("metrics server failed: %w", err)
		}
	case <-ctx.Done():
		log.Info("Context cancelled (TLS profile change or shutdown), shutting down server...")
	case <-quit:
		log.Info("Shutdown signal received, shutting down server...")
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("server forced to shutdown: %w", err)
	}

	if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
		log.Error("Metrics server forced to shutdown", "error", err)
	}

	log.Info("Server exited gracefully")
	return nil
}

// initStore creates the PostgreSQL store for API key management.
// DBConnectionURL is validated in cfg.Validate() before this is called.
func initStore(ctx context.Context, log *logger.Logger, cfg *config.Config) (api_keys.MetadataStore, error) { //nolint:ireturn // Returns MetadataStore interface by design.
	log.Info("Connecting to PostgreSQL database...", "tenant", cfg.TenantName)
	if cfg.DBReadConnectionURL == "" {
		return api_keys.NewPostgresStoreFromURL(ctx, log, cfg.DBConnectionURL, cfg.TenantName)
	}
	log.Info("Using PostgreSQL read replica for local read-only queries")
	return api_keys.NewPostgresStoreFromURLs(ctx, log, cfg.DBConnectionURL, cfg.DBReadConnectionURL, cfg.TenantName)
}

func registerHandlers(
	ctx context.Context,
	log *logger.Logger,
	router *gin.Engine,
	cfg *config.Config,
	cluster *config.ClusterConfig,
	store api_keys.MetadataStore,
	metricsRecorder *metrics.PrometheusRecorder,
	profileMinVersion uint16,
	profileCipherSuites []uint16,
) error {
	healthHandler := handlers.NewHealthHandler()
	// /health is the stable process contract. Register the separate database
	// component endpoint only when the configured store can report it.
	router.GET("/health", healthHandler.HealthCheck)
	if reporter, ok := store.(handlers.DatabaseHealthReporter); ok {
		healthHandler = healthHandler.WithDatabaseHealth(reporter)
		router.GET("/health/database", healthHandler.DatabaseHealthCheck)
	}

	log.Info("Starting informers and waiting for cache sync...")
	if !cluster.StartAndWaitForSync(ctx.Done()) {
		return errors.New("failed to sync informer caches")
	}
	log.Info("Informer caches synced successfully")

	v1Routes := router.Group("/v1")

	authPolicyChecker := authpolicy.NewChecker(log, cluster.MaaSAuthPolicyLister)
	subscriptionSelector := subscription.NewSelector(log, cluster.MaaSSubscriptionLister, cluster.MaaSModelRefLister, authPolicyChecker,
		subscription.WithTenantName(cfg.TenantName),
		subscription.WithSubscriptionNamespace(cfg.MaaSSubscriptionNamespace),
		subscription.WithGuardrailPlanResolver(subscription.NewGuardrailPlanResolver(
			cfg.AITenantNamespace,
			cfg.AITenantName,
			cluster.AITenantGetter,
			cluster.MaasTenantConfigGetter,
			cluster.AIGuardrailGetter,
		)))

	resolveCtx, resolveCancel := context.WithTimeout(ctx, time.Duration(cfg.AccessCheckTimeoutSeconds)*time.Second)
	gatewayInternalHost, err := config.ResolveGatewayInternalHost(resolveCtx, cluster.ClientSet, cfg.GatewayName, cfg.GatewayNamespace)
	resolveCancel()
	if err != nil {
		return fmt.Errorf("failed to resolve gateway internal address: %w", err)
	}
	if gatewayInternalHost == "" {
		return fmt.Errorf("gateway service not found for %s/%s: model access probes require a resolvable gateway internal host",
			cfg.GatewayNamespace, cfg.GatewayName)
	}
	log.Info("Resolved gateway internal host for access probes", "host", gatewayInternalHost)

	modelManager, err := models.NewManager(log, cfg.AccessCheckTimeoutSeconds, gatewayInternalHost, cfg.DiscoveryEnableHTTP2, profileMinVersion, profileCipherSuites)
	if err != nil {
		log.Fatal("Failed to create model manager", "error", err)
	}

	tokenHandler := token.NewHandler(log, cfg.TenantName).WithKubeClient(cluster.ClientSet)
	modelsHandler := handlers.NewModelsHandler(log, modelManager, subscriptionSelector, cluster.MaaSModelRefLister, metricsRecorder)
	subscriptionHandler := subscription.NewHandler(log, subscriptionSelector, metricsRecorder)

	apiKeyService := api_keys.NewServiceWithLogger(store, cfg, subscriptionSelector, log)
	apiKeyService.StartDebounceCleanup(ctx)
	apiKeyHandler := api_keys.NewHandler(
		log,
		apiKeyService,
		cluster.AdminChecker,
		metricsRecorder,
		subscriptionSelector,
	)

	tenantLogCfg := middleware.TenantLoggerConfig{
		DefaultTenant:   cfg.TenantName,
		TenantNamespace: cfg.MaaSSubscriptionNamespace,
		GatewayName:     cfg.GatewayName,
	}
	// Model listing accepts both the verified OIDC identity envelope and the
	// existing trusted username/group headers.
	modelAuthMiddleware := make([]gin.HandlerFunc, 0, 3)
	modelAuthMiddleware = append(modelAuthMiddleware,
		tokenHandler.ExtractVerifiedIdentityOptional(),              //nolint:contextcheck // gin middleware uses c.Request.Context()
		tokenHandler.ExtractUserInfoOptional(token.AuthModeGateway), //nolint:contextcheck // gin middleware uses c.Request.Context()
		middleware.TenantLogger(log, tenantLogCfg),
	)
	v1Routes.GET("/models", append(modelAuthMiddleware, modelsHandler.ListLLMs)...)

	// Management routes may receive the new verified-identity envelope. Keeping
	// it optional here preserves older gateways and deployments with no
	// LLMInferenceService; malformed or duplicate envelopes still fail closed.
	optionalAuthMiddleware := []gin.HandlerFunc{
		tokenHandler.ExtractVerifiedIdentityOptional(),              //nolint:contextcheck // gin middleware uses c.Request.Context()
		tokenHandler.ExtractUserInfoOptional(token.AuthModeGateway), //nolint:contextcheck // gin middleware uses c.Request.Context()
		middleware.TenantLogger(log, tenantLogCfg),
	}

	// Non-OIDC authentication methods reach maas-api through the gateway's
	// trusted username/group headers. GetMe prefers the verified OIDC envelope
	// when it is available.
	v1Routes.GET("/me", append(optionalAuthMiddleware, tokenHandler.GetMe)...)

	// Subscription listing routes use optional auth so they can return an empty
	// list when no LLMInferenceService is deployed (same rationale as /v1/models).
	v1Routes.GET("/subscriptions", append(optionalAuthMiddleware, subscriptionHandler.ListSubscriptions)...)
	v1Routes.GET("/model/:model-id/subscriptions", append(optionalAuthMiddleware, subscriptionHandler.ListSubscriptionsForModel)...)

	// API Key routes use strict auth for mutating operations.
	// Only the search/listing endpoint uses optional auth so it can return
	// an empty result when no LLMInferenceService is deployed (same rationale
	// as /v1/models and /v1/subscriptions).
	strictAuthMiddleware := []gin.HandlerFunc{
		tokenHandler.ExtractVerifiedIdentityOptional(),      //nolint:contextcheck // gin middleware uses c.Request.Context()
		tokenHandler.ExtractUserInfo(token.AuthModeGateway), //nolint:contextcheck // gin middleware uses c.Request.Context()
		middleware.TenantLogger(log, tenantLogCfg),
	}
	apiKeyRoutes := v1Routes.Group("/api-keys", strictAuthMiddleware...)
	apiKeyRoutes.GET("/config", apiKeyHandler.GetAPIKeyConfig)         // Get API key limits
	apiKeyRoutes.POST("", apiKeyHandler.CreateAPIKey)                  // Create hash-based key
	apiKeyRoutes.POST("/bulk-revoke", apiKeyHandler.BulkRevokeAPIKeys) // Bulk revoke keys
	apiKeyRoutes.GET("/:id", apiKeyHandler.GetAPIKey)                  // Get specific key
	apiKeyRoutes.DELETE("/:id", apiKeyHandler.RevokeAPIKey)            // Revoke specific key

	// API key search uses optional auth — returns empty list when no auth context
	v1Routes.POST("/api-keys/search", append(optionalAuthMiddleware, apiKeyHandler.SearchAPIKeys)...)

	// Tenant/Gateway discovery route - authenticated via TokenReview + SubjectAccessReview (system:authenticated)
	tenantHandler := tenant.NewHandler(
		log,
		cluster.DynamicClient,
		cluster.ClientSet.Discovery(),
		cfg.TenantName,
		cfg.GatewayName,
		cfg.GatewayNamespace,
	).WithAITenant(cfg.AITenantName, cfg.AITenantNamespace)
	v1Routes.GET("/tenants",
		tokenHandler.RejectTrustedIdentityHeaders(),       //nolint:contextcheck // gin middleware uses c.Request.Context()
		auth.TenantAuthMiddleware(log, cluster.ClientSet), //nolint:contextcheck // gin middleware uses c.Request.Context()
		tenantHandler.GetTenantInfo)

	// Internal routes used by Authorino remain unauthenticated because they are
	// callbacks from the gateway. Cleanup routes require the dedicated cleanup
	// ServiceAccount token and are additionally restricted by NetworkPolicy.
	internalRoutes := router.Group("/internal/v1")
	internalRoutes.POST("/api-keys/validate", tokenHandler.RejectTrustedIdentityHeaders(), //nolint:contextcheck // gin middleware uses c.Request.Context()
		apiKeyHandler.ValidateAPIKeyHandler)
	cleanupAuth := auth.CleanupAuthMiddleware(log, cluster.ClientSet, "maas-api-cleanup", cfg.Namespace) //nolint:contextcheck // gin middleware uses c.Request.Context()
	internalRoutes.POST("/api-keys/cleanup", cleanupAuth, apiKeyHandler.CleanupExpiredEphemeralKeys)
	internalRoutes.DELETE("/tenants/:tenant/api-keys", cleanupAuth, apiKeyHandler.RevokeTenantAPIKeys)
	internalRoutes.DELETE("/tenants/:tenant/subscriptions/:subscription/api-keys", cleanupAuth, apiKeyHandler.RevokeSubscriptionAPIKeys)
	internalRoutes.POST("/subscriptions/select", tokenHandler.RejectTrustedIdentityHeaders(), //nolint:contextcheck // gin middleware uses c.Request.Context()
		subscriptionHandler.SelectSubscription)

	// Read-only Loki proxy (GET /v1/logs*). Only registered when
	// LOKI_READ_ENDPOINT is configured. The internal route accepts the
	// gateway-verified identity envelope for OIDC callers and Kubernetes
	// TokenReview for OpenShift callers. Legacy gateway identity headers are
	// rejected so direct callers cannot spoof them.
	//
	// Trust boundary: maas-api cannot distinguish an envelope generated by the
	// gateway from one generated by an admitted dashboard workload. NetworkPolicy
	// is the origin control, not cryptographic proof: principals that can create
	// or compromise a pod admitted by that policy can forge an OIDC identity and
	// read logs through this read-only endpoint. Treat pod-creation RBAC in the
	// admitted namespaces as equivalent to gateway trust. External callers cannot
	// exploit that trust because the gateway overwrites the envelope and the
	// public maas-api route does not expose /v1/logs.
	if cfg.LokiReadEndpoint != "" {
		lokiHandler, err := lokiproxy.NewHandler(log, cfg.LokiReadEndpoint, cfg.LokiReadToken, cfg.LokiReadCA, cluster.AdminChecker)
		if err != nil {
			return fmt.Errorf("failed to create Loki proxy handler: %w", err)
		}
		if cfg.LokiReadUseServiceAccountToken && strings.TrimSpace(cfg.LokiReadToken) == "" {
			_, err = lokiHandler.WithServiceAccountTokenPath("/var/run/secrets/kubernetes.io/serviceaccount/token")
			if err != nil {
				return fmt.Errorf("failed to configure Loki proxy service-account token: %w", err)
			}
		}
		lokiHandler.WithScopeOrgID(cfg.LokiReadScopeOrgID)
		lokiAuthMiddleware := []gin.HandlerFunc{
			tokenHandler.RejectLegacyGatewayIdentityHeaders(),               //nolint:contextcheck // gin middleware uses c.Request.Context()
			tokenHandler.ExtractVerifiedIdentityOptional(),                  //nolint:contextcheck // gin middleware uses c.Request.Context()
			tokenHandler.ExtractUserInfo(token.AuthModeGatewayOrKubernetes), //nolint:contextcheck // gin middleware uses c.Request.Context()
			middleware.TenantLogger(log, tenantLogCfg),
		}
		lokiRoutes := v1Routes.Group("", lokiAuthMiddleware...)
		lokiHandler.RegisterRoutes(lokiRoutes) //nolint:contextcheck // gin middleware uses c.Request.Context()
		log.Info("Loki read proxy enabled", "upstream", cfg.LokiReadEndpoint)
	} else {
		log.Info("Loki read proxy disabled: LOKI_READ_ENDPOINT is not set")
	}

	return nil
}

// isLocalhostOrigin reports whether the origin is an http://localhost or
// http://127.0.0.1 address, used by the debug-mode CORS policy to restrict
// cross-origin access to local development only.
// Only plain HTTP is accepted — local dev servers do not use HTTPS.
// (CWE-942 / FIND-Debug-CORS.)
func isLocalhostOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func debugCORSConfig() cors.Config {
	return cors.Config{
		AllowMethods:     []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"Authorization", "Content-Type", "Accept"},
		ExposeHeaders:    []string{"Content-Type"},
		AllowOriginFunc:  isLocalhostOrigin,
		AllowCredentials: false,
		MaxAge:           12 * time.Hour,
	}
}

// setupTLSProfile fetches the OpenShift cluster TLS security profile and starts
// a watcher that cancels the context on profile changes. Returns the profile's
// minVersion and cipherSuites for use in buildTLSConfig. When both API and
// metrics HTTPS are disabled, returns zero values so flag-based defaults apply.
//
// Watcher create and cache-sync failures fail closed so the process cannot
// serve with a stale cluster TLS profile. Transient fetch errors still fall
// back to Intermediate defaults (with the watcher registered to self-heal).
func setupTLSProfile(ctx context.Context, log *logger.Logger, cfg *config.Config, restConfig *rest.Config, cancel context.CancelFunc) (uint16, []uint16, error) {
	if !cfg.Secure && !cfg.MetricsSecure {
		return 0, nil, nil
	}
	if restConfig == nil {
		return 0, nil, errors.New("HTTPS is enabled but Kubernetes REST configuration is unavailable")
	}

	settings, watchSettings, fetchErr := fetchTLSSettingsWithRetry(ctx, log, restConfig)
	if fetchErr != nil {
		return 0, nil, fetchErr
	}
	profile := settings.AppliedProfile()

	log.Info("Using cluster TLS security profile",
		"configuredType", string(settings.Profile.Type),
		"appliedType", string(profile.Type),
		"minTLSVersion", profile.MinTLSVersion,
		"tlsAdherence", settings.Adherence)

	profileMinVersion, profileCipherSuites, unsupported, err := tlsprofile.TLSConfigFromProfile(profile)
	if err != nil {
		return 0, nil, fmt.Errorf("applying cluster TLS profile: %w", err)
	}
	if len(unsupported) > 0 {
		log.Warn("TLS profile contains ciphers not supported by this Go version (ignored)",
			"unsupportedCiphers", unsupported)
	}

	if watchSettings {
		watcher, watchErr := newTLSProfileWatcher(restConfig, settings, func(oldSettings, newSettings tlsprofile.Settings) {
			log.Info("TLS security profile or adherence policy changed, initiating graceful shutdown to reload",
				"oldType", string(oldSettings.Profile.Type), "newType", string(newSettings.Profile.Type),
				"oldAdherence", oldSettings.Adherence, "newAdherence", newSettings.Adherence)
			cancel()
		})
		if watchErr != nil {
			return 0, nil, fmt.Errorf("unable to create TLS profile watcher: %w", watchErr)
		}
		if err := watcher.Start(ctx.Done()); err != nil {
			return 0, nil, fmt.Errorf("TLS profile watcher failed to sync: %w", err)
		}
	}

	return profileMinVersion, profileCipherSuites, nil
}

// fetchTLSSettingsWithRetry attempts to fetch the OpenShift TLS security profile
// and adherence policy.
// The platform is determined via API discovery first: when config.openshift.io is
// not served (non-OpenShift), returns watchSettings=false with nil error without
// requesting the profile at all — a direct request for an unserved group can fail
// with 404 or 403 depending on cluster specifics, so its error must not be used to
// detect the platform. Authorization errors are returned to the caller: against a
// group discovery confirmed as served they indicate missing RBAC; when discovery
// failed the platform is unknown, since an unserved group also answers 403. Other
// transient errors are retried a few times before logging and returning the default
// Intermediate profile with watchSettings=true, allowing the watcher to self-heal
// when the API recovers.
func fetchTLSSettingsWithRetry(ctx context.Context, log *logger.Logger, restConfig *rest.Config) (tlsprofile.Settings, bool, error) {
	discoveryCtx, discoveryCancel := context.WithTimeout(ctx, tlsProfileFetchTimeout)
	available, discoveryErr := configAPIAvailable(discoveryCtx, restConfig)
	discoveryCancel()
	if discoveryErr != nil {
		// Discovery itself failed (e.g. transient apiserver unavailability).
		// Fall back to probing the profile directly; IsAPIUnavailable still
		// recognizes an unserved group from the probe error.
		log.Info("API discovery failed, probing the cluster TLS profile directly", "error", discoveryErr)
	} else if !available {
		log.Info("config.openshift.io API group not served, using default Intermediate TLS profile " +
			"(expected on non-OpenShift clusters)")
		return tlsprofile.DefaultSettings(), false, nil
	}

	var lastErr error
	for attempt := range tlsProfileFetchMaxRetries {
		fetchCtx, fetchCancel := context.WithTimeout(ctx, tlsProfileFetchTimeout)
		settings, err := fetchClusterTLSSettings(fetchCtx, restConfig)
		fetchCancel()

		if err == nil {
			return settings, true, nil
		}

		if tlsprofile.IsAPIUnavailable(err) {
			log.Info("config.openshift.io API not available, using default Intermediate TLS profile "+
				"(expected on non-OpenShift clusters)", "error", err)
			return tlsprofile.DefaultSettings(), false, nil
		}

		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			// Preserve the authorization error instead of retrying into a watcher
			// whose informer can never sync. A 403 only proves missing RBAC when
			// discovery confirmed the group is served; otherwise the group may be
			// unserved (authorization is evaluated before routing).
			if discoveryErr != nil {
				return tlsprofile.DefaultSettings(), false, fmt.Errorf(
					"cannot determine whether config.openshift.io is served: API discovery failed (%w) "+
						"and the cluster TLS profile request was denied: %w", discoveryErr, err)
			}
			return tlsprofile.DefaultSettings(), false, fmt.Errorf(
				"cluster TLS profile is not readable: config.openshift.io is served, access is denied; check maas-api RBAC: %w",
				err)
		}
		if tlsprofile.IsProfileValidationError(err) {
			return tlsprofile.DefaultSettings(), false, fmt.Errorf("invalid cluster TLS profile: %w", err)
		}

		lastErr = err
		if attempt < tlsProfileFetchMaxRetries-1 {
			log.Info("Transient error fetching cluster TLS profile, retrying",
				"error", err, "attempt", attempt+1, "maxRetries", tlsProfileFetchMaxRetries)
			select {
			case <-ctx.Done():
				return tlsprofile.DefaultSettings(), false, ctx.Err()
			case <-time.After(tlsProfileRetryDelay):
			}
		}
	}

	log.Info("Failed to fetch cluster TLS profile after retries, using default Intermediate TLS profile",
		"error", lastErr)
	return tlsprofile.DefaultSettings(), true, nil
}
