package main

// kild backup: list, take, inspect, download, delete, pin and verify backups.
// Restores live in backup_restore.go, destinations and policies in backup_dest.go.
//
// Researched before designing (cited in the commit too):
//   - restic (restic.readthedocs.io, "Working with repositories" / "forget"): snapshots
//     listed newest first with short ids, keep-last/hourly/daily/weekly/monthly
//     retention flags, `restic check --read-data` as the restore test.
//   - Heroku pg:backups and Fly.io `fly postgres backup` (devcenter.heroku.com/articles/
//     heroku-postgres-backups, fly.io/docs/postgres/managing/backup-and-restore): one
//     command per verb, capture --wait-style progress, restore into a new database next to
//     the live one, then promote it.
//   - GitHub CLI `gh repo delete` / Terraform `destroy`: typed confirmation (type the
//     name) for irreversible actions, --yes to skip it in scripts.
//   - clig.dev: human output on a TTY, --json for scripts, progress on stderr only.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
)

// ---- API views ----

// apiErr is an error object inside a view: what happened, why, and the fix.
type apiErr struct {
	Code string `json:"code"`
	What string `json:"what"`
	Why  string `json:"why"`
	Fix  string `json:"fix"`
}

// cli turns e into a cliError; cmd is offered only when the server gave no fix.
func (e *apiErr) cli(what, fix, cmd string) *cliError {
	if e == nil {
		e = &apiErr{}
	}
	ce := &cliError{What: firstNonEmpty(e.What, what), Why: e.Why, Fix: e.Fix, Code: firstNonEmpty(e.Code, "failed")}
	if ce.Fix == "" {
		ce.Fix, ce.Cmd = fix, cmd
	}
	return ce
}

type apiRestoreTest struct {
	State      string     `json:"state"`
	At         *time.Time `json:"at"`
	DurationMs int64      `json:"durationMs"`
	Message    string     `json:"message"`
}

type apiBackup struct {
	ID            string          `json:"id"`
	EnvironmentID string          `json:"environmentId"`
	ResourceID    string          `json:"resourceId"`
	ResourceName  string          `json:"resourceName"`
	Method        string          `json:"method"`
	Engine        string          `json:"engine"`
	State         string          `json:"state"`
	Trigger       string          `json:"trigger"`
	Note          string          `json:"note"`
	SizeBytes     int64           `json:"sizeBytes"`
	StoredBytes   int64           `json:"storedBytes"`
	DestinationID string          `json:"destinationId"`
	KeyID         string          `json:"keyId"`
	Sha256        string          `json:"sha256"`
	Tiers         []string        `json:"tiers"`
	Pinned        bool            `json:"pinned"`
	StartedAt     *time.Time      `json:"startedAt"`
	FinishedAt    *time.Time      `json:"finishedAt"`
	DurationMs    int64           `json:"durationMs"`
	Error         *apiErr         `json:"error"`
	RestoreTest   *apiRestoreTest `json:"restoreTest"`
	CreatedAt     time.Time       `json:"createdAt"`
}

func (b *apiBackup) name() string { return firstNonEmpty(b.ResourceName, b.ResourceID) }

func backupDone(state string) bool { return state == "succeeded" || state == "failed" }

// shortBackupID is what delete asks you to type: the last 6 characters of the id.
func shortBackupID(id string) string {
	if len(id) <= 6 {
		return id
	}
	return id[len(id)-6:]
}

// bglyph is how a backup, restore or step state reads at a glance.
func bglyph(state string) glyph {
	switch state {
	case "succeeded", "passed", "ready", "swapped", "done", "ok":
		return gOK
	case "queued", "running", "preparing", "restoring", "verifying":
		return gActive
	case "failed":
		return gFail
	case "aborted":
		return gCancel
	case "skipped":
		return gDone
	}
	return gInfo
}

