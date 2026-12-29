package released_test

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/released"
	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
)

func TestReleasedMigrationsAreUnchanged(t *testing.T) {
	migrations, err := schema.Migrations(schema.FS)
	require.NoError(t, err)
	releases, err := released.Releases()
	require.NoError(t, err)

	for _, problem := range problems(migrations, releases) {
		t.Error(problem)
	}
}

func TestProblems(t *testing.T) {
	a := schema.Migration{Number: 1, Name: "a", Checksum: "aa"}
	b := schema.Migration{Number: 2, Name: "b", Checksum: "bb"}
	c := schema.Migration{Number: 3, Name: "c", Checksum: "cc"}
	d := schema.Migration{Number: 4, Name: "d", Checksum: "dd"}
	edited := schema.Migration{Number: 2, Name: "b", Checksum: "edited"}
	editedAgain := schema.Migration{Number: 2, Name: "b", Checksum: "edited again"}
	other := schema.Migration{Number: 2, Name: "other", Checksum: "bb"}

	tests := []struct {
		name        string
		migrations  []schema.Migration
		corrections []released.Correction
		// want has the beginning of each problem.
		want []string
	}{
		{name: "same as the last release", migrations: []schema.Migration{a, b, c}},
		{name: "new migration", migrations: []schema.Migration{a, b, c, d}},
		{
			name:       "edited",
			migrations: []schema.Migration{a, edited, c},
			want:       []string{"0002_b: the content differs from the one released in 1.0, 1.1. Restore it"},
		},
		{
			name:       "renamed, or number used again",
			migrations: []schema.Migration{a, other, c},
			want:       []string{"0002_other: the number belongs to 0002_b, released in 1.0, 1.1. Keep that file"},
		},
		{
			name:       "last one missing",
			migrations: []schema.Migration{a, b},
			want:       []string{"0003_c: the file is missing, but it was released in 1.1. Port it"},
		},
		{
			name:       "released one removed",
			migrations: []schema.Migration{a, c},
			want: []string{
				"0003_c: 0002 is missing before it",
				"0002_b: the file is missing, but it was released in 1.0, 1.1. Port it",
			},
		},
		{
			name:       "number left out",
			migrations: []schema.Migration{a, b, c, {Number: 5, Name: "e", Checksum: "ee"}},
			want:       []string{"0005_e: 0004 is missing before it"},
		},
		{
			name:        "correction with a reason",
			migrations:  []schema.Migration{a, edited, c},
			corrections: []released.Correction{{Released: b, Checksum: "edited", Reason: "fails on a table with rows"}},
		},
		{
			name:        "correction without a reason",
			migrations:  []schema.Migration{a, edited, c},
			corrections: []released.Correction{{Released: b, Checksum: "edited", Reason: " "}},
			want:        []string{"0002_b: the content differs"},
		},
		{
			name:        "correction for other content",
			migrations:  []schema.Migration{a, editedAgain, c},
			corrections: []released.Correction{{Released: b, Checksum: "edited", Reason: "fails on a table with rows"}},
			want:        []string{"0002_b: the content differs"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := released.Corrections
			t.Cleanup(func() { released.Corrections = original })
			released.Corrections = tt.corrections

			got := problems(tt.migrations, []released.Release{
				{Version: "1.0", Migrations: []schema.Migration{a, b}},
				{Version: "1.1", Migrations: []schema.Migration{a, b, c}},
			})

			require.Len(t, got, len(tt.want), "problems: %q", got)
			for i, want := range tt.want {
				assert.True(t, strings.HasPrefix(got[i], want), "%q should start with %q", got[i], want)
			}
		})
	}
}

// A release that shipped a correction has other content than the releases before it.
func TestProblemsAfterReleasedCorrection(t *testing.T) {
	before := schema.Migration{Number: 1, Name: "a", Checksum: "before"}
	corrected := schema.Migration{Number: 1, Name: "a", Checksum: "corrected"}
	releases := []released.Release{
		{Version: "1.0", Migrations: []schema.Migration{before}},
		{Version: "1.1", Migrations: []schema.Migration{corrected}},
	}
	original := released.Corrections
	t.Cleanup(func() { released.Corrections = original })
	released.Corrections = []released.Correction{{Released: before, Checksum: "corrected", Reason: "fails on a table with rows"}}

	assert.Empty(t, problems([]schema.Migration{corrected}, releases))

	got := problems([]schema.Migration{before}, releases)
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "0001_a: the content differs from the one released in 1.1.")
}

func TestReadList(t *testing.T) {
	migrations, err := released.ReadList(strings.NewReader("0001 a aa\n0002 b bb a later column\r\n"))

	require.NoError(t, err)
	assert.Equal(t, []schema.Migration{{Number: 1, Name: "a", Checksum: "aa"}, {Number: 2, Name: "b", Checksum: "bb"}}, migrations)
}

func TestReadListReportsReadError(t *testing.T) {
	_, err := released.ReadList(io.MultiReader(strings.NewReader("0001 a aa\n"), iotest.ErrReader(errors.New("broken"))))

	require.EqualError(t, err, "failed to read the list: broken")
}

func TestReadListRejects(t *testing.T) {
	tests := []struct {
		name, list, want string
	}{
		{"output of an image without the flag", "", "the list is empty"},
		{"missing checksum", "0001 a\n", "needs a number, a name and a checksum"},
		{"other text", "flag provided but not defined\n", "doesn't start with a number"},
		{"timestamp as number", "20261230 a aa\n", "value out of range"},
		{"number used twice", "0001 a aa\n0001 b bb\n", "0001_b comes after 0001_a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := released.ReadList(strings.NewReader(tt.list))
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// problems returns why migrations don't continue the ones of the releases.
func problems(migrations []schema.Migration, releases []released.Release) []string {
	var problems []string
	var last uint
	for _, m := range migrations {
		if m.Number != last+1 {
			problems = append(problems, fmt.Sprintf("%s: %04d is missing before it", m, last+1))
		}
		last = m.Number
	}

	var shipped []schema.Migration
	versions := map[schema.Migration][]string{}
	for _, release := range releases {
		for _, m := range release.Migrations {
			if versions[m] == nil {
				shipped = append(shipped, m)
			}
			versions[m] = append(versions[m], release.Version)
		}
	}
	for _, m := range shipped {
		in := strings.Join(versions[m], ", ")
		i := slices.IndexFunc(migrations, func(other schema.Migration) bool { return other.Number == m.Number })
		switch {
		case i < 0:
			problems = append(problems, fmt.Sprintf("%s: the file is missing, but it was released in %s. "+
				"Port it with the same number and content, from main or from the branch that has it", m, in))
		case migrations[i].Name != m.Name:
			problems = append(problems, fmt.Sprintf("%s: the number belongs to %s, released in %s. "+
				"Keep that file and use the next free number", migrations[i], m, in))
		case migrations[i] != m && !released.IsCorrected(m, migrations[i]):
			problems = append(problems, fmt.Sprintf("%s: the content differs from the one released in %s. Restore it and add a new migration. "+
				"If the released file has to change, add it with the reason to Corrections in db/released/released.go", m, in))
		}
	}
	return problems
}
