package main

// kild devbox (D212, D291-D294): personal development environments from a
// repository and its devcontainer.json. Named "dev box" so it is never
// confused with a workspace (Kild's team space). The commands map onto
// /v1/projects/{id}/devboxes and /v1/devboxes/{id}; create, start and
// rebuild follow the setup by polling until it runs or fails.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiDevboxPort struct {
	Port    int    `json:"port"`
	Label   string `json:"label"`
	Editor  bool   `json:"editor"`
	URL     string `json:"url"`
	OpenURL string `json:"openUrl"`
	State   string `json:"state"`
	Message string `json:"message"`
}

type apiDevbox struct {
	ID            string          `json:"id"`
	ProjectID     string          `json:"projectId"`
	EnvironmentID string          `json:"environmentId"`
	OwnerID       string          `json:"ownerId"`
	Name          string          `json:"name"`
	Repository    string          `json:"repository"`
	Branch        string          `json:"branch"`
	State         string          `json:"state"`
	Message       string          `json:"message"`
	Notice        string          `json:"notice"`
	Step          string          `json:"step"`
	SandboxID     string          `json:"sandboxId"`
	Image         string          `json:"image"`
	CPU           float64         `json:"cpu"`
	MemoryBytes   int64           `json:"memoryBytes"`
	DiskBytes     int64           `json:"diskBytes"`
	GPU           bool            `json:"gpu,omitempty"`
	Network       string          `json:"network"`
	Service       string          `json:"service"`
	VolumeDriver  string          `json:"volumeDriver"`
	Prebuild      string          `json:"prebuild"`
	Folder        string          `json:"folder"`
	Ports         []apiDevboxPort `json:"ports"`
	IdleAt        *time.Time      `json:"idleAt"`
	IdleReason    string          `json:"idleReason"`
	RemovedAt     *time.Time      `json:"removedAt"`
	CreatedAt     time.Time       `json:"createdAt"`
}

type apiDevboxView struct {
	Devbox apiDevbox     `json:"devbox"`
	Log    []string      `json:"log"`
	Owner  bool          `json:"owner"`
	Git    *apiDevboxGit `json:"git"`
	Docs   string        `json:"docs"`
}

type apiDevboxLimits struct {
	Enabled        bool  `json:"enabled"`
	Running        int   `json:"running"`
	Total          int   `json:"total"`
	DiskBytes      int64 `json:"diskBytes"`
	MaxRunning     int   `json:"maxRunning"`
	MaxTotal       int   `json:"maxTotal"`
	MaxDiskBytes   int64 `json:"maxDiskBytes"`
	ProjectRunning int   `json:"projectMaxRunning"`
	ProjectTotal   int   `json:"projectMaxTotal"`
}

