package postgres

import (
	"io/fs"
	"slices"
	"testing"

	"idp-cmi/migrations"
)

// ADR-0001 D103: a migration below the newest one that ran, and that has not run, is named.
func TestMissingMigrationsAreTheOnesBelowTheNewestThatRan(t *testing.T) {
	known := []migration{{version: 1, name: "0001_a.sql"}, {version: 2, name: "0002_b.sql"}, {version: 3, name: "0003_c.sql"}, {version: 4, name: "0004_d.sql"}}
	for _, c := range []struct {
		name    string
		applied []int
		want    []string
	}{
		{"an empty database", nil, nil},
		{"all applied", []int{1, 2, 3, 4}, nil},
		{"the last two pending", []int{1, 2}, nil},
		{"a gap in the middle", []int{4, 1, 3}, []string{"0002_b.sql"}},
		{"two gaps", []int{2, 4}, []string{"0001_a.sql", "0003_c.sql"}},
		{"a database newer than the binary", []int{1, 2, 3, 4, 5, 7}, nil},
		{"a newer database with a gap", []int{1, 2, 4, 5}, []string{"0003_c.sql"}},
	} {
		if got := missingMigrations(c.applied, known); !slices.Equal(got, c.want) {
			t.Errorf("%s: missing %v, want %v", c.name, got, c.want)
		}
	}
}

// A file that was forgotten, or two of one number, is seen here and not in a database (ADR-0001 D103).
func TestTheEmbeddedMigrationsAreNumberedFromOneWithoutAGap(t *testing.T) {
	files, err := fs.Glob(migrations.FS, "*.sql")
	known := load()
	if err != nil || len(known) == 0 || len(known) != len(files) { // load passes over a name it cannot read
		t.Fatalf("%d migrations loaded of the files %v (%v)", len(known), files, err)
	}
	for i, m := range known {
		if m.version != i+1 {
			t.Fatalf("%s is in the place of number %d", m.name, i+1)
		}
	}
}
