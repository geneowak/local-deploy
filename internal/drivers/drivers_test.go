package drivers_test

import (
	"slices"
	"testing"

	"github.com/geneowak/local-deploy/internal/drivers"
)

func TestBuiltin(t *testing.T) {
	names := drivers.Names()
	if !slices.Equal(names, []string{"generic", "go", "hugo", "laravel", "spa"}) {
		t.Fatalf("Names = %v", names)
	}
	if !slices.IsSorted(names) || len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Fatalf("names must be sorted and unique: %v", names)
	}
	for _, name := range names {
		if d, ok := drivers.Lookup(name); !ok || d.Name != name {
			t.Errorf("Lookup(%q) = %v, %v", name, d, ok)
		}
	}
	if _, ok := drivers.Lookup("rails"); ok {
		t.Error("Lookup(rails) succeeded")
	}
}
