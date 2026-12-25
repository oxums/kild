package main

// kild backup pitr: point-in-time recovery of a Postgres database (core/pitr,
// D351), and the moment kild backup restore --to takes. Designs used: Neon's
// restore (look at a copy, then switch), Heroku's pg:rollback --to and
// CloudNativePG's targetTime (a moment always carries its offset), and java.time's
// ZoneRules (a wall-clock time has no, one or two offsets).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiPitr struct {
	ResourceID    string     `json:"resourceId"`
	State         string     `json:"state"`
	CoveredAt     *time.Time `json:"coveredAt"`
	Earliest      *time.Time `json:"earliest"`
	Problem       *apiErr    `json:"problem"`
	Enabled       bool       `json:"enabled"`
	Available     bool       `json:"available"`
	WindowMs      int64      `json:"windowMs"`
	DestinationID string     `json:"destinationId"`
	Destination   string     `json:"destination"`
	Keep          *struct {
		Bytes  int64  `json:"bytes"`
		Source string `json:"source"`
	} `json:"keep"`
	StoredBytes int64 `json:"storedBytes"`
	Estimate    *struct {
		LogPerDay int64 `json:"logPerDay"`
		BaseBytes int64 `json:"baseBytes"`
		PerDay    int64 `json:"perDay"`
		Total     int64 `json:"total"`
	} `json:"estimate"`
	Warnings   []string   `json:"warnings"`
	NextBaseAt *time.Time `json:"nextBaseAt"`
}

type apiPitrGap struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Reason string    `json:"reason"`
}

const (
	momentFormat = "2006-01-02 15:04:05"
	gapsShown    = 5
)

func pitrPath(envID, resID string) string {
	return "/v1/environments/" + url.PathEscape(envID) + "/resources/" + url.PathEscape(resID) + "/pitr"
}

func getPitr(ctx context.Context, s *bscope) (apiPitr, json.RawMessage, error) {
	var st apiPitr
	raw, err := bdo(ctx, s.c, http.MethodGet, pitrPath(s.env.ID, s.resID), nil, nil, &st)
	return st, raw, err
}

func sizeText(n int64) string { return firstNonEmpty(hbytes(n), "0 B") }

func windowText(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if day := 24 * time.Hour; d >= day && d%day == 0 {
		return strconv.Itoa(int(d/day)) + "d"
	}
	return strings.Replace(strings.Replace(d.String(), "m0s", "m", 1), "h0m", "h", 1)
}

// parseWindow reads 7d, 36h or 1h30m into milliseconds.
func parseWindow(s string) (int64, error) {
	num, mult := s, time.Duration(1)
	if n, ok := strings.CutSuffix(s, "d"); ok {
		num, mult = n+"h", 24
	}
	d, err := time.ParseDuration(num)
	if err != nil || d <= 0 {
		return 0, &cliError{What: "Can't read the window " + strconv.Quote(s), Why: "It is a number of days or hours.", Fix: "For example:", Cmd: "--window 7d\n--window 36h", Code: "usage"}
	}
	return (d * mult).Milliseconds(), nil
}

// pitrCost is what the archive takes, for a window that may differ from the
// one the server calculated with.
func pitrCost(st *apiPitr, windowMs int64) string {
	e := st.Estimate
	if e == nil {
		return "Not enough writes measured yet to estimate the cost."
	}
	total := e.Total + int64(float64(windowMs-st.WindowMs)/float64((24*time.Hour).Milliseconds())*float64(e.PerDay))
	return fmt.Sprintf("About %s of log a day and %s for each base backup: about %s once the window of %s is full, before compression.",
		sizeText(e.LogPerDay), sizeText(e.BaseBytes), sizeText(total), windowText(windowMs))
}

// shorterWindow says what a shorter window deletes; "" when it is not shorter.
func shorterWindow(st *apiPitr, windowMs int64) string {
	if !st.Enabled || windowMs >= st.WindowMs {
		return ""
	}
	return "Moments older than " + windowText(windowMs) + " can't be restored any more, and their part of the archive is deleted. The window is " + windowText(st.WindowMs) + " now."
}

