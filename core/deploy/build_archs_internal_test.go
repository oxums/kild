package deploy

import (
	"context"
	"errors"
	"testing"
)

// A failed build that names a base image without this processor says which ones the image has. Anything
// else, and a registry that does not answer, leaves the message as it is.
func TestBaseArchs(t *testing.T) {
	const lacks = "Dockerfile line 1, FROM acme/app:1: acme/app:1 has no riscv64 build. Start FROM an image that has one, or set the service's architecture to one that this image has (no match for platform)"
	asked := ""
	e := &Engine{imageArchs: func(_ context.Context, project, ref string) ([]string, error) {
		asked = project + " " + ref
		return []string{"amd64", "arm64"}, nil
	}}
	snap := &Snapshot{ProjectID: "prj"}
	if got := e.baseArchs(t.Context(), snap, lacks); got != ". acme/app:1 has builds for amd64, arm64" || asked != "prj acme/app:1" {
		t.Errorf("%q, asked for %q", got, asked)
	}
	asked = ""
	if got := e.baseArchs(t.Context(), snap, "exit code: 1"); got != "" || asked != "" {
		t.Errorf("another failure: %q, asked for %q", got, asked)
	}
	e.imageArchs = func(context.Context, string, string) ([]string, error) { return nil, errors.New("no network") }
	if got := e.baseArchs(t.Context(), snap, lacks); got != "" {
		t.Errorf("no answer: %q", got)
	}
}
