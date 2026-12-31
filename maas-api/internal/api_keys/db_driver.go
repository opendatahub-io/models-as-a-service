package api_keys

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/jackc/pgx/v5/stdlib" // PostgreSQL driver
	"k8s.io/utils/env"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

const (
	defaultMaxOpenConns        = 25
	defaultMaxIdleConns        = 5
	defaultConnMaxLifetimeSecs = 300

	// migrationLockTimeoutSQL ends a migration that waits for a table lock, because every key lookup waits behind it.
	// PostgreSQL stops an autovacuum that is in the way after deadlock_timeout, so the limit has to be longer.
	migrationLockTimeoutSQL = "SELECT set_config('lock_timeout', greatest(3000, 2 * setting::int)::text, false) FROM pg_settings WHERE name = 'deadlock_timeout'"
	noLockTimeoutSQL        = "SET lock_timeout = 0"
)

// concurrentMigration defines a migration that must run outside a transaction block.
// This is because golang-migrate wraps each migration in a transaction, which prevents statements
// like CREATE INDEX CONCURRENTLY. These run separately after the main migration runner.
type concurrentMigration struct {
	name string
	sql  string
}

// Append new concurrent migrations to this list.
var concurrentMigrations = []concurrentMigration{
	{
		name: "idx_api_keys_labels_gin",
		sql:  "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_api_keys_labels_gin ON api_keys USING GIN (labels jsonb_path_ops)",
	},
	{
		name: "idx_api_keys_tenant_subscription_id_active",
		sql:  "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_api_keys_tenant_subscription_id_active ON api_keys(tenant, subscription_id) WHERE deleted_at IS NULL",
	},
	// Future concurrent indexes go here.
}

// NewPostgresStoreFromURL creates a PostgreSQL store from a writable connection URL.
// It automatically applies database schema migrations on startup using golang-migrate.
// URL format: postgresql://user:password@host:port/database
// tenantName is used to filter all database queries to enforce tenant isolation.
func NewPostgresStoreFromURL(ctx context.Context, log *logger.Logger, databaseURL string, tenantName string) (*PostgresStore, error) {
	return NewPostgresStoreFromURLs(ctx, log, databaseURL, "", tenantName)
}

// NewPostgresStoreFromURLs creates a PostgreSQL store with separate writable and
// optional read-only connection pools. Schema migrations run only against the
// writable pool. An explicitly configured read pool must be reachable at startup.
//
// The two pools are intentionally not interchangeable. The writable pool owns schema
// state and every mutation. The read pool keeps the API-key validation hot path and
// administrative queries local to a cluster. Read routing is an explicit consistency
// contract: revocation visibility is bounded by asynchronous replication lag.
func NewPostgresStoreFromURLs(ctx context.Context, log *logger.Logger, writeURL, readURL string, tenantName string) (*PostgresStore, error) {
	writeURL = strings.TrimSpace(writeURL)
	readURL = strings.TrimSpace(readURL)

	if err := validateDatabaseURL(writeURL); err != nil {
		return nil, fmt.Errorf("invalid database URL: writable database %w", err)
	}
	if readURL != "" {
		if err := validateDatabaseURL(readURL); err != nil {
			return nil, fmt.Errorf("invalid database URL: read-only database %w", err)
		}
		readURL = escapeRawAt(readURL)
	}
	writeURL = escapeRawAt(writeURL)

	writeDB, err := sql.Open("pgx", writeURL)
	if err != nil {
		return nil, fmt.Errorf("failed to open writable PostgreSQL connection: %w", err)
	}

	configureConnectionPool(writeDB)

	// Ping before migration so network, authentication, and TLS failures are reported as
	// connection failures rather than as confusing migration errors. Startup remains
	// fail-closed for the primary because no read replica can substitute for schema
	// ownership or writable state.
	if err := writeDB.PingContext(ctx); err != nil {
		writeDB.Close()
		return nil, fmt.Errorf("failed to connect to writable PostgreSQL: %w", err)
	}

	// Apply ordinary and concurrent migrations before opening the read pool. PostgreSQL
	// replicas receive DDL through replication; executing it directly against a read-only
	// endpoint would fail and could also hide a topology where the replica is not actually
	// following this primary.
	newerSchema, err := runMigrations(writeDB, log)
	if err != nil {
		writeDB.Close()
		return nil, fmt.Errorf("failed to apply schema migrations: %w", err)
	}
	// A newer release may have dropped an index that this build still creates.
	if !newerSchema {
		if err := runConcurrentMigrations(ctx, writeDB, log); err != nil {
			writeDB.Close()
			return nil, fmt.Errorf("failed to apply concurrent migrations: %w", err)
		}
	}

	readDB := writeDB
	if readURL != "" {
		readDB, err = sql.Open("pgx", readURL)
		if err != nil {
			writeDB.Close()
			return nil, fmt.Errorf("failed to open read-only PostgreSQL connection: %w", err)
		}
		configureConnectionPool(readDB)
		// A configured read endpoint is also fail-closed at startup. Falling back silently
		// here would make a GitOps typo or missing Service look like a successful rollout
		// while every local read, including API-key validation, crosses clusters to
		// the primary.
		if err := readDB.PingContext(ctx); err != nil {
			readDB.Close()
			writeDB.Close()
			return nil, fmt.Errorf("failed to connect to read-only PostgreSQL: %w", err)
		}
		log.Info("Connected to PostgreSQL read replica", "tenant", tenantName)
	}

	log.Info("Connected to PostgreSQL database (schema applied)", "tenant", tenantName, "read_replica_configured", readURL != "")
	store := &PostgresStore{
		writeDB:    writeDB,
		readDB:     readDB,
		logger:     log,
		tenantName: tenantName,
		metrics:    newStoreMetrics(),
	}
	store.readHealthy.Store(true)
	return store, nil
}

