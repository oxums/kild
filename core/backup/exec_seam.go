package backup

import "context"

// RunIn runs `sh -c script` in a resource's running workload and returns its
// output (stdout, then the last lines of stderr) and exit code. Environment
// branching (core/api/ops_envs_branch.go) uses it for the post-clone hook and
// credential rotation; env adds to the workload's own variables.
func (s *Service) RunIn(ctx context.Context, envID, resID, script string, env map[string]string) (string, int32, error) {
	t, err := s.resolve(ctx, envID, resID)
	if err != nil {
		return "", 0, err
	}
	c, _, err := s.container(t)
	if err != nil {
		return "", 0, err
	}
	w, err := s.runningWorkload(ctx, c, t)
	if err != nil {
		return "", 0, err
	}
	out, r, err := execText(ctx, c, w.Handle, script, env, nil)
	if r.Stderr != "" {
		out += "\n" + r.Stderr
	}
	return out, r.Code, err
}
