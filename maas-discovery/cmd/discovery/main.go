package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/auth"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/cache"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/cert"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/handler"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/metrics"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/middleware"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/tlsprofile"
)

const (
	shutdownTimeout           = 15 * time.Second
	tlsProfileFetchMaxRetries = 3
	tlsProfileFetchTimeout    = 10 * time.Second
	tlsProfileFetchRetryDelay = 2 * time.Second
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal error", "error", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8443", "listen address")
	metricsAddr := flag.String("metrics-addr", ":9090", "listen address for the Prometheus metrics endpoint (cluster-internal); empty disables")
	metricsSecureFlag := flag.Bool("metrics-secure", true, "serve metrics over HTTPS with kube authn/authz (TokenReview + SubjectAccessReview for GET /metrics)")
	metricsCertDir := flag.String("metrics-cert-dir", "/tmp/k8s-metrics-server/metrics-certs",
		"directory containing tls.crt/tls.key for the metrics server (OpenShift service-ca mount)")
	tlsCert := flag.String("tls-cert", "", "path to TLS certificate file")
	tlsKey := flag.String("tls-key", "", "path to TLS key file")
	selfSigned := flag.Bool("self-signed", false, "generate a self-signed certificate for development")
	kubeconfig := flag.String("kubeconfig", "", "path to kubeconfig file (out-of-cluster only)")
	tenantNamespace := flag.String("aitenant-namespace", "ai-tenants", "namespace where AITenant CRs are created")
	gatewayNamespace := flag.String("gateway-namespace", "openshift-ingress", "namespace of Gateway resources")
	logLevel := flag.String("log-level", "info", "log level: debug, info, warn, error")
	authCacheTTL := flag.Duration("auth-cache-ttl", 30*time.Second, "TTL for cached successful token auth decisions; 0 disables caching")
	authCacheNegativeTTL := flag.Duration("auth-cache-negative-ttl", 2*time.Second, "TTL for cached rejected token auth decisions")
	authCacheMaxEntries := flag.Int("auth-cache-max-entries", 8192, "maximum cached token auth decisions (LRU eviction)")
	flag.Parse()

	// Validate the auth cache flags here rather than letting NewReviewCache
	// panic after the informer sync: a bad value should fail fast, before
	// anything starts.
	if *authCacheTTL < 0 {
		return fmt.Errorf("--auth-cache-ttl must not be negative: %s", *authCacheTTL)
	}
	if *authCacheTTL > 0 && *authCacheNegativeTTL <= 0 {
		return fmt.Errorf("--auth-cache-negative-ttl must be positive when caching is enabled: %s", *authCacheNegativeTTL)
	}
	if *authCacheTTL > 0 && *authCacheMaxEntries <= 0 {
		return fmt.Errorf("--auth-cache-max-entries must be positive when caching is enabled: %d", *authCacheMaxEntries)
	}

	level, err := parseLogLevel(*logLevel)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	m := metrics.New()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	restConfig, restErr := getRestConfig(*kubeconfig)
	if restErr != nil {
		if *kubeconfig != "" {
			return fmt.Errorf("loading kubeconfig %s: %w", *kubeconfig, restErr)
		}
		log.Warn("no kubeconfig available, using stub cache and default TLS profile for development", "error", restErr)
	}

	profileMinVersion, profileCipherSuites, err := setupTLSProfile(ctx, log, restConfig, cancel)
	if err != nil {
		return fmt.Errorf("setting up TLS profile: %w", err)
	}

	tlsConfig, err := buildTLSConfig(*tlsCert, *tlsKey, *selfSigned, profileMinVersion, profileCipherSuites)
	if err != nil {
		return fmt.Errorf("configuring TLS: %w", err)
	}

	tc, err := buildCache(ctx, log, restConfig, *tenantNamespace, *gatewayNamespace, m)
	if err != nil {
		return fmt.Errorf("creating cache: %w", err)
	}

	h := handler.NewWithLogger(tc, log)

	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	if err := engine.SetTrustedProxies(nil); err != nil {
		return fmt.Errorf("setting trusted proxies: %w", err)
	}
	// Prometheus must be registered before gin.Recovery so it wraps it: a
	// handler panic unwinds through Recovery before the metrics middleware's
	// post-handler code runs, so registering it after would never record
	// panics as 500s.
	engine.Use(middleware.Prometheus(m))
	engine.Use(gin.Recovery())
	engine.Use(middleware.RequestID())
	engine.Use(middleware.AccessLogger(log))

	var authMiddleware []gin.HandlerFunc
	var metricsKubeClient kubernetes.Interface
	if restConfig != nil {
		kubeClient, clientErr := kubernetes.NewForConfig(restConfig)
		if clientErr != nil {
			return fmt.Errorf("creating kubernetes client for auth: %w", clientErr)
		}
		metricsKubeClient = kubeClient
		reviewer := auth.NewTokenReviewer(log, kubeClient, *tenantNamespace)
		cachedReviewer := auth.NewReviewCache(reviewer, auth.ReviewCacheOptions{
			TTL:         *authCacheTTL,
			NegativeTTL: *authCacheNegativeTTL,
			MaxEntries:  *authCacheMaxEntries,
		})
		// Connect the auth-cache effectiveness metrics (RHAI-90736) to the
		// review cache shipped in #1921. Until this call the metrics are
		// absent from the endpoint rather than reporting misleading zeros.
		m.RegisterAuthCacheStats(func() metrics.AuthCacheStats {
			s := cachedReviewer.Stats()
			return metrics.AuthCacheStats{Hits: s.Hits, Misses: s.Misses, Evictions: s.Evictions}
		})
		authMiddleware = append(authMiddleware, auth.TokenReviewMiddleware(log, cachedReviewer))
	}
	h.RegisterRoutes(engine, authMiddleware...)

	srv := newServer(*addr, engine, tlsConfig)

	// The metrics endpoint serves on a separate cluster-internal port that is
	// never attached to the tenant-facing gateway route. Secure by default:
	// HTTPS with the service-ca certificate plus TokenReview/SAR authn/authz,
	// matching the maas-api convention. Without a cluster connection (local
	// development) it falls back to plain HTTP with a warning.
	var metricsSrv *http.Server
	metricsSecure := *metricsSecureFlag
	if *metricsAddr != "" {
		if metricsSecure && restConfig == nil {
			log.Warn("no cluster connection available, serving metrics over plain HTTP without authentication (development only)")
			metricsSecure = false
		}
		metricsSrv = newMetricsServer(log, m, metrics.ServerOptions{
			Addr:         *metricsAddr,
			Secure:       metricsSecure,
			CertDir:      *metricsCertDir,
			KubeClient:   metricsKubeClient,
			Log:          log,
			MinVersion:   profileMinVersion,
			CipherSuites: profileCipherSuites,
		})
	}

	errCh := make(chan error, 2)
	go func() {
		log.Info("starting discovery service", "addr", *addr)
		if serr := srv.ListenAndServeTLS("", ""); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- serr
		}
	}()
	if metricsSrv != nil {
		go func() {
			log.Info("starting metrics endpoint", "addr", *metricsAddr, "secure", metricsSecure)
			var serr error
			if metricsSecure {
				serr = metricsSrv.ListenAndServeTLS("", "")
			} else {
				serr = metricsSrv.ListenAndServe()
			}
			// Observability must never take down the tenant API: a metrics
			// server failure (e.g. port conflict) is logged and dropped
			// rather than propagated to the main error channel.
			if serr != nil && !errors.Is(serr, http.ErrServerClosed) {
				log.Error("metrics server failed, continuing without metrics", "error", serr)
			}
		}()
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-quit:
		log.Info("shutting down", "signal", sig.String())
	case err := <-errCh:
		return fmt.Errorf("server error: %w", err)
	case <-ctx.Done():
		log.Info("context cancelled, shutting down")
	}

	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown error: %w", err)
	}
	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("metrics shutdown error: %w", err)
		}
	}
	log.Info("server stopped")
	return nil
}

