package fake

import (
	"fmt"
	"os"
	"path"
	"path/filepath"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// compared is what of a spec makes a workload another one, as in c/docker: not its swap limit, which changes
// while it runs, and not env_defaults, which are only advice and go by what the machine has free just then.
func compared(s *containerv1.WorkloadSpec) *containerv1.WorkloadSpec {
	s = proto.CloneOf(s)
	s.EnvDefaults = nil
	if s.Resources != nil {
		s.Resources.MemorySwapBytes = nil
	}
	return s
}

// rewriteFiles replaces mounted files' content by path (live reload, P2b),
// also in the workload's pretend file tree so the file browser shows it; a
// path that is not mounted is refused, as on c/container. Called with b.mu held.
func (b *backend) rewriteFiles(handle string, spec *containerv1.WorkloadSpec, files []*containerv1.FileMount) error {
	idx := map[string]int{}
	for i, f := range spec.Files {
		idx[path.Clean(f.Path)] = i
	}
	for _, f := range files {
		i, ok := idx[path.Clean(f.Path)]
		if !ok {
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s is not mounted in workload %s; adding or moving a file mount needs a redeploy", f.Path, spec.WorkloadId))
		}
		spec.Files[i].Content = f.Content
		if dir, err := b.treeDir(handle); err == nil {
			p := filepath.Join(dir, filepath.FromSlash(path.Clean(f.Path)))
			if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
				_ = os.WriteFile(p, f.Content, 0o644)
			}
		}
	}
	return nil
}
