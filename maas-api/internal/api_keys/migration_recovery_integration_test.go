//go:build integration

package api_keys

import (
	"database/sql"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

const (
	createItems = "CREATE TABLE IF NOT EXISTS items (id INT PRIMARY KEY);"

	// addColumns stops between its statements for as long as the test holds the gate.
	addColumns = `
		SET LOCAL lock_timeout = 0;
		ALTER TABLE items ADD COLUMN IF NOT EXISTS a INT;
		SELECT pg_advisory_xact_lock(14);
		ALTER TABLE items ADD COLUMN IF NOT EXISTS b INT;`
)

// interruptedMigrations are the migrations the tests interrupt. The last file is the one with the gate.
var interruptedMigrations = []struct {
	name    string
	files   fstest.MapFS
	version int
}{
	{
		name:    "first migration",
		files:   fstest.MapFS{"0001_create_items.up.sql": sqlFile(createItems + addColumns)},
		version: 1,
	},
	{
		name: "migration after a gap",
		files: fstest.MapFS{
			"0001_create_items.up.sql": sqlFile(createItems),
			"0003_add_columns.up.sql":  sqlFile(addColumns),
		},
		version: 3,
	},
}

func TestPostgresMigrationRecovery_KilledProcess(t *testing.T) {
	for _, tt := range interruptedMigrations {
		t.Run(tt.name, func(t *testing.T) {
			databaseURL := newTestDatabase(t)
			db := openTestDatabase(t, databaseURL)
			openGate := closeGate(t, db)

			// given a process that is killed while PostgreSQL runs its migration
			dir := t.TempDir()
			for name, file := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), file.Data, 0o600))
			}
			process := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMigrationProcess$")
			process.Env = append(os.Environ(), "MIGRATION_DATABASE_URL="+databaseURL, "MIGRATION_DIR="+dir)
			require.NoError(t, process.Start())
			waitForLockWaiters(t, db, 1)
			require.NoError(t, process.Process.Kill())
			require.Error(t, process.Wait())

			// when the next start happens before PostgreSQL has completed the file
			started := startMigrations(t, databaseURL, tt.files)
			waitForLockWaiters(t, db, 2)
			requireVersion(t, db, tt.version, true)
			openGate()

			// then
			require.NoError(t, <-started)
			requireMigrated(t, db, tt.files, tt.version)
		})
	}
}

// TestMigrationProcess is the process that TestPostgresMigrationRecovery_KilledProcess kills.
func TestMigrationProcess(t *testing.T) {
	databaseURL := os.Getenv("MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		return
	}
	require.NoError(t, <-startMigrations(t, databaseURL, os.DirFS(os.Getenv("MIGRATION_DIR"))))
}

