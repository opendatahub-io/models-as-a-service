package lokiproxy_test

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"testing"

	"github.com/gin-gonic/gin"
	logqlv2 "github.com/observatorium/api/logql/v2"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/lokiproxy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
)

const testOrganizationID = "42c3e46f-2477-44d7-a85b-d3b43f6b31fa"
const testUsername = "admin@example.com"

type upstreamRecord struct {
	method        string
	path          string
	query         url.Values
	authorization string
}

// newUpstream starts a fake Loki that records the last request and replies with
// the given status and body.
func newUpstream(t *testing.T, status int, body string) (*httptest.Server, *upstreamRecord) {
	t.Helper()

	record := &upstreamRecord{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record.method = r.Method
		record.path = r.URL.Path
		record.query = r.URL.Query()
		record.authorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, record
}

// newRouter builds a router that mirrors the production middleware chain for
// the Loki proxy: the gateway-verified identity envelope is parsed first, then
// the trusted identity headers are parsed into the user context, then the
// proxy routes are registered. pathPrefix is appended to the fake upstream's
// URL to exercise base-path concatenation.
func newRouter(t *testing.T, pathPrefix string) (*gin.Engine, *upstreamRecord) {
	t.Helper()
	return newRouterFor(t, pathPrefix, newTokenHandler())
}

// newTokenHandler returns the token handler of a tenant that identifies users by
// their login name.
func newTokenHandler() *token.Handler {
	return token.NewHandler(logger.Production(), "test-tenant").WithIdentityMode(func() (bool, error) { return false, nil })
}

func newRouterFor(t *testing.T, pathPrefix string, tokenHandler *token.Handler) (*gin.Engine, *upstreamRecord) {
	t.Helper()

	gin.SetMode(gin.TestMode)

	upstream, record := newUpstream(t, http.StatusOK, `{"status":"success"}`)

	lokiHandler, err := lokiproxy.NewHandler(logger.Production(), upstream.URL+pathPrefix, "", "")
	require.NoError(t, err)

	router := gin.New()
	v1 := router.Group("/v1", tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfo())
	lokiHandler.RegisterRoutes(v1)

	return router, record
}

// lokiRequest issues a request with the trusted gateway identity envelope.
func lokiRequest(t *testing.T, router *gin.Engine, method, target, identity string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(constant.HeaderIdentity, identity)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// identityEnvelope builds a verified OIDC identity envelope for the test
// organization with the given roles JSON array.
func identityEnvelope(roles string) string {
	return `{"source":"oidc","claims":{"iss":"https://issuer.example.com","sub":"admin-subject","aud":"maas-api","azp":"maas-client","preferred_username":"` +
		testUsername + `","groups":["ai-grid-users"],"org_id":"` +
		testOrganizationID + `","roles":` + roles + `}}`
}

func adminIdentity() string {
	return identityEnvelope(`["admins"]`)
}

func userIdentity() string {
	return identityEnvelope(`[]`)
}

// selectorMatchers parses a LogQL expression and returns the matchers of every
// stream selector found in it (sorted for stable comparison).
func selectorMatchers(t *testing.T, query string) []string {
	t.Helper()

	expr, err := logqlv2.ParseExpr(query)
	require.NoError(t, err)

	var matchers []string
	expr.Walk(func(e any) {
		if le, ok := e.(*logqlv2.StreamMatcherExpr); ok {
			for _, m := range le.Matchers() {
				matchers = append(matchers, m.String())
			}
		}
	})
	sort.Strings(matchers)
	return matchers
}

func TestProxyQueryRangeEnforcesOrganizationMatcher(t *testing.T) {
	router, record := newRouter(t, "/api/logs/v1/application")

	w := lokiRequest(t, router, http.MethodGet,
		"/v1/logs/loki/api/v1/query_range?query="+url.QueryEscape(`{app="api", organization_id="other-org"}`)+"&limit=100", adminIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"status":"success"}`, w.Body.String())
	require.Equal(t, http.MethodGet, record.method)
	require.Equal(t, "/api/logs/v1/application/loki/api/v1/query_range", record.path)
	require.Equal(t, "100", record.query.Get("limit"))

	matchers := selectorMatchers(t, record.query.Get("query"))
	require.Contains(t, matchers, `organization_id="`+testOrganizationID+`"`)
	require.NotContains(t, matchers, `organization_id="other-org"`)
}

func TestProxyQueryInstantEnforcesOrganizationMatcher(t *testing.T) {
	router, record := newRouter(t, "/api/logs/v1/application")

	w := lokiRequest(t, router, http.MethodGet,
		"/v1/logs/loki/api/v1/query?query="+url.QueryEscape(`sum(count_over_time({app="api", organization_id="other-org"}[5m]))`)+"&time=1234567890", adminIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, http.MethodGet, record.method)
	require.Equal(t, "/api/logs/v1/application/loki/api/v1/query", record.path)
	require.Equal(t, "1234567890", record.query.Get("time"))

	matchers := selectorMatchers(t, record.query.Get("query"))
	require.Contains(t, matchers, `organization_id="`+testOrganizationID+`"`)
	require.NotContains(t, matchers, `organization_id="other-org"`)
}

func TestProxyQueryInstantOnlyUserEnforcesMatchers(t *testing.T) {
	router, record := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet,
		"/v1/logs/loki/api/v1/query?only_user=true&query="+
			url.QueryEscape(`sum(count_over_time({app="api", organization_id="other-org", user_id="victim"}[5m]))`),
		userIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "/loki/api/v1/query", record.path)
	require.NotContains(t, record.query, "only_user")

	matchers := selectorMatchers(t, record.query.Get("query"))
	require.Contains(t, matchers, `organization_id="`+testOrganizationID+`"`)
	require.Contains(t, matchers, `user_id="admin@example.com"`)
	require.NotContains(t, matchers, `organization_id="other-org"`)
	require.NotContains(t, matchers, `user_id="victim"`)
}

func TestProxyLabelsInjectsSelectorWhenQueryAbsent(t *testing.T) {
	router, record := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/labels?start=1", adminIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "/loki/api/v1/labels", record.path)
	require.Equal(t, "1", record.query.Get("start"))
	require.Equal(t, []string{`organization_id="` + testOrganizationID + `"`}, selectorMatchers(t, record.query.Get("query")))
}

func TestProxyLabelValues(t *testing.T) {
	router, record := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/label/organization_id/values?query="+
		url.QueryEscape(`{organization_id="other"}`), adminIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "/loki/api/v1/label/organization_id/values", record.path)
	require.Equal(t, []string{`organization_id="` + testOrganizationID + `"`}, selectorMatchers(t, record.query.Get("query")))
}

func TestProxyRejectsInvalidLabelName(t *testing.T) {
	router, _ := newRouter(t, "")

	// Invalid label name characters are rejected by the handler.
	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/label/bad!name/values", adminIdentity())
	require.Equal(t, http.StatusBadRequest, w.Code)

	// Path traversal in the label name does not match the route at all.
	w = lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/label/..%2Frules/values", adminIdentity())
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestProxyRejectsInvalidQuery(t *testing.T) {
	router, _ := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?query="+url.QueryEscape(`{app=`), adminIdentity())
	require.Equal(t, http.StatusBadRequest, w.Code)

	w = lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query?query="+url.QueryEscape(`{app=`), adminIdentity())
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestProxyOnlyUserAuthzMatrix(t *testing.T) {
	query := "?query=" + url.QueryEscape(`{app="api"}`)

	tt := []struct {
		desc     string
		identity string
		onlyUser string
		expected int
	}{
		{
			desc:     "admin without flag is authorized",
			identity: adminIdentity(),
			onlyUser: "",
			expected: http.StatusOK,
		},
		{
			desc:     "admin with flag is authorized and self-scoped",
			identity: adminIdentity(),
			onlyUser: "true",
			expected: http.StatusOK,
		},
		{
			desc:     "organization user with flag is authorized",
			identity: userIdentity(),
			onlyUser: "true",
			expected: http.StatusOK,
		},
		{
			desc:     "organization user without flag is rejected",
			identity: userIdentity(),
			onlyUser: "",
			expected: http.StatusForbidden,
		},
		{
			desc:     "unknown role without flag is rejected",
			identity: identityEnvelope(`["owner"]`),
			onlyUser: "",
			expected: http.StatusForbidden,
		},
		{
			desc:     "unknown role with flag is authorized as organization member",
			identity: identityEnvelope(`["owner"]`),
			onlyUser: "true",
			expected: http.StatusOK,
		},
	}

	for _, tc := range tt {
		t.Run(tc.desc, func(t *testing.T) {
			router, record := newRouter(t, "")

			target := "/v1/logs/loki/api/v1/query_range" + query
			if tc.onlyUser != "" {
				target += "&only_user=" + tc.onlyUser
			}
			w := lokiRequest(t, router, http.MethodGet, target, tc.identity)

			require.Equal(t, tc.expected, w.Code)
			if tc.expected == http.StatusOK {
				require.Equal(t, "/loki/api/v1/query_range", record.path)
			} else {
				require.Empty(t, record.path, "upstream must not be called")
			}
		})
	}
}

func TestProxyOnlyUserInjectsUserAndOrganizationMatchers(t *testing.T) {
	router, record := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet,
		"/v1/logs/loki/api/v1/query_range?only_user=true&query="+url.QueryEscape(`{app="api", organization_id="other-org", user_id="victim"}`),
		userIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, record.query, "only_user", "only_user must not be forwarded upstream")

	matchers := selectorMatchers(t, record.query.Get("query"))
	require.Contains(t, matchers, `organization_id="`+testOrganizationID+`"`)
	require.Contains(t, matchers, `user_id="admin@example.com"`)
	require.NotContains(t, matchers, `organization_id="other-org"`)
	require.NotContains(t, matchers, `user_id="victim"`)
}

// Usage logs carry the user name that the gateway uses, so the matcher has to use the same.
// The consumer portal sends the identity without it, and the tenant's setting decides.
func TestProxyOnlyUserFollowsIdentityMode(t *testing.T) {
	for name, tc := range map[string]struct {
		usesSubject bool
		header      string
		want        string
	}{
		"portal, tenant uses the login name":  {want: testUsername},
		"portal, tenant uses the subject":     {usesSubject: true, want: "admin-subject"},
		"gateway, tenant uses the login name": {header: testUsername, want: testUsername},
		"gateway, tenant uses the subject":    {usesSubject: true, header: "admin-subject", want: "admin-subject"},
	} {
		t.Run(name, func(t *testing.T) {
			tokenHandler := token.NewHandler(logger.Production(), "test-tenant").
				WithIdentityMode(func() (bool, error) { return tc.usesSubject, nil })
			router, record := newRouterFor(t, "", tokenHandler)
			req := httptest.NewRequest(http.MethodGet, "/v1/logs/loki/api/v1/labels?only_user=true", nil)
			req.Header.Set(constant.HeaderIdentity, userIdentity())
			if tc.header != "" {
				req.Header.Set(constant.HeaderUsername, tc.header)
			}

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code)
			require.Contains(t, selectorMatchers(t, record.query.Get("query")), `user_id="`+tc.want+`"`)
		})
	}
}

func TestProxyOnlyUserInjectsSelectorWhenQueryAbsent(t *testing.T) {
	router, record := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/labels?only_user=true&start=1", userIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, []string{`organization_id="` + testOrganizationID + `"`, `user_id="admin@example.com"`}, selectorMatchers(t, record.query.Get("query")))
}

func TestProxyOnlyUserAdminKeepsOrganizationWideViewWithoutFlag(t *testing.T) {
	router, record := newRouter(t, "")

	// An admin may query arbitrary user_id values via plain LogQL; only the
	// organization matcher is injected.
	w := lokiRequest(t, router, http.MethodGet,
		"/v1/logs/loki/api/v1/query_range?query="+url.QueryEscape(`{user_id="someone-else"}`),
		adminIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	matchers := selectorMatchers(t, record.query.Get("query"))
	require.Contains(t, matchers, `organization_id="`+testOrganizationID+`"`)
	require.Contains(t, matchers, `user_id="someone-else"`)
	require.NotContains(t, matchers, `user_id="admin@example.com"`)
}

func TestProxyOnlyUserInvalidFlagValue(t *testing.T) {
	router, record := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?only_user=yes&query=%7B%7D", adminIdentity())

	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Empty(t, record.path, "upstream must not be called")
}

func TestProxyRejectsNonAdmin(t *testing.T) {
	router, record := newRouter(t, "")

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?query="+url.QueryEscape(`{app="api"}`),
		userIdentity())

	require.Equal(t, http.StatusForbidden, w.Code)
	require.Empty(t, record.path, "upstream must not be called")
}

func TestProxyRejectsMissingOrganization(t *testing.T) {
	router, record := newRouter(t, "")

	req := httptest.NewRequest(http.MethodGet, "/v1/logs/loki/api/v1/query_range?query=%7B%7D", nil)
	req.Header.Set(constant.HeaderUsername, "admin@example.com")
	req.Header.Set(constant.HeaderGroup, `["ai-grid-users"]`)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Empty(t, record.path, "upstream must not be called")
}

func TestProxyRejectsNonGetAndUnknownPaths(t *testing.T) {
	router, record := newRouter(t, "")

	// Only GET is accepted.
	w := lokiRequest(t, router, http.MethodPost, "/v1/logs/loki/api/v1/query_range?query=%7B%7D", adminIdentity())
	require.Equal(t, http.StatusNotFound, w.Code)
	w = lokiRequest(t, router, http.MethodPost, "/v1/logs/loki/api/v1/query?query=%7B%7D", adminIdentity())
	require.Equal(t, http.StatusNotFound, w.Code)

	// Only the registered read endpoints are proxied.
	w = lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/series?match=%7B%7D", adminIdentity())
	require.Equal(t, http.StatusNotFound, w.Code)

	w = lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/tail?query=%7B%7D", adminIdentity())
	require.Equal(t, http.StatusNotFound, w.Code)

	w = lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/prom/query", adminIdentity())
	require.Equal(t, http.StatusNotFound, w.Code)

	require.Empty(t, record.path, "upstream must not be called")
}

func TestProxyPassesThroughUpstreamError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"status":"error"}`)
	}))
	t.Cleanup(upstream.Close)

	tokenHandler := newTokenHandler()
	lokiHandler, err := lokiproxy.NewHandler(logger.Production(), upstream.URL, "", "")
	require.NoError(t, err)

	router := gin.New()
	lokiHandler.RegisterRoutes(router.Group("/v1", tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfo()))

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?query=%7B%7D", adminIdentity())

	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.JSONEq(t, `{"status":"error"}`, w.Body.String())
}

