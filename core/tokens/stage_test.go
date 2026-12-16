package tokens

import (
	"strings"
	"testing"
)

func TestStageScopeIsValid(t *testing.T) {
	got, err := NormalizeScopes([]string{"Stage", "environment:stage", "read"})
	if err != nil || strings.Join(got, ",") != "environment:stage,read,stage" {
		t.Fatalf("got %v %v", got, err)
	}
}
