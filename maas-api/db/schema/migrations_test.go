package schema_test

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
)

// Two pull requests that add the same number conflict in migrations.sum. Without it git merges
// both, and maas-api can't start.
func TestMigrationsSumMatchesFiles(t *testing.T) {
	migrations, err := schema.Migrations(schema.FS)
	require.NoError(t, err)
	sum, err := os.ReadFile("migrations.sum")
	require.NoError(t, err)

	var list strings.Builder
	require.NoError(t, schema.WriteList(&list, migrations))
	assert.Equal(t, list.String(), string(sum),
		"migrations.sum needs the expected lines. Add the line of a new migration at the end. Don't edit a merged migration, add a new one")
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