func pitrConfirm(title, why, retry string) (bool, error) {
	if !flagYes && !interactive() {
		return false, &cliError{What: "Not done: this needs confirmation", Why: why + " Prompts are off (no TTY, or --json).", Fix: "Confirm with --yes:", Cmd: retry + " --yes", Code: "confirmation_required"}
	}
	ok, err := confirm("pitr", title, false)
	if err == nil && !ok {
		stderr.step("pitr", gCancel, "Cancelled: nothing changed")
	}
	return ok, err
}

func pitrStateGlyph(state string) glyph {
	switch state {
	case "protected":
		return gOK
	case "starting":
		return gActive
	case "behind", "attention":
		return gWarn
	}
	return gInfo
}

func pitrStateText(st *apiPitr) string {
	switch st.State {
	case "off":
		if st.Earliest != nil {
			return "off, earlier moments can still be restored"
		}
		return "off"
	case "starting":
		return "starting, nothing can be restored before the first base backup is done"
	case "protected":
		return "protected to the second"
	case "behind":
		return "behind, the newest changes are not archived yet"
	case "asleep":
		return "asleep, nothing is written and nothing is missing"
	case "stopped":
		return "the database is not running"
	case "attention":
		return "stopped until you fix the problem below"
	}
	return st.State
}

func localMoment(at time.Time) string { return at.Local().Format(momentFormat) }

func agoMoment(t *tw, at time.Time) string {
	d := time.Since(at)
	text := ago(at)
	if d >= 0 && d < time.Minute {
		text = strconv.Itoa(int(d.Seconds())) + "s ago"
	}
	return localMoment(at) + t.paint(rDim, " ("+text+")")
}

func printPitr(t *tw, name string, st *apiPitr, gaps []apiPitrGap) {
	t.step("pitr", pitrStateGlyph(st.State), t.paint(rBold, name)+t.paint(rDim, t.dot()+pitrStateText(st)))
	if st.CoveredAt != nil {
		t.step("newest", gNone, agoMoment(t, *st.CoveredAt))
	}
	if st.Earliest != nil {
		t.step("oldest", gNone, agoMoment(t, *st.Earliest))
	}
	if st.Enabled {
		t.step("window", gNone, windowText(st.WindowMs))
		t.step("dest", gNone, firstNonEmpty(st.Destination, st.DestinationID))
	}
	if k := st.Keep; k != nil {
		limit := "unlimited"
		if k.Bytes > 0 {
			limit = "at most " + sizeText(k.Bytes)
		}
		by := "set by Kild"
		if k.Source == "yours" {
			by = "set in the database"
		}
		t.step("log", gNone, limit+" kept on the database's disk while the archive is behind"+t.paint(rDim, t.dot()+by))
	}
	if st.StoredBytes > 0 {
		t.step("stored", gNone, sizeText(st.StoredBytes))
	}
	if st.Enabled && st.NextBaseAt != nil {
		next := localMoment(*st.NextBaseAt)
		if st.NextBaseAt.Before(time.Now()) {
			next = "due now"
		}
		t.step("base", gNone, "next base backup: "+next)
	}
	if !st.Enabled && st.Available {
		t.step("cost", gNone, pitrCost(st, st.WindowMs))
	}
	if st.Problem != nil {
		t.problem("error", st.Problem.cli("The archive has a problem", "", ""))
	}
	for _, w := range st.Warnings {
		t.step("note", gWarn, sanitize(w))
	}
	if n := len(gaps) - gapsShown; n > 0 {
		t.step("gap", gInfo, fmt.Sprintf("%d older gaps (--json lists every one)", n))
		gaps = gaps[n:]
	}
	for _, g := range gaps {
		t.step("gap", gWarn, localMoment(g.From)+" to "+localMoment(g.To)+" can't be restored")
		if g.Reason != "" {
			t.note("", sanitize(g.Reason))
		}
	}
	if !st.Enabled && st.Available {
		t.note("", "Turn it on: kild backup pitr on "+name)
	}
}

