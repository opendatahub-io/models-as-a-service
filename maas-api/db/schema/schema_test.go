package schema

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// A 3.5 database is left at schema version 9. Startup calls versionExists on
// that version before it looks for anything newer, so migrations 8 and 9 have
// to stay in the embedded set.
func TestEmbeddedMigrationsReachVersion9(t *testing.T) {
	src, err := iofs.New(FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := src.Close(); err != nil {
			t.Error(err)
		}
	})

	version, err := src.First()
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("first migration = %d, want 1", version)
	}

	for want := uint(2); want <= 9; want++ {
		next, err := src.Next(version)
		if err != nil {
			t.Fatalf("next after %d: %v", version, err)
		}
		if next != want {
			t.Fatalf("next after %d = %d, want %d", version, next, want)
		}
		version = next
	}

	if _, err := src.Next(version); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("next after %d = %v, want os.ErrNotExist", version, err)
	}

	assertUpContains(t, src, 8, "ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT ''")
	assertUpContains(t, src, 9, "ADD COLUMN IF NOT EXISTS issuer TEXT NOT NULL DEFAULT ''")

	if _, ident, err := src.ReadDown(8); err != nil {
		t.Fatalf("read down 8 (%s): %v", ident, err)
	}
	if _, ident, err := src.ReadDown(9); err != nil {
		t.Fatalf("read down 9 (%s): %v", ident, err)
	}
}

func assertUpContains(t *testing.T, src source.Driver, version uint, want string) {
	t.Helper()

	body, ident, err := src.ReadUp(version)
	if err != nil {
		t.Fatalf("read up %d: %v", version, err)
	}
	defer body.Close()

	sql, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sql), want) {
		t.Fatalf("migration %d (%s) = %q, want it to contain %q", version, ident, sql, want)
	}
}
