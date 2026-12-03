package metrics_test

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/cert"
	"github.com/opendatahub-io/models-as-a-service/maas-discovery/internal/metrics"
)

// fakeAuthzClient returns a clientset whose TokenReview authenticates the
// given user and whose SubjectAccessReview allows GET /metrics only when
// allow is true.
func fakeAuthzClient(username string, allow bool) *kubefake.Clientset {
	client := kubefake.NewSimpleClientset()
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.TokenReview{
			Status: authv1.TokenReviewStatus{
				Authenticated: username != "",
				User: authv1.UserInfo{
					Username: username,
					Groups:   []string{"system:authenticated"},
				},
			},
		}, nil
	})
	client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authzv1.SubjectAccessReview{
			Status: authzv1.SubjectAccessReviewStatus{Allowed: allow},
		}, nil
	})
	return client
}

func writeTestCerts(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	tlsCert, err := cert.Generate("maas-discovery-metrics-test")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), encodePEMCert(tlsCert), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), encodePEMKey(tlsCert), 0o600))
	return dir
}

// certPoolFor returns a trust pool containing exactly the certificate
// currently on disk in dir.
func certPoolFor(t *testing.T, dir string) *x509.CertPool {
	t.Helper()
	pemCert, err := os.ReadFile(filepath.Join(dir, "tls.crt"))
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(pemCert))
	return pool
}

// metricsClient returns an HTTPS client that trusts exactly the certificate
// currently on disk in dir — the same trust model a real scraper has, so the
// tests verify the served certificate rather than bypassing verification.
func metricsClient(t *testing.T, dir string) *http.Client {
	t.Helper()
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: certPoolFor(t, dir), ServerName: "localhost"},
	}}
}

func TestNewServer_SecureRequiresKubeClientAndCertDir(t *testing.T) {
	m := metrics.New()

	_, err := m.NewServer(metrics.ServerOptions{Addr: ":0", Secure: true})
	require.ErrorContains(t, err, "kubernetes client")

	_, err = m.NewServer(metrics.ServerOptions{Addr: ":0", Secure: true, KubeClient: fakeAuthzClient("scraper", true)})
	assert.ErrorContains(t, err, "cert dir")
}

func TestNewServer_SecureServesMetricsOverTLSWithAuthz(t *testing.T) {
	m := metrics.New()
	m.SetInformerSynced(metrics.ResourceAITenants, true)

	dir := writeTestCerts(t)
	srv, err := m.NewServer(metrics.ServerOptions{
		Addr:       "127.0.0.1:0",
		Secure:     true,
		CertDir:    dir,
		KubeClient: fakeAuthzClient("scraper", true),
	})
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go srv.ServeTLS(ln, "", "") //nolint:errcheck // test server

	url := "https://" + ln.Addr().String() + "/metrics"
	client := metricsClient(t, dir)

	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer scraper-token")

	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "discovery_informer_synced")
}

func TestMetricsAuthFilter(t *testing.T) {
	m := metrics.New()

	cases := []struct {
		name       string
		client     *kubefake.Clientset
		authHeader string
		wantCode   int
	}{
		{
			name:       "no bearer token",
			client:     fakeAuthzClient("scraper", true),
			authHeader: "",
			wantCode:   http.StatusUnauthorized,
		},
		{
			name:       "token not authenticated",
			client:     fakeAuthzClient("", true),
			authHeader: "Bearer bad-token",
			wantCode:   http.StatusUnauthorized,
		},
		{
			name:       "authenticated but not authorized",
			client:     fakeAuthzClient("scraper", false),
			authHeader: "Bearer scraper-token",
			wantCode:   http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := m.NewServer(metrics.ServerOptions{
				Addr:       "127.0.0.1:0",
				Secure:     true,
				CertDir:    writeTestCerts(t),
				KubeClient: tc.client,
			})
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodGet, "https://127.0.0.1/metrics", nil)
			require.NoError(t, err)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}

			// Route directly through the server handler to avoid port
			// allocation for each subtest.
			w := httptest.NewRecorder()
			srv.Handler.ServeHTTP(w, req)
			assert.Equal(t, tc.wantCode, w.Code)
		})
	}
}