func pitrStatus(cmd *cobra.Command, s *bscope, watch bool, poll time.Duration) error {
	ctx := cmd.Context()
	st, raw, err := getPitr(ctx, s)
	if err != nil {
		return err
	}
	var tl struct {
		Gaps []apiPitrGap `json:"gaps"`
	}
	rawTL, err := bdo(ctx, s.c, http.MethodGet, pitrPath(s.env.ID, s.resID)+"/timeline", nil, nil, &tl)
	if err != nil {
		return err
	}
	switch {
	case !flagJSON:
		if !st.Available && !st.Enabled && st.Earliest == nil {
			stdout.step("pitr", gInfo, s.resName+" has no point-in-time recovery: it is not a Postgres database, or an admin turned pitr.enabled off.")
			stdout.note("", "Scheduled backups work for every database: kild backup policy show "+s.resName)
			return nil
		}
		printPitr(stdout, s.resName, &st, tl.Gaps)
	case watch: // one line per change
		if err := printJSONLine(raw); err != nil {
			return err
		}
	default:
		if err := printJSON(map[string]json.RawMessage{"status": raw, "timeline": rawTL}); err != nil {
			return err
		}
	}
	if !watch {
		return nil
	}
	line := func(st *apiPitr) string {
		text := pitrStateText(st)
		if st.CoveredAt != nil {
			text += stdout.dot() + "up to " + localMoment(*st.CoveredAt)
		}
		if st.Problem != nil {
			text += stdout.dot() + sanitize(st.Problem.What)
		}
		return text
	}
	for last := line(&st); ; {
		select {
		case <-ctx.Done():
			return nil // Ctrl+C
		case <-time.After(poll):
		}
		if st, raw, err = getPitr(ctx, s); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		now := line(&st)
		if now == last {
			continue
		}
		last = now
		if flagJSON {
			if err := printJSONLine(raw); err != nil {
				return err
			}
		} else {
			stdout.step("pitr", pitrStateGlyph(st.State), now)
		}
	}
}

func printJSONLine(raw json.RawMessage) error { return json.NewEncoder(os.Stdout).Encode(raw) } // compacts it

// pitrTable lists the Postgres databases of an environment: one request for
// what the server found each resource to be, one for each that is Postgres.
func pitrTable(ctx context.Context, s *bscope) error {
	var v struct {
		Items []struct {
			ResourceID   string    `json:"resourceId"`
			ResourceName string    `json:"resourceName"`
			Policy       apiPolicy `json:"policy"`
		} `json:"items"`
	}
	if err := s.c.do(ctx, http.MethodGet, "/v1/environments/"+url.PathEscape(s.env.ID)+"/backup-policies", nil, nil, &v); err != nil {
		return err
	}
	var items []json.RawMessage
	var rows [][]string
	var gl []glyph
	for _, r := range v.Items {
		if r.Policy.Detected.Engine != "postgres" {
			continue
		}
		one := *s
		one.resID, one.resName = r.ResourceID, r.ResourceName
		st, raw, err := getPitr(ctx, &one)
		if err != nil {
			return err
		}
		if !st.Enabled && !st.Available {
			continue
		}
		items = append(items, raw)
		newest, window, stored := "", "", hbytes(st.StoredBytes)
		if st.CoveredAt != nil {
			newest = localMoment(*st.CoveredAt)
		}
		if st.Enabled {
			window = windowText(st.WindowMs)
		}
		note := ""
		if st.Problem != nil {
			note = sanitize(st.Problem.What)
		}
		rows, gl = append(rows, []string{one.resName, st.State, window, newest, stored, note}), append(gl, pitrStateGlyph(st.State))
	}
	if flagJSON {
		return printList(items, "")
	}
	if len(rows) == 0 {
		stdout.step("pitr", gInfo, "No database in "+s.env.Name+" can have point-in-time recovery: it needs Postgres, and the setting pitr.enabled on.")
		return nil
	}
	btable(stdout, []string{"DATABASE", "STATE", "WINDOW", "UP TO", "STORED", ""}, rows, gl, 1)
	return nil
}

type pitrOnOpts struct {
	env, window, dest string
	acceptSlots       bool
}

