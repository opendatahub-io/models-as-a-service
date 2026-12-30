//go:build integration

package api_keys

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

func TestPostgresStoreFromURLs_RawAtInPassword(t *testing.T) {
	adminURL, _ := testDatabaseURLs(t)
	// The admin applies the schema, so the role owns nothing and can be dropped.
	admin, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), adminURL, "test-tenant")
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	role := "raw_at_" + strings.ReplaceAll(uuid.NewString(), "-", "_")
	_, err = admin.writeDB.ExecContext(t.Context(), fmt.Sprintf("CREATE ROLE %s SUPERUSER LOGIN PASSWORD 'pw@s3cret'", role))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.writeDB.Exec("DROP ROLE " + role)
		assert.NoError(t, err)
	})
	parsed, err := url.Parse(adminURL)
	require.NoError(t, err)
	parsed.User = nil
	rawURL := strings.Replace(parsed.String(), "://", "://"+role+":pw@s3cret@", 1)

	store, err := NewPostgresStoreFromURLs(t.Context(), logger.Development(), rawURL, rawURL, "test-tenant")

	require.NoError(t, err)
	require.NoError(t, store.Close())
}
