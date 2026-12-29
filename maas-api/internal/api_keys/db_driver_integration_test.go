//go:build integration

package api_keys

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

const (
	migrationTestTenant = "test-tenant"
	addColumnMigration  = "ALTER TABLE api_keys ADD COLUMN from_newer_build TEXT NOT NULL DEFAULT ''"
)

func TestPostgresStore_StartsOnNewerSchema(t *testing.T) {
	// given a database with a key, migrated further by another build
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	addTestKey(t, store, "existing")
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)
	require.NoError(t, applyNextMigration(t, databaseURL, buildVersion+1, addColumnMigration))

	// when
	first, warnings := startStore(t, databaseURL)

	// then
	require.Equal(t, 1, warnings.Len())
	fields := warnings.All()[0].ContextMap()
	assert.EqualValues(t, buildVersion+1, fields["databaseVersion"])
	assert.EqualValues(t, buildVersion, fields["buildVersion"])
	requireActiveKey(t, first, "existing")
	addTestKey(t, first, "new")
	requireActiveKey(t, first, "new")

	// A start waits for the migration lock without a limit, so check the lock first.
	requireMigrationLockFree(t, db)
	second, _ := startStore(t, databaseURL)
	requireActiveKey(t, second, "new")

	version, dirty := schemaVersion(t, db)
	assert.Equal(t, buildVersion+1, version)
	assert.False(t, dirty)
}

func TestPostgresStore_KeepsIndexesOfNewerSchema(t *testing.T) {
	// given a newer build that dropped an index this build creates outside of the migration files
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)
	index := ConcurrentMigrationNames()[0]
	require.NoError(t, applyNextMigration(t, databaseURL, buildVersion+1, "DROP INDEX "+index))

	// when
	startStore(t, databaseURL)

	// then
	var exists bool
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT to_regclass($1) IS NOT NULL", index).Scan(&exists))
	assert.False(t, exists)
}

// Another pod can take the migration lock while this one starts. Waiting for it in Up is not safe
// on a newer schema, see runMigrations.
func TestPostgresStore_StartsOnNewerSchemaWhileMigrationLockIsTaken(t *testing.T) {
	ctx := t.Context()
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)
	require.NoError(t, applyNextMigration(t, databaseURL, buildVersion+1, addColumnMigration))

	// given a start that waits for the lock behind one session and ahead of another
	lockID := migrationLockID(t, db)
	ahead, err := db.Conn(ctx)
	require.NoError(t, err)
	defer ahead.Close()
	behind, err := db.Conn(ctx)
	require.NoError(t, err)
	defer behind.Close()
	_, err = ahead.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID)
	require.NoError(t, err)

	started := make(chan error, 1)
	go func() {
		store, err := NewPostgresStoreFromURL(ctx, logger.Development(), databaseURL, migrationTestTenant)
		if err == nil {
			err = store.Close()
		}
		started <- err
	}()
	waitForLockWaiters(t, db, 1)

	locked := make(chan error, 1)
	go func() {
		_, err := behind.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID)
		locked <- err
	}()
	waitForLockWaiters(t, db, 2)

	// when the start gets the lock once and the session behind it takes it next
	_, err = ahead.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", lockID)
	require.NoError(t, err)
	require.NoError(t, <-locked)

	// then
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("start waits for the migration lock although there is nothing to apply")
	}
}