func dur(ms int64) string {
	if ms <= 0 {
		return ""
	}
	d := time.Duration(ms) * time.Millisecond
	if d < 10*time.Second {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

func hbytes(n int64) string {
	if n <= 0 {
		return ""
	}
	return humanize.Bytes(uint64(n))
}

// ---- calling the API ----

func backupPath(id string) string { return "/v1/backups/" + url.PathEscape(id) }

// printLogs prints the output of the backup or restore at path.
func printLogs(cmd *cobra.Command, path string, follow bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	res, err := c.stream(ctx, path+"/logs", url.Values{"follow": {strconv.FormatBool(follow)}}, "text/plain")
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sanitize(sc.Text())
		if flagJSON {
			_ = enc.Encode(map[string]string{"text": line})
		} else {
			stdout.printf("%s\n", line)
		}
	}
	if ctx.Err() != nil {
		return nil // Ctrl+C
	}
	return sc.Err()
}

// bdo calls the API and keeps the raw answer, so --json prints it unchanged.
func bdo(ctx context.Context, c *apiClient, method, path string, q url.Values, in, out any) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.do(ctx, method, path, q, in, &raw); err != nil {
		return nil, err
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, &cliError{What: "Unexpected answer from " + c.base.Host, Why: method + " " + path + " did not return the JSON kild expected (" + err.Error() + ").",
				Fix: "Check that the CLI and server versions match (kild version, kild status).", Code: "bad_response", err: err}
		}
	}
	return raw, nil
}

// printRaw prints a JSON answer as the server sent it, indented.
func printRaw(raw json.RawMessage) error {
	var b bytes.Buffer
	if len(raw) == 0 || json.Indent(&b, raw, "", "  ") != nil {
		b.Reset()
		b.Write(raw)
	}
	b.WriteByte('\n')
	_, err := os.Stdout.Write(b.Bytes())
	return err
}

// listPages GETs a {items, next} list, following next while all is set; the
// result is one {items, next} document.
func listPages(ctx context.Context, c *apiClient, path string, q url.Values, all bool) ([]json.RawMessage, string, error) {
	var items []json.RawMessage
	for {
		var page struct {
			Items []json.RawMessage `json:"items"`
			Next  string            `json:"next"`
		}
		if _, err := bdo(ctx, c, http.MethodGet, path, q, nil, &page); err != nil {
			return nil, "", err
		}
		items = append(items, page.Items...)
		if !all || page.Next == "" {
			return items, page.Next, nil
		}
		q.Set("after", page.Next)
	}
}

// decodeItems unmarshals each raw item into a T.
func decodeItems[T any](raw []json.RawMessage) ([]T, error) {
	out := make([]T, len(raw))
	for i, r := range raw {
		if err := json.Unmarshal(r, &out[i]); err != nil {
			return nil, &cliError{What: "Unexpected answer from the server", Why: "A list item was not the JSON kild expected (" + err.Error() + ").",
				Fix: "Check that the CLI and server versions match (kild status).", Code: "bad_response", err: err}
		}
	}
	return out, nil
}

func printList(items []json.RawMessage, next string) error {
	if items == nil {
		items = []json.RawMessage{}
	}
	raw, _ := json.Marshal(map[string]any{"items": items, "next": next})
	return printRaw(raw)
}

// ---- where a command acts ----

// bscope is the environment (and maybe resource) a backup command acts on.
type bscope struct {
	c       *apiClient
	link    *link
	env     apiEnv
	resID   string
	resName string
}

// backupScope resolves --env (name or id; default: the linked environment) and the
// resource (name or id; with linkedRes, default: the linked service).
func backupScope(cmd *cobra.Command, envArg, resArg string, linkedRes, needRes bool) (*bscope, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, err
	}
	l, err := findLink(".")
	if err != nil {
		return nil, err
	}
	if l != nil && l.Server != "" && !sameServer(l.Server, c.base.String()) {
		if envArg == "" && cf.server == "" {
			return nil, &cliError{What: "This directory is linked on another server", Why: fmt.Sprintf("The link points at %s; you are signed in to %s.", l.Server, c.base.String()),
				Fix: "Link that instance, or pass --env:", Cmd: "kild link " + l.Server + "\n--env <name>", Code: "other_server"}
		}
		l = nil // its ids mean nothing on this server
	}
	s := &bscope{c: c, link: l}
	ctx := cmd.Context()
	switch {
	case envArg != "":
		if s.env, err = findEnv(ctx, c, l, envArg); err != nil {
			return nil, err
		}
	case l == nil:
		return nil, &cliError{What: "Which environment?", Why: "This directory is not linked, so kild doesn't know the environment.",
			Fix: "Attach it, or pass the environment:", Cmd: "kild attach\n--env <name or id>", Code: "not_linked"}
	default:
		s.env = apiEnv{ID: l.EnvironmentID, Name: l.EnvironmentName, ProjectID: l.ProjectID}
	}
	switch {
	case resArg != "" && strings.HasPrefix(resArg, "res_"):
		s.resID, s.resName = resArg, resArg
	case resArg != "":
		v, err := envView(ctx, c, s.env.ID)
		if err != nil {
			return nil, err
		}
		r, err := match("resource", resArg, v.Resources, func(r apiResource) string { return r.ID }, resName)
		if err != nil {
			return nil, err
		}
		s.resID, s.resName = r.ID, resName(r)
	case linkedRes && l != nil && l.ServiceID != "":
		s.resID, s.resName = l.ServiceID, l.ServiceName // resource ids are the same in every environment
	case needRes:
		return nil, &cliError{What: "Which resource?", Why: "No resource was named and none is linked here.",
			Fix: "Name it (a database, volume or service), or attach one:", Cmd: cmd.CommandPath() + " <resource>\nkild attach --service <name>", Code: "no_service"}
	}
	return s, nil
}