func TestNewHandlerValidatesEndpoint(t *testing.T) {
	_, err := lokiproxy.NewHandler(logger.Production(), "", "", "")
	require.Error(t, err)

	_, err = lokiproxy.NewHandler(logger.Production(), "not-a-url", "", "")
	require.Error(t, err)

	_, err = lokiproxy.NewHandler(logger.Production(), "ftp://loki.example", "", "")
	require.Error(t, err)

	_, err = lokiproxy.NewHandler(logger.Production(), "https://loki.example/api/logs/v1/application", "", "")
	require.NoError(t, err)
}

func TestProxyInjectsUpstreamBearerToken(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream, record := newUpstream(t, http.StatusOK, `{"status":"success"}`)

	tokenHandler := newTokenHandler()
	lokiHandler, err := lokiproxy.NewHandler(logger.Production(), upstream.URL, "sa-token-123", "")
	require.NoError(t, err)

	router := gin.New()
	lokiHandler.RegisterRoutes(router.Group("/v1", tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfo()))

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?query=%7B%7D", adminIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "Bearer sa-token-123", record.authorization)
}

func TestProxyWithoutTokenSendsNoAuthorizationHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream, record := newUpstream(t, http.StatusOK, `{"status":"success"}`)

	tokenHandler := newTokenHandler()
	lokiHandler, err := lokiproxy.NewHandler(logger.Production(), upstream.URL, "", "")
	require.NoError(t, err)

	router := gin.New()
	lokiHandler.RegisterRoutes(router.Group("/v1", tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfo()))

	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?query=%7B%7D", adminIdentity())

	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, record.authorization)
}