// newMetricsServer builds the metrics server, degrading to nil (metrics
// disabled) instead of failing startup: the tenant API must not become
// unavailable because observability cannot be served — e.g. when the
// deployment does not yet mount the service-ca certificate. The failure is
// logged at error level so a missing metrics endpoint stays visible.
func newMetricsServer(log *slog.Logger, m *metrics.Metrics, opts metrics.ServerOptions) *http.Server {
	srv, err := m.NewServer(opts)
	if err != nil {
		log.Error("unable to start metrics server, continuing without metrics",
			"error", err, "addr", opts.Addr, "secure", opts.Secure)
		return nil
	}
	return srv
}

func newServer(addr string, handler http.Handler, tlsConfig *tls.Config) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	if tlsConfig != nil && !slices.Contains(tlsConfig.NextProtos, "h2") {
		disableHTTP2(srv)
	}
	return srv
}

// disableHTTP2 prevents net/http from running its HTTP/2 setup on a server
// whose TLS configuration cannot serve it. NextProtos alone is not enough:
// ListenAndServeTLS runs the HTTP/2 startup check before applying ALPN, and
// that check rejects TLS 1.2 cipher lists without an ECDHE AES-128-GCM suite.
func disableHTTP2(srv *http.Server) {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv.Protocols = protocols
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid --log-level %q: use debug, info, warn, or error", raw)
	}
}