func TestMetricsAuthFilter_FailsClosedOnAPIError(t *testing.T) {
	m := metrics.New()

	client := kubefake.NewSimpleClientset()
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, assert.AnError
	})

	srv, err := m.NewServer(metrics.ServerOptions{
		Addr:       "127.0.0.1:0",
		Secure:     true,
		CertDir:    writeTestCerts(t),
		KubeClient: client,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer some-token")
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestMetricsAuthFilter_AuthorizesNonResourceURLGet(t *testing.T) {
	client := kubefake.NewSimpleClientset()
	var sarSeen *authzv1.SubjectAccessReview
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authv1.TokenReview{
			Status: authv1.TokenReviewStatus{
				Authenticated: true,
				User: authv1.UserInfo{
					Username: "scraper",
					UID:      "scraper-uid",
					Groups:   []string{"system:authenticated", "scraper-group"},
					Extra: map[string]authv1.ExtraValue{
						"authentication.kubernetes.io/credential-id": {"JTI=abc"},
					},
				},
			},
		}, nil
	})
	client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj, ok := action.(k8stesting.CreateAction).GetObject().(*authzv1.SubjectAccessReview)
		if ok {
			sarSeen = obj
		}
		return true, &authzv1.SubjectAccessReview{
			Status: authzv1.SubjectAccessReviewStatus{Allowed: true},
		}, nil
	})

	m := metrics.New()
	srv, err := m.NewServer(metrics.ServerOptions{
		Addr:       "127.0.0.1:0",
		Secure:     true,
		CertDir:    writeTestCerts(t),
		KubeClient: client,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scraper-token")
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	require.NotNil(t, sarSeen)
	nra := sarSeen.Spec.NonResourceAttributes
	require.NotNil(t, nra)
	assert.Equal(t, "/metrics", nra.Path)
	assert.Equal(t, "get", nra.Verb)
	// The SAR must carry the complete authenticated identity: Kubernetes
	// authorization can consider UID and Extra, so dropping them can
	// produce a decision that disagrees with the token's real identity.
	assert.Equal(t, "scraper", sarSeen.Spec.User)
	assert.Equal(t, "scraper-uid", sarSeen.Spec.UID)
	assert.Equal(t, []string{"system:authenticated", "scraper-group"}, sarSeen.Spec.Groups)
	assert.Equal(t, authzv1.ExtraValue{"JTI=abc"}, sarSeen.Spec.Extra["authentication.kubernetes.io/credential-id"])
}

// TestMetricsAuthFilter_RejectsNonGET: scrapers only GET; other methods are
// rejected by the mux with 405 before any TokenReview/SAR is spent.
func TestMetricsAuthFilter_RejectsNonGET(t *testing.T) {
	client := fakeAuthzClient("scraper", true)
	m := metrics.New()
	srv, err := m.NewServer(metrics.ServerOptions{
		Addr:       "127.0.0.1:0",
		Secure:     true,
		CertDir:    writeTestCerts(t),
		KubeClient: client,
	})
	require.NoError(t, err)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "/metrics", nil)
		req.Header.Set("Authorization", "Bearer scraper-token")
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code, "%s must be rejected", method)
	}

	actions := client.Actions()
	for _, a := range actions {
		assert.NotContains(t, []string{"tokenreviews", "subjectaccessreviews"}, a.GetResource().Resource,
			"non-GET methods must not spend TokenReview/SAR calls")
	}
}

// writeCertPair writes a freshly generated self-signed certificate pair
// into dir, overwriting any previous pair (used to simulate rotation).
func writeCertPair(t *testing.T, dir, instance string) {
	t.Helper()
	tlsCert, err := cert.Generate(instance)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), encodePEMCert(tlsCert), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), encodePEMKey(tlsCert), 0o600))
}

// TestNewServer_AES256OnlyTLS12DisablesHTTP2: an AES-256-only TLS 1.2
// profile has no HTTP/2-eligible cipher suite (Go requires ECDHE AES-128
// GCM), so the server must disable HTTP/2 and still serve scrapes over
// HTTP/1.1 — regression test for the metrics-server TLS negotiation.
func TestNewServer_AES256OnlyTLS12DisablesHTTP2(t *testing.T) {
	m := metrics.New()
	m.SetInformerSynced(metrics.ResourceAITenants, true)

	dir := writeTestCerts(t)
	srv, err := m.NewServer(metrics.ServerOptions{
		Addr:         "127.0.0.1:0",
		Secure:       true,
		CertDir:      dir,
		KubeClient:   fakeAuthzClient("scraper", true),
		MinVersion:   tls.VersionTLS12,
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384},
	})
	require.NoError(t, err)
	require.NotNil(t, srv.Protocols, "HTTP/2 must be explicitly disabled")
	assert.False(t, srv.Protocols.HTTP2())
	assert.Equal(t, []string{"http/1.1"}, srv.TLSConfig.NextProtos)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go srv.ServeTLS(ln, "", "") //nolint:errcheck // test server

	// TLS 1.2 client: the profile's cipher list only constrains TLS 1.2
	// (a 1.3 handshake would pick 1.3 suites), so the regression is
	// exercised by a client offering exactly the profile's floor.
	tls12Client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{ //nolint:gosec // G402: test-only, pins the client to the profile's TLS 1.2 floor
			RootCAs:    certPoolFor(t, dir),
			ServerName: "localhost",
			MaxVersion: tls.VersionTLS12,
		},
	}}
	req, err := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+"/metrics", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer scraper-token")

	resp, err := tls12Client.Do(req)
	require.NoError(t, err, "AES-256-only TLS 1.2 profile must not break serving")
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "HTTP/1.1", resp.Proto, "HTTP/2 must not be negotiated")
	assert.Equal(t, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384, resp.TLS.CipherSuite)
	assert.Equal(t, uint16(tls.VersionTLS12), resp.TLS.Version)
}

