package token_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/constant"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/token"
)

func setupRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	h := token.NewHandler(logger.Development(), "test")
	router := gin.New()
	router.Use(h.ExtractUserInfo())
	router.GET("/test", func(c *gin.Context) {
		user, exists := c.Get("user")
		if !exists {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "user not found in context"})
			return
		}
		c.JSON(http.StatusOK, user)
	})

	return router
}

// TestExtractUserInfo_TenantFromConfig verifies that the ExtractUserInfo middleware
// correctly sets the tenant from the handler's configured tenantName (from TENANT_NAME env var).
func TestExtractUserInfo_TenantFromConfig(t *testing.T) {
	router := setupRouter(t)

	t.Run("TenantFromHandler", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(constant.HeaderUsername, "testuser")
		req.Header.Set(constant.HeaderGroup, `["group1"]`)
		req.Header.Set(constant.HeaderOrganizationID, "stable-org")

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var body token.UserContext
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "testuser", body.Username)
		assert.Equal(t, []string{"group1"}, body.Groups)
		assert.Equal(t, "test", body.Tenant, "tenant should come from handler config")
		assert.Equal(t, "stable-org", body.OrganizationID)
	})
}

// setupOptionalRouter creates a test router using ExtractUserInfoOptional middleware.
func setupOptionalRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	h := token.NewHandler(logger.Development(), "test")
	router := gin.New()
	router.Use(h.ExtractUserInfoOptional())
	router.GET("/test", func(c *gin.Context) {
		user, exists := c.Get("user")
		if !exists {
			c.JSON(http.StatusOK, gin.H{"user_present": false})
			return
		}
		uc, ok := user.(*token.UserContext)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid user context"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"user_present": true,
			"username":     uc.Username,
			"groups":       uc.Groups,
			"tenant":       uc.Tenant,
		})
	})

	return router
}

