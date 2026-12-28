package deploy

import (
	"strings"
	"testing"
	"unicode/utf8"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

func TestStepsThatEnded(t *testing.T) {
	var b BuildStats
	ended := map[string]endedStep{}
	long := strings.Repeat("é", maxStepName)
	for _, x := range []struct {
		id, name string
		cached   bool
		ms       int64
	}{{"from", "[1/3] FROM node:24", true, 5}, {"int", "[internal] load metadata", false, 1}, {"run", long, true, 0}, {"from", "[1/3] FROM node:24", false, 900}} {
		b.finished(x.name, &builderv1.StepFinished{StepId: x.id, Cached: x.cached, DurationMs: x.ms}, ended)
	}
	if b.Steps != 3 || b.Cached != 1 || len(b.StepList) != 2 || b.StepList[0] != (BuildStep{"[1/3] FROM node:24", false, 900}) {
		t.Errorf("%+v", b)
	}
	if n := b.StepList[1].Name; !utf8.ValidString(n) || len(n) > maxStepName {
		t.Error("a name was cut inside a character")
	}
}