// TestNewServer_CertRotationServedWithoutRestart: the lazy certificate
// loader must serve a replaced certificate on subsequent handshakes — a
// loader that cached after the first successful handshake would fail this.
func TestNewServer_CertRotationServedWithoutRestart(t *testing.T) {
	m := metrics.New()
	m.SetInformerSynced(metrics.ResourceAITenants, true)

	dir := t.TempDir()
	writeCertPair(t, dir, "maas-discovery-metrics-original")
	srv, err := m.NewServer(metrics.ServerOptions{
		Addr:       "127.0.0.1:0",
		Secure:     true,
		CertDir:    dir,
		KubeClient: fakeAuthzClient("scraper", true),
	})
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go srv.ServeTLS(ln, "", "") //nolint:errcheck // test server

	url := "https://" + ln.Addr().String() + "/metrics"
	// The original certificate's trust pool, kept so fresh clients can be
	// built after the rotation (http.Transport pools connections, so a new
	// handshake — and thus the rotated certificate — is only seen by a
	// client that did not reuse the pre-rotation connection).
	originalPool := certPoolFor(t, dir)
	trustPool := func(pool *x509.CertPool) *http.Client {
		return &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"},
		}}
	}

	scrape := func(client *http.Client) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer scraper-token")
		return client.Do(req)
	}

	resp, err := scrape(trustPool(originalPool))
	require.NoError(t, err)
	resp.Body.Close()

	// Service-ca rotates the serving certificate: the pair on disk is
	// replaced. The next handshake must present the new certificate.
	writeCertPair(t, dir, "maas-discovery-metrics-rotated")

	resp, err = scrape(trustPool(certPoolFor(t, dir)))
	require.NoError(t, err, "the rotated certificate must be served without a restart")
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// A fresh client trusting only the original certificate now fails the
	// handshake, proving the served certificate actually changed.
	resp, err = scrape(trustPool(originalPool))
	require.Error(t, err, "the original certificate must no longer be served")
	if resp != nil {
		resp.Body.Close()
	}
}

// encodePEMCert/encodePEMKey serialize the in-memory certificate to the PEM
// bytes the cert loader expects on disk.
func encodePEMCert(c tls.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})
}

func encodePEMKey(c tls.Certificate) []byte {
	der, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// TestNewServer_SecureStartsWithoutCert: the service-ca Secret can appear
// after the pod starts (the cert volume is optional), so secure serving must
// not require the certificate files at construction — the server starts,
// handshakes fail until the certificate exists, and the first scrape after
// it appears succeeds without a restart.
func TestNewServer_SecureStartsWithoutCert(t *testing.T) {
	m := metrics.New()
	m.SetInformerSynced(metrics.ResourceAITenants, true)

	// Empty cert dir: construction must succeed.
	dir := t.TempDir()
	srv, err := m.NewServer(metrics.ServerOptions{
		Addr:       "127.0.0.1:0",
		Secure:     true,
		CertDir:    dir,
		KubeClient: fakeAuthzClient("scraper", true),
	})
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go srv.ServeTLS(ln, "", "") //nolint:errcheck // test server

	url := "https://" + ln.Addr().String() + "/metrics"
	// Probe with a client that trusts nothing: before the certificate
	// exists the server's lazy loader fails the handshake outright.
	probe := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool(), ServerName: "localhost"},
	}}

	// Before the certificate exists, the handshake fails — but the tenant
	// API is unaffected and the endpoint is simply not serving.
	resp, err := probe.Get(url)
	require.Error(t, err, "TLS handshake must fail while the certificate is missing")
	if resp != nil {
		resp.Body.Close()
	}

	// The certificate appears (service-ca provisions the Secret, kubelet
	// projects it into the mounted dir): the next scrape must succeed.
	tlsCert, err := cert.Generate("maas-discovery-metrics-test")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.crt"), encodePEMCert(tlsCert), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tls.key"), encodePEMKey(tlsCert), 0o600))

	client := metricsClient(t, dir)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer scraper-token")

	resp, err = client.Do(req)
	require.NoError(t, err, "the metrics endpoint must start serving once the certificate exists")
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
