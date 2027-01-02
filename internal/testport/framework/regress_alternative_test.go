package framework

import (
	"os"
	"path/filepath"
	"testing"
)

// TestClosestAlternative pins M0150-0149: like pg_regress results_differ, an
// output that matches <case>_N.out passes, and otherwise the alternative
// closest to the output is the one compared.
func TestClosestAlternative(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "c.out")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("c.out", "a\nb\nc\n")
	write("c_1.out", "a\nskip\n")
	write("c_2.out", "a\nb\nx\n")
	norm := func(s string) string { return NormalizeRegressOutput(s) }

	if alt, ok := closestAlternative(base, norm("a\nb\nc\n"), norm("a\nskip\n")); !ok || filepath.Base(alt) != "c_1.out" {
		t.Errorf("exact match with c_1.out: got %q, %v", alt, ok)
	}
	if alt, ok := closestAlternative(base, norm("a\nb\nc\n"), norm("a\nb\ny\n")); ok || alt != norm("a\nb\nx\n") && alt != "" {
		t.Errorf("no match: got %q, %v", alt, ok)
	}
	if alt, ok := closestAlternative(base, norm("a\nb\nc\n"), norm("z\nz\nz\nz\n")); ok {
		t.Errorf("no alternative matches: got %q, %v", alt, ok)
	}
}