type apiPrebuild struct {
	ID         string     `json:"id"`
	Repository string     `json:"repository"`
	Branch     string     `json:"branch"`
	Commit     string     `json:"commit"`
	State      string     `json:"state"`
	Step       string     `json:"step"`
	Message    string     `json:"message"`
	CreatedAt  time.Time  `json:"createdAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

type apiPrebuildTarget struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
}

// devboxState is a state as people read it: setting_up is "setting up".
func devboxState(state string) string { return strings.ReplaceAll(state, "_", " ") }

func devboxGlyph(state string) glyph {
	switch state {
	case "running", "ready":
		return gOK
	case "creating", "setting_up", "starting", "stopping", "building":
		return gActive
	case "setup_failed", "failed":
		return gFail
	case "stopped":
		return gDone
	}
	return gInfo
}

// devboxSettled reports whether a dev box stopped moving: polling ends there.
func devboxSettled(state string) bool {
	switch state {
	case "running", "stopped", "setup_failed", "failed":
		return true
	}
	return false
}

// parseRepoRef reads owner/repo, owner/repo@branch or a repository URL
// (https://github.com/owner/repo.git, git@github.com:owner/repo).
func parseRepoRef(s string) (repo, branch string, err error) {
	s = strings.TrimSpace(s)
	if _, rest, ok := strings.Cut(s, "://"); ok {
		_, s, _ = strings.Cut(rest, "/") // drop the host
	} else if rest, ok := strings.CutPrefix(s, "git@"); ok {
		_, s, _ = strings.Cut(rest, ":")
	}
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s, branch = s[:i], s[i+1:]
	}
	s = strings.TrimSuffix(strings.Trim(s, "/"), ".git")
	parts := strings.Split(s, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(s, " \t") {
		return "", "", &cliError{What: fmt.Sprintf("%q is not a repository", s), Why: "A dev box clones owner/name from a connected source provider.",
			Fix: "Name it as owner/name, with @branch for a branch:", Cmd: "kild devbox create acme/api@main", Code: "usage"}
	}
	return s, branch, nil
}

// sshHostBlock is an ~/.ssh/config entry for editors that connect over SSH
// (VS Code Remote-SSH, JetBrains Gateway).
func sshHostBlock(alias, host string, port int, user, knownHosts string) string {
	return fmt.Sprintf("Host %s\n  HostName %s\n  Port %d\n  User %s\n  UserKnownHostsFile \"%s\"\n  StrictHostKeyChecking yes\n", alias, host, port, user, filepath.ToSlash(knownHosts))
}

// devboxes lists a project's dev boxes (owner=me with mine).
func (s *scope) devboxes(projectID string, mine bool) ([]apiDevbox, apiDevboxLimits, json.RawMessage, error) {
	q := url.Values{}
	if mine {
		q.Set("owner", "me")
	}
	var raw json.RawMessage
	if err := s.c.do(s.cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(projectID)+"/devboxes", q, nil, &raw); err != nil {
		return nil, apiDevboxLimits{}, nil, err
	}
	var l struct {
		Items  []apiDevbox     `json:"items"`
		Limits apiDevboxLimits `json:"limits"`
	}
	err := json.Unmarshal(raw, &l)
	return l.Items, l.Limits, raw, err
}

// devbox resolves a devbox_ id, or a name in the selected or attached project (asks when unclear).
func (s *scope) devbox(ref string) (apiDevbox, error) {
	if ref == "" {
		ref = flagStr(s.cmd, "devbox")
	}
	if strings.HasPrefix(ref, "devbox_") {
		return apiDevbox{ID: ref, Name: ref}, nil
	}
	p, err := s.project("")
	if err != nil {
		return apiDevbox{}, err
	}
	items, _, _, err := s.devboxes(p.ID, false)
	if err != nil {
		return apiDevbox{}, err
	}
	return pickFrom("dev box", "devbox", ref, items, func(b apiDevbox) string { return b.ID }, func(b apiDevbox) string { return b.Name },
		func(b apiDevbox) string { return b.Name }, func(b apiDevbox) string { return devboxState(b.State) + " · " + b.Repository })
}

func (s *scope) devboxView(id string) (*apiDevboxView, json.RawMessage, error) {
	var raw json.RawMessage
	if err := s.c.do(s.cmd.Context(), http.MethodGet, "/v1/devboxes/"+url.PathEscape(id), nil, nil, &raw); err != nil {
		return nil, nil, err
	}
	var v apiDevboxView
	return &v, raw, json.Unmarshal(raw, &v)
}

// waitDevbox follows a dev box until it settles. Ctrl+C stops following, not the dev box.
func (s *scope) waitDevbox(b apiDevbox, poll time.Duration) (*apiDevboxView, error) {
	ctx := s.cmd.Context()
	sp := stderr.spin("devbox", devboxProgress(b))
	for {
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			stderr.note("devbox", "Stopped following; "+b.Name+" keeps setting up. Check on it: kild devbox show "+b.ID)
			return nil, ctx.Err()
		case <-time.After(poll):
		}
		v, _, err := s.devboxView(b.ID)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				continue // the select above says what happened
			}
			sp.end(gFail, "")
			return nil, err
		}
		b = v.Devbox
		sp.set(devboxProgress(b))
		if devboxSettled(b.State) {
			if b.State == "running" {
				sp.end(gOK, b.Name+" is running"+stderr.paint(rDim, stderr.dot()+b.Repository+branchSuffix(b.Branch)))
			} else {
				sp.end(devboxGlyph(b.State), b.Name+" is "+devboxState(b.State))
			}
			return v, nil
		}
	}
}

func branchSuffix(branch string) string {
	if branch == "" {
		return ""
	}
	return "@" + branch
}

func devboxProgress(b apiDevbox) string {
	text := upperFirst(devboxState(b.State))
	if b.Step != "" {
		text += stderr.dot() + b.Step
	}
	if b.Message != "" {
		text += stderr.dot() + truncate(b.Message, 80)
	}
	return text + "…"
}

// finishWait reports a settled dev box: its URLs when running, the log and the fix when not.
func finishWait(v *apiDevboxView) error {
	b := v.Devbox
	if b.Notice != "" {
		stderr.step("", gWarn, b.Notice)
	}
	switch b.State {
	case "running":
		stderr.note("", "Editor: kild devbox open "+b.ID+"   Terminal: kild devbox shell "+b.ID+"   SSH: kild devbox ssh "+b.ID)
		return nil
	case "setup_failed", "failed":
		for _, l := range tail(v.Log, 15) {
			stderr.printf("  %s\n", stderr.paint(rDim, l))
		}
		why := b.Message
		if why == "" {
			why = "Its setup stopped in state " + b.State + "; the log above says which step."
		}
		return &cliError{What: b.Name + " did not start", Why: why, Fix: "Fix the step in the repository's devcontainer.json (or the setting named above), then set it up again:",
			Cmd: "kild devbox rebuild " + b.ID, Code: "devbox_" + b.State, Docs: v.Docs}
	}
	return nil
}

func tail(lines []string, n int) []string {
	if n <= 0 || len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}

func devboxSize(b apiDevbox) string {
	size := fmt.Sprintf("%g CPU · %s · %s disk", b.CPU, humanBytes(b.MemoryBytes), humanBytes(b.DiskBytes))
	if b.GPU {
		size += " · GPU"
	}
	return size
}

func devboxIdle(b apiDevbox) string {
	switch {
	case b.RemovedAt != nil:
		return "owner left the project"
	case b.State != "running":
		return ""
	case b.IdleReason != "":
		return "kept up: " + b.IdleReason
	case b.IdleAt != nil:
		return "idle stop in " + max(time.Until(*b.IdleAt), 0).Round(time.Minute).String()
	}
	return "in use"
}

func init() {
	var mine bool
	dbx := &cobra.Command{
		Use:     "devbox [name] [command]",
		Aliases: []string{"devboxes"},
		Short:   "Dev boxes: personal development environments from a repository (create, open, ssh, stop, rebuild, prebuilds)",
		Long: `A dev box is your own development environment: a long-lived sandbox set up from a repository
and its devcontainer.json, with a browser editor, terminals, SSH and private forwarded ports.
Files under /workspaces survive stop and rebuild. It stops by itself when idle (devbox.idle_timeout).
Only you open yours; project admins may stop or delete it.`,
		Example: `  kild devboxes
  kild devbox create acme/api --branch main
  kild devbox api-main open
  kild devbox api-main ssh
  kild devbox api-main stop`,
	}
	list := func(cmd *cobra.Command, _ string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		p, err := s.project("")
		if err != nil {
			return err
		}
		items, l, raw, err := s.devboxes(p.ID, mine)
		if err != nil {
			return err
		}
		if flagJSON {
			_, err := os.Stdout.Write(append(raw, '\n'))
			return err
		}
		if !l.Enabled {
			stdout.step("", gWarn, "Dev boxes are off in "+p.Name+". An admin turns them on: kild config set devbox.enabled true --scope project --id "+p.ID)
		}
		if len(items) == 0 {
			stdout.step("", gInfo, "No dev boxes in "+p.Name+". Create one: kild devbox create <owner/repo>")
			return nil
		}
		var cells [][]string
		for _, b := range items {
			cells = append(cells, []string{stdout.glyph(devboxGlyph(b.State)) + " " + b.Name, devboxState(b.State), b.Repository + branchSuffix(b.Branch),
				devboxSize(b), devboxIdle(b), stdout.paint(rDim, b.ID)})
		}
		table(stdout, []string{"  NAME", "STATE", "REPOSITORY", "SIZE", "", "ID"}, cells)
		stdout.note("", fmt.Sprintf("Yours: %d of %d running · %d of %d dev boxes · %s of %s disk", l.Running, l.MaxRunning, l.Total, l.MaxTotal, humanBytes(l.DiskBytes), humanBytes(l.MaxDiskBytes)))
		return nil
	}
	var tailN int
	show := func(cmd *cobra.Command, ref string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		b, err := s.devbox(ref)
		if err != nil {
			return err
		}
		v, raw, err := s.devboxView(b.ID)
		if err != nil {
			return err
		}
		if flagJSON {
			_, err := os.Stdout.Write(append(raw, '\n'))
			return err
		}
		b = v.Devbox
		stdout.printf("%s\n", stdout.paint(rBold, b.Name))
		state := devboxState(b.State)
		if b.Step != "" {
			state += stdout.paint(rDim, stdout.dot()+b.Step)
		}
		stdout.step("state", devboxGlyph(b.State), state)
		if b.Message != "" {
			stdout.note("", b.Message)
		}
		if v.Docs != "" {
			stdout.note("", "Guide: "+v.Docs)
		}
		if b.Notice != "" {
			stdout.step("", gWarn, b.Notice)
		}
		if b.RemovedAt != nil {
			stdout.step("", gWarn, "Its owner left the project on "+b.RemovedAt.Local().Format("Jan 2")+". It is deleted some days later (the setting devbox.member_grace) unless they come back.")
		}
		stdout.step("repo", gNone, b.Repository+branchSuffix(b.Branch))
		if b.Image != "" {
			stdout.step("image", gNone, b.Image)
		}
		stdout.step("size", gNone, devboxSize(b))
		network := "isolated"
		if b.Network == "private" {
			network = "the environment's private network"
			if b.Service != "" {
				network += ", with " + b.Service + "'s variables"
			}
		}
		stdout.step("network", gNone, network)
		if idle := devboxIdle(b); idle != "" {
			stdout.step("idle", gNone, idle)
		}
		if b.Prebuild != "" {
			stdout.step("prebuild", gNone, b.Prebuild)
		}
		if g := v.Git; g != nil && g.State != "unknown" {
			if g.State == "ready" {
				stdout.step("push", gOK, "with your credential for "+g.Host)
			} else {
				stdout.step("push", gWarn, g.Message)
			}
		}
		for _, p := range b.Ports {
			label := p.Label
			if p.Editor {
				label = "Editor"
			}
			text := fmt.Sprintf("%d", p.Port)
			if label != "" {
				text += " " + label
			}
			text += stdout.dot() + strings.ReplaceAll(p.State, "_", " ")
			if p.URL != "" {
				text += stdout.dot() + p.URL
			}
			stdout.step("port", devboxGlyph(map[string]string{"ready": "ready", "error": "failed", "provisioning": "creating"}[p.State]), text)
			if p.Message != "" {
				stdout.note("", p.Message)
			}
		}
		stdout.step("id", gNone, stdout.paint(rDim, b.ID))
		if lines := tail(v.Log, tailN); len(lines) > 0 {
			stdout.blank()
			for _, l := range lines {
				stdout.printf("  %s\n", stdout.paint(rDim, l))
			}
		}
		return nil
	}
	noun(dbx, []string{"project", "env"}, list, show, nil)
	dbx.PersistentFlags().String("devbox", "", "dev box name or id")
	dbx.PersistentFlags().IntVar(&tailN, "tail", 10, "setup log lines show prints (0: all)")

	dbx.AddCommand(verb(&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List a project's dev boxes and your quotas", Args: cobra.NoArgs,
		Example: "  kild devbox list --mine", RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, "") }}))
	dbx.PersistentFlags().BoolVar(&mine, "mine", false, "only your dev boxes")
	dbx.AddCommand(verb(&cobra.Command{Use: "show [devbox]", Short: "A dev box's state, ports and the end of its setup log", Args: cobra.MaximumNArgs(1),
		Example: "  kild devbox show api-main --tail 50", RunE: func(cmd *cobra.Command, args []string) error { return show(cmd, firstOr(args, "")) }}))

	one := func(use, short, example string, run func(cmd *cobra.Command, s *scope, b apiDevbox, args []string) error) *cobra.Command {
		return verb(&cobra.Command{Use: use, Short: short, Example: example, Args: cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := newScope(cmd)
				if err != nil {
					return err
				}
				b, err := s.devbox(firstOr(args, ""))
				if err != nil {
					return err
				}
				return run(cmd, s, b, args)
			}})
	}

	var poll time.Duration
	var noWait bool
	var branch, name, svcRef, mem, disk, node string
	var cpu float64
	var attach bool
	create := &cobra.Command{
		Use: "create <owner/repo[@branch]>", Aliases: []string{"new"}, Short: "Create a dev box from a repository and follow its setup",
		Long: `Creates a dev box from the repository's devcontainer.json (or devbox.default_image when it has none)
and follows its setup until it runs. It starts from the newest ready prebuild of the branch when there is one.
--attach joins the environment's private network (it needs deploy rights there); --service adds that
service's variables.`,
		Example: `  kild devbox create acme/api
  kild devbox create acme/api@feature-x --name api-x
  kild devbox create https://github.com/acme/api --cpu 4 --memory 8GiB --disk 30GiB
  kild devbox create acme/api --env staging --attach --service api
  kild devbox create acme/api --no-wait --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			repo, at, err := parseRepoRef(args[0])
			if err != nil {
				return err
			}
			if branch == "" {
				branch = at
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"repository": repo, "branch": branch, "name": name, "attach": attach, "cpu": cpu}
			if node != "" {
				body["node"] = node
			}
			var projectID string
			if flagStr(cmd, "env") != "" || svcRef != "" {
				p, e, err := s.env("")
				if err != nil {
					return err
				}
				projectID, body["environmentId"] = p.ID, e.ID
				if svcRef != "" {
					if !attach {
						return &cliError{What: "--service needs --attach", Why: "A service's variables come with the environment's private network.", Fix: "Add --attach:", Cmd: "kild devbox create " + args[0] + " --attach --service " + svcRef, Code: "usage"}
					}
					ref := svcRef
					if !strings.Contains(ref, "/") && !strings.HasPrefix(ref, "res_") {
						ref = e.Name + "/" + ref
					}
					_, _, r, err := s.service(ref)
					if err != nil {
						return err
					}
					body["service"] = r.ID
				}
			} else {
				p, err := s.project("")
				if err != nil {
					return err
				}
				projectID = p.ID
			}
			for flag, v := range map[string]string{"memoryBytes": mem, "diskBytes": disk} {
				if v == "" {
					continue
				}
				n, err := parseSize(v)
				if err != nil {
					return &cliError{What: "Can't read the size " + v, Why: err.Error(), Fix: "Use a size with a unit:", Cmd: "--memory 8GiB --disk 30GiB", Code: "usage"}
				}
				body[flag] = n
			}
			sp := stderr.spin("devbox", "Creating a dev box from "+repo+branchSuffix(branch)+"…")
			var b apiDevbox
			err = s.c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(projectID)+"/devboxes", nil, body, &b)
			sp.end(gNone, "")
			if err != nil {
				return err
			}
			return followDevbox(s, b, noWait, poll)
		},
	}
	f := create.Flags()
	f.StringVar(&branch, "branch", "", "branch to check out (default: the repository's default branch)")
	f.StringVar(&name, "name", "", "dev box name (default: the repository's name and branch)")
	f.BoolVar(&attach, "attach", false, "join the environment's private network (needs deploy rights on it)")
	f.StringVar(&svcRef, "service", "", "with --attach: a service in the environment whose variables the dev box gets")
	f.StringVar(&node, "node", "", "machine it runs on and stays on, by name (default: the server's own, where prebuilds are saved)")
	f.Float64Var(&cpu, "cpu", 0, "vCPUs (default: hostRequirements.cpus, else devbox.cpu)")
	f.StringVar(&mem, "memory", "", "memory, e.g. 8GiB (default: hostRequirements.memory, else devbox.memory)")
	f.StringVar(&disk, "disk", "", "size of the /workspaces volume, e.g. 30GiB (default: hostRequirements.storage, else devbox.disk.default)")
	_ = create.RegisterFlagCompletionFunc("service", completeServices)
	dbx.AddCommand(verb(create))
	dbx.PersistentFlags().BoolVar(&noWait, "no-wait", false, "create, start and rebuild return at once instead of following the setup")
	dbx.PersistentFlags().DurationVar(&poll, "poll", time.Second, "how often the setup is checked while following it; env KILD_POLL")

	dbx.AddCommand(one("logs [devbox]", "Print a dev box's setup log", "  kild devbox api-main logs\n  kild devbox logs devbox_01J… --json",
		func(cmd *cobra.Command, s *scope, b apiDevbox, _ []string) error {
			v, _, err := s.devboxView(b.ID)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]any{"id": v.Devbox.ID, "state": v.Devbox.State, "log": v.Log})
			}
			if len(v.Log) == 0 {
				stderr.step("", gInfo, v.Devbox.Name+" has no setup log yet.")
				return nil
			}
			for _, l := range v.Log {
				fmt.Println(l)
			}
			return nil
		}))

	for _, act := range []struct {
		verb, short, example string
		follow               bool
	}{
		{"start", "Start a stopped dev box where it left off", "  kild devbox api-main start", true},
		{"stop", "Stop a dev box (memory and files are kept)", "  kild devbox api-main stop", false},
		{"rebuild", "Set a dev box up again from its devcontainer.json (keeps /workspaces)", "  kild devbox api-main rebuild\n  kild devbox rebuild devbox_01J… --yes", true},
	} {
		dbx.AddCommand(one(act.verb+" [devbox]", act.short, act.example, func(cmd *cobra.Command, s *scope, b apiDevbox, _ []string) error {
			if act.verb == "rebuild" {
				v, _, err := s.devboxView(b.ID)
				if err != nil {
					return err
				}
				if b = v.Devbox; b.VolumeDriver == "" && b.SandboxID != "" {
					if err := confirmDanger("rebuild "+b.Name+" from the repository (it has no volume, so changes that were not pushed are lost)", b.Name, "kild devbox rebuild "+b.ID); err != nil {
						return err
					}
				} else if ok, err := confirm("rebuild", "Rebuild "+b.Name+"? /workspaces stays. Files outside it (your home folder too) and running programs are lost", true); err != nil || !ok {
					return err
				}
			}
			var out apiDevbox
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/devboxes/"+url.PathEscape(b.ID)+"/"+act.verb, nil, nil, &out); err != nil {
				return err
			}
			if act.follow {
				return followDevbox(s, out, noWait, poll)
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step(act.verb, devboxGlyph(out.State), out.Name+stdout.dot()+devboxState(out.State))
			return nil
		}))
	}

	var force bool
	del := one("delete [devbox]", "Delete a dev box with its files", "  kild devbox api-main delete\n  kild devbox delete devbox_01J… --yes",
		func(cmd *cobra.Command, s *scope, b apiDevbox, _ []string) error {
			v, _, err := s.devboxView(b.ID) // its name, when it was given by id
			if err != nil {
				return err
			}
			b = v.Devbox
			q, rerun := url.Values{"confirm": {"true"}}, "kild devbox delete "+b.ID
			if force {
				q.Set("force", "true")
				rerun += " --force"
			}
			if err := confirmDanger("delete dev box "+b.Name+" and its files (uncommitted and unpushed work is lost)", b.Name, rerun); err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, "/v1/devboxes/"+url.PathEscape(b.ID), q, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": b.ID})
			}
			stdout.step("deleted", gOK, b.Name)
			return nil
		})
	del.Aliases = []string{"rm", "remove"}
	del.Flags().BoolVar(&force, "force", false, "remove it from Kild even when its sandbox or volume cannot be deleted (they stay on the machine)")
	dbx.AddCommand(del)

	// running answers a dev box's view when it runs, else the fix. shell: one whose
	// setup failed will do, as looking around in it is how to find out why.
	running := func(s *scope, b apiDevbox, shell bool) (*apiDevboxView, error) {
		v, _, err := s.devboxView(b.ID)
		if err != nil {
			return nil, err
		}
		if !v.Owner {
			return nil, &cliError{What: v.Devbox.Name + " is someone else's dev box", Why: "Dev boxes are personal: only their owner opens the editor, terminals, SSH and ports.",
				Fix: "Create your own from the same repository:", Cmd: "kild devbox create " + v.Devbox.Repository + branchSuffix(v.Devbox.Branch), Code: "not_owner"}
		}
		return v, devboxReady(v.Devbox, shell)
	}

	var printURL bool
	open := one("open [devbox]", "Open a dev box's browser editor", "  kild devbox api-main open\n  kild devbox open api-main --print",
		func(cmd *cobra.Command, s *scope, b apiDevbox, _ []string) error {
			v, err := running(s, b, false)
			if err != nil {
				return err
			}
			for _, p := range v.Devbox.Ports {
				if !p.Editor {
					continue
				}
				if p.OpenURL == "" || p.State != "ready" {
					why := "Its port is " + strings.ReplaceAll(p.State, "_", " ") + "."
					if p.Message != "" {
						why += " " + p.Message
					}
					if p.State == "error" { // the message has the reason and its fix
						return &cliError{What: "The editor cannot be reached", Why: why, Fix: "Its shell and SSH may still work:", Cmd: "kild devbox shell " + v.Devbox.ID, Code: "editor_unreachable"}
					}
					return &cliError{What: "The editor is not ready", Why: why, Fix: "Wait a moment, or read the editor's log in a terminal:", Cmd: "kild devbox shell " + v.Devbox.ID + "\ncat /tmp/kild-editor.log", Code: "editor_not_ready"}
				}
				if flagJSON {
					return printJSON(map[string]string{"url": p.OpenURL})
				}
				if printURL {
					fmt.Println(p.OpenURL)
					return nil
				}
				if err := openBrowser(p.OpenURL); err != nil {
					stdout.step("", gWarn, "Couldn't open a browser ("+err.Error()+"). Open this address yourself:")
					fmt.Println(p.OpenURL)
					return nil
				}
				stdout.step("open", gOK, "Opened the editor for "+v.Devbox.Name+stdout.paint(rDim, stdout.dot()+p.URL))
				return nil
			}
			return &cliError{What: v.Devbox.Name + " has no browser editor", Why: "devbox.ide.enabled is off here, or it was off when the dev box was set up.",
				Fix: "Turn it on, then rebuild the dev box (or connect your own editor over SSH: kild devbox ssh " + v.Devbox.ID + " --config):", Cmd: "kild config set devbox.ide.enabled true\nkild devbox rebuild " + v.Devbox.ID, Code: "no_editor"}
		})
	open.Flags().BoolVar(&printURL, "print", false, "print the editor's address (with its access token) instead of opening a browser")
	dbx.AddCommand(open)

	dbx.AddCommand(one("shell [devbox]", "Open a terminal in a dev box", "  kild devbox api-main shell",
		func(cmd *cobra.Command, s *scope, b apiDevbox, _ []string) error {
			v, err := running(s, b, true)
			if err != nil {
				return err
			}
			code, err := runShell(cmd.Context(), &service{c: s.c, id: v.Devbox.SandboxID, name: v.Devbox.Name}, -1, "", 10)
			if err != nil {
				return err
			}
			if code != 0 {
				return exitCode(int(code))
			}
			return nil
		}))

	var sshPrint, sshConfig bool
	sshCmd := verb(&cobra.Command{
		Use:   "ssh [devbox] [-- ssh arguments]",
		Short: "SSH into a dev box through Kild's SSH gateway",
		Long: "Runs ssh against the gateway with the host key pinned, like kild ssh. Everything after -- goes to ssh. " +
			"--config prints an ~/.ssh/config entry for VS Code Remote-SSH and JetBrains Gateway.",
		Example: `  kild devbox api-main ssh
  kild devbox ssh api-main -- -L 3000:localhost:3000 -N
  kild devbox ssh api-main --print
  kild devbox ssh api-main --config >> ~/.ssh/config`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, rest := "", args
			if dash := cmd.ArgsLenAtDash(); dash != 0 && len(args) > 0 {
				ref, rest = args[0], args[1:]
				if dash < 0 {
					rest = nil
				}
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			b, err := s.devbox(ref)
			if err != nil {
				return err
			}
			v, err := running(s, b, true)
			if err != nil {
				return err
			}
			svc := &service{c: s.c, id: v.Devbox.ID, name: v.Devbox.ID} // its sandbox's id changes with a rebuild
			if !sshConfig {
				return runSSH(cmd.Context(), svc, rest, sshPrint)
			}
			var info apiSSH
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/ssh", url.Values{"resourceId": {svc.id}}, nil, &info); err != nil {
				return err
			}
			if !info.Listening {
				return runSSH(cmd.Context(), svc, nil, true) // explains the gateway being off
			}
			host := strings.TrimSuffix(strings.SplitN(info.KnownHosts, " ", 2)[0], "]")
			host = strings.TrimPrefix(strings.Split(host, "]:")[0], "[")
			dir, err := os.UserConfigDir()
			if err != nil {
				dir = os.TempDir()
			}
			kh := filepath.Join(dir, "kild", "known_hosts-"+boxSlug(host)) // kild ssh rewrites known_hosts for the server it goes to
			if err := os.MkdirAll(filepath.Dir(kh), 0o700); err == nil {
				_ = os.WriteFile(kh, []byte(info.KnownHosts+"\n"), 0o600)
			}
			fmt.Print(sshHostBlock("kild-"+boxSlug(v.Devbox.Name), host, info.Port, info.User, kh))
			if len(info.Keys) == 0 {
				stderr.note("", "You have no SSH key on Kild, so editors would ask for your token. Add this computer's key: kild save-ssh-key")
			}
			return nil
		},
	})
	sshCmd.Flags().BoolVar(&sshPrint, "print", false, "print the ssh, scp and sftp commands instead of running ssh")
	sshCmd.Flags().BoolVar(&sshConfig, "config", false, "print an ~/.ssh/config entry for editors that connect over SSH")
	dbx.AddCommand(sshCmd)

	dbx.AddCommand(prebuildsCmd())
	dbx.AddCommand(gitCredsCmd())
	root.AddCommand(dbx)
}

// devboxReady says why a dev box cannot be opened now, and the command that helps.
func devboxReady(b apiDevbox, shell bool) error {
	e := &cliError{What: b.Name + " is not running", Why: "It is " + devboxState(b.State) + ".", Code: "devbox_not_running"}
	switch b.State {
	case "running":
		if b.SandboxID != "" {
			return nil
		}
	case "setup_failed":
		if shell && b.SandboxID != "" {
			return nil
		}
		e.Why, e.Fix, e.Cmd = "Its setup failed: "+b.Message, "Fix that, then set it up again:", "kild devbox rebuild "+b.ID
		return e
	case "creating", "setting_up", "starting", "stopping":
		e.Fix, e.Cmd = "Wait until it is done. Watch it:", "kild devbox show "+b.ID
		return e
	}
	e.Fix, e.Cmd = "Start it first:", "kild devbox start "+b.ID
	return e
}

// followDevbox prints a dev box after create, start or rebuild, following its setup unless noWait.
func followDevbox(s *scope, b apiDevbox, noWait bool, poll time.Duration) error {
	if noWait || devboxSettled(b.State) {
		if flagJSON {
			return printJSON(b)
		}
		stdout.step("devbox", devboxGlyph(b.State), b.Name+stdout.dot()+devboxState(b.State)+stdout.paint(rDim, stdout.dot()+b.ID))
		if !devboxSettled(b.State) {
			stdout.note("", "Setting up in the background. Follow it: kild devbox show "+b.ID)
		}
		return nil
	}
	v, err := s.waitDevbox(b, poll)
	if err != nil {
		return err
	}
	if flagJSON {
		if err := printJSON(v.Devbox); err != nil {
			return err
		}
	}
	return finishWait(v)
}

// prebuildsCmd is kild devbox prebuilds: list, set and run.
func prebuildsCmd() *cobra.Command {
	pb := &cobra.Command{Use: "prebuilds", Aliases: []string{"prebuild"}, Short: "Prebuilds: dev boxes set up ahead on every push, so new ones start in seconds"}
	project := func(cmd *cobra.Command) (*scope, apiProject, error) {
		s, err := newScope(cmd)
		if err != nil {
			return nil, apiProject{}, err
		}
		p, err := s.project("")
		return s, p, err
	}
	pbPath := func(projectID string) string {
		return "/v1/projects/" + url.PathEscape(projectID) + "/devboxes/prebuilds"
	}
	targets := func(args []string) ([]apiPrebuildTarget, error) {
		out := []apiPrebuildTarget{}
		for _, a := range args {
			repo, branch, err := parseRepoRef(a)
			if err != nil {
				return nil, err
			}
			if branch == "" {
				return nil, &cliError{What: "No branch in " + a, Why: "A prebuild is of one branch.", Fix: "Add @branch:", Cmd: "kild devbox prebuilds set " + repo + "@main", Code: "usage"}
			}
			out = append(out, apiPrebuildTarget{Repository: repo, Branch: branch})
		}
		return out, nil
	}

	pb.AddCommand(verb(&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "The branches prebuilt on every push, and the prebuilds", Args: cobra.NoArgs,
		Example: "  kild devbox prebuilds list --project api",
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, p, err := project(cmd)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, pbPath(p.ID), nil, nil, &raw); err != nil {
				return err
			}
			var l struct {
				Settings struct {
					EnvironmentID string              `json:"environmentId"`
					Targets       []apiPrebuildTarget `json:"targets"`
				} `json:"settings"`
				Items []apiPrebuild `json:"items"`
			}
			if printed, err := rawOut(raw, &l); printed || err != nil {
				return err
			}
			if len(l.Settings.Targets) == 0 {
				stdout.step("", gInfo, "No branch of "+p.Name+" is prebuilt. Prebuild one on every push: kild devbox prebuilds set <owner/repo@branch>")
			} else {
				var ts []string
				for _, t := range l.Settings.Targets {
					ts = append(ts, t.Repository+"@"+t.Branch)
				}
				where := "the project's first environment"
				if l.Settings.EnvironmentID != "" {
					where = s.envLabel(s.tree.envOf(l.Settings.EnvironmentID))
				}
				stdout.step("prebuilt", gInfo, strings.Join(ts, ", ")+stdout.paint(rDim, stdout.dot()+"in "+where))
			}
			if len(l.Items) == 0 {
				return nil
			}
			stdout.blank()
			var cells [][]string
			for _, i := range l.Items {
				what := i.Step
				if i.Message != "" {
					what = truncate(i.Message, 60)
				}
				commit := i.Commit
				if len(commit) > 7 {
					commit = commit[:7]
				}
				cells = append(cells, []string{stdout.glyph(devboxGlyph(i.State)) + " " + i.Repository + "@" + i.Branch, i.State, commit, what, ago(i.CreatedAt), stdout.paint(rDim, i.ID)})
			}
			table(stdout, []string{"  BRANCH", "STATE", "COMMIT", "", "WHEN", "ID"}, cells)
			return nil
		}}))

	var none bool
	set := &cobra.Command{Use: "set [owner/repo@branch...]", Short: "Set the branches prebuilt on every push (replaces the list)",
		Long:    "Replaces the list of branches that are prebuilt on every push. The prebuilds of a branch that is no longer in it are deleted; dev boxes made from them stay.",
		Example: "  kild devbox prebuilds set acme/api@main acme/web@main\n  kild devbox prebuilds set acme/api@main --env staging\n  kild devbox prebuilds set --none",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !none {
				return &cliError{What: "No branch given", Why: "set replaces the whole list; an empty one turns prebuilds off.", Fix: "Name the branches, or pass --none to turn prebuilds off:", Cmd: "kild devbox prebuilds set acme/api@main", Code: "usage"}
			}
			ts, err := targets(args)
			if err != nil {
				return err
			}
			s, p, err := project(cmd)
			if err != nil {
				return err
			}
			body := map[string]any{"targets": ts}
			if flagStr(cmd, "env") != "" {
				_, e, err := s.env("")
				if err != nil {
					return err
				}
				body["environmentId"] = e.ID
			}
			var out json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPut, pbPath(p.ID), nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				_, err := os.Stdout.Write(append(out, '\n'))
				return err
			}
			if len(ts) == 0 {
				stdout.step("prebuilds", gOK, "Prebuilds are off in "+p.Name+", and the ones it had are deleted. Dev boxes made from them stay.")
				return nil
			}
			stdout.step("prebuilds", gOK, fmt.Sprintf("%s prebuilt on every push in %s", plural(len(ts), "branch"), p.Name))
			stdout.note("", "Prebuild one now: kild devbox prebuilds run "+args[0])
			return nil
		}}
	set.Flags().BoolVar(&none, "none", false, "prebuild nothing (turn prebuilds off)")
	pb.AddCommand(verb(set))

	pb.AddCommand(verb(&cobra.Command{Use: "run <owner/repo@branch>", Short: "Prebuild a branch's newest commit now (a running one of the same branch is cancelled)", Args: cobra.ExactArgs(1),
		Example: "  kild devbox prebuilds run acme/api@main",
		RunE: func(cmd *cobra.Command, args []string) error {
			ts, err := targets(args)
			if err != nil {
				return err
			}
			s, p, err := project(cmd)
			if err != nil {
				return err
			}
			var out apiPrebuild
			if err := s.c.do(cmd.Context(), http.MethodPost, pbPath(p.ID)+"/run", nil, ts[0], &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("prebuild", devboxGlyph(out.State), out.Repository+"@"+out.Branch+stdout.dot()+out.State+stdout.paint(rDim, stdout.dot()+out.ID))
			stdout.note("", "Follow it: kild devbox prebuilds logs "+out.ID)
			return nil
		}}))

	pb.AddCommand(verb(&cobra.Command{Use: "logs <prebuild>", Short: "Print a prebuild's log, for one that failed", Args: cobra.ExactArgs(1),
		Example: "  kild devbox prebuilds logs prebuild_01J…",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/devbox-prebuilds/"+url.PathEscape(args[0]), nil, nil, &raw); err != nil {
				return err
			}
			var p struct {
				apiPrebuild
				Log []string `json:"log"`
			}
			if printed, err := rawOut(raw, &p); printed || err != nil {
				return err
			}
			for _, l := range p.Log {
				fmt.Println(l)
			}
			state := p.State
			if p.Step != "" {
				state += stderr.dot() + p.Step
			}
			stderr.step("prebuild", devboxGlyph(p.State), p.Repository+"@"+p.Branch+stderr.dot()+state)
			return nil
		}}))
	return pb
}