func pitrOn(cmd *cobra.Command, db string, o pitrOnOpts) error {
	s, err := backupScope(cmd, o.env, db, false, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	body := map[string]any{"enabled": true}
	retry := "kild backup pitr on " + db
	if o.env != "" {
		retry += " --env " + o.env
	}
	var windowMs int64
	if o.window != "" {
		if windowMs, err = parseWindow(o.window); err != nil {
			return err
		}
		body["windowMs"] = windowMs
		retry += " --window " + o.window
	}
	var dest apiDest
	if o.dest != "" {
		if dest, err = findDest(ctx, s.c, o.dest); err != nil {
			return err
		}
		body["destinationId"] = dest.ID
		retry += " --destination " + dest.ID
	}
	st, _, err := getPitr(ctx, s)
	if err != nil {
		return err
	}
	if windowMs == 0 {
		windowMs = st.WindowMs // left out, the server keeps it
	}
	if st.Available { // otherwise the server says why it can't be turned on
		if !flagJSON {
			stderr.brand("Point-in-time recovery for " + s.resName)
			stderr.step("cost", gInfo, pitrCost(&st, windowMs))
			stderr.step("dest", gInfo, firstNonEmpty(dest.Name, st.Destination, "the default destination"))
			for _, w := range st.Warnings {
				stderr.step("note", gWarn, sanitize(w))
			}
			if less := shorterWindow(&st, windowMs); less != "" {
				stderr.step("note", gWarn, less)
			}
			if st.Enabled && dest.ID != "" && dest.ID != st.DestinationID {
				stderr.step("note", gWarn, "It is on already. Another destination starts a new archive there: moments until its first base backup is done can't be restored.")
			}
		}
		title := "Turn point-in-time recovery on for " + s.resName + ", window " + windowText(windowMs) + "?"
		if st.Enabled {
			title = "Change point-in-time recovery of " + s.resName + ", window " + windowText(windowMs) + "?"
		}
		if ok, err := pitrConfirm(title, firstNonEmpty(shorterWindow(&st, windowMs), "It stores a continuous archive at the destination."), retry); err != nil || !ok {
			return err
		}
	}
	put := func() (raw json.RawMessage, err error) {
		err = confirmDeletes(retry, func(yes bool) (err error) {
			if yes {
				body["confirmDelete"] = true
			}
			raw, err = bdo(ctx, s.c, http.MethodPut, pitrPath(s.env.ID, s.resID), nil, body, &st)
			return err
		})
		return raw, err
	}
	raw, err := put()
	var ce *cliError
	if errors.As(err, &ce) && ce.Code == "confirmation_required" {
		if !o.acceptSlots && !interactive() {
			return &cliError{What: ce.What, Why: ce.Why, Fix: "Read it, then accept the limit with its own flag (--yes does not):", Cmd: retry + " --yes --accept-slot-limit", Code: ce.Code}
		}
		if !flagJSON {
			stderr.step("slots", gWarn, ce.What)
			stderr.note("", ce.Why)
		}
		if !o.acceptSlots {
			ok, err := confirm("slots", "Let the limit apply to those slots too?", false)
			if err != nil {
				return err
			}
			if !ok {
				stderr.step("pitr", gCancel, "Cancelled: nothing changed")
				return nil
			}
		}
		body["confirm"] = "yes"
		raw, err = put()
	}
	if err != nil {
		return err
	}
	if flagJSON {
		return printRaw(raw)
	}
	stderr.step("pitr", gOK, "Point-in-time recovery is on for "+s.resName+stderr.paint(rDim, stderr.dot()+pitrStateText(&st)))
	stderr.note("", "Follow it: kild backup pitr status "+s.resName+" --watch")
	return nil
}

func pitrOff(cmd *cobra.Command, db, env string) error {
	s, err := backupScope(cmd, env, db, false, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	st, raw, err := getPitr(ctx, s)
	if err != nil {
		return err
	}
	if !st.Enabled {
		if flagJSON {
			return printRaw(raw)
		}
		stderr.step("pitr", gInfo, "Point-in-time recovery is already off for "+s.resName)
		return nil
	}
	keeps := "What is archived stays restorable until it leaves the window (" + windowText(st.WindowMs) + "). Changes from now on are not archived."
	if !flagJSON {
		stderr.step("pitr", gInfo, keeps)
	}
	retry := "kild backup pitr off " + db
	if env != "" {
		retry += " --env " + env
	}
	if ok, err := pitrConfirm("Turn point-in-time recovery off for "+s.resName+"?", keeps, retry); err != nil || !ok {
		return err
	}
	if raw, err = bdo(ctx, s.c, http.MethodPut, pitrPath(s.env.ID, s.resID), nil, map[string]any{"enabled": false}, &st); err != nil {
		return err
	}
	if flagJSON {
		return printRaw(raw)
	}
	stderr.step("pitr", gOK, "Point-in-time recovery is off for "+s.resName)
	for _, w := range st.Warnings { // its replication slot could not be removed yet
		stderr.step("note", gWarn, sanitize(w))
	}
	return nil
}

func pitrBase(cmd *cobra.Command, db, env string, wait bool, poll time.Duration) error {
	s, err := backupScope(cmd, env, db, false, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	var b apiBackup
	raw, err := bdo(ctx, s.c, http.MethodPost, pitrPath(s.env.ID, s.resID)+"/base", nil, nil, &b)
	if err != nil {
		return err
	}
	if !wait {
		if flagJSON {
			return printRaw(raw)
		}
		verb := "Queued a base backup of "
		if b.State == "running" {
			verb = "A base backup is already running for "
		}
		stderr.step("base", gOK, verb+b.name()+stderr.paint(rDim, stderr.dot()+b.ID))
		stderr.note("", "Follow it: kild backup logs -f "+b.ID)
		return nil
	}
	b, raw, stopped, err := waitBackup(ctx, s.c, b, raw, poll, "base", func(b *apiBackup) bool { return backupDone(b.State) }, func(b *apiBackup) string { return b.State })
	if err != nil || stopped {
		return err
	}
	if flagJSON {
		if err := printRaw(raw); err != nil {
			return err
		}
	}
	if b.State == "failed" {
		return b.Error.cli("The base backup of "+b.name()+" failed", "Read its output:", "kild backup logs "+b.ID)
	}
	if !flagJSON {
		stderr.step("base", gOK, "Base backup of "+b.name()+" done"+stderr.paint(rDim, stderr.dot()+sizeText(b.StoredBytes)+" stored"+stderr.dot()+dur(b.DurationMs)+stderr.dot()+b.ID))
	}
	return nil
}

func pitrCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pitr",
		Short: "Point-in-time recovery: restore a Postgres database to any second",
		Long: `With point-in-time recovery a Postgres database keeps a continuous archive of its
changes at a backup destination, so it can be restored to any second of the window.
Nothing restarts when you turn it on or off.

Restore with: kild backup restore <database> --to "2026-12-21 14:02"`,
		Example: `  kild backup pitr on db --window 14d
  kild backup pitr status db
  kild backup restore db --to "5m ago"`,
	}
	envFlag := func(c *cobra.Command, p *string) {
		c.Flags().StringVar(p, "env", "", "environment name or id (default: the linked one); env KILD_ENV")
		_ = c.RegisterFlagCompletionFunc("env", completeEnvs)
	}

	var o pitrOnOpts
	on := &cobra.Command{
		Use:   "on <database>",
		Short: "Turn it on, or change its window or destination (shows the cost and asks first)",
		Long: `Shows what the archive will cost, asks, then checks the running database and turns
point-in-time recovery on. When something is missing, nothing changes and kild says
what to do. Moments can be restored once the first base backup is done.`,
		Example:           "  kild backup pitr on db\n  kild backup pitr on db --window 14d --destination r2 --yes",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeServices,
		RunE:              func(cmd *cobra.Command, args []string) error { return pitrOn(cmd, args[0], o) },
	}
	envFlag(on, &o.env)
	on.Flags().StringVar(&o.window, "window", "", "how far back it can be restored, such as 7d or 36h (default: the current one, else the setting pitr.window)")
	on.Flags().StringVar(&o.dest, "destination", "", "backup destination, name or id (default: the current one, else the default destination)")
	on.Flags().BoolVar(&o.acceptSlots, "accept-slot-limit", false, "accept that Kild's limit on the kept log also applies to replication slots of your own (--yes does not accept this)")
	_ = on.RegisterFlagCompletionFunc("destination", completeDests)

	var offEnv string
	off := &cobra.Command{
		Use:               "off <database>",
		Short:             "Turn it off (asks first); what is archived stays until it leaves the window",
		Example:           "  kild backup pitr off db",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeServices,
		RunE:              func(cmd *cobra.Command, args []string) error { return pitrOff(cmd, args[0], offEnv) },
	}
	envFlag(off, &offEnv)

	var stEnv string
	var watch bool
	var stPoll time.Duration
	status := &cobra.Command{
		Use:   "status [database]",
		Short: "Show what can be restored, gaps and problems; without a database, every Postgres database",
		Example: `  kild backup pitr status
  kild backup pitr status db --watch
  kild backup pitr status db --json | jq .timeline.gaps`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			if watch && len(args) == 0 {
				return &cliError{What: "Which database should be watched?", Why: "--watch follows one database.", Fix: "Name it:", Cmd: "kild backup pitr status <database> --watch", Code: "usage"}
			}
			s, err := backupScope(cmd, stEnv, firstArg(args), false, false)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				return pitrTable(cmd.Context(), s)
			}
			return pitrStatus(cmd, s, watch, stPoll)
		},
	}
	envFlag(status, &stEnv)
	status.Flags().BoolVar(&watch, "watch", false, "keep running and print a line for each change (with --json: one JSON object per line)")
	status.Flags().DurationVar(&stPoll, "poll", 5*time.Second, "how often --watch checks; env KILD_POLL")

	var baseEnv string
	var wait bool
	var basePoll time.Duration
	base := &cobra.Command{
		Use:   "base <database>",
		Short: "Take a base backup now, for faster restores to moments after it",
		Long: `Kild takes base backups by itself (pitr.base.interval). Take one before a risky change:
a restore to a moment shortly after a base backup has less log to replay. If one is
already queued or running, that one is returned.`,
		Example:           "  kild backup pitr base db --wait",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeServices,
		RunE:              func(cmd *cobra.Command, args []string) error { return pitrBase(cmd, args[0], baseEnv, wait, basePoll) },
	}
	envFlag(base, &baseEnv)
	base.Flags().BoolVar(&wait, "wait", false, "follow the base backup until it ends")
	base.Flags().DurationVar(&basePoll, "poll", 2*time.Second, "how often --wait checks progress; env KILD_POLL")

	for _, c := range []*cobra.Command{on, off, status, base} {
		cmd.AddCommand(cli(clientFlags(c)))
	}
	return cmd
}

