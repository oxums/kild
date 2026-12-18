package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestBelowLayout(t *testing.T) {
	if got := belowLayout(nil, 108, 72); got != (Position{}) {
		t.Fatalf("empty canvas: got %+v, want the origin", got)
	}
	layout := map[string]domain.Position{"a": {X: 40, Y: -80}, "b": {X: -420, Y: 40}}
	if got := belowLayout(layout, 108, 72); got != (Position{X: -420, Y: 40 + 108 + 72}) {
		t.Fatalf("got %+v, want left-aligned one row under the lowest card", got)
	}
}
