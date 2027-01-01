package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac/ts"
)

// Edge case 17 of docs/33 "iacts": every keyword of every settings schema has
// a type, so a new one is noticed here and not as a field typed unknown.
func TestGeneratorCoversSchemas(t *testing.T) {
	kinds := iacKinds()
	if len(kinds) != len(domain.ResourceKinds) {
		t.Fatalf("%d kinds of %d", len(kinds), len(domain.ResourceKinds))
	}
	file, unknown := ts.Generate(ts.Input{Kinds: kinds})
	if len(unknown) > 0 {
		t.Errorf("core/iac/ts/schema.go does not know: %q", unknown)
	}
	if len(file) < 10_000 {
		t.Errorf("only %d bytes", len(file))
	}
}