// findEnv matches an environment by id or name, preferring the linked project's.
func findEnv(ctx context.Context, c *apiClient, l *link, want string) (apiEnv, error) {
	_, es, err := listProjects(ctx, c)
	if err != nil {
		return apiEnv{}, err
	}
	byID, byName := func(e apiEnv) string { return e.ID }, func(e apiEnv) string { return e.Name }
	if l != nil {
		var mine []apiEnv
		for _, e := range es {
			if e.ProjectID == l.ProjectID {
				mine = append(mine, e)
			}
		}
		if e, err := match("environment", want, mine, byID, byName); err == nil {
			return e, nil
		}
	}
	return match("environment", want, es, byID, byName)
}

// ---- output ----

// btable prints rows in aligned columns under a dim header; column gcol (or none
// when gcol < 0) is preceded by gl[i], the first column is bold.
func btable(t *tw, head []string, rows [][]string, gl []glyph, gcol int) {
	w := make([]int, len(head))
	for _, r := range append([][]string{head}, rows...) {
		for i, c := range r {
			w[i] = max(w[i], ansi.StringWidth(c))
		}
	}
	line := func(r []string, g glyph, hdr bool) string {
		var b strings.Builder
		b.WriteString("  ")
		for i, c := range r {
			cell := c
			if i < len(r)-1 {
				cell += strings.Repeat(" ", w[i]-ansi.StringWidth(c))
			}
			switch {
			case hdr:
				cell = t.paint(rDim, cell)
			case i == 0:
				cell = t.paint(rBold, cell)
			case i == len(r)-1:
				cell = t.paint(rDim, cell)
			}
			if i == gcol {
				if hdr {
					cell = "  " + cell
				} else {
					cell = t.glyph(g) + " " + cell
				}
			}
			b.WriteString(cell + "  ")
		}
		return ansi.Truncate(strings.TrimRight(b.String(), " "), max(t.width, 60), "…")
	}
	t.printf("%s\n", line(head, gNone, true))
	for i, r := range rows {
		g := gNone
		if i < len(gl) {
			g = gl[i]
		}
		t.printf("%s\n", line(r, g, false))
	}
}

func backupRow(b *apiBackup) ([]string, glyph) {
	var extra []string
	if b.Trigger != "" && b.Trigger != "schedule" {
		extra = append(extra, strings.ReplaceAll(b.Trigger, "_", "-"))
	}
	if b.Pinned {
		extra = append(extra, "pinned")
	}
	extra = append(extra, b.Tiers...)
	if rt := b.RestoreTest; rt != nil {
		extra = append(extra, "test "+rt.State)
	}
	if b.Note != "" {
		extra = append(extra, strconv.Quote(truncate(b.Note, 30)))
	}
	size := hbytes(b.StoredBytes)
	if b.State != "succeeded" {
		size = ""
	}
	return []string{b.ID, b.name(), b.State, size, ago(b.CreatedAt), dur(b.DurationMs), strings.Join(extra, ", ")}, bglyph(b.State)
}

func printBackups(t *tw, bs []apiBackup) {
	rows := make([][]string, len(bs))
	gl := make([]glyph, len(bs))
	for i := range bs {
		rows[i], gl[i] = backupRow(&bs[i])
	}
	btable(t, []string{"ID", "RESOURCE", "STATE", "SIZE", "CREATED", "TOOK", ""}, rows, gl, 2)
}

