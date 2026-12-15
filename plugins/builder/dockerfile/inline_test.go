package dockerfile

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
)

// D72: the inline Dockerfile is written outside the build context and handed
// to BuildKit as the dockerfile directory; the repository's own is not read.
func TestPrepareInline(t *testing.T) {
	f := Frontend()
	dir := t.TempDir()
	ctxDir := filepath.Join(dir, "src")
	_ = os.MkdirAll(ctxDir, 0o750)
	_ = os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM repo-one"), 0o600)
	text := "FROM alpine:3.22\nEXPOSE 8080\nCMD [\"/app\"]\n"
	j := &bk.Job{Req: &builderv1.BuildRequest{Source: &builderv1.Source{DockerfileInline: text, ConfigPath: "Dockerfile"}},
		Checkout: &bk.Checkout{Dir: ctxDir, Root: ctxDir}, Dir: dir, Log: func(string) {}}
	args, plan, err := f.Prepare(t.Context(), nil, j)
	if err != nil {
		t.Fatal(err)
	}
	inline := filepath.Join(dir, "inline")
	if b, err := os.ReadFile(filepath.Join(inline, "Dockerfile")); err != nil || string(b) != text {
		t.Errorf("written Dockerfile %q %v", b, err)
	}
	if !slices.Contains(args, "dockerfile="+inline) || !slices.Contains(args, "context="+ctxDir) || !slices.Contains(args, "filename=Dockerfile") {
		t.Errorf("buildctl args %v", args)
	}
	if plan.StartCommand != "/app" || !slices.Equal(plan.Ports, []uint32{8080}) || plan.DockerfilePath != "" {
		t.Errorf("plan from the inline text: %+v", plan)
	}
}