func validateDatabaseURL(databaseURL string) error {
	if !strings.HasPrefix(databaseURL, "postgresql://") && !strings.HasPrefix(databaseURL, "postgres://") {
		return errors.New("must start with postgresql:// or postgres://")
	}
	return nil
}

// runMigrations applies database schema migrations using golang-migrate.
// It reports whether the database already has a newer schema than this build. Such a database is left unchanged.
func runMigrations(db *sql.DB, log *logger.Logger) (bool, error) {
	// Create migration source from embedded schema files
	files, err := iofs.New(schema.FS, ".")
	if err != nil {
		return false, fmt.Errorf("failed to create schema migration source: %w", err)
	}
	latest, err := latestVersion(files)
	if err != nil {
		return false, fmt.Errorf("failed to read schema migration files: %w", err)
	}

	// Create database driver for schema migrations
	driver, err := postgres.WithInstance(db, &postgres.Config{})
	if err != nil {
		return false, fmt.Errorf("failed to create schema migration driver: %w", err)
	}

	return migrateSchema(driver, files, latest, log)
}

// migrateSchema reads the version and migrates under one hold of the migration lock, so that no other
// build can change the schema in between. All builds use this lock, one pod at a time gets past it.
func migrateSchema(driver database.Driver, files source.Driver, latest uint, log *logger.Logger) (bool, error) {
	if err := driver.Lock(); err != nil {
		return false, fmt.Errorf("failed to get the schema migration lock: %w", err)
	}
	newerSchema, err := migrateLocked(driver, files, latest, log)
	// A session that keeps the lock blocks every later start until this pod exits.
	if unlockErr := driver.Unlock(); unlockErr != nil {
		return false, errors.Join(err, fmt.Errorf("failed to release the schema migration lock: %w", unlockErr))
	}
	return newerSchema, err
}

// lockedDriver is a driver whose migration lock the caller already holds.
type lockedDriver struct{ database.Driver }

func (lockedDriver) Lock() error   { return nil }
func (lockedDriver) Unlock() error { return nil }

