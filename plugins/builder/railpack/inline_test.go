package railpack

import (
	"testing"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// D72: Railpack builds an inline Dockerfile itself, with the Dockerfile
// frontend, so an install with only Railpack builds templates like PocketBase.
func TestDetectBuildsInline(t *testing.T) {
	res, err := (&frontend{}).Detect(t.Context(), nil, nil, &builderv1.Source{DockerfileInline: "FROM alpine\nCMD [\"true\"]"})
	if err != nil || !res.Matched || res.Plan.GetLanguage() != "dockerfile" {
		t.Fatalf("detect %+v %v", res, err)
	}
}
