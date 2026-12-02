package postgres

import (
	"strings"
	"testing"
)

// The one rule for a subject that every component of the platform applies (H6, ADR-0001 D82).
func TestValidSubjectSharedVectors(t *testing.T) {
	for _, bad := range []string{"", "  ", "  ", "(none)", "[erased]", "erased-1", "Erased-1", "DELETED-x", "deleted-", "a\x00b", "a\nb", "a\u0085b", "a\x7fb", "\xff", strings.Repeat("é", 513)} {
		if err := ValidSubject(bad); err == nil {
			t.Errorf("%q is accepted", bad)
		}
	}
	for _, ok := range []string{strings.Repeat("é", 512), "erased", "alice-erased-1", "ops", "9b2c1f0e-0d6a-4c53-8a47-5f0f0e3d2a11", "(none) of them", "[erased] x"} {
		if err := ValidSubject(ok); err != nil {
			t.Errorf("%q is refused: %v", ok, err)
		}
	}
}
