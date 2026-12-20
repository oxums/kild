package main

// kild release status|promote|promote-full|pause|resume|abort|switch|switch-back:
// the CLI side of blue-green and canary releases (core/api ops_release.go, D196).

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiRollout struct {
	ID       string `json:"id"`
	Stable   string `json:"stable"`
	Resource string `json:"resourceId"`
	Strategy string `json:"strategy"`
	State    string `json:"state"`
	Step     int    `json:"step"`
	Steps    []struct {
		Weight   float64 `json:"weight"`
		Duration float64 `json:"duration"`
		Approval bool    `json:"approval"`
	} `json:"steps"`
	Weight         int    `json:"weight"`
	Target         int    `json:"target"`
	Message        string `json:"message"`
	Error          string `json:"error"`
	CanaryReplicas int    `json:"canaryReplicas"`
	Replicas       int    `json:"replicas"`
	RemainingMs    int64  `json:"remainingMs"`
	Header         *struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"header"`
	Runs []struct {
		Verdict string `json:"verdict"`
		Why     string `json:"why"`
	} `json:"runs"`
}

func init() {
	rel := &cobra.Command{
		Use:   "release",
		Short: "Blue-green and canary releases: status, promote, pause, abort, switch",
		Long: "A service with a release strategy (Settings → Deploy → Release, or config.release in the IaC file) deploys its new version next to the old one " +
			"and moves traffic in steps. These commands act on the release running now; the service defaults to the linked one.",
		Example: "  kild release status web\n  kild release promote web\n  kild release abort web --yes\n  kild release switch shop/production/web",
	}
	// running finds the service's newest release.
	running := func(cmd *cobra.Command, args []string) (*scope, apiRollout, string, error) {
		s, err := newScope(cmd)
		if err != nil {
			return nil, apiRollout{}, "", err
		}
		_, e, r, err := s.service(firstOr(args, ""))
		if err != nil {
			return nil, apiRollout{}, "", err
		}
		var list []apiRollout
		if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(e.ID)+"/rollouts", nil, nil, &list); err != nil {
			return nil, apiRollout{}, "", err
		}
		var best *apiRollout
		for i := range list {
			if list[i].Resource == r.ID && (best == nil || list[i].ID > best.ID) {
				best = &list[i]
			}
		}
		if best == nil {
			return nil, apiRollout{}, "", &cliError{What: r.Name + " has no release running",
				Why:  "Its last deploy was rolling (its release strategy, or nothing was running yet), or the release ended and the old version is gone.",
				Fix:  "Set a release strategy in Settings → Deploy → Release (or config.release), then deploy:",
				Cmd:  "kild service " + r.Name + " redeploy",
				Code: "no_release"}
		}
		return s, *best, s.envLabel(e) + "/" + r.Name, nil
	}
	rel.AddCommand(verb(&cobra.Command{
		Use: "status [service]", Short: "The release running now: steps, share, analysis", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, ro, name, err := running(cmd, args)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ro)
			}
			printRollout(name, ro)
			return nil
		},
	}))
	type action struct {
		use, short, confirm string
	}
	for _, a := range []action{
		{"promote", "End the current step now and move to the next share", ""},
		{"promote-full", "Skip every step left: the new version takes all traffic", "Send every request to the new version now?"},
		{"pause", "Hold the release at its current share", ""},
		{"resume", "Go on from where it was paused", ""},
		{"abort", "Take the new version out: its share goes to 0, then it stops", "Abort the release? The new version stops and the old one serves everything."},
		{"switch", "Blue-green: send all traffic to the new version", "Switch all traffic to the new version?"},
		{"switch-back", "Blue-green: send all traffic back to the old version", "Switch all traffic back to the old version? The new one stops."},
	} {
		rel.AddCommand(verb(&cobra.Command{
			Use: a.use + " [service]", Short: a.short, Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, ro, name, err := running(cmd, args)
				if err != nil {
					return err
				}
				if a.confirm != "" {
					if !flagYes && !interactive() {
						return &cliError{What: "kild release " + a.use + " needs confirmation", Why: "It changes where live traffic goes, and there is no terminal to ask in (or --json is on).",
							Fix: "Run it again with --yes once you are sure:", Cmd: "kild release " + a.use + " " + firstOr(args, "") + " --yes", Code: "confirmation_required"}
					}
					ok, err := confirm("release", a.confirm, false)
					if err != nil || !ok {
						return err
					}
				}
				var out apiRollout
				if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/deployments/"+url.PathEscape(ro.ID)+"/rollout/"+a.use, nil, nil, &out); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(out)
				}
				printRollout(name, out)
				return nil
			},
		}))
	}
	root.AddCommand(rel)
}

func printRollout(name string, r apiRollout) {
	g := gActive
	switch r.State {
	case "done":
		g = gOK
	case "aborted", "aborting":
		g = gFail
	case "paused", "waiting":
		g = gWarn
	}
	stdout.printf("%s\n", stdout.paint(rBold, name+stdout.dot()+r.Strategy+stdout.dot()+r.State))
	stdout.step("share", g, fmt.Sprintf("%g%% of requests on the new version (%s)", float64(r.Weight)/10, r.ID)+pending(r))
	if r.Strategy == "canary" {
		var steps []string
		for i, st := range r.Steps {
			s := fmt.Sprintf("%g%%", st.Weight)
			if st.Approval {
				s += " until approved"
			} else {
				s += " for " + (time.Duration(st.Duration) * time.Second).String()
			}
			if i == r.Step {
				s = stdout.paint(rBold, "› "+s)
			}
			steps = append(steps, s)
		}
		stdout.step("steps", gInfo, strings.Join(steps, stdout.dot()))
		stdout.step("replicas", gInfo, fmt.Sprintf("%d of %d on the new version", r.CanaryReplicas, r.Replicas))
	}
	if r.RemainingMs > 0 {
		stdout.step("left", gInfo, (time.Duration(r.RemainingMs)*time.Millisecond).Round(time.Second).String()+" in this step")
	}
	if r.Header != nil && r.Header.Value != "" {
		stdout.step("preview", gInfo, fmt.Sprintf("curl -H '%s: %s' …  reaches the new version at any share", r.Header.Name, r.Header.Value))
	}
	if n := len(r.Runs); n > 0 {
		last := r.Runs[n-1]
		lg := gOK
		switch last.Verdict {
		case "fail":
			lg = gFail
		case "inconclusive":
			lg = gWarn
		}
		stdout.step("analysis", lg, strings.TrimSpace(last.Verdict+" "+last.Why))
	}
	stdout.step("", gInfo, r.Message)
	if r.Error != "" {
		stdout.step("error", gFail, r.Error)
	}
}

func pending(r apiRollout) string {
	if r.Target == r.Weight {
		return ""
	}
	return fmt.Sprintf(", moving to %g%%", float64(r.Target)/10)
}