func TestNewHandlerRejectsMalformedCA(t *testing.T) {
	_, err := lokiproxy.NewHandler(logger.Production(), "https://loki.example", "", "not a pem bundle")
	require.Error(t, err)
	require.Contains(t, err.Error(), "LOKI_READ_CA")

	// Whitespace-only is treated as absent: system pool only, no error.
	_, err = lokiproxy.NewHandler(logger.Production(), "https://loki.example", "", "  \n\t")
	require.NoError(t, err)
}

// TestProxyCAAppendedToSystemPool verifies that a PEM bundle passed as
// LOKI_READ_CA is appended to (not replacing) the system trust pool: the
// proxy reaches a TLS upstream whose certificate is trusted only through the
// supplied bundle.
func TestProxyCAAppendedToSystemPool(t *testing.T) {
	gin.SetMode(gin.TestMode)

	record := &upstreamRecord{}
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record.method = r.Method
		record.path = r.URL.Path
		record.query = r.URL.Query()
		record.authorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"status":"success"}`)
	}))
	t.Cleanup(tlsServer.Close)

	// The self-signed test certificate is not in the system trust store.
	cert := tlsServer.TLS.Certificates[0]
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))

	// Without the CA the TLS handshake fails and the proxy answers 502.
	tokenHandler := newTokenHandler()
	withoutCA, err := lokiproxy.NewHandler(logger.Production(), tlsServer.URL, "", "")
	require.NoError(t, err)
	router := gin.New()
	withoutCA.RegisterRoutes(router.Group("/v1", tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfo()))
	w := lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?query=%7B%7D", adminIdentity())
	require.Equal(t, http.StatusBadGateway, w.Code)

	// With the CA appended to the system pool the upstream is reachable.
	withCA, err := lokiproxy.NewHandler(logger.Production(), tlsServer.URL, "", caPEM)
	require.NoError(t, err)
	router = gin.New()
	withCA.RegisterRoutes(router.Group("/v1", tokenHandler.ExtractVerifiedIdentityOptional(), tokenHandler.ExtractUserInfo()))
	w = lokiRequest(t, router, http.MethodGet, "/v1/logs/loki/api/v1/query_range?query=%7B%7D", adminIdentity())
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "/loki/api/v1/query_range", record.path)
}
