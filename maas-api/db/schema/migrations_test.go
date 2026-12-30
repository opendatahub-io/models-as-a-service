package schema_test

import (
	"flag"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
)

var update = flag.Bool("update", false, "add the lines of new migrations to migrations.sum")

// Two pull requests that add the same number conflict in migrations.sum. Without it git merges
// both, and maas-api can't start.
func TestMigrationsSumMatchesFiles(t *testing.T) {
	migrations, err := schema.Migrations(schema.FS)
	require.NoError(t, err)
	sum, err := os.ReadFile("migrations.sum")
	require.NoError(t, err)

	var list strings.Builder
	require.NoError(t, schema.WriteList(&list, migrations))
	if *update {
		sum = []byte(withNewLines(string(sum), list.String()))
		require.NoError(t, os.WriteFile("migrations.sum", sum, 0o600)) //nolint:gosec // The path is a constant.
	}
	assert.Equal(t, list.String(), string(sum),
		"Run make generate to add the line of a new migration. Don't edit a merged migration, add a new one. "+
			"If yours isn't merged yet, delete its line first")
}

// withNewLines adds the lines of list whose number isn't in sum. It keeps every line of sum, so the
// test still fails for an edited or a removed migration.
func withNewLines(sum, list string) string {
	lines := slices.Collect(strings.Lines(sum))
	for line := range strings.Lines(list) {
		number, _, _ := strings.Cut(line, " ")
		if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, number+" ") }) {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	return strings.Join(lines, "")
}

func TestWithNewLines(t *testing.T) {
	tests := []struct {
		name, sum, list, want string
	}{
		{"new migration", "0001 a aa\n", "0001 a aa\n0002 b bb\n", "0001 a aa\n0002 b bb\n"},
		{"line lost in a merge", "0001 a aa\n0003 c cc\n", "0001 a aa\n0002 b bb\n0003 c cc\n", "0001 a aa\n0002 b bb\n0003 c cc\n"},
		{"edited migration", "0001 a aa\n", "0001 a edited\n", "0001 a aa\n"},
		{"removed migration", "0001 a aa\n0002 b bb\n", "0001 a aa\n", "0001 a aa\n0002 b bb\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, withNewLines(tt.sum, tt.list))
		})
	}
}

func TestMigrations(t *testing.T) {
	files := fstest.MapFS{
		"10_c.up.sql":     {Data: []byte("SELECT 10;\n")},
		"0002_b.up.sql":   {Data: []byte("SELECT 2;\r\n")},
		"0002_b.down.sql": {Data: []byte("SELECT -2;\n")},
		"0001_a.up.sql":   {},
	}

	migrations, err := schema.Migrations(files)

	require.NoError(t, err)
	var list strings.Builder
	require.NoError(t, schema.WriteList(&list, migrations))
	assert.Equal(t, `0001 a e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
0002 b c2fb0d1c749ca4844e0da66c12a21108d2505f9b0bfe070ce0ed099365a43e63
0010 c 58265d0440e75a2734f7ba1d36def58dca54772d82d238cac8b220f1de05d784
`, list.String())
}

func TestMigrationsRejectsFilesThatMaasAPICannotUse(t *testing.T) {
	tests := []struct {
		name string
		file string
		want string
	}{
		{"number used by two up files", "0001_other.up.sql", "duplicate migration file: 0001_other.up.sql"},
		{"number used by two down files", "0001_other.down.sql", "duplicate migration file: 0001_other.down.sql"},
		{"down file without an up file", "0002_b.down.sql", "migration 0002 has no .up.sql file"},
		{"no direction in the name", "0002_b.sql", "0002_b.sql is not named like"},
		{"no underscore after the number", "0002-b.up.sql", "0002-b.up.sql is not named like"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := schema.Migrations(fstest.MapFS{"0001_a.up.sql": {}, "0001_a.down.sql": {}, tt.file: {}})
			require.ErrorContains(t, err, tt.want)
		})
	}
}
