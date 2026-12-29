//go:build integration

package api_keys_test

import (
	"database/sql"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

// TestPostgresUpgradeFromReleasedSchema starts maas-api on databases that released versions left behind.
// RHOAI 3.6.0 ends at version 7 and 3.5.7 at version 9. A 3.5.7 database that was recovered by hand
// has the columns of 8 and 9, but its version was set back to 7.
func TestPostgresUpgradeFromReleasedSchema(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}

	newInstall := newTestDatabase(t)
	openStore(t, newInstall, "tenant-a")
	wantVersion, wantSchema := schemaVersion(t, newInstall), describeAPIKeys(t, newInstall)

	for name, tc := range map[string]struct{ applied, recorded int }{
		"from 3.6.0":                    {applied: 7, recorded: 7},
		"from 3.5.7":                    {applied: 9, recorded: 9},
		"from 3.5.7, recovered by hand": {applied: 9, recorded: 7},
	} {
		t.Run(name, func(t *testing.T) {
			dbURL := newTestDatabase(t)
			migrateTo(t, dbURL, tc.applied)
			db := openDB(t, dbURL)
			for _, tenant := range []string{"tenant-a", "tenant-b"} {
				_, err := db.ExecContext(t.Context(), `INSERT INTO api_keys (id, username, name, key_hash, user_groups, subscription, tenant)
					VALUES ($1, 'alice', 'old', $2, '{group1}', 'subscription1', $3)`, "old-"+tenant, "old-hash-"+tenant, tenant)
				require.NoError(t, err)
			}
			_, err := db.ExecContext(t.Context(), "UPDATE schema_migrations SET version = $1", tc.recorded)
			require.NoError(t, err)

			for _, tenant := range []string{"tenant-a", "tenant-b"} {
				store := openStore(t, dbURL, tenant)

				key, err := store.GetByHash(t.Context(), "old-hash-"+tenant)
				require.NoError(t, err)
				assert.Equal(t, "old-"+tenant, key.ID)

				require.NoError(t, store.AddKey(t.Context(), "alice", "new-"+tenant, "new-hash-"+tenant,
					"new", "", []string{"group1"}, "subscription1", tenant, nil, false, nil, api_keys.KeyOrigin{}))
				key, err = store.GetByHash(t.Context(), "new-hash-"+tenant)
				require.NoError(t, err)
				assert.Equal(t, "new-"+tenant, key.ID)
			}

			assert.Equal(t, wantVersion, schemaVersion(t, dbURL))
			assert.Equal(t, wantSchema, describeAPIKeys(t, dbURL))
		})
	}
}

func openStore(t *testing.T, dbURL, tenant string) *api_keys.PostgresStore {
	t.Helper()
	store, err := api_keys.NewPostgresStoreFromURL(t.Context(), logger.Development(), dbURL, tenant)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func openDB(t *testing.T, dbURL string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// newTestDatabase creates an empty database next to the one in TEST_DATABASE_URL and returns its URL.
func newTestDatabase(t *testing.T) string {
	t.Helper()
	admin, err := sql.Open("pgx", os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	name := fmt.Sprintf("maas_upgrade_%d", time.Now().UnixNano())
	_, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		_ = admin.Close()
	})
	dbURL, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	require.NoError(t, err)
	dbURL.Path = "/" + name
	return dbURL.String()
}

// migrateTo applies the migrations up to and including last, as a release with only these files does.
func migrateTo(t *testing.T, dbURL string, last int) {
	t.Helper()
	names, err := fs.Glob(schema.FS, "*.up.sql")
	require.NoError(t, err)
	files := fstest.MapFS{}
	for _, name := range names {
		var version int
		_, err := fmt.Sscanf(name, "%04d_", &version)
		require.NoError(t, err)
		if version <= last {
			content, err := schema.FS.ReadFile(name)
			require.NoError(t, err)
			files[name] = &fstest.MapFile{Data: content}
		}
	}
	require.Len(t, files, last, "the build lacks a migration that a release contains")

	source, err := iofs.New(files, ".")
	require.NoError(t, err)
	driver, err := postgres.WithInstance(openDB(t, dbURL), &postgres.Config{})
	require.NoError(t, err)
	m, err := migrate.NewWithInstance("iofs", source, "postgres", driver)
	require.NoError(t, err)
	require.NoError(t, m.Up())
}

func schemaVersion(t *testing.T, dbURL string) string {
	t.Helper()
	var version int
	var dirty bool
	require.NoError(t, openDB(t, dbURL).QueryRowContext(t.Context(), "SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty))
	return fmt.Sprintf("%d dirty=%t", version, dirty)
}

// describeAPIKeys returns the columns and indexes of api_keys, independent of the column order.
func describeAPIKeys(t *testing.T, dbURL string) []string {
	t.Helper()
	rows, err := openDB(t, dbURL).QueryContext(t.Context(), `
		SELECT 'column ' || column_name || ' ' || data_type || ' nullable=' || is_nullable || ' default=' || coalesce(column_default, '')
		FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'api_keys'
		UNION ALL
		SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'api_keys'
		ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		out = append(out, line)
	}
	require.NoError(t, rows.Err())
	return out
}
