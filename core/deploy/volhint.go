package deploy

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Permission hint (D71): a replica that died saying "permission denied" about
// a path in one of its writable volumes gets the cause and the fix named,
// instead of a bare exit code. New volumes are initialised for the image's
// user; this is for volumes made before that, or filled by another image.

var rePermDenied = regexp.MustCompile(`(?i)permission denied|\beacces\b|operation not permitted|\beperm\b`)

// volumePermHint is the sentence to add, or "" when the lines don't show it.
func volumePermHint(lines []string, vols []Mount) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if !rePermDenied.MatchString(lines[i]) {
			continue
		}
		for _, m := range vols {
			if !m.ReadOnly && mentionsPath(lines[i], m.MountPath) {
				return fmt.Sprintf(" It could not write volume %s at %s (permission denied): the image runs as a non-root user and the volume's files belong to another user, usually root "+
					"(volumes made before Kild copied the image's files in, or filled by another image). Fix: the volume's menu → Fix volume permissions…, or run: kild volumes fix-permissions %s",
					m.Name, m.MountPath, strconv.Quote(m.Name))
			}
		}
	}
	return ""
}

// mentionsPath: line names p or a path under it (not /data in /database).
func mentionsPath(line, p string) bool {
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return false
	}
	for i := 0; i < len(line); {
		j := strings.Index(line[i:], p)
		if j < 0 {
			return false
		}
		end := i + j + len(p)
		if end == len(line) || strings.ContainsRune("/'\"` :,;)]", rune(line[end])) {
			return true
		}
		i += j + 1
	}
	return false
}

// permHintFor reads a stopped replica's last lines when it has writable volumes.
func (e *Engine) permHintFor(ctx context.Context, c interface {
	Logs(context.Context, *connect.Request[containerv1.LogsRequest]) (*connect.ServerStreamForClient[containerv1.LogsResponse], error)
}, w *containerv1.Workload, snap *Snapshot) string {
	if w == nil || w.OomKilled || w.ExitCode == 0 || len(snap.Volumes) == 0 {
		return ""
	}
	return volumePermHint(e.tail(ctx, c, w.Handle), snap.Volumes)
}