// migrateLocked applies the migrations of this build unless the database has a newer schema.
// The caller holds the migration lock.
func migrateLocked(driver database.Driver, files source.Driver, latest uint, log *logger.Logger) (bool, error) {
	if err := resetDirtyVersion(driver, files, log); err != nil {
		return false, err
	}
	databaseVersion, _, err := driver.Version()
	if err != nil {
		return false, fmt.Errorf("failed to read schema version: %w", err)
	}
	if databaseVersion > int(latest) {
		// The database stores only the last version, so a lower migration that was skipped goes unnoticed.
		log.Warn("Database schema is newer than this build, no migrations applied",
			"databaseVersion", databaseVersion, "buildVersion", latest)
		return true, nil
	}

	// Create schema migrator
	m, err := migrate.NewWithInstance("iofs", files, "postgres", lockedDriver{driver})
	if err != nil {
		return false, fmt.Errorf("failed to create schema migrator: %w", err)
	}

	// Not before the migration lock is held, the wait for another pod's migration can take longer.
	if err := driver.Run(strings.NewReader(migrationLockTimeoutSQL)); err != nil {
		return false, fmt.Errorf("failed to limit lock waits: %w", err)
	}

	// Run schema migrations
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		err = fmt.Errorf("schema migration failed: %w", err)
		// A dirty version stops pods of every release.
		return false, errors.Join(err, resetDirtyVersion(driver, files, log))
	}

	version, dirty, _ := m.Version()
	if dirty {
		log.Warn("Database schema is in dirty state", "version", version)
	} else {
		log.Info("Database schema applied", "version", version)
	}

	return false, nil
}

// resetDirtyVersion sets the version back to the previous migration when it's dirty, so that Up applies the
// failed or interrupted file again. PostgreSQL may have completed that file after the pod was gone, so every
// file has to be safe to apply twice.
//
// The version is also dirty while another pod migrates, so the caller has to hold the migration lock.
func resetDirtyVersion(driver database.Driver, files source.Driver, log *logger.Logger) error {
	version, dirty, err := driver.Version()
	if err != nil {
		return fmt.Errorf("failed to read schema version: %w", err)
	}
	if !dirty {
		return nil
	}

	previous, err := previousVersion(files, version)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("schema version %d is dirty and this build has no migration file for it, "+
			"start a maas-api release that contains it and do not force the version", version)
	}
	if err != nil {
		return fmt.Errorf("failed to read schema migration files: %w", err)
	}
	// A backup can hold a lock on schema_migrations. Key lookups don't read that table, so wait for it.
	if err := driver.Run(strings.NewReader(noLockTimeoutSQL)); err != nil {
		return fmt.Errorf("failed to turn off lock_timeout: %w", err)
	}
	if err := driver.SetVersion(previous, false); err != nil {
		return fmt.Errorf("failed to reset schema version %d: %w", version, err)
	}
	log.Warn("Schema migration failed or was interrupted, it will be applied again", "version", version)
	return nil
}

// previousVersion returns the number of the migration before version, or database.NilVersion for the first one.
// It returns fs.ErrNotExist when this build has no file for version.
func previousVersion(files source.Driver, version int) (int, error) {
	first, err := files.First()
	if err != nil {
		return 0, err
	}
	if version == int(first) {
		return database.NilVersion, nil
	}
	previous, err := files.Prev(uint(version))
	return int(previous), err
}

// latestVersion returns the number of the last migration this build contains.
func latestVersion(files source.Driver) (uint, error) {
	latest, err := files.First()
	if err != nil {
		return 0, err
	}
	for {
		next, err := files.Next(latest)
		if errors.Is(err, fs.ErrNotExist) {
			return latest, nil
		}
		if err != nil {
			return 0, err
		}
		latest = next
	}
}

// configureConnectionPool sets optimal connection pool settings.
func configureConnectionPool(db *sql.DB) {
	maxOpenConns, _ := env.GetInt("DB_MAX_OPEN_CONNS", defaultMaxOpenConns)
	maxIdleConns, _ := env.GetInt("DB_MAX_IDLE_CONNS", defaultMaxIdleConns)
	connMaxLifetimeSecs, _ := env.GetInt("DB_CONN_MAX_LIFETIME_SECONDS", defaultConnMaxLifetimeSecs)

	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxIdleConns)
	db.SetConnMaxLifetime(time.Duration(connMaxLifetimeSecs) * time.Second)
}

// Return the names of the concurrent migrations. (A convenience getter that supports better schema-migration integration testing.)
func ConcurrentMigrationNames() []string {
	names := make([]string, len(concurrentMigrations))
	for i, m := range concurrentMigrations {
		names[i] = m.name
	}
	return names
}

// Apply schema migrations that cannot be run inside a transaction block and must be run concurrently.
// If they can run inside a transaction block then the correct place is in the runMigrations function.
func runConcurrentMigrations(ctx context.Context, db *sql.DB, log *logger.Logger) error {
	for _, m := range concurrentMigrations {
		log.Info("Applying concurrent migration", "name", m.name)
		if _, err := db.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("concurrent migration %q failed: %w", m.name, err)
		}
	}
	return nil
}
