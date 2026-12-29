// Package released records the migrations of each release. A database applies a migration once and
// remembers only its number, so a released migration can't change anymore. The tests in this package
// compare the files in db/schema with the record.
//
// Each release has a file <version>.txt with the output of maas-api --list-migrations. The files of
// releases without that flag were made from the source of the image. A release branch needs only
// the releases that can be upgraded to it. maas-api doesn't import this package.
package released

import (
	"bufio"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
)

//go:embed *.txt
var files embed.FS

// Correction declares that a released migration has other content now. Databases that applied the
// released content keep it.
type Correction struct {
	Released schema.Migration
	// Checksum is the one of the corrected file.
	Checksum string
	Reason   string
}

// Corrections lists the declared corrections. When releases shipped several contents of a migration,
// each of them needs an entry.
var Corrections = []Correction{}

// IsCorrected reports whether current is a declared correction of released.
func IsCorrected(released, current schema.Migration) bool {
	return slices.ContainsFunc(Corrections, func(c Correction) bool {
		corrected := c.Released
		corrected.Checksum = c.Checksum
		return c.Released == released && corrected == current && strings.TrimSpace(c.Reason) != ""
	})
}

// Release is a released version and the migrations in its image.
type Release struct {
	Version    string
	Migrations []schema.Migration
}

// Releases returns the recorded releases.
func Releases() ([]Release, error) {
	names, err := fs.Glob(files, "*.txt")
	if err != nil {
		return nil, fmt.Errorf("failed to find releases: %w", err)
	}

	releases := make([]Release, 0, len(names))
	for _, name := range names {
		file, err := files.Open(name)
		if err != nil {
			return nil, fmt.Errorf("failed to open release: %w", err)
		}
		migrations, err := ReadList(file)
		if err != nil {
			return nil, fmt.Errorf("db/released/%s: %w", name, err)
		}
		releases = append(releases, Release{Version: strings.TrimSuffix(name, ".txt"), Migrations: migrations})
	}
	return releases, nil
}

// ReadList reads the output of maas-api --list-migrations. Columns after the checksum are ignored.
func ReadList(r io.Reader) ([]schema.Migration, error) {
	var migrations []schema.Migration
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		columns := strings.Fields(lines.Text())
		if len(columns) < 3 {
			return nil, fmt.Errorf("line %q needs a number, a name and a checksum", lines.Text())
		}
		number, err := strconv.ParseUint(columns[0], 10, 16)
		if err != nil {
			return nil, fmt.Errorf("line %q doesn't start with a number: %w", lines.Text(), err)
		}
		m := schema.Migration{Number: uint(number), Name: columns[1], Checksum: columns[2]}
		if len(migrations) > 0 && m.Number <= migrations[len(migrations)-1].Number {
			return nil, fmt.Errorf("%s comes after %s", m, migrations[len(migrations)-1])
		}
		migrations = append(migrations, m)
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("failed to read the list: %w", err)
	}
	if len(migrations) == 0 {
		// The output of an image without the flag. An empty list would fit every other one.
		return nil, errors.New("the list is empty")
	}
	return migrations, nil
}