// Another build can migrate the database after this one has read the version, see runMigrations.
func TestPostgresStore_StartsWhenAnotherBuildMigratesDuringStart(t *testing.T) {
	ctx := t.Context()
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)

	// given a start that has read the version and waits in Up, behind the session of a newer build
	lockID := migrationLockID(t, db)
	ahead, err := db.Conn(ctx)
	require.NoError(t, err)
	defer ahead.Close()
	newerBuild, err := db.Conn(ctx)
	require.NoError(t, err)
	defer newerBuild.Close()
	_, err = ahead.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID)
	require.NoError(t, err)

	started := make(chan error, 1)
	go func() {
		store, err := NewPostgresStoreFromURL(ctx, logger.Development(), databaseURL, migrationTestTenant)
		if err == nil {
			err = store.Close()
		}
		started <- err
	}()
	waitForLockWaiters(t, db, 1)

	locked := make(chan error, 1)
	go func() {
		_, err := newerBuild.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID)
		locked <- err
	}()
	waitForLockWaiters(t, db, 2)
	_, err = ahead.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", lockID)
	require.NoError(t, err)
	require.NoError(t, <-locked)
	waitForLockWaiters(t, db, 1)

	// when the newer build applies its migration and releases the lock
	_, err = newerBuild.ExecContext(ctx, addColumnMigration)
	require.NoError(t, err)
	_, err = newerBuild.ExecContext(ctx, "UPDATE schema_migrations SET version = $1", buildVersion+1)
	require.NoError(t, err)
	_, err = newerBuild.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", lockID)
	require.NoError(t, err)

	// then
	require.NoError(t, <-started)
	requireMigrationLockFree(t, db)
	version, dirty := schemaVersion(t, db)
	assert.Equal(t, buildVersion+1, version)
	assert.False(t, dirty)
}

// Up reports a missing file also for a version that is not newer, which still has to stop the start.
func TestPostgresStore_VersionWithoutFileFailsStartup(t *testing.T) {
	// given a version below the last migration of this build that has no file
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	_, err := db.ExecContext(t.Context(), "UPDATE schema_migrations SET version = 0")
	require.NoError(t, err)

	// when
	_, err = NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)

	// then
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestPostgresStore_DirtyNewerSchemaFailsStartup(t *testing.T) {
	// given a migration of another build that failed
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)
	require.Error(t, applyNextMigration(t, databaseURL, buildVersion+1, "SELECT 1/0"))

	// when
	_, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)

	// then
	var dirtyErr migrate.ErrDirty
	require.ErrorAs(t, err, &dirtyErr)
	assert.Equal(t, buildVersion+1, dirtyErr.Version)
	version, dirty := schemaVersion(t, db)
	assert.Equal(t, buildVersion+1, version)
	assert.True(t, dirty)
}

func TestPostgresStore_StartsOnSameSchema(t *testing.T) {
	// given
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	first, _ := startStore(t, databaseURL)
	addTestKey(t, first, "existing")
	buildVersion, _ := schemaVersion(t, db)

	// when
	second, warnings := startStore(t, databaseURL)

	// then
	assert.Zero(t, warnings.Len())
	requireActiveKey(t, second, "existing")
	requireMigrationLockFree(t, db)
	version, dirty := schemaVersion(t, db)
	assert.Equal(t, buildVersion, version)
	assert.False(t, dirty)
}

// On a newer schema a start runs no statement that needs a writable session, so only the check stops it.
func TestPostgresStore_ReadOnlyDatabaseFailsStartupOnNewerSchema(t *testing.T) {
	// given a database migrated further by another build that accepts no writes, like a standby
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)
	require.NoError(t, applyNextMigration(t, databaseURL, buildVersion+1, addColumnMigration))
	makeReadOnly(t, db)

	// when
	_, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)

	// then
	require.ErrorContains(t, err, "writable PostgreSQL does not accept writes")
}

func TestPostgresStore_ReadOnlyDatabaseFailsStartup(t *testing.T) {
	// given a database at the version of this build that accepts no writes, like a standby
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	makeReadOnly(t, db)

	// when
	_, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)

	// then
	require.ErrorContains(t, err, "writable PostgreSQL does not accept writes")
}

// newTestDatabase creates an empty database on the server of TEST_DATABASE_URL, because these tests
// change the schema version that all other tests rely on. The user needs the CREATEDB privilege.
func newTestDatabase(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	serverURL, _ := testDatabaseURLs(t)
	databaseURL, err := url.Parse(serverURL)
	require.NoError(t, err)
	server := openTestDatabase(t, serverURL)

	name := "maas_api_test_" + strings.ToLower(rand.Text())
	_, err = server.Exec("CREATE DATABASE " + name)
	require.NoError(t, err)
	t.Cleanup(func() {
		// golang-migrate doesn't return its connection to the pool, so closing the store leaves a session.
		_, err := server.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		assert.NoError(t, err)
	})

	databaseURL.Path = "/" + name
	// A dbname or database query parameter overrides the path, and the tests would then migrate the
	// database of TEST_DATABASE_URL.
	var connected string
	row := openTestDatabase(t, databaseURL.String()).QueryRowContext(t.Context(), "SELECT current_database()")
	require.NoError(t, row.Scan(&connected))
	require.Equal(t, name, connected, "TEST_DATABASE_URL has to name its database in the path")
	return databaseURL.String()
}