func TestPostgresMigrationRecovery_EndedSession(t *testing.T) {
	for _, tt := range interruptedMigrations {
		t.Run(tt.name, func(t *testing.T) {
			databaseURL := newTestDatabase(t)
			db := openTestDatabase(t, databaseURL)
			openGate := closeGate(t, db)

			// given a session that is ended on the server in the middle of a migration
			started := startMigrations(t, databaseURL, tt.files)
			waitForLockWaiters(t, db, 1)
			_, err := db.ExecContext(t.Context(), `
				SELECT pg_terminate_backend(pid) FROM pg_locks
				WHERE locktype = 'advisory' AND objid = 14 AND NOT granted
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
			require.NoError(t, err)
			require.Error(t, <-started)
			requireVersion(t, db, tt.version, true)
			openGate()

			// when
			err = <-startMigrations(t, databaseURL, tt.files)

			// then
			require.NoError(t, err)
			requireMigrated(t, db, tt.files, tt.version)
		})
	}
}

func TestPostgresMigrationRecovery_AppliedButNotRecorded(t *testing.T) {
	for _, tt := range interruptedMigrations {
		t.Run(tt.name, func(t *testing.T) {
			databaseURL := newTestDatabase(t)
			db := openTestDatabase(t, databaseURL)

			// given
			require.NoError(t, <-startMigrations(t, databaseURL, tt.files))
			markDirty(t, db)

			// when several pods start
			var starts [4]<-chan error
			for i := range starts {
				starts[i] = startMigrations(t, databaseURL, tt.files)
			}

			// then
			for _, started := range starts {
				require.NoError(t, <-started)
			}
			requireMigrated(t, db, tt.files, tt.version)
		})
	}
}

// The version is also dirty while another pod migrates. A reset at that moment would apply the file twice.
func TestPostgresMigrationRecovery_RunningMigration(t *testing.T) {
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	openGate := closeGate(t, db)
	files := fstest.MapFS{
		"0001_create_items.up.sql": sqlFile(createItems),
		"0002_add_columns.up.sql":  sqlFile(addColumns + "INSERT INTO items SELECT count(*) FROM items;"),
	}

	// given a pod that has connected before another pod migrates
	migrations, latest := readMigrations(t, files)
	driver, err := postgres.WithInstance(openTestDatabase(t, databaseURL), &postgres.Config{})
	require.NoError(t, err)
	migrating := startMigrations(t, databaseURL, files)
	waitForLockWaiters(t, db, 1)

	// when
	waiting := make(chan error, 1)
	go func() {
		_, err := migrateSchema(driver, migrations, latest, logger.Development())
		waiting <- err
	}()
	waitForLockWaiters(t, db, 2)

	// then it waits longer than a migration waits for a table lock
	time.Sleep(3500 * time.Millisecond)
	require.Empty(t, waiting)
	requireVersion(t, db, 2, true)
	openGate()
	require.NoError(t, <-migrating)
	require.NoError(t, <-waiting)
	requireMigrated(t, db, files, 2)
	var runs int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM items").Scan(&runs))
	require.Equal(t, 1, runs)
}

// TestPostgresMigrationRecovery_CorrectedFile uses a file that only fails when the table has rows.
func TestPostgresMigrationRecovery_CorrectedFile(t *testing.T) {
	previousRelease := fstest.MapFS{"0001_create_items.up.sql": sqlFile(createItems)}
	original := fstest.MapFS{
		"0001_create_items.up.sql": sqlFile(createItems),
		"0002_add_amount.up.sql":   sqlFile("ALTER TABLE items ADD COLUMN IF NOT EXISTS amount INT NOT NULL;"),
	}
	corrected := fstest.MapFS{
		"0001_create_items.up.sql": sqlFile(createItems),
		"0002_add_amount.up.sql":   sqlFile("ALTER TABLE items ADD COLUMN IF NOT EXISTS amount INT NOT NULL DEFAULT 0;"),
	}

	t.Run("original file failed", func(t *testing.T) {
		databaseURL := newTestDatabase(t)
		db := openTestDatabase(t, databaseURL)
		require.NoError(t, <-startMigrations(t, databaseURL, previousRelease))
		_, err := db.ExecContext(t.Context(), "INSERT INTO items VALUES (1)")
		require.NoError(t, err)

		// Every start reports the SQL error, not only the first one.
		for range 2 {
			require.ErrorContains(t, <-startMigrations(t, databaseURL, original), "contains null values")
			requireVersion(t, db, 1, false)
			requireMigrationLockFree(t, db)
		}
		require.NoError(t, <-startMigrations(t, databaseURL, previousRelease))

		require.NoError(t, <-startMigrations(t, databaseURL, corrected))
		requireMigrated(t, db, corrected, 2)
	})

	t.Run("original file succeeded", func(t *testing.T) {
		databaseURL := newTestDatabase(t)
		db := openTestDatabase(t, databaseURL)
		require.NoError(t, <-startMigrations(t, databaseURL, original))

		require.NoError(t, <-startMigrations(t, databaseURL, corrected))
		requireVersion(t, db, 2, false)
	})
}

// TestPostgresMigrationRecovery_FilesApplyTwice recovers every embedded file right after it was applied.
func TestPostgresMigrationRecovery_FilesApplyTwice(t *testing.T) {
	const insertKeys = "INSERT INTO api_keys (id, username, name, key_hash, user_groups, subscription"
	// 0003 adds a required column without a default, so it only works on an empty table.
	rowsAfter := map[string]string{
		"0003_add_subscription_column.up.sql": insertKeys + `) VALUES
			('1', 'alice', 'first', 'hash-1', '{group1}', 'sub1'),
			('2', 'bob', 'second', 'hash-2', '{}', 'sub2')`,
		"0004_add_tenant_column.up.sql": insertKeys + `, tenant, status) VALUES
			('3', 'alice', 'first', 'hash-3', '{group1,group2}', 'sub1', 'other-tenant', 'active'),
			('4', 'carol', 'second', 'hash-4', '{}', 'sub1', 'other-tenant', 'revoked')`,
	}
	names, err := fs.Glob(schema.FS, "*.up.sql")
	require.NoError(t, err)
	require.NotEmpty(t, names)

	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	files := fstest.MapFS{}
	for _, name := range names {
		content, err := schema.FS.ReadFile(name)
		require.NoError(t, err)
		files[name] = &fstest.MapFile{Data: content}

		// An interrupted file has to leave nothing behind, so it must not contain a COMMIT.
		assert.False(t, endsTransaction(t, db, string(content)), "%s ends its transaction", name)

		require.NoError(t, <-startMigrations(t, databaseURL, files), name)
		schemaOnce, rowsOnce := schemaOf(t, db), rowsOf(t, db)
		markDirty(t, db)
		require.NoError(t, <-startMigrations(t, databaseURL, files), "%s can't be applied twice", name)
		assert.Equal(t, schemaOnce, schemaOf(t, db), "%s changes the schema when it's applied twice", name)
		assert.Equal(t, rowsOnce, rowsOf(t, db), "%s changes rows when it's applied twice", name)

		if rows, ok := rowsAfter[name]; ok {
			_, err := db.ExecContext(t.Context(), rows)
			require.NoError(t, err)
		}
	}
	var tenants int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(DISTINCT tenant) FROM api_keys").Scan(&tenants))
	require.Equal(t, 2, tenants)
}

// Key lookups wait behind a migration that waits for a table lock, so it has to give up and leave a clean version.
func TestPostgresMigrationRecovery_BlockedByOpenTransaction(t *testing.T) {
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	files := fstest.MapFS{"0001_create_items.up.sql": sqlFile(createItems)}
	require.NoError(t, <-startMigrations(t, databaseURL, files))
	files["0002_add_column.up.sql"] = sqlFile("ALTER TABLE items ADD COLUMN IF NOT EXISTS a INT;")

	// given
	open, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = open.ExecContext(t.Context(), "SELECT * FROM items")
	require.NoError(t, err)

	// when
	started := startMigrations(t, databaseURL, files)

	// then
	require.Eventually(t, func() bool { return len(started) == 1 }, 10*time.Second, 50*time.Millisecond, "the migration still waits")
	require.ErrorContains(t, <-started, "55P03")
	requireVersion(t, db, 1, false)
	requireMigrationLockFree(t, db)
	require.NoError(t, open.Commit())
	require.NoError(t, <-startMigrations(t, databaseURL, files))
	requireMigrated(t, db, files, 2)
}

// The version must not stay dirty when another session, such as a backup, uses schema_migrations.
func TestPostgresMigrationRecovery_BlockedReset(t *testing.T) {
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	files := fstest.MapFS{"0001_create_items.up.sql": sqlFile(createItems)}
	require.NoError(t, <-startMigrations(t, databaseURL, files))
	files["0002_add_column.up.sql"] = sqlFile("ALTER TABLE items ADD COLUMN IF NOT EXISTS a INT;")
	open, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = open.ExecContext(t.Context(), "SELECT * FROM items")
	require.NoError(t, err)

	// given a backup that starts while the migration waits
	started := startMigrations(t, databaseURL, files)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		version, _ := schemaVersion(t, db)
		require.Equal(c, 2, version)
	}, 10*time.Second, 20*time.Millisecond)
	backup, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = backup.ExecContext(t.Context(), "SELECT * FROM schema_migrations")
	require.NoError(t, err)

	// when it takes longer than the lock_timeout of the migration, once for the file and once for the reset
	time.Sleep(6500 * time.Millisecond)
	require.Empty(t, started, "the reset has to wait")
	require.NoError(t, backup.Commit())

	// then
	require.ErrorContains(t, <-started, "55P03")
	requireVersion(t, db, 1, false)
	requireMigrationLockFree(t, db)
}

func sqlFile(content string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(content)}
}

func readMigrations(t *testing.T, files fs.FS) (source.Driver, uint) {
	t.Helper()

	migrations, err := iofs.New(files, ".")
	require.NoError(t, err)
	latest, err := latestVersion(migrations)
	require.NoError(t, err)
	return migrations, latest
}

// startMigrations runs the migrations in files like a new pod, with its own connection pool.
func startMigrations(t *testing.T, databaseURL string, files fs.FS) <-chan error {
	t.Helper()

	migrations, latest := readMigrations(t, files)
	db := openTestDatabase(t, databaseURL)

	started := make(chan error, 1)
	go func() {
		driver, err := postgres.WithInstance(db, &postgres.Config{})
		if err == nil {
			_, err = migrateSchema(driver, migrations, latest, logger.Development())
		}
		started <- err
	}()
	return started
}

// closeGate stops addColumns until the returned function is called.
func closeGate(t *testing.T, db *sql.DB) func() {
	t.Helper()

	gate, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = gate.ExecContext(t.Context(), "SELECT pg_advisory_xact_lock(14)")
	require.NoError(t, err)
	return func() { require.NoError(t, gate.Commit()) }
}

// endsTransaction applies the file in a transaction, compares the transaction ID and rolls back.
func endsTransaction(t *testing.T, db *sql.DB, file string) bool {
	t.Helper()

	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }() // Fails when the file has ended the transaction.

	var before, after int64
	require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT txid_current()").Scan(&before))
	_, err = tx.ExecContext(t.Context(), file)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT txid_current()").Scan(&after))
	return before != after
}

func markDirty(t *testing.T, db *sql.DB) {
	t.Helper()

	_, err := db.ExecContext(t.Context(), "UPDATE schema_migrations SET dirty = TRUE")
	require.NoError(t, err)
}

// requireMigrated compares the schema with one from a run without interruption.
func requireMigrated(t *testing.T, db *sql.DB, files fs.FS, version int) {
	t.Helper()

	databaseURL := newTestDatabase(t)
	require.NoError(t, <-startMigrations(t, databaseURL, files))

	require.Equal(t, schemaOf(t, openTestDatabase(t, databaseURL)), schemaOf(t, db))
	requireVersion(t, db, version, false)
	requireMigrationLockFree(t, db)
}

func requireVersion(t *testing.T, db *sql.DB, version int, dirty bool) {
	t.Helper()

	actualVersion, actualDirty := schemaVersion(t, db)
	require.Equal(t, version, actualVersion)
	require.Equal(t, dirty, actualDirty)
}

func schemaOf(t *testing.T, db *sql.DB) string {
	t.Helper()

	var definition string
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT coalesce(string_agg(line, E'\n' ORDER BY line), '') FROM (
			SELECT format('column %s.%s %s %s nullable=%s default=%s',
				table_name, ordinal_position, column_name, data_type, is_nullable, column_default) AS line
			FROM information_schema.columns WHERE table_schema = 'public'
			UNION ALL
			SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
			UNION ALL
			SELECT format('constraint %s.%s %s', conrelid::regclass, conname, pg_get_constraintdef(oid))
			FROM pg_constraint WHERE connamespace = 'public'::regnamespace
		) AS lines`).Scan(&definition))
	return definition
}

// rowsOf returns the rows of every table that a migration can change.
func rowsOf(t *testing.T, db *sql.DB) string {
	t.Helper()

	var rows string
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT string_agg(table_name || query_to_xml(format('SELECT * FROM %I t ORDER BY t::text', table_name), true, false, '')::text,
			E'\n' ORDER BY table_name)
		FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name <> 'schema_migrations'`).Scan(&rows))
	return rows
}