func printBackup(t *tw, b *apiBackup) {
	t.step("backup", bglyph(b.State), t.paint(rBold, b.name())+t.paint(rDim, t.dot()+b.State+t.dot()+b.ID))
	method := firstNonEmpty(b.Method, "?")
	if b.Engine != "" {
		method += " (" + b.Engine + ")"
	}
	t.step("method", gNone, method+t.paint(rDim, t.dot()+b.Trigger+" backup"))
	if b.State == "succeeded" {
		t.step("size", gNone, hbytes(b.SizeBytes)+t.paint(rDim, " → "+hbytes(b.StoredBytes)+" stored, encrypted"))
	}
	when := b.CreatedAt.Local().Format("2006-01-02 15:04") + t.paint(rDim, " ("+ago(b.CreatedAt)+")")
	if d := dur(b.DurationMs); d != "" {
		when += t.paint(rDim, t.dot()+"took "+d)
	}
	t.step("time", gNone, when)
	var keep []string
	if b.Pinned {
		keep = append(keep, "pinned (never pruned)")
	}
	if len(b.Tiers) > 0 {
		keep = append(keep, "kept as "+strings.Join(b.Tiers, ", "))
	}
	if len(keep) > 0 {
		t.step("keep", gNone, strings.Join(keep, t.dot()))
	}
	if b.DestinationID != "" {
		t.step("dest", gNone, b.DestinationID+t.paint(rDim, t.dot()+"key "+firstNonEmpty(b.KeyID, "?")))
	}
	if b.Sha256 != "" {
		t.printf("%s   %s\n", t.label("sha256"), t.paint(rDim, b.Sha256)) // unwrapped: copyable
	}
	if rt := b.RestoreTest; rt != nil {
		text := "restore test " + rt.State
		if rt.At != nil {
			text += t.paint(rDim, t.dot()+ago(*rt.At))
		}
		if d := dur(rt.DurationMs); d != "" {
			text += t.paint(rDim, t.dot()+d)
		}
		t.step("test", bglyph(rt.State), text)
		if rt.Message != "" {
			t.note("", rt.Message)
		}
	}
	if b.Note != "" {
		t.step("note", gNone, sanitize(b.Note))
	}
	if b.Error != nil {
		t.problem("error", b.Error.cli("The backup failed", "Read its output:", "kild backup logs "+b.ID))
	}
}

// ---- waiting ----

// waitBackup polls a backup until done says so, one line per state change.
// stopped: Ctrl+C ended the wait (the work continues on the server).
func waitBackup(ctx context.Context, c *apiClient, b apiBackup, raw json.RawMessage, poll time.Duration, label string,
	done func(*apiBackup) bool, state func(*apiBackup) string) (apiBackup, json.RawMessage, bool, error) {
	start, last := time.Now(), ""
	var sp *spinner
	show := func() {
		s := state(&b)
		if s == last || flagJSON {
			return
		}
		if sp != nil {
			sp.end(gDone, upperFirst(last))
		}
		last, sp = s, nil
		if !done(&b) {
			sp = stderr.spin(label, upperFirst(s)+" "+b.name()+"…")
		}
	}
	show()
	for !done(&b) {
		select {
		case <-ctx.Done():
			if sp != nil {
				sp.end(gInfo, "Stopped waiting; it continues on the server: kild backup show "+b.ID)
			}
			return b, raw, true, nil
		case <-time.After(poll):
		}
		var nb apiBackup
		nraw, err := bdo(ctx, c, http.MethodGet, backupPath(b.ID), nil, nil, &nb)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			if sp != nil {
				sp.end(gNone, "")
			}
			return b, raw, false, err
		}
		b, raw = nb, nraw
		if sp != nil {
			sp.set(fmt.Sprintf("%s %s…%s%s", upperFirst(state(&b)), b.name(), stderr.dot(), time.Since(start).Round(time.Second)))
		}
		show()
	}
	if sp != nil {
		sp.end(gNone, "")
	}
	return b, raw, false, nil
}

// ---- dangerous actions ----

// dangerConfirm asks before something irreversible. false, nil: the user said no.
func dangerConfirm(label, title, retry string) (bool, error) {
	ok, err := confirm(label, title, false)
	if err != nil || ok {
		return ok, err
	}
	if !interactive() {
		return false, &cliError{What: "Not done: this needs confirmation", Why: "It can't be undone, and prompts are off (no TTY, or --json).",
			Fix: "Confirm with --yes:", Cmd: retry + " --yes", Code: "confirmation_required"}
	}
	stderr.step(label, gCancel, "Cancelled: nothing changed")
	return false, nil
}

