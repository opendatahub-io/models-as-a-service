package models

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

// Transport settings for the client initialized at startup.
const (
	httpMaxIdleConns          = 100
	httpIdleConnTimeout       = 90 * time.Second
	maxDiscoveryConcurrency   = 10
	defaultAccessCheckTimeout = 15 * time.Second
)

// kubeServiceAccountCAPath is the path to the Kubernetes service account CA certificate.
// This CA is used to validate TLS certificates for cluster-internal services.
const kubeServiceAccountCAPath = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"

// Manager filters authorized models by the readiness reported on MaaSModelRef.
type Manager struct {
	logger              *logger.Logger
	httpClient          *http.Client
	accessCheckTimeout  time.Duration
	gatewayInternalHost string
}

// NewManager initializes the manager and its TLS client at startup.
// FilterModelsByAccess uses the supplied model metadata without calling the client.
func NewManager(
	log *logger.Logger,
	accessCheckTimeoutSeconds int,
	gatewayInternalHost string,
	enableHTTP2 bool,
	profileMinVersion uint16,
	profileCipherSuites []uint16,
) (*Manager, error) {
	if log == nil {
		return nil, errors.New("log is required")
	}
	timeout := defaultAccessCheckTimeout
	if accessCheckTimeoutSeconds > 0 {
		timeout = time.Duration(accessCheckTimeoutSeconds) * time.Second
	}

	tlsConfig, err := BuildClusterTLSConfigFromPath(log, kubeServiceAccountCAPath, enableHTTP2, profileMinVersion, profileCipherSuites)
	if err != nil {
		return nil, fmt.Errorf("failed to build TLS config: %w", err)
	}

	transport := &http.Transport{
		TLSClientConfig:     tlsConfig,
		MaxIdleConns:        httpMaxIdleConns,
		MaxIdleConnsPerHost: maxDiscoveryConcurrency,
		IdleConnTimeout:     httpIdleConnTimeout,
	}

	if gatewayInternalHost != "" {
		dialer := &net.Dialer{}
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				port = "443"
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(gatewayInternalHost, port))
		}
	}

	return &Manager{
		logger:              log,
		accessCheckTimeout:  timeout,
		gatewayInternalHost: gatewayInternalHost,
		httpClient: &http.Client{
			Transport: transport,
		},
	}, nil
}

// BuildClusterTLSConfig creates a TLS config for cluster-internal communication using
// the default Kubernetes service account CA path. It is a convenience wrapper around
// BuildClusterTLSConfigFromPath.
func BuildClusterTLSConfig(log *logger.Logger) (*tls.Config, error) {
	return BuildClusterTLSConfigFromPath(log, kubeServiceAccountCAPath, false, 0, nil)
}

// BuildClusterTLSConfigFromPath creates a TLS config for cluster-internal communication.
// It starts with the system root CAs and appends the CA certificate at caPath when present.
// profileMinVersion and profileCipherSuites come from the cluster TLS security profile when set.
// This ensures both public CAs and cluster CAs are trusted, supporting endpoints with
// publicly-trusted certificates as well as cluster-internal services.
//
// If caPath does not exist, system root CAs are used alone (development/out-of-cluster mode).
// If caPath exists but cannot be read or parsed, an error is returned to prevent insecure fallback.
func BuildClusterTLSConfigFromPath(log *logger.Logger, caPath string, enableHTTP2 bool, profileMinVersion uint16, profileCipherSuites []uint16) (*tls.Config, error) {
	if log == nil {
		return nil, errors.New("log is required")
	}

	caCertPool, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("failed to load system certificate pool: %w", err)
	}

	caCert, err := os.ReadFile(caPath)
	if err != nil {
		if os.IsNotExist(err) {
			log.Debug("Kubernetes service account CA not found, using system root CAs only",
				"path", caPath)
		} else {
			return nil, fmt.Errorf("failed to read CA certificate: %w", err)
		}
	} else {
		if !caCertPool.AppendCertsFromPEM(caCert) {
			return nil, errors.New("failed to parse Kubernetes service account CA certificate")
		}
		log.Debug("Using system root CAs with Kubernetes service account CA appended",
			"path", caPath)
	}

	tlsCfg := &tls.Config{
		RootCAs:    caCertPool,
		MinVersion: tls.VersionTLS12,
	}
	if profileMinVersion > 0 {
		tlsCfg.MinVersion = profileMinVersion
	}
	if len(profileCipherSuites) > 0 {
		tlsCfg.CipherSuites = profileCipherSuites
	}
	if enableHTTP2 {
		tlsCfg.NextProtos = []string{"h2", "http/1.1"}
	}
	return tlsCfg, nil
}

// FilterModelsByAccess keeps ready models of supported kinds. Callers must
// restrict the input to models the caller's subscriptions and policies allow.
func (m *Manager) FilterModelsByAccess(ctx context.Context, models []Model, _ string, _ string) []Model {
	if len(models) == 0 {
		return models
	}

	log := m.logger.WithContext(ctx)
	log.Debug("FilterModelsByAccess: filtering models by readiness", "count", len(models))
	// Initialize to empty slice (not nil) so JSON marshals as [] instead of null.
	out := make([]Model, 0, len(models))
	for _, model := range models {
		switch model.Kind {
		case kindExternalModel:
			// ExternalModel endpoints require the provider API key injected by IPP;
			// probing is not possible with the user's MaaS token.
			if model.Ready {
				log.Debug("FilterModelsByAccess: including ExternalModel (no probe)", "id", model.ID)
				out = append(out, model)
			} else {
				log.Debug("FilterModelsByAccess: skipping ExternalModel (not ready)", "id", model.ID)
			}
		case kindLLMISvc, kindLLMISvcAlternate, "":
			// Both kindLLMISvc ("llmisvc") and kindLLMISvcAlternate ("LLMInferenceService") are
			// valid values for MaaSModelRef spec.modelRef.kind; empty defaults to kindLLMISvc.
			if model.Ready {
				log.Debug("FilterModelsByAccess: including LLMInferenceService (no probe)", "id", model.ID)
				out = append(out, model)
			} else {
				log.Debug("FilterModelsByAccess: skipping LLMInferenceService (not ready)", "id", model.ID)
			}
		default:
			log.Debug("FilterModelsByAccess: skipping model with unknown kind", "id", model.ID, "kind", model.Kind)
		}
	}
	log.Debug("FilterModelsByAccess: complete", "input", len(models), "accessible", len(out))
	return out
}