func openTestDatabase(t *testing.T, databaseURL string) *sql.DB {
	t.Helper()

	db, err := sql.Open("pgx", databaseURL)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

// startStore opens the store like maas-api does and returns the warnings it logged.
func startStore(t *testing.T, databaseURL string) (*PostgresStore, *observer.ObservedLogs) {
	t.Helper()

	core, warnings := observer.New(zapcore.WarnLevel)
	log := logger.Development()
	log.SugaredLogger = zap.New(core).Sugar()
	store, err := NewPostgresStoreFromURL(t.Context(), log, databaseURL, migrationTestTenant)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	return store, warnings
}

// applyNextMigration migrates the database like a build that has one more file than this one.
func applyNextMigration(t *testing.T, databaseURL string, version int, statement string) error {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, schema.FS))
	file := filepath.Join(dir, fmt.Sprintf("%04d_next.up.sql", version))
	require.NoError(t, os.WriteFile(file, []byte(statement), 0o600))
	files, err := iofs.New(os.DirFS(dir), ".")
	require.NoError(t, err)

	driver, err := postgres.WithInstance(openTestDatabase(t, databaseURL), &postgres.Config{})
	require.NoError(t, err)
	defer driver.Close()
	m, err := migrate.NewWithInstance("iofs", files, "postgres", driver)
	require.NoError(t, err)
	return m.Up()
}

// makeReadOnly makes the sessions that connect to the database of db from now on read-only.
func makeReadOnly(t *testing.T, db *sql.DB) {
	t.Helper()

	var name string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&name))
	_, err := db.ExecContext(t.Context(), "ALTER DATABASE "+name+" SET default_transaction_read_only = on")
	require.NoError(t, err)
}

func schemaVersion(t *testing.T, db *sql.DB) (int, bool) {
	t.Helper()

	var version int
	var dirty bool
	row := db.QueryRowContext(t.Context(), "SELECT version, dirty FROM schema_migrations")
	require.NoError(t, row.Scan(&version, &dirty))
	return version, dirty
}

func addTestKey(t *testing.T, store *PostgresStore, name string) {
	t.Helper()

	require.NoError(t, store.AddKey(t.Context(), "alice", name, "hash-"+name, name, "",
		[]string{"group1"}, "subscription1", migrationTestTenant, nil, false, nil))
}

func requireActiveKey(t *testing.T, store *PostgresStore, name string) {
	t.Helper()

	key, err := store.GetByHash(t.Context(), "hash-"+name)
	require.NoError(t, err)
	assert.Equal(t, name, key.ID)
	assert.Equal(t, StatusActive, key.Status)
}

// migrationLockID returns the key of the advisory lock that golang-migrate takes in this database.
func migrationLockID(t *testing.T, db *sql.DB) string {
	t.Helper()

	var databaseName, schemaName string
	row := db.QueryRowContext(t.Context(), "SELECT current_database(), current_schema()")
	require.NoError(t, row.Scan(&databaseName, &schemaName))
	id, err := database.GenerateAdvisoryLockId(databaseName, schemaName, postgres.DefaultMigrationsTable)
	require.NoError(t, err)
	return id
}

func requireMigrationLockFree(t *testing.T, db *sql.DB) {
	t.Helper()

	var free bool
	row := db.QueryRowContext(t.Context(), "SELECT pg_try_advisory_xact_lock($1)", migrationLockID(t, db))
	require.NoError(t, row.Scan(&free))
	require.True(t, free, "a session still holds the migration lock")
}

func waitForLockWaiters(t *testing.T, db *sql.DB, want int) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var waiting int
		row := db.QueryRowContext(t.Context(), `
			SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
		require.NoError(c, row.Scan(&waiting))
		require.Equal(c, want, waiting)
	}, 10*time.Second, 20*time.Millisecond)
}