//nolint:ireturn // returns Stub or InformerCache depending on environment
func buildCache(ctx context.Context, log *slog.Logger, restConfig *rest.Config, tenantNS, gatewayNS string, m *metrics.Metrics) (cache.TenantCache, error) {
	if restConfig == nil {
		return cache.NewStub(), nil
	}

	ic, err := cache.NewInformerCache(cache.InformerCacheOptions{
		RestConfig:       restConfig,
		TenantNamespace:  tenantNS,
		GatewayNamespace: gatewayNS,
		Log:              log,
		Metrics:          m,
	})
	if err != nil {
		return nil, fmt.Errorf("creating informer cache: %w", err)
	}

	if err := ic.Start(ctx); err != nil {
		return nil, fmt.Errorf("starting informer cache: %w", err)
	}

	return ic, nil
}

func getRestConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return clientcmd.BuildConfigFromFlags("", clientcmd.RecommendedHomeFile)
	}
	return cfg, nil
}

func buildTLSConfig(certFile, keyFile string, selfSigned bool, profileMinVersion uint16, profileCipherSuites []uint16) (*tls.Config, error) {
	var tlsCert tls.Certificate
	var err error

	switch {
	case certFile != "" && keyFile != "":
		tlsCert, err = tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("loading TLS certificate: %w", err)
		}
	case selfSigned:
		tlsCert, err = cert.Generate("maas-discovery")
		if err != nil {
			return nil, fmt.Errorf("generating self-signed certificate: %w", err)
		}
	default:
		return nil, errors.New("TLS is required: provide --tls-cert and --tls-key, or use --self-signed for development")
	}

	minVersion := profileMinVersion
	if minVersion == 0 {
		minVersion = tls.VersionTLS12
	}

	cfg := &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		MinVersion:   minVersion,
		NextProtos:   tlsNextProtos(minVersion, profileCipherSuites),
	}
	if len(profileCipherSuites) > 0 {
		cfg.CipherSuites = profileCipherSuites
	}

	return cfg, nil
}

func tlsNextProtos(minVersion uint16, cipherSuites []uint16) []string {
	if minVersion < tls.VersionTLS12 {
		return []string{"http/1.1"}
	}
	// TLS 1.3 and an empty TLS 1.2 cipher list both use Go's defaults, which
	// include an HTTP/2-eligible ECDHE AES-128-GCM suite.
	if minVersion >= tls.VersionTLS13 || len(cipherSuites) == 0 {
		return []string{"h2", "http/1.1"}
	}
	for _, id := range cipherSuites {
		// Go's net/http requires an ECDHE AES-128-GCM suite for HTTP/2;
		// RSA key exchange suites do not qualify.
		if id == tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 ||
			id == tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256 {
			return []string{"h2", "http/1.1"}
		}
	}
	return []string{"http/1.1"}
}

func setupTLSProfile(ctx context.Context, log *slog.Logger, restConfig *rest.Config, cancel context.CancelFunc) (uint16, []uint16, error) {
	if restConfig == nil {
		return 0, nil, nil
	}

	settings, watchSettings, fetchErr := fetchTLSSettingsWithRetry(ctx, log, restConfig)
	if fetchErr != nil {
		return 0, nil, fetchErr
	}
	profile := settings.AppliedProfile()

	log.Info("using cluster TLS security profile",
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
		watcher, watchErr := tlsprofile.NewWatcher(restConfig, settings, func(oldSettings, newSettings tlsprofile.Settings) {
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

func fetchTLSSettingsWithRetry(ctx context.Context, log *slog.Logger, restConfig *rest.Config) (tlsprofile.Settings, bool, error) {
	var lastErr error
	for attempt := range tlsProfileFetchMaxRetries {
		fetchCtx, fetchCancel := context.WithTimeout(ctx, tlsProfileFetchTimeout)
		settings, err := tlsprofile.FetchTLSSettings(fetchCtx, restConfig)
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
			return tlsprofile.DefaultSettings(), false, fmt.Errorf(
				"cluster TLS profile is not readable (check the maas-discovery RBAC): %w", err)
		}
		if tlsprofile.IsProfileValidationError(err) {
			return tlsprofile.DefaultSettings(), false, fmt.Errorf("invalid cluster TLS profile: %w", err)
		}

		lastErr = err
		if attempt < tlsProfileFetchMaxRetries-1 {
			log.Info("transient error fetching cluster TLS profile, retrying",
				"error", err, "attempt", attempt+1, "maxRetries", tlsProfileFetchMaxRetries)
			select {
			case <-ctx.Done():
				return tlsprofile.DefaultSettings(), false, ctx.Err()
			case <-time.After(tlsProfileFetchRetryDelay):
			}
		}
	}

	log.Info("failed to fetch cluster TLS profile after retries, using default Intermediate profile",
		"error", lastErr)
	return tlsprofile.DefaultSettings(), true, nil
}
