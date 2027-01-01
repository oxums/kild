package dockerfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
)

// The Dockerfile is read on the host, so a link to a file of the host is refused.
func TestDockerfileLinkOutside(t *testing.T) {
	f := Frontend()
	dir, host := t.TempDir(), t.TempDir()
	key := filepath.Join(host, "key")
	_ = os.WriteFile(key, []byte("FROM the-key"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "real"), []byte("FROM alpine:3.22"), 0o600)
	if err := os.Symlink(key, filepath.Join(dir, "Dockerfile")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	_ = os.Symlink("real", filepath.Join(dir, "linked"))
	co := &bk.Checkout{Dir: dir, Root: dir}
	j := &bk.Job{Req: &builderv1.BuildRequest{Source: &builderv1.Source{}}, Checkout: co, Dir: t.TempDir(), Log: func(string) {}}
	if _, _, err := f.Prepare(t.Context(), nil, j); err == nil || !strings.Contains(err.Error(), "must lead to a file of the same repository") {
		t.Errorf("prepare: %v", err)
	}
	if res, err := f.Detect(t.Context(), nil, co, j.Req.Source); err == nil {
		t.Errorf("detect: %v", res)
	}
	if b := f.(bk.BaseReporter).BaseImages(j); b != nil {
		t.Errorf("base images %v", b)
	}
	j.Req.Source.ConfigPath = "linked"
	if _, plan, err := f.Prepare(t.Context(), nil, j); err != nil || plan.DockerfilePath != "linked" {
		t.Errorf("a link inside the repository: %v %v", plan, err)
	}
}