// ---- kild backup restore --to ----

type restoreToOpts struct {
	at, chain, env, toEnv, res string
	swap                       bool
	poll                       time.Duration
}

func restoreTo(cmd *cobra.Command, db string, o restoreToOpts) error {
	if strings.HasPrefix(db, "bak_") {
		return &cliError{What: "Say either which backup or which moment", Why: "With --to Kild picks the base backup itself, so it needs the database and not a backup id.",
			Fix: "Name the database, or leave --to out:", Cmd: "kild backup restore <database> --to " + strconv.Quote(o.at) + "\nkild backup restore " + db, Code: "usage"}
	}
	at, day, err := parseMoment(o.at, time.Now(), time.Local)
	if err != nil {
		return err
	}
	s, err := backupScope(cmd, o.env, db, false, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	body := map[string]string{"targetTime": at.Format(time.RFC3339Nano), "sourceEnvironmentId": s.env.ID, "sourceResourceId": s.resID}
	if o.chain != "" {
		body["chainId"] = o.chain
	}
	env, into := s.env, s.resName
	if o.toEnv != "" {
		if env, err = findEnv(ctx, s.c, s.link, o.toEnv); err != nil {
			return err
		}
		body["targetEnvironmentId"] = env.ID
	}
	if o.res != "" {
		v, err := envView(ctx, s.c, env.ID)
		if err != nil {
			return err
		}
		r, err := match("resource", o.res, v.Resources, func(r apiResource) string { return r.ID }, resName)
		if err != nil {
			return err
		}
		body["targetResourceId"], into = r.ID, resName(r)
	}
	if !flagJSON {
		stderr.brand("Restore " + s.resName + " to a moment")
		text := at.Format(momentFormat + " -07:00")
		if day != "" {
			text += " (" + day + ")"
		}
		stderr.step("to", gInfo, text+stderr.paint(rDim, stderr.dot()+"your time zone"))
		stderr.step("", gInfo, at.UTC().Format(momentFormat)+" UTC")
		stderr.step("into", gInfo, env.Name+" / "+into+stderr.paint(rDim, stderr.dot()+"a staged copy; live data untouched"))
	}
	var rs apiRestore
	raw, err := bdo(ctx, s.c, http.MethodPost, "/v1/restores", nil, body, &rs)
	if err != nil {
		return err
	}
	rs, raw, stopped, err := followRestore(ctx, s.c, rs, raw, o.poll)
	if err != nil || stopped {
		return err
	}
	return finishRestore(ctx, s.c, rs, raw, env, o.swap)
}

var reAgo = regexp.MustCompile(`^(\d{1,5}) ?([smhd]) ago$`)

// parseMoment reads the moment a person typed. A time without an offset is wall
// clock time in loc. day says which day a time without a date means.
func parseMoment(s string, now time.Time, loc *time.Location) (at time.Time, day string, err error) {
	s = strings.TrimSpace(s)
	now = now.In(loc)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.In(loc), "", nil
	}
	if m := reAgo.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
		return now.Add(-time.Duration(n) * unit).Truncate(time.Second), "", nil
	}
	for _, f := range []string{"2006-01-02 15:04", momentFormat} {
		if w, err := time.Parse(f, s); err == nil {
			at, err := wallTime(w, loc)
			return at, "", err
		}
	}
	for _, f := range []string{"15:04", "15:04:05"} {
		c, err := time.Parse(f, s)
		if err != nil {
			continue
		}
		on := func(back int) time.Time {
			return time.Date(now.Year(), now.Month(), now.Day()-back, c.Hour(), c.Minute(), c.Second(), 0, time.UTC)
		}
		day, wall := "today", on(0)
		at, edge := instants(wall, loc)
		if first := append(at, edge)[0]; first.After(now) {
			day, wall = "yesterday", on(1)
		}
		t, err := wallTime(wall, loc)
		return t, day, err
	}
	return time.Time{}, "", &cliError{What: "Can't read the moment " + strconv.Quote(s), Why: "It is not a date and time, a time of day, or a time back from now.",
		Fix: "Write it in one of these ways (your time zone, unless it has an offset):", Cmd: "--to \"2026-12-21 14:02\"\n--to 14:02\n--to \"5m ago\"\n--to 2026-12-21T14:02:00+01:00", Code: "bad_moment"}
}

