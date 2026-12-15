package fake

import (
	"encoding/json"
	"testing"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// D72: an inline Dockerfile builds with no source, one step per instruction.
func TestInlineDockerfile(t *testing.T) {
	b := &builder{}
	if _, err := b.cfg.Set(json.RawMessage(`{"platforms":["linux/amd64"]}`)); err != nil {
		t.Fatal(err)
	}
	src := &builderv1.Source{DockerfileInline: "FROM alpine\n# note\nRUN true\n"}
	if d := b.validate(&builderv1.BuildRequest{Source: src}); len(d.Errors) != 0 {
		t.Errorf("an empty context with an inline Dockerfile refused: %v", d.Errors)
	}
	if d := b.validate(&builderv1.BuildRequest{Source: &builderv1.Source{}}); len(d.Errors) == 0 {
		t.Errorf("no source at all accepted")
	}
	if p := detect(src); p.Builder != "b/dockerfile" || len(p.Steps) != 2 || p.Steps[1].Name != "RUN true" {
		t.Errorf("plan %+v", p)
	}
}
