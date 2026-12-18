package api

import (
	"slices"
	"testing"
)

// A counter's growth per step; a drop is a server restart from 0.
func TestIncreases(t *testing.T) {
	got := increases([]float64{0, 3, 3, 10, 2, 5})
	if want := []uint64{0, 3, 0, 7, 2, 3}; !slices.Equal(got, want) {
		t.Fatalf("increases = %v, want %v", got, want)
	}
}