// instants are the moments a clock in loc shows wall (given as UTC): one, two
// when clocks go back over it, or none when they jump over it; edge is then the
// moment they jump.
func instants(wall time.Time, loc *time.Location) (at []time.Time, edge time.Time) {
	offset := func(t time.Time) time.Duration {
		_, o := t.In(loc).Zone()
		return time.Duration(o) * time.Second
	}
	before, after := offset(wall.Add(-26*time.Hour)), offset(wall.Add(26*time.Hour)) // offsets go from -12 to +14 hours
	for _, o := range []time.Duration{before, after} {
		if t := wall.Add(-o); offset(t) == o && (len(at) == 0 || !at[0].Equal(t)) {
			at = append(at, t.In(loc))
		}
	}
	if len(at) == 0 {
		edge, _ = wall.Add(-before).In(loc).ZoneBounds()
	}
	return at, edge
}

func wallTime(wall time.Time, loc *time.Location) (time.Time, error) {
	at, edge := instants(wall, loc)
	switch len(at) {
	case 1:
		return at[0], nil
	case 2:
		return time.Time{}, &cliError{What: wall.Format(momentFormat) + " happened twice", Why: "The clocks went back that day in your time zone, so that time exists with two offsets.",
			Fix: "Copy the one you mean (the first is the earlier one):", Cmd: "--to " + at[0].Format(time.RFC3339) + "\n--to " + at[1].Format(time.RFC3339), Code: "ambiguous_moment"}
	}
	last, first := edge.Add(-time.Second), edge
	return time.Time{}, &cliError{What: wall.Format(momentFormat) + " never happened", Why: fmt.Sprintf("The clocks went forward that day in your time zone, from %s straight to %s.", last.Format("15:04:05"), first.Format("15:04:05")),
		Fix: "Pick the last moment before the jump or the first after it:", Cmd: "--to " + last.Format(time.RFC3339) + "\n--to " + first.Format(time.RFC3339), Code: "skipped_moment"}
}