// ---- completion ----

func completeBackups(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	c := completionClient(cmd)
	if c == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	q := url.Values{"limit": {"50"}}
	if l, _ := findLink("."); l != nil && sameServer(l.Server, c.base.String()) {
		q.Set("environmentId", l.EnvironmentID)
	}
	raw, _, err := listPages(cmd.Context(), c, "/v1/backups", q, false)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	bs, _ := decodeItems[apiBackup](raw)
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.ID+"\t"+b.name()+" · "+b.State+" · "+ago(b.CreatedAt))
	}
	return out, cobra.ShellCompDirectiveNoFileComp | cobra.ShellCompDirectiveKeepOrder
}

// ---- commands ----

func init() { root.AddCommand(backupCmd()) }

// backupCmd builds the whole `kild backup` tree (fresh flags each call, for tests).
func backupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "backup",
		Aliases: []string{"backups"},
		Short:   "Back up, verify and restore databases and volumes",
		Long: `Backups are encrypted copies of a resource's data (a database dump, a volume
archive or snapshot) stored at a destination (a local directory, S3, or a Kild bucket),
taken on a schedule set by the resource's policy or on demand.

A restore never touches live data: it fills a staged copy next to the resource, checks
it, and only a swap (a changeset you review and deploy) puts it live.`,
		Example: `  kild backup list
  kild backup now --wait
  kild backup restore bak_01j… --to-env staging
  kild backup policy set --schedule "0 3 * * *" --keep-last 7 --daily 14`,
	}

	var env, res, state string
	var limit int
	var all bool
	list := &cobra.Command{
		Use:     "list [resource]",
		Aliases: []string{"ls"},
		Short:   "List backups, newest first",
		Long:    "Lists the backups of the linked environment (or --env), or of one resource.",
		Example: `  kild backup list
  kild backup list db --state failed
  kild backup list --env staging --all --json | jq '.items[].id'`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := backupScope(cmd, env, firstNonEmpty(firstArg(args), res), false, false)
			if err != nil {
				return err
			}
			q := url.Values{"environmentId": {s.env.ID}, "limit": {strconv.Itoa(limit)}}
			if s.resID != "" {
				q.Set("resourceId", s.resID)
			}
			if state != "" {
				q.Set("state", state)
			}
			raw, next, err := listPages(cmd.Context(), s.c, "/v1/backups", q, all)
			if err != nil {
				return err
			}
			if flagJSON {
				return printList(raw, next)
			}
			bs, err := decodeItems[apiBackup](raw)
			if err != nil {
				return err
			}
			where := firstNonEmpty(s.resName, s.env.Name)
			if len(bs) == 0 {
				stdout.step("backup", gInfo, "No backups"+map[bool]string{true: " (" + state + ")"}[state != ""]+" for "+where+" yet.")
				stdout.note("", "Take one now: kild backup now"+map[bool]string{true: " " + s.resName}[s.resName != ""])
				return nil
			}
			printBackups(stdout, bs)
			if next != "" {
				stdout.note("", fmt.Sprintf("Showing the newest %d: --all lists every one, --limit changes the page size.", len(bs)))
			}
			return nil
		},
	}
	lf := list.Flags()
	lf.StringVar(&env, "env", "", "environment name or id (default: the linked one); env KILD_ENV")
	lf.StringVar(&res, "resource", "", "only this resource's backups (name or id)")
	lf.StringVar(&state, "state", "", "only backups in this state: queued, running, succeeded, failed")
	lf.IntVar(&limit, "limit", 50, "backups per page; env KILD_LIMIT")
	lf.BoolVar(&all, "all", false, "list every backup (follow every page)")
	_ = list.RegisterFlagCompletionFunc("env", completeEnvs)
	_ = list.RegisterFlagCompletionFunc("resource", completeServices)
	_ = list.RegisterFlagCompletionFunc("state", cobra.FixedCompletions([]string{"queued", "running", "succeeded", "failed"}, cobra.ShellCompDirectiveNoFileComp))

	var nowEnv, nowRes, note string
	var wait bool
	var poll time.Duration
	now := &cobra.Command{
		Use:   "now [resource]",
		Short: "Take a backup now (of the linked service, or the one named)",
		Long: `Queues a backup of the resource. If one is already queued or running for it,
that one is returned instead of starting a second. With --wait, kild follows it
until it ends and explains a failure.`,
		Example: `  kild backup now
  kild backup now db --note "before the v2 migration" --wait`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := backupScope(cmd, nowEnv, firstNonEmpty(firstArg(args), nowRes), true, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var b apiBackup
			raw, err := bdo(ctx, s.c, http.MethodPost, "/v1/backups", nil, map[string]string{"environmentId": s.env.ID, "resourceId": s.resID, "note": note}, &b)
			if err != nil {
				return err
			}
			if !wait {
				if flagJSON {
					return printRaw(raw)
				}
				verb := "Queued a backup of "
				if b.State == "running" {
					verb = "A backup is already running for "
				}
				stderr.step("backup", gOK, verb+b.name()+stderr.paint(rDim, stderr.dot()+b.ID))
				stderr.note("", "Follow it: kild backup logs -f "+b.ID)
				return nil
			}
			b, raw, stopped, err := waitBackup(ctx, s.c, b, raw, poll, "backup", func(b *apiBackup) bool { return backupDone(b.State) }, func(b *apiBackup) string { return b.State })
			if err != nil || stopped {
				return err
			}
			if flagJSON {
				if err := printRaw(raw); err != nil {
					return err
				}
			}
			if b.State == "failed" {
				return b.Error.cli("The backup of "+b.name()+" failed", "Read its output:", "kild backup logs "+b.ID)
			}
			if !flagJSON {
				stderr.step("backup", gOK, "Backed up "+b.name()+stderr.paint(rDim, stderr.dot()+hbytes(b.StoredBytes)+" stored"+stderr.dot()+dur(b.DurationMs)+stderr.dot()+b.ID))
			}
			return nil
		},
	}
	nf := now.Flags()
	nf.StringVar(&nowEnv, "env", "", "environment name or id (default: the linked one); env KILD_ENV")
	nf.StringVar(&nowRes, "resource", "", "resource name or id (default: the linked service)")
	nf.StringVar(&note, "note", "", "a note to remember it by, e.g. \"before the v2 migration\"")
	nf.BoolVar(&wait, "wait", false, "follow the backup until it ends")
	nf.DurationVar(&poll, "poll", 2*time.Second, "how often --wait checks progress; env KILD_POLL")
	_ = now.RegisterFlagCompletionFunc("env", completeEnvs)
	_ = now.RegisterFlagCompletionFunc("resource", completeServices)

	show := &cobra.Command{
		Use:               "show <id>",
		Short:             "Show one backup: size, timing, retention, restore test and errors",
		Example:           "  kild backup show bak_01j…",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBackups,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var b apiBackup
			raw, err := bdo(cmd.Context(), c, http.MethodGet, backupPath(args[0]), nil, nil, &b)
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			printBackup(stdout, &b)
			return nil
		},
	}

	var follow bool
	logs := &cobra.Command{
		Use:               "logs <id>",
		Short:             "Print a backup's output, or follow it live",
		Example:           "  kild backup logs bak_01j…\n  kild backup logs -f bak_01j…",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBackups,
		RunE:              func(cmd *cobra.Command, args []string) error { return printLogs(cmd, backupPath(args[0]), follow) },
	}
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "keep streaming until the backup ends")

	var outFile string
	var force bool
	download := &cobra.Command{
		Use:   "download <id>",
		Short: "Download a backup's encrypted file",
		Long: `Saves the backup object as stored (encrypted). The file name comes from the server
unless -o is given; -o - writes to stdout. An existing file is kept unless --force.`,
		Example:           "  kild backup download bak_01j…\n  kild backup download bak_01j… -o db.kbk\n  kild backup download bak_01j… -o - | aws s3 cp - s3://offsite/db.kbk",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBackups,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBackupDownload(cmd, args[0], outFile, force)
		},
	}
	download.Flags().StringVarP(&outFile, "output", "o", "", "file to write (- for stdout; default: the server's file name)")
	download.Flags().BoolVar(&force, "force", false, "overwrite the file if it exists")

	del := &cobra.Command{
		Use:     "delete <id>",
		Aliases: []string{"rm"},
		Short:   "Delete a backup (asks first)",
		Long: `Deletes the backup and its stored object. This can't be undone, so kild asks
first (--yes skips the question). Pinned backups must be unpinned first.`,
		Example:           "  kild backup delete bak_01j…",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBackups,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var b apiBackup
			if _, err := bdo(ctx, c, http.MethodGet, backupPath(args[0]), nil, nil, &b); err != nil {
				return err
			}
			body := map[string]string{}
			if b.State != "failed" { // a failed backup holds no data: no confirmation
				if b.Pinned {
					return &cliError{What: "This backup is pinned", Why: "Pinned backups are protected from deletion and pruning.", Fix: "Unpin it first:", Cmd: "kild backup unpin " + b.ID, Code: "pinned"}
				}
				title := fmt.Sprintf("Delete the backup of %s from %s (%s)? This can't be undone.", b.name(), ago(b.CreatedAt), firstNonEmpty(hbytes(b.StoredBytes), "empty"))
				if ok, err := dangerConfirm("delete", title, "kild backup delete "+b.ID); err != nil || !ok {
					return err
				}
				body["confirm"] = shortBackupID(b.ID)
			}
			if _, err := bdo(ctx, c, http.MethodDelete, backupPath(b.ID), nil, body, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": b.ID})
			}
			stderr.step("delete", gOK, "Deleted the backup of "+b.name()+stderr.paint(rDim, stderr.dot()+b.ID))
			return nil
		},
	}

	var off bool
	pinRun := func(pinned bool) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			p := pinned && !off
			var b apiBackup
			raw, err := bdo(cmd.Context(), c, http.MethodPost, backupPath(args[0])+"/pin", nil, map[string]bool{"pinned": p}, &b)
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			if p {
				stderr.step("pin", gOK, "Pinned the backup of "+b.name()+stderr.paint(rDim, stderr.dot()+"retention never prunes it"+stderr.dot()+b.ID))
			} else {
				stderr.step("pin", gOK, "Unpinned the backup of "+b.name()+stderr.paint(rDim, stderr.dot()+"retention may prune it now"+stderr.dot()+b.ID))
			}
			return nil
		}
	}
	pin := &cobra.Command{
		Use:               "pin <id>",
		Short:             "Keep a backup forever (retention never prunes it)",
		Example:           "  kild backup pin bak_01j…\n  kild backup pin bak_01j… --off",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBackups,
		RunE:              pinRun(true),
	}
	pin.Flags().BoolVar(&off, "off", false, "unpin instead")
	unpin := &cobra.Command{
		Use:               "unpin <id>",
		Short:             "Let retention prune a pinned backup again",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBackups,
		RunE:              pinRun(false),
	}

	var vwait bool
	var vpoll time.Duration
	verify := &cobra.Command{
		Use:   "verify <id>",
		Short: "Run a restore test: restore the backup into a scratch copy and check it",
		Long: `Queues a restore test: Kild restores the backup into a throwaway copy, checks
it opens and holds data, then removes the copy. Live data is never touched.`,
		Example:           "  kild backup verify bak_01j… --wait",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBackups,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var b apiBackup
			raw, err := bdo(ctx, c, http.MethodPost, backupPath(args[0])+"/verify", nil, nil, &b)
			if err != nil {
				return err
			}
			if !vwait {
				if flagJSON {
					return printRaw(raw)
				}
				stderr.step("verify", gOK, "Restore test queued for "+b.name()+stderr.paint(rDim, stderr.dot()+b.ID))
				stderr.note("", "See the result: kild backup show "+b.ID)
				return nil
			}
			testDone := func(b *apiBackup) bool {
				return b.RestoreTest != nil && (b.RestoreTest.State == "passed" || b.RestoreTest.State == "failed")
			}
			testState := func(b *apiBackup) string {
				if b.RestoreTest == nil {
					return "queued"
				}
				return b.RestoreTest.State
			}
			b, raw, stopped, err := waitBackup(ctx, c, b, raw, vpoll, "verify", testDone, func(b *apiBackup) string { return "testing (" + testState(b) + ")" })
			if err != nil || stopped {
				return err
			}
			if flagJSON {
				if err := printRaw(raw); err != nil {
					return err
				}
			}
			rt := b.RestoreTest
			if rt.State == "failed" {
				return &cliError{What: "The restore test of " + b.name() + " failed", Why: firstNonEmpty(rt.Message, "No reason was given."),
					Fix: "Read the backup's output, and take a fresh backup once the cause is fixed:", Cmd: "kild backup logs " + b.ID + "\nkild backup now " + b.name() + " --wait", Code: "restore_test_failed"}
			}
			if !flagJSON {
				stderr.step("verify", gOK, "Restore test passed"+stderr.paint(rDim, stderr.dot()+b.name()+stderr.dot()+dur(rt.DurationMs)+stderr.dot()+b.ID))
			}
			return nil
		},
	}
	verify.Flags().BoolVar(&vwait, "wait", false, "wait for the result")
	verify.Flags().DurationVar(&vpoll, "poll", 2*time.Second, "how often --wait checks progress; env KILD_POLL")

	for _, c := range []*cobra.Command{list, now, show, logs, download, del, pin, unpin, verify} {
		cmd.AddCommand(cli(clientFlags(c)))
	}
	cmd.AddCommand(restoreCmd(), restoresCmd(), destinationsCmd(), policyCmd(), pitrCmd())
	return cmd
}

