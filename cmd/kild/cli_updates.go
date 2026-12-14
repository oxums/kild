package main

// kild updates: automatic updates of a deployed service (core/autoupdate,
// API in core/api/ops_updates.go): state, check, apply, skip, unskip, restore.

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func addUpdatesCmd(root *cobra.Command) {
	var version string
	updates := &cobra.Command{
		Use:   "updates [service]",
		Short: "Automatic updates of a service: state, check, apply, skip, restore",
		Long: `A service deployed from an image (or a template) can pick up new versions
(Settings → Updates, or the project default autoupdate.default.mode): Kild
checks the digest behind its tag, newer tags on its track (patch, minor, major,
a pattern) or the template's recommended version, and notifies, stages a
changeset for review or applies it: inside the maintenance window, after a
snapshot or backup, watching it through the soak time and rolling back failures.`,
		Example: `  kild updates web
  kild updates check web
  kild updates apply web
  kild updates skip web --version 1.28.0
  kild updates unskip web --version 1.28.0
  kild updates restore web --yes`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error { return runUpdates(cmd, "", firstArg(args), version) },
	}
	for _, a := range []struct{ name, short string }{
		{"check", "Check for a new version now (auto mode applies what it finds, inside the window)"},
		{"apply", "Apply the newest version now (any mode, outside the window)"},
		{"skip", "Never apply a version automatically (default: the newest)"},
		{"unskip", "Take a version off the skip list (--version)"},
		{"restore", "Restore the snapshot or backup taken before the last update"},
	} {
		c := &cobra.Command{Use: a.name + " [service]", Short: a.short, Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
			RunE: func(cmd *cobra.Command, args []string) error { return runUpdates(cmd, a.name, firstArg(args), version) }}
		if a.name == "skip" || a.name == "unskip" {
			c.Flags().StringVar(&version, "version", "", "The version: a tag, or a digest for the digest track")
		}
		updates.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(updates)))
}

type updateStateView struct {
	Image        string    `json:"image"`
	Kind         string    `json:"kind"`
	Mode         string    `json:"mode"`
	Source       string    `json:"source"`
	Track        string    `json:"track"`
	Status       string    `json:"status"`
	Current      string    `json:"current"`
	Latest       string    `json:"latest"`
	Changelog    string    `json:"changelog"`
	Waiting      string    `json:"waiting"`
	DeploymentID string    `json:"deploymentId"`
	CheckedAt    time.Time `json:"checkedAt"`
	NextCheck    time.Time `json:"nextCheck"`
	Error        string    `json:"error"`
	Skipped      []string  `json:"skipped"`
	Saved        []struct {
		Kind, ID, Name, State string
	} `json:"saved"`
	History []struct {
		At      time.Time `json:"at"`
		Action  string    `json:"action"`
		Message string    `json:"message"`
	} `json:"history"`
}

func shortDigest(d string) string {
	if _, h, ok := strings.Cut(d, ":"); ok && strings.HasPrefix(d, "sha256:") && len(h) > 12 {
		return h[:12]
	}
	return d
}

func runUpdates(cmd *cobra.Command, action, arg, version string) error {
	s, err := resolveService(cmd, arg)
	if err != nil {
		return err
	}
	method, path := http.MethodGet, "/v1/resources/"+url.PathEscape(s.id)+"/image-update"
	var body any
	switch action {
	case "":
	case "unskip":
		if version == "" {
			return &cliError{What: "Which version?", Why: "unskip takes a version off the skip list; kild updates " + s.name + " lists them.",
				Fix: "Name it:", Cmd: "kild updates unskip " + s.name + " --version <tag or digest>", Code: "version_required"}
		}
		body = map[string]string{"version": version}
	case "skip":
		body = map[string]string{"version": version}
	case "apply", "restore":
		if action == "restore" && !flagYes {
			if !interactive() {
				return &cliError{What: "Restoring needs confirmation", Why: "It brings " + s.name + "'s data back to how it was before its last update, and there is no terminal to ask in.",
					Fix: "Confirm with --yes:", Cmd: "kild updates restore " + s.name + " --yes", Code: "confirmation_required"}
			}
			ok, err := confirm("restore", fmt.Sprintf("Restore the data %s had before its last update? Changes made since are replaced once you swap or deploy it.", s.name), false)
			if err != nil {
				return err
			}
			if !ok {
				stderr.step("", gCancel, "Nothing restored")
				return nil
			}
		}
		body = map[string]bool{"confirm": true} // apply: the CLI command is the decision (databases need it)
	}
	if action != "" {
		method, path = http.MethodPost, path+"/"+action
	}
	var st *updateStateView
	if err := s.c.do(cmd.Context(), method, path, nil, body, &st); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(st)
	}
	t := stdout
	if st == nil {
		t.step("updates", gInfo, s.name+" has not been checked yet. Turn on Settings → Updates, or run: kild updates check "+s.name)
		return nil
	}
	g := map[string]glyph{"up-to-date": gOK, "available": gActive, "staged": gActive, "waiting": gActive, "preparing": gActive, "deploying": gActive, "soaking": gActive, "failed": gFail, "rolled-back": gWarn, "error": gWarn}[st.Status]
	how := "mode " + st.Mode + t.dot() + st.Source + "/" + st.Track + t.dot() + "running " + shortDigest(st.Current)
	if st.Latest != "" && st.Latest != st.Current {
		how += t.dot() + "newest " + shortDigest(st.Latest)
	}
	t.step(st.Status, g, fmt.Sprintf("%s %s", t.paint(rBold, st.Image), t.paint(rDim, how)))
	for _, line := range []string{st.Error, st.Waiting} {
		if line != "" {
			t.step("", gNone, t.paint(rYellow, line))
		}
	}
	if st.Changelog != "" {
		t.step("", gNone, t.paint(rDim, "changelog "+st.Changelog))
	}
	for _, sv := range st.Saved {
		t.step("", gNone, t.paint(rDim, fmt.Sprintf("saved %s %s (%s) %s", sv.Kind, sv.ID, sv.Name, sv.State)))
	}
	if len(st.Skipped) > 0 {
		t.step("", gNone, t.paint(rDim, "skipped "+strings.Join(st.Skipped, ", ")))
	}
	if !st.CheckedAt.IsZero() {
		t.step("", gNone, t.paint(rDim, "checked "+ago(st.CheckedAt)+ifStr(!st.NextCheck.IsZero(), t.dot()+"next "+until(st.NextCheck, time.Now()), "")))
	}
	for i, h := range st.History {
		if i == 5 {
			break
		}
		t.step(ago(h.At), gDone, h.Message)
	}
	return nil
}