func TestExtractUserInfoOptional(t *testing.T) {
	t.Run("sets user context when both headers present", func(t *testing.T) {
		router := setupOptionalRouter(t)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(constant.HeaderUsername, "testuser")
		req.Header.Set(constant.HeaderGroup, `["group1"]`)

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, true, body["user_present"])
		assert.Equal(t, "testuser", body["username"])
		assert.Equal(t, "test", body["tenant"])
	})

	t.Run("continues without user context when no headers present", func(t *testing.T) {
		router := setupOptionalRouter(t)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		// No auth headers set

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, false, body["user_present"])
	})

	t.Run("continues without user context when only username header present", func(t *testing.T) {
		router := setupOptionalRouter(t)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(constant.HeaderUsername, "testuser")
		// No group header

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, false, body["user_present"])
	})

	t.Run("continues without user context when only group header present", func(t *testing.T) {
		router := setupOptionalRouter(t)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(constant.HeaderGroup, `["group1"]`)
		// No username header

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, false, body["user_present"])
	})

	t.Run("sets an empty group list for an empty array header", func(t *testing.T) {
		router := setupOptionalRouter(t)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(constant.HeaderUsername, "testuser")
		req.Header.Set(constant.HeaderGroup, "[]")

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var body struct {
			UserPresent bool     `json:"user_present"`
			Username    string   `json:"username"`
			Groups      []string `json:"groups"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.True(t, body.UserPresent)
		assert.Equal(t, "testuser", body.Username)
		assert.Equal(t, []string{}, body.Groups)
	})

	t.Run("preserves group values from header", func(t *testing.T) {
		router := setupOptionalRouter(t)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(constant.HeaderUsername, "testuser")
		req.Header.Set(constant.HeaderGroup, `[" org/users ","quote\\\"comma,pipe|"]`)

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var body struct {
			Groups []string `json:"groups"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, []string{" org/users ", `quote\"comma,pipe|`}, body.Groups)
	})

	t.Run("aborts when group header is malformed", func(t *testing.T) {
		router := setupOptionalRouter(t)
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header.Set(constant.HeaderUsername, "testuser")
		req.Header.Set(constant.HeaderGroup, "not-valid-format")

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "AUTH_FAILURE", body["exceptionCode"])
	})

	t.Run("derives user context from verified identity", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		handler := token.NewHandler(logger.Development(), "test")
		router := gin.New()
		router.Use(handler.ExtractVerifiedIdentityOptional(), handler.ExtractUserInfoOptional())
		router.GET("/test", func(c *gin.Context) {
			user, exists := c.Get("user")
			if !exists {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "user context missing"})
				return
			}
			userContext, ok := user.(*token.UserContext)
			if !ok {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid user context"})
				return
			}
			c.JSON(http.StatusOK, gin.H{"user": userContext})
		})

		request := httptest.NewRequest(http.MethodGet, "/test", nil)
		request.Header.Set(constant.HeaderIdentity, validIdentityEnvelope)
		request.Header.Set(constant.HeaderUsername, "alex")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			User token.UserContext `json:"user"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		user := response.User
		assert.Equal(t, "alex", user.Username)
		assert.Equal(t, []string{
			"system:authenticated",
			"42c3e46f-2477-44d7-a85b-d3b43f6b31fa/users",
		}, user.Groups)
		assert.Equal(t, "test", user.Tenant)
	})

	t.Run("drops verified identity groups when one group is invalid", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		handler := token.NewHandler(logger.Development(), "test")
		router := gin.New()
		router.Use(handler.ExtractVerifiedIdentityOptional(), handler.ExtractUserInfoOptional())
		router.GET("/test", func(c *gin.Context) {
			user, exists := c.Get("user")
			if !exists {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "user context missing"})
				return
			}
			c.JSON(http.StatusOK, user)
		})

		envelope := strings.Replace(
			validIdentityEnvelope,
			`"groups": ["users"]`,
			`"groups": ["valid-group", "bad,group"]`,
			1,
		)
		request := httptest.NewRequest(http.MethodGet, "/test", nil)
		request.Header.Set(constant.HeaderIdentity, envelope)
		request.Header.Set(constant.HeaderUsername, "alex")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)

		require.Equal(t, http.StatusOK, recorder.Code)
		var user token.UserContext
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &user))
		assert.Equal(t, []string{"system:authenticated"}, user.Groups)
	})
}

// verifiedClaimsEnvelope is an identity envelope with the given user names.
func verifiedClaimsEnvelope(t *testing.T, subject, loginName string) string {
	t.Helper()
	envelope, err := json.Marshal(map[string]any{"source": "oidc", "claims": map[string]any{
		"iss": "https://issuer.example.com", "sub": subject, "aud": "maas-api", "azp": "maas-client", "preferred_username": loginName,
	}})
	require.NoError(t, err)
	return string(envelope)
}

func usesSubject(result bool, err error) func() (bool, error) {
	return func() (bool, error) { return result, err }
}

// userOf runs a request through the middleware that every route but /v1/me uses, required or
// optional, and returns its user context and status.
func userOf(t *testing.T, handler *token.Handler, required bool, headers map[string]string) (*token.UserContext, int) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	extractUser := handler.ExtractUserInfoOptional()
	if required {
		extractUser = handler.ExtractUserInfo()
	}
	router := gin.New()
	router.Use(handler.ExtractVerifiedIdentityOptional(), extractUser)
	var user *token.UserContext
	router.GET("/test", func(c *gin.Context) {
		if value, exists := c.Get("user"); exists {
			user, _ = value.(*token.UserContext)
		}
		c.Status(http.StatusOK)
	})
	request := httptest.NewRequest(http.MethodGet, "/test", nil)
	for header, value := range headers {
		request.Header.Set(header, value)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return user, recorder.Code
}

// TestVerifiedIdentityUsername checks which claim of a verified identity is the user name.
func TestVerifiedIdentityUsername(t *testing.T) {
	const nbsp = "\xc2\xa0" // A space to Unicode, but not to HTTP.
	errRead := errors.New("cache is not synced")

	for name, tc := range map[string]struct {
		subject, loginName string // of the token
		header             string // X-MaaS-Username, not sent when empty
		usesSubject        func() (bool, error)
		want               string // the request is refused when empty
	}{
		"gateway sends the login name": {subject: "user-1", loginName: "alex", header: "alex", want: "alex"},
		"gateway sends the subject":    {subject: "user-1", loginName: "alex", header: "user-1", want: "user-1"},
		"gateway sends another name":   {subject: "user-1", loginName: "alex", header: "bob", usesSubject: usesSubject(false, nil)},
		// The header is what the gateway used for this request, the setting can be newer.
		"gateway and setting differ": {subject: "user-1", loginName: "alex", header: "alex", usesSubject: usesSubject(true, nil), want: "alex"},

		"no header, tenant uses the login name": {subject: "user-1", loginName: "alex", usesSubject: usesSubject(false, nil), want: "alex"},
		"no header, tenant uses the subject":    {subject: "user-1", loginName: "alex", usesSubject: usesSubject(true, nil), want: "user-1"},
		"no header, no login name":              {subject: "user-1", usesSubject: usesSubject(false, nil), want: "user-1"},
		"no header, unknown setting":            {subject: "user-1", loginName: "alex", usesSubject: usesSubject(false, errRead)},
		"no header, no setting":                 {subject: "user-1", loginName: "alex"},

		"login name ends in U+00A0":             {subject: "user-1", loginName: "bob" + nbsp, header: "bob" + nbsp, want: "bob" + nbsp},
		"login name ends in U+00A0, not sent":   {subject: "user-1", loginName: "bob" + nbsp, header: "bob"},
		"login name in spaces":                  {subject: "user-1", loginName: " bob ", header: "bob", want: " bob "},
		"login name in spaces, no header":       {subject: "user-1", loginName: " bob ", usesSubject: usesSubject(false, nil), want: " bob "},
		"login name of spaces, dropped by HTTP": {subject: "user-1", loginName: " ", header: " ", usesSubject: usesSubject(false, nil), want: " "},
		"subject ends in U+00A0":                {subject: "bob" + nbsp, loginName: "alex", header: "bob" + nbsp, want: "bob" + nbsp},
		"subject in spaces":                     {subject: " bob ", loginName: "alex", header: "bob", want: " bob "},

		// The header fits both claims once HTTP has dropped the spaces, so the setting decides.
		"subject in spaces around the login name":       {subject: " bob ", loginName: "bob", header: "bob", usesSubject: usesSubject(true, nil), want: " bob "},
		"login name in spaces around the subject":       {subject: "bob", loginName: " bob ", header: "bob", usesSubject: usesSubject(true, nil), want: "bob"},
		"subject in spaces, tenant uses the login name": {subject: " bob ", loginName: "bob", header: "bob", usesSubject: usesSubject(false, nil), want: "bob"},
		"login name in spaces, tenant uses it":          {subject: "bob", loginName: " bob ", header: "bob", usesSubject: usesSubject(false, nil), want: " bob "},
		"claims differ in spaces only, unknown setting": {subject: " bob ", loginName: "bob", header: "bob", usesSubject: usesSubject(false, errRead)},
		"claims differ in spaces only, no setting":      {subject: " bob ", loginName: "bob", header: "bob"},
		"claims are equal, the setting is not needed":   {subject: "bob", loginName: "bob", header: "bob", want: "bob"},
	} {
		for _, required := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/required=%v", name, required), func(t *testing.T) {
				handler := token.NewHandler(logger.Development(), "test")
				if tc.usesSubject != nil {
					handler = handler.WithIdentityMode(tc.usesSubject)
				}
				headers := map[string]string{constant.HeaderIdentity: verifiedClaimsEnvelope(t, tc.subject, tc.loginName)}
				if tc.header != "" {
					headers[constant.HeaderUsername] = tc.header
				}

				user, status := userOf(t, handler, required, headers)

				if tc.want == "" {
					assert.Nil(t, user)
					assert.Equal(t, http.StatusInternalServerError, status)
					return
				}
				require.Equal(t, http.StatusOK, status)
				require.NotNil(t, user)
				assert.Equal(t, tc.want, user.Username)
			})
		}
	}
}

// TestKeyOriginHeaders covers the values stored with a new API key. The issuer is set for a
// user whom the tenant identifies by the subject claim, and is then part of the owner.
func TestKeyOriginHeaders(t *testing.T) {
	const issuer = "https://issuer.example.com"
	envelope := verifiedClaimsEnvelope(t, "user-1", "alex")
	withoutLoginName := verifiedClaimsEnvelope(t, "user-1", "")
	inSpaces := verifiedClaimsEnvelope(t, " bob ", "bob") // The header fits both claims.

	for name, tc := range map[string]struct {
		username, issuer string // sent by the gateway, not sent when empty
		identity         string // the groups header is sent instead when empty
		usesSubject      func() (bool, error)
		wantIssuer       string
	}{
		"no envelope":            {username: "user-1", issuer: issuer, wantIssuer: issuer},
		"no envelope, no issuer": {username: "alex"},

		"envelope, subject":    {username: "user-1", issuer: issuer, identity: envelope, wantIssuer: issuer},
		"envelope, login name": {username: "alex", identity: envelope},
		// A header never supplies the value.
		"envelope, login name with the issuer of the token": {username: "alex", issuer: issuer, identity: envelope},
		"envelope, subject with another issuer":             {username: "user-1", issuer: "https://other.example.com", identity: envelope, wantIssuer: issuer},
		// A gateway that passes over the login name goes by the subject.
		"envelope, subject without the issuer header": {username: "user-1", identity: envelope, wantIssuer: issuer},

		// A token without a login name is named by its subject in either kind of tenant. Only
		// the issuer header tells them apart.
		"no login name, tenant uses the subject":    {username: "user-1", issuer: issuer, identity: withoutLoginName, wantIssuer: issuer},
		"no login name, tenant uses the login name": {username: "user-1", identity: withoutLoginName},
		"no login name, another issuer":             {username: "user-1", issuer: "https://other.example.com", identity: withoutLoginName},

		// The consumer portal sends the envelope only.
		"envelope only, tenant uses the subject":                   {identity: envelope, usesSubject: usesSubject(true, nil), wantIssuer: issuer},
		"envelope only, tenant uses the login name":                {identity: envelope, usesSubject: usesSubject(false, nil)},
		"envelope only, no login name, tenant uses the login name": {identity: withoutLoginName, usesSubject: usesSubject(false, nil)},
		"claims differ in spaces only, tenant uses the subject":    {username: "bob", identity: inSpaces, usesSubject: usesSubject(true, nil), wantIssuer: issuer},
		"claims differ in spaces only, tenant uses the login name": {username: "bob", identity: inSpaces, usesSubject: usesSubject(false, nil)},
	} {
		for _, required := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/required=%v", name, required), func(t *testing.T) {
				headers := map[string]string{constant.HeaderDisplayName: "Alex User"}
				if tc.username != "" {
					headers[constant.HeaderUsername] = tc.username
				}
				if tc.issuer != "" {
					headers[constant.HeaderIssuer] = tc.issuer
				}
				if tc.identity != "" {
					headers[constant.HeaderIdentity] = tc.identity
				} else {
					headers[constant.HeaderGroup] = `["users"]`
				}
				handler := token.NewHandler(logger.Development(), "test")
				if tc.usesSubject != nil {
					handler = handler.WithIdentityMode(tc.usesSubject)
				}

				user, status := userOf(t, handler, required, headers)

				require.Equal(t, http.StatusOK, status)
				require.NotNil(t, user)
				assert.Equal(t, "Alex User", user.DisplayName)
				assert.Equal(t, tc.wantIssuer, user.Issuer)
			})
		}
	}
}

// GET /v1/me answers from the claims, so it works without a user. The organization still has to
// reach the access log.
func TestExtractUserInfoForMe(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := token.NewHandler(logger.Development(), "test")
	router := gin.New()
	var hasUser bool
	var organizationID string
	router.GET("/v1/me", handler.ExtractVerifiedIdentityOptional(), handler.ExtractUserInfoForMe(), func(c *gin.Context) {
		_, hasUser = c.Get("user")
		organizationID = token.OrganizationIDFromContext(c)
		handler.GetMe(c)
	})
	request := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	request.Header.Set(constant.HeaderIdentity, validIdentityEnvelope)
	recorder := httptest.NewRecorder()

	router.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.False(t, hasUser)
	assert.Equal(t, "42c3e46f-2477-44d7-a85b-d3b43f6b31fa", organizationID)
}

// The gateway uses the name with its white space in its own checks.
func TestUsernameHeaderIsKept(t *testing.T) {
	const username = "bob\xc2\xa0"
	for _, required := range []bool{true, false} {
		user, status := userOf(t, token.NewHandler(logger.Development(), "test"), required,
			map[string]string{constant.HeaderUsername: username, constant.HeaderGroup: `["users"]`})
		require.Equal(t, http.StatusOK, status)
		require.NotNil(t, user)
		assert.Equal(t, username, user.Username)
	}
}

// TestBlankUsernameHeader covers requests without an envelope. A name of white space only is
// no name.
func TestBlankUsernameHeader(t *testing.T) {
	for name, username := range map[string]string{"empty": "", "spaces": "  ", "U+00A0": "\xc2\xa0"} {
		t.Run(name, func(t *testing.T) {
			handler := token.NewHandler(logger.Development(), "test")
			headers := map[string]string{constant.HeaderUsername: username, constant.HeaderGroup: `["users"]`}

			user, status := userOf(t, handler, true, headers)
			assert.Nil(t, user)
			assert.Equal(t, http.StatusInternalServerError, status)

			// Without an auth policy the optional routes go on without a user.
			user, status = userOf(t, handler, false, headers)
			assert.Nil(t, user)
			assert.Equal(t, http.StatusOK, status)
		})
	}
}