// ---- download ----

type dlCounter struct {
	n  int64
	on func(int64)
}

func (w *dlCounter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	w.on(w.n)
	return len(p), nil
}

func runBackupDownload(cmd *cobra.Command, id, out string, force bool) error {
	if out == "-" && isTTY(os.Stdout) {
		return &cliError{What: "Refusing to write the backup to the terminal", Why: "It is binary (encrypted) data.", Fix: "Redirect it, or save it to a file:", Cmd: "kild backup download " + id + " -o - > backup.kbk\nkild backup download " + id, Code: "usage"}
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	res, err := c.stream(ctx, backupPath(id)+"/download", nil, "application/octet-stream")
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if out == "-" {
		_, err := io.Copy(os.Stdout, res.Body)
		return err
	}
	if out == "" {
		out = id + ".kbk"
		if _, p, err := mime.ParseMediaType(res.Header.Get("Content-Disposition")); err == nil {
			if n := filepath.Base(filepath.Clean("/" + strings.ReplaceAll(p["filename"], "\\", "/"))); n != "" && n != "." && n != "/" && n != string(filepath.Separator) && !strings.Contains(n, ":") {
				out = n // only a bare name: the server never picks the directory
			}
		}
	}
	if _, err := os.Stat(out); err == nil && !force {
		return &cliError{What: out + " already exists", Why: "kild never overwrites a file without being asked.", Fix: "Overwrite it, or pick another name:", Cmd: "kild backup download " + id + " --force\nkild backup download " + id + " -o other.kbk", Code: "file_exists"}
	}
	tmp := out + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return &cliError{What: "Can't create " + tmp, Why: err.Error(), Fix: "Check that the directory is writable, or pick another path with -o.", Code: "file_unwritable"}
	}
	total := res.ContentLength
	sp := stderr.spin("fetch", "Downloading "+id+"…")
	cw := &dlCounter{on: func(n int64) {
		if total > 0 {
			sp.set(fmt.Sprintf("Downloading %d%%%s%s of %s", n*100/total, stderr.dot(), humanize.Bytes(uint64(n)), humanize.Bytes(uint64(total))))
		} else {
			sp.set("Downloading " + humanize.Bytes(uint64(n)))
		}
	}}
	_, err = io.Copy(io.MultiWriter(f, cw), res.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && total > 0 && cw.n != total {
		err = fmt.Errorf("got %s of %s", humanize.Bytes(uint64(cw.n)), humanize.Bytes(uint64(total)))
	}
	if err != nil {
		sp.end(gNone, "")
		_ = os.Remove(tmp)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &cliError{What: "The download didn't finish", Why: err.Error() + ". Nothing was saved.", Fix: "Run the same command again.", Code: "download_failed", err: err}
	}
	if err := os.Rename(tmp, out); err != nil {
		sp.end(gNone, "")
		_ = os.Remove(tmp)
		return &cliError{What: "Can't save " + out, Why: err.Error(), Fix: "Close programs using the file, or pick another path with -o.", Code: "file_unwritable"}
	}
	abs, _ := filepath.Abs(out)
	if flagJSON {
		sp.end(gNone, "")
		return printJSON(map[string]any{"path": abs, "bytes": cw.n})
	}
	sp.end(gOK, "Saved "+shortPath(abs)+stderr.paint(rDim, stderr.dot()+humanize.Bytes(uint64(cw.n))+stderr.dot()+"encrypted"))
	return nil
}
