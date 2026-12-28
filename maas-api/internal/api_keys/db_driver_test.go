package api_keys //nolint:testpackage // Tests the unexported latestVersion.

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLatestVersion(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  uint
	}{
		{name: "single file", files: []string{"0001_a.up.sql"}, want: 1},
		{name: "up and down files", files: []string{"0001_a.up.sql", "0002_b.up.sql", "0002_b.down.sql"}, want: 2},
		{name: "gap", files: []string{"0001_a.up.sql", "0002_b.up.sql", "0010_c.up.sql"}, want: 10},
		{name: "numeric order", files: []string{"9_a.up.sql", "10_b.up.sql"}, want: 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{}
			for _, name := range tt.files {
				fsys[name] = &fstest.MapFile{}
			}
			files, err := iofs.New(fsys, ".")
			require.NoError(t, err)

			got, err := latestVersion(files)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLatestVersion_NoFiles(t *testing.T) {
	files, err := iofs.New(fstest.MapFS{}, ".")
	require.NoError(t, err)

	_, err = latestVersion(files)

	require.ErrorIs(t, err, fs.ErrNotExist)
}
