package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// Migration is an up migration. maas-api never runs the down migrations.
type Migration struct {
	Number uint
	Name   string
	// Checksum is the SHA-256 of the file as it is, the same as sha256sum prints. A change of a
	// comment or a line ending counts too.
	Checksum string
}

func (m Migration) String() string {
	return fmt.Sprintf("%04d_%s", m.Number, m.Name)
}

// Migrations returns the migrations in fsys, lowest number first. It reads them the way maas-api
// does at startup, so it fails for files that maas-api can't start with.
func Migrations(fsys fs.FS) ([]Migration, error) {
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("failed to find migrations: %w", err)
	}
	for _, file := range files {
		if _, err := source.DefaultParse(file); err != nil {
			// golang-migrate skips such a file without an error.
			return nil, fmt.Errorf("%s is not named like 0001_name.up.sql or 0001_name.down.sql: %w", file, err)
		}
	}

	driver, err := iofs.New(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("failed to load migrations: %w", err)
	}
	migrations := make([]Migration, 0, len(files))
	number, err := driver.First()
	for ; err == nil; number, err = driver.Next(number) {
		m, err := readMigration(driver, number)
		if err != nil {
			return nil, err
		}
		migrations = append(migrations, m)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to find the next migration: %w", err)
	}
	return migrations, nil
}

func readMigration(driver source.Driver, number uint) (Migration, error) {
	file, name, err := driver.ReadUp(number)
	if err != nil {
		return Migration{}, fmt.Errorf("migration %04d has no .up.sql file: %w", number, err)
	}
	defer file.Close()

	checksum := sha256.New()
	if _, err := io.Copy(checksum, file); err != nil {
		return Migration{}, fmt.Errorf("failed to read migration %04d: %w", number, err)
	}
	return Migration{Number: number, Name: name, Checksum: hex.EncodeToString(checksum.Sum(nil))}, nil
}

// WriteList writes a line with number, name and checksum for each migration. The files in
// db/released have this format.
func WriteList(w io.Writer, migrations []Migration) error {
	for _, m := range migrations {
		if _, err := fmt.Fprintf(w, "%04d %s %s\n", m.Number, m.Name, m.Checksum); err != nil {
			return fmt.Errorf("failed to write the list of migrations: %w", err)
		}
	}
	return nil
}
