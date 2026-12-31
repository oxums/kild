package main

// kild environment travel: an environment as it was at an earlier moment, with
// its settings and data, as a copy beside it or in place (core/timetravel, D379).
// The plan is printed before anything asks, and its token starts the run: what
// was read is what is done, or nothing. Designs used: terraform's saved plan, Neon's
// and Heroku's restores (look at a copy first, then switch) and restic's forget for
// how long points stay. Runs after cli_envs.go's init, like cli_envs_life.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiTravelObstacle struct {
	Name string `json:"name"`
	Code string `json:"code"`
	Why  string `json:"why"`
	Fix  string `json:"fix"`
}

type apiTravelVerdict struct {
	OK       bool                `json:"ok"`
	Problems []apiTravelObstacle `json:"problems"`
}

type apiTravelRow struct {
	Name         string     `json:"name"`
	Does         string     `json:"does"`
	InCopy       string     `json:"inCopy"`
	Source       string     `json:"source"`
	At           *time.Time `json:"at"`
	Runs         string     `json:"runs"`
	Commit       string     `json:"commitSha"`
	Starts       string     `json:"starts"`
	InCopyStarts string     `json:"inCopyStarts"`
	Why          string     `json:"why"`
	Fix          string     `json:"fix"`
	Before       *time.Time `json:"before"`
	After        *time.Time `json:"after"`
	Notes        []string   `json:"notes"`
}

type apiTravelPlan struct {
	At         time.Time        `json:"at"`
	What       string           `json:"what"`
	Token      string           `json:"token"`
	Same       *time.Time       `json:"same"`
	Revision   int64            `json:"revision"`
	Head       int64            `json:"head"`
	Rows       []apiTravelRow   `json:"rows"`
	Back       apiTravelVerdict `json:"back"`
	Copy       apiTravelVerdict `json:"copy"`
	CopyNotes  []string         `json:"copyNotes"`
	Rotated    []string         `json:"rotated"`
	UndoKeepMs int64            `json:"undoKeepMs"`
}

type apiTravelRun struct {
	ID       string    `json:"id"`
	Mode     string    `json:"mode"`
	At       time.Time `json:"at"`
	State    string    `json:"state"`
	Step     string    `json:"step"`
	Auto     bool      `json:"auto"`
	IntoName string    `json:"intoName"`
	Items    []struct {
		ID      string     `json:"resourceId"`
		Name    string     `json:"name"`
		Source  string     `json:"source"`
		At      *time.Time `json:"at"`
		State   string     `json:"state"`
		Message string     `json:"message"`
	} `json:"items"`
	Services   []apiTravelService `json:"services"`
	NotStarted *apiTravelService  `json:"notStarted"`
	Notes      []string           `json:"notes"`
	Error      *apiErr            `json:"error"`
	ReadyUntil *time.Time         `json:"readyUntil"`
	DownFrom   *time.Time         `json:"downFrom"`
	DownTo     *time.Time         `json:"downTo"`
	DoneAt     *time.Time         `json:"doneAt"`
	UndoUntil  *time.Time         `json:"undoUntil"`
	KeptUntil  *time.Time         `json:"keptUntil"`
}

type apiTravelService struct {
	ID         string `json:"resourceId"`
	Name       string `json:"name"`
	State      string `json:"state"`
	Deployment string `json:"deploymentId"`
	Message    string `json:"message"`
}

// logs are the commands that show why something did not start.
func (r *apiTravelRun) logs() (rows [][2]string) {
	list := r.Services
	if r.NotStarted != nil {
		list = append(list[:len(list):len(list)], *r.NotStarted)
	}
	for _, s := range list {
		if s.State == "failed" && s.Deployment != "" {
			rows = append(rows, [2]string{"kild logs " + quoteArg(r.IntoName+"/"+s.Name) + " --deployment " + s.Deployment, "why " + sanitize(s.Name) + " did not start"})
		}
	}
	return rows
}

func (r *apiTravelRun) open() bool {
	return slices.Contains([]string{"preparing", "ready", "switching", "undoing"}, r.State)
}

type apiTravelSince struct {
	Revisions  int      `json:"revisions"`
	Resources  []string `json:"resources"`
	Added      []string `json:"added"`
	Stays      []string `json:"stays"`
	Drops      []string `json:"drops"`
	UndoKeepMs int64    `json:"undoKeepMs"`
	Problem    *apiErr  `json:"problem"`
}

type apiTravelView struct {
	Run   apiTravelRun    `json:"run"`
	Since *apiTravelSince `json:"since"`
}

type apiTravelPoint struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
	Name   string    `json:"name"`
	Kept   bool      `json:"kept"`
	State  string    `json:"state"`
	Parts  []struct {
		Name  string `json:"name"`
		Bytes int64  `json:"bytes"`
	} `json:"parts"`
	Missed []struct {
		Name string `json:"name"`
		Why  string `json:"why"`
	} `json:"missed"`
	SpreadMs int64 `json:"spreadMs"`
	Wide     bool  `json:"wide"`
}

type apiTravelAbility struct {
	ID     string `json:"resourceId"`
	Name   string `json:"name"`
	Way    string `json:"way"`
	Points bool   `json:"points"`
	Stays  bool   `json:"stays"`
	Why    string `json:"why"`
	Fix    string `json:"fix"`
}

type apiTravelState struct {
	Enabled   bool               `json:"enabled"`
	Abilities []apiTravelAbility `json:"abilities"`
	Points    []apiTravelPoint   `json:"points"`
	UsedBytes int64              `json:"usedBytes"`
	Runs      []apiTravelRun     `json:"runs"`
	Schedule  struct {
		Schedule     string   `json:"schedule"`
		Resources    []string `json:"resources"`
		KeepLast     int      `json:"keepLast"`
		KeepHourly   int      `json:"keepHourly"`
		KeepDaily    int      `json:"keepDaily"`
		KeepWeekly   int      `json:"keepWeekly"`
		BeforeDeploy bool     `json:"beforeDeploy"`
		UndoKeepMs   int64    `json:"undoKeepMs"`
	} `json:"schedule"`
	NextAt *time.Time `json:"nextAt"`
	Paused *apiErr    `json:"paused"`
	Failed *apiErr    `json:"failed"`
}

const travelCmd = "kild environment travel"

func travelPath(envID, rest string) string {
	return "/v1/environments/" + url.PathEscape(envID) + "/time-travel" + rest
}

func travelRunPath(id, rest string) string { return "/v1/time-travel/" + url.PathEscape(id) + rest }

func getTravel(ctx context.Context, c *apiClient, envID string) (st apiTravelState, raw json.RawMessage, err error) {
	raw, err = bdo(ctx, c, http.MethodGet, travelPath(envID, ""), nil, nil, &st)
	return st, raw, err
}

// ---- words ----

// travelData says of when the data of a resource is, seen from the moment asked for.
func travelData(source string, of *time.Time, at time.Time) string {
	if of == nil {
		return ""
	}
	early := at.Sub(*of).Round(time.Second)
	text := "exactly " + localMoment(*of)
	if early > 0 {
		text = localMoment(*of) + ", " + windowText(early.Milliseconds()) + " earlier"
	}
	if source == "backup" {
		text = "its backup of " + strings.TrimPrefix(text, "exactly ")
	}
	return text
}

// travelRow says what one resource does, in place or in a copy.
func travelRow(r apiTravelRow, at time.Time, copied bool) (g glyph, text string) {
	does, starts := r.Does, r.Starts
	if copied {
		does, starts = r.InCopy, r.InCopyStarts
	}
	data := travelData(r.Source, r.At, at)
	switch does {
	case "returns":
		g, text = gOK, data
	case "comes_back":
		g, text = gOK, strings.TrimPrefix(data+", ", ", ")+"it was deleted since"
	case "removed":
		g, text = gWarn, "goes away, it did not exist then"
	case "stays":
		g, text = gInfo, "stays as it is"
	case "empty":
		g, text = gWarn, "comes back without data"
	case "settings":
		g, text = gInfo, "its settings"
	case "left_out":
		if g, text = gWarn, "stays out"; r.Why == "" {
			text += ", it is not in the settings of today"
		}
	case "blocked":
		g, text = gFail, "its data can't come back"
	case "absent":
		return gInfo, "is not in the copy"
	default:
		g, text = gInfo, does
	}
	version := ""
	switch r.Runs {
	case "then":
		version = "runs the version of then"
	case "build":
		version = "its version of then is built again"
	case "missing":
		version = "its version of then is gone"
	}
	if version != "" {
		if len(r.Commit) >= 7 {
			version += " (" + r.Commit[:7] + ")"
		}
		text += ", " + version
	}
	switch starts {
	case "paused":
		text += ", paused"
	case "stopped":
		text += ", not started"
	}
	return g, text
}

func printTravelPlan(t *tw, name string, p *apiTravelPlan, copied bool) {
	title := name + " as of "
	if copied {
		title = "A copy of " + name + " as of "
	}
	t.brand(title + localMoment(p.At))
	t.step("moment", gInfo, localMoment(p.At)+t.paint(rDim, t.dot()+"your time zone"+t.dot()+p.At.UTC().Format(momentFormat)+" UTC"))
	switch {
	case p.What == "data":
		t.step("settings", gInfo, "Those of today")
	case p.Revision == p.Head:
		t.step("settings", gInfo, "The same as today")
	default:
		t.step("settings", gInfo, fmt.Sprintf("Revision %d; today is %d", p.Revision, p.Head))
	}
	for _, r := range p.Rows {
		g, text := travelRow(r, p.At, copied)
		t.step("", g, t.paint(rBold, sanitize(r.Name))+t.dot()+text)
		if r.Why != "" {
			t.note("why", sanitize(r.Why))
		}
		if r.Fix != "" {
			t.note("fix", sanitize(r.Fix))
		}
		for _, n := range r.Notes {
			t.note("", sanitize(n))
		}
		if says := map[string]string{"blocked": "It can go to ", "left_out": "It was there until "}[r.Does]; says != "" {
			for _, at := range []*time.Time{r.Before, r.After} {
				if at != nil {
					t.note("", says+localMoment(*at)+": --to "+at.Format(time.RFC3339Nano))
				}
			}
		}
	}
	if copied {
		for _, n := range p.CopyNotes {
			t.step("copy", gWarn, sanitize(n))
		}
	} else if len(p.Rotated) > 0 {
		t.step("secrets", gWarn, sanitize(strings.Join(p.Rotated, ", "))+t.dot()+"rotated since, so the old value is in use again")
		t.note("fix", "Rotate it once more afterwards: kild rotation now <variable>")
	}
	if p.Same != nil {
		t.step("tip", gInfo, "All data is from one moment with --to "+p.Same.Format(time.RFC3339Nano))
	}
}

// travelBlocked prints what is in the way, and returns the error that ends the command.
func travelBlocked(t *tw, name, what string, v apiTravelVerdict, fix, cmd string) error {
	if !flagJSON {
		for _, o := range v.Problems {
			who := ""
			if o.Name != "" {
				who = t.paint(rBold, sanitize(o.Name)) + t.dot()
			}
			t.step("", gFail, who+sanitize(o.Why))
			if o.Fix != "" {
				t.note("fix", sanitize(o.Fix))
			}
		}
	}
	e := &cliError{What: name + " " + what, Why: "In the way: " + plural(len(v.Problems), "thing") + ", listed above. Nothing was changed.", Fix: fix, Cmd: cmd, Code: "blocked"}
	if len(v.Problems) > 0 {
		o := v.Problems[0]
		if e.Code = firstNonEmpty(o.Code, e.Code); flagJSON {
			e.Why, e.Fix, e.Cmd = strings.TrimPrefix(o.Name+": ", ": ")+o.Why, o.Fix, ""
		}
	}
	return e
}

// ---- a moment ----

type travelWhen struct{ env, to, point string }

func (w *travelWhen) flags(c *cobra.Command) {
	c.Flags().StringVar(&w.env, "env", "", "environment (name or id; default: the linked one)")
	c.Flags().StringVar(&w.to, "to", "", `the moment: "2026-12-21 14:02", 14:02, "5m ago" (your time zone), or with an offset`)
	c.Flags().StringVar(&w.point, "point", "", "a point in time, by name or id, instead of --to")
	_ = c.RegisterFlagCompletionFunc("point", completeTravelPoints)
	_ = c.RegisterFlagCompletionFunc("env", completeEnvs)
}

// flag is the moment as it was typed, for a command that is shown.
func (w *travelWhen) flag() string {
	s := " --to " + quoteArg(w.to)
	if w.point != "" {
		s = " --point " + quoteArg(w.point)
	}
	if w.env != "" {
		s += " --env " + quoteArg(w.env)
	}
	return s
}

func travelPointName(p apiTravelPoint) string { return firstNonEmpty(p.Name, p.ID) }

func donePoints(st *apiTravelState) []apiTravelPoint {
	return slices.DeleteFunc(slices.Clone(st.Points), func(p apiTravelPoint) bool { return p.State != "done" })
}

// ask reads the moment into the body of a request. Without one, a person picks a point.
func (w *travelWhen) ask(ctx context.Context, c *apiClient, env apiEnv, verb string, body map[string]any) error {
	switch {
	case w.to != "" && w.point != "":
		return &cliError{What: "Say either --to or --point", Why: "Both say which moment is meant.", Fix: "Leave one out:", Cmd: travelCmd + " " + verb + " --to " + quoteArg(w.to) + "\n" + travelCmd + " " + verb + " --point " + quoteArg(w.point), Code: "usage"}
	case w.to != "":
		at, _, err := parseMoment(w.to, time.Now(), time.Local)
		if err != nil {
			return err
		}
		body["at"] = at.Format(time.RFC3339Nano)
		return nil
	case w.point == "" && !interactive():
		return &cliError{What: "Which moment?", Why: "Neither --to nor --point says it, and there is no terminal to ask in.", Fix: "Name a moment, or a point in time:", Cmd: travelCmd + " " + verb + " --to \"1h ago\"\n" + travelCmd + " " + verb + " --point <point>\n" + travelCmd + " list", Code: "usage"}
	}
	st, _, err := getTravel(ctx, c, env.ID)
	if err != nil {
		return err
	}
	pts := donePoints(&st)
	if w.point == "" && len(pts) == 0 {
		return &cliError{What: "Which moment?", Why: env.Name + " has no points in time.", Fix: "Name a moment, or take a point now and before every deployment from now on:", Cmd: travelCmd + " " + verb + " --to \"1h ago\"\n" + travelCmd + " point\n" + travelCmd + " schedule hourly --before-deploy", Code: "usage"}
	}
	id := func(p apiTravelPoint) string { return p.ID }
	p, err := pickFrom("point", "point", w.point, pts, id, travelPointName, func(p apiTravelPoint) string { return strings.TrimSpace(localMoment(p.At) + " " + p.Name) },
		func(p apiTravelPoint) string { return ago(p.At) })
	if err != nil {
		return err
	}
	w.point, body["point"] = p.ID, p.ID
	return nil
}

func travelPlan(ctx context.Context, c *apiClient, env apiEnv, body map[string]any) (p apiTravelPlan, raw json.RawMessage, err error) {
	raw, err = bdo(ctx, c, http.MethodPost, travelPath(env.ID, "/plan"), nil, body, &p)
	return p, raw, err
}

// ---- runs ----

// travelRunOf finds a run: by its id, else the newest of the environment that fits.
func travelRunOf(cmd *cobra.Command, env string, args []string, fits func(r *apiTravelRun) bool, none *cliError) (*apiClient, apiTravelView, json.RawMessage, error) {
	var v apiTravelView
	id := firstArg(args)
	var c *apiClient
	var err error
	if id != "" {
		c, err = newClient(cmd, true)
	} else {
		var e apiEnv
		var st apiTravelState
		if c, e, _, err = linkedEnv(cmd, env); err == nil {
			st, _, err = getTravel(cmd.Context(), c, e.ID)
		}
		if err != nil {
			return nil, v, nil, err
		}
		i := slices.IndexFunc(st.Runs, func(r apiTravelRun) bool { return fits(&r) })
		if i < 0 {
			none.What = e.Name + " " + none.What
			return nil, v, nil, none
		}
		id = st.Runs[i].ID
	}
	if err != nil {
		return nil, v, nil, err
	}
	raw, err := bdo(cmd.Context(), c, http.MethodGet, travelRunPath(id, ""), nil, nil, &v)
	return c, v, raw, err
}

func printTravelRun(t *tw, v *apiTravelView) error {
	r := &v.Run
	what := r.IntoName + " back to " + localMoment(r.At)
	if r.Mode == "copy" {
		what = "A copy, " + r.IntoName + ", as of " + localMoment(r.At)
	}
	t.step("run", travelGlyph(r.State), t.paint(rBold, sanitize(what))+t.paint(rDim, t.dot()+r.ID))
	t.step("state", gNone, travelStateText(r))
	for _, i := range r.Items {
		t.step("", travelGlyph(i.State), sanitize(i.Name)+t.dot()+firstNonEmpty(sanitize(i.Message), i.State)+t.paint(rDim, t.dot()+travelData(i.Source, i.At, r.At)))
	}
	if r.State == "switching" || r.State == "undoing" {
		for _, s := range r.Services {
			t.step("", travelGlyph(s.State), sanitize(s.Name)+t.dot()+firstNonEmpty(sanitize(s.Message), s.State))
		}
	}
	for _, n := range r.Notes {
		t.step("note", gWarn, sanitize(n))
	}
	if r.Error != nil {
		t.problem("error", r.Error.cli("It did not work", "", ""))
	}
	rows := r.logs()
	switch {
	case r.State == "ready":
		rows = append(rows, [2]string{travelCmd + " switch " + r.ID, "switch now; the environment stops for a while"}, [2]string{travelCmd + " stop " + r.ID, "end it; nothing was changed"})
	case r.State == "preparing":
		rows = append(rows, [2]string{travelCmd + " stop " + r.ID, "end it; nothing was changed"})
	case r.State == "done" && r.UndoUntil != nil && time.Now().Before(*r.UndoUntil):
		if v.Since != nil && v.Since.Problem != nil {
			t.problem("undo", v.Since.Problem.cli("It can't be undone now", "", ""))
			break
		}
		rows = append(rows, [2]string{travelCmd + " undo " + r.ID, "until " + localMoment(*r.UndoUntil)})
	case r.KeptUntil != nil && time.Now().Before(*r.KeptUntil):
		t.step("kept", gInfo, "What was written in between stays in volumes beside the rest until "+localMoment(*r.KeptUntil))
	}
	if len(rows) > 0 {
		t.blank()
		t.panel("Next steps", t.cmdRows(rows))
	}
	return nil
}

func travelGlyph(state string) glyph {
	switch state {
	case "done", "undone", "ready", "running":
		return gOK
	case "failed":
		return gFail
	case "aborted", "gone":
		return gCancel
	case "paused":
		return gInfo
	case "waiting", "stopped":
		return gNone
	}
	return gActive
}

func travelStateText(r *apiTravelRun) string {
	switch r.State {
	case "preparing":
		return "The copies are being made and checked. Nothing that runs is touched."
	case "ready":
		text := "Every copy is ready. Nothing was changed yet."
		if r.ReadyUntil != nil {
			text += " It waits until " + localMoment(*r.ReadyUntil) + "."
		}
		return text
	case "switching":
		if r.Mode == "copy" {
			return "The copy starts."
		}
		return travelStep(r)
	case "undoing":
		return "It goes back to how it was. " + travelStep(r)
	case "done":
		text := "Done."
		if r.DoneAt != nil {
			text = "Done, " + ago(*r.DoneAt) + "."
		}
		if r.Error != nil {
			text += " An undo did not work, and changed nothing."
		}
		return text
	case "undone":
		return "Undone. It is as it was before."
	case "aborted":
		return "Stopped. Nothing was changed."
	case "failed":
		if r.Mode == "copy" {
			return "It did not work. There is no copy."
		}
		return "It did not work. The environment is as it was before."
	}
	return r.State
}

func travelStep(r *apiTravelRun) string {
	switch r.Step {
	case "stop":
		return "The environment stops."
	case "point":
		return "The last moment before it is kept."
	case "apply":
		return "It switches."
	case "start":
		return "The environment starts."
	}
	return "The environment stops and starts."
}

type travelFollow struct {
	poll     time.Duration
	detach   bool
	stopping bool // being stopped is what was asked for
	undoing  bool // the undo is
}

func (f *travelFollow) flags(c *cobra.Command) {
	c.Flags().BoolVar(&f.detach, "detach", false, "start it and don't follow it")
	c.Flags().DurationVar(&f.poll, "poll", time.Second, "how often to check progress; env KILD_POLL")
}

// follow prints what a run does, until it ends or waits for somebody.
func (f *travelFollow) follow(ctx context.Context, c *apiClient, v apiTravelView, raw json.RawMessage) error {
	id := v.Run.ID
	if f.detach {
		if flagJSON {
			return printRaw(raw)
		}
		stderr.step("", gOK, "Started"+stderr.paint(rDim, stderr.dot()+id))
		stderr.note("", "See how far it is: "+travelCmd+" show "+id)
		return nil
	}
	var sp *spinner
	said, began := map[string]bool{}, time.Now()
	say := func(key string, g glyph, text string) {
		if said[key] {
			return
		}
		said[key] = true
		if sp != nil {
			sp.end(gNone, "")
			sp = nil
		}
		if !flagJSON {
			stderr.step("", g, text)
		}
	}
	for {
		r := &v.Run
		for _, i := range r.Items {
			if i.State == "ready" {
				say("item "+i.ID, gOK, sanitize(i.Name)+" is ready"+stderr.paint(rDim, stderr.dot()+travelData(i.Source, i.At, r.At)))
			}
		}
		if r.Mode == "back" && r.State == "switching" {
			say("switching", gWarn, r.IntoName+" stops now")
		}
		if r.State == "undoing" && r.Error != nil {
			say("back", gWarn, sanitize(r.Error.What)+". "+r.IntoName+" goes back to how it was")
		}
		if r.Step == "start" {
			for _, s := range r.Services {
				if s.State == "running" {
					say(r.State+" "+s.ID, gOK, sanitize(s.Name)+" runs")
				}
			}
		}
		if !r.open() || r.State == "ready" && !r.Auto {
			if sp != nil {
				sp.end(gNone, "")
			}
			return f.end(r, raw)
		}
		if !flagJSON {
			now := strings.TrimSuffix(travelStateText(r), ".")
			if r.State == "ready" {
				now = "Every copy is ready"
			}
			if now += stderr.dot() + time.Since(began).Round(time.Second).String(); sp == nil {
				sp = stderr.spin("", now)
			} else {
				sp.set(now)
			}
		}
		var err error
		select {
		case <-ctx.Done():
		case <-time.After(f.poll):
			v = apiTravelView{}
			raw, err = bdo(ctx, c, http.MethodGet, travelRunPath(id, ""), nil, nil, &v)
		}
		if ctx.Err() != nil || err != nil {
			if sp != nil {
				sp.end(gNone, "")
			}
			stderr.step("", gInfo, "Stopped following. It goes on on the server. See how far it is: "+travelCmd+" show "+id)
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

// end says how a run ended. What was not asked for is an error.
func (f *travelFollow) end(r *apiTravelRun, raw json.RawMessage) error {
	if flagJSON {
		if err := printRaw(raw); err != nil {
			return err
		}
	} else {
		for _, n := range r.Notes {
			stderr.step("note", gWarn, sanitize(n))
		}
	}
	down := ""
	if r.DownFrom != nil && r.DownTo != nil {
		down = " It was down for " + firstNonEmpty(dur(r.DownTo.Sub(*r.DownFrom).Milliseconds()), "a moment") + "."
	}
	var text string
	rows := r.logs()
	switch {
	case r.State == "ready":
		text = "Every copy is ready. Nothing was changed yet."
		rows = append(rows, [2]string{travelCmd + " switch " + r.ID, r.IntoName + " stops for a while and goes back"}, [2]string{travelCmd + " stop " + r.ID, "end it; nothing was changed"})
	case r.State == "done" && r.Mode == "copy":
		text = r.IntoName + " is open, as of " + localMoment(r.At) + "."
		rows = append(rows, [2]string{"kild attach --env " + quoteArg(r.IntoName), "work with it here"})
	case r.State == "done" && f.undoing:
		e := r.Error.cli("It was not undone", "See what it did:", travelCmd+" show "+r.ID)
		e.Why = strings.TrimSpace(e.Why + " The environment is as it was before the undo.")
		return e
	case r.State == "done":
		text = r.IntoName + " is as it was at " + localMoment(r.At) + "." + down
		if r.UndoUntil != nil {
			rows = append(rows, [2]string{travelCmd + " undo " + r.ID, "until " + localMoment(*r.UndoUntil)})
		}
	case r.State == "undone":
		text = r.IntoName + " is as it was before." + down
	case r.State == "aborted" && f.stopping:
		text = "Stopped. Nothing was changed."
	case r.State == "aborted":
		return &cliError{What: "It was stopped", Why: "Somebody stopped it. Nothing was changed.", Fix: "Start it again when it is wanted.", Code: "stopped"}
	default:
		e := r.Error.cli("It did not work", "See what it did:", travelCmd+" show "+r.ID)
		if e.Cmd == "" && len(rows) > 0 {
			e.Cmd = rows[0][0]
		}
		e.Why = strings.TrimSpace(e.Why + " " + strings.TrimPrefix(travelStateText(r), "It did not work. ") + down)
		return e
	}
	if flagJSON {
		return nil
	}
	stderr.step("", gOK, text)
	if len(rows) > 0 {
		stderr.blank()
		stderr.panel("Next steps", stderr.cmdRows(rows))
	}
	return nil
}

// ---- the commands ----

func travelList(cmd *cobra.Command, env string) error {
	c, e, _, err := linkedEnv(cmd, env)
	if err != nil {
		return err
	}
	st, raw, err := getTravel(cmd.Context(), c, e.ID)
	if err != nil {
		return err
	}
	if flagJSON {
		return printRaw(raw)
	}
	t := stdout
	s := st.Schedule
	when := "no schedule, points only by hand"
	if s.Schedule != "" {
		when = "points " + s.Schedule
	}
	if s.BeforeDeploy {
		when += ", and before every deployment"
	}
	t.step("travel", gInfo, t.paint(rBold, e.Name)+t.paint(rDim, t.dot()+when))
	if !st.Enabled {
		t.step("", gWarn, "Time travel is off for this server. An administrator turns it on: kild config set timetravel.enabled true")
	}
	if st.NextAt != nil {
		t.step("next", gNone, localMoment(*st.NextAt))
	}
	keeps := fmt.Sprintf("the newest %d, %d hourly, %d daily, %d weekly", s.KeepLast, s.KeepHourly, s.KeepDaily, s.KeepWeekly)
	if s.KeepLast+s.KeepHourly+s.KeepDaily+s.KeepWeekly == 0 {
		keeps = "every point"
	}
	t.step("keeps", gNone, keeps+t.paint(rDim, t.dot()+sizeText(st.UsedBytes)+" used"))
	for _, p := range []*apiErr{st.Paused, st.Failed} {
		if p != nil {
			t.problem("points", p.cli("No points are taken", "", ""))
		}
	}
	only := slices.ContainsFunc(s.Resources, func(x string) bool { return !strings.HasPrefix(x, "-") })
	var can, out []string
	for _, a := range st.Abilities {
		left := a.Points && (slices.Contains(s.Resources, "-"+a.ID) || only && !slices.Contains(s.Resources, a.ID))
		if left {
			out = append(out, a.Name)
		}
		switch {
		case a.Stays:
			t.step("", gInfo, sanitize(a.Name)+t.dot()+"stays as it is when going back")
		case a.Way == "none":
			t.step("", gWarn, sanitize(a.Name)+t.dot()+sanitize(a.Why))
			if a.Fix != "" {
				t.note("fix", sanitize(a.Fix))
			}
		case left && a.Way == "points": // it is named below
		default:
			how := map[string]string{"moment": "to any second", "points": "to a point", "backup": "to a backup"}[a.Way]
			can = append(can, a.Name+" "+how)
		}
	}
	if len(can) > 0 {
		t.step("back", gOK, sanitize(strings.Join(can, ", ")))
	}
	if len(out) > 0 {
		t.step("", gInfo, "Left out of points: "+sanitize(strings.Join(out, ", ")))
	}
	if len(st.Points) > 0 {
		t.blank()
		var rows [][]string
		for _, p := range st.Points {
			names, size := []string{}, int64(0)
			for _, x := range p.Parts {
				if size += x.Bytes; !slices.Contains(names, x.Name) {
					names = append(names, x.Name)
				}
			}
			note := map[string]string{"schedule": "schedule", "manual": "by hand", "deploy": "before a deployment", "switch": "before it went back", "undo": "before that was undone"}[p.Reason]
			if p.Kept {
				note += ", kept"
			}
			if p.State != "done" {
				note = p.State
			}
			for i, m := range p.Missed {
				note += map[bool]string{true: ", without ", false: ", "}[i == 0] + m.Name
			}
			rows = append(rows, []string{p.ID, localMoment(p.At), sanitize(p.Name), sanitize(note), sanitize(strings.Join(names, ", ")), hbytes(size)})
		}
		table(t, []string{"Point", "Taken", "Name", "Why", "Has", "Size"}, rows)
	}
	if len(st.Runs) > 0 {
		t.blank()
		var rows [][]string
		for _, r := range st.Runs {
			what := "went back"
			if r.Mode == "copy" {
				what = "copy " + r.IntoName
			}
			rows = append(rows, []string{r.ID, localMoment(r.At), sanitize(what), r.State})
		}
		table(t, []string{"Run", "Moment", "What", "State"}, rows)
	}
	if len(st.Points) == 0 {
		t.blank()
		t.panel("Next steps", t.cmdRows([][2]string{{travelCmd + " point", "take a point now"}, {travelCmd + " schedule hourly --before-deploy", "take one every hour and before every deployment"}}))
	}
	return nil
}

func travelStart(cmd *cobra.Command, w travelWhen, mode, name string, onlyData, wait bool, f travelFollow) error {
	c, e, _, err := linkedEnv(cmd, w.env)
	if err != nil {
		return err
	}
	ctx, body := cmd.Context(), map[string]any{}
	if onlyData {
		body["what"] = "data"
	}
	verb := mode
	if err := w.ask(ctx, c, e, verb, body); err != nil {
		return err
	}
	p, raw, err := travelPlan(ctx, c, e, body)
	if err != nil {
		return err
	}
	again := w.flag()
	if onlyData {
		again += " --data-only"
	}
	if !flagJSON {
		printTravelPlan(stderr, e.Name, &p, mode == "copy")
	}
	if mode == "copy" {
		if !p.Copy.OK {
			if flagJSON {
				_ = printRaw(raw)
			}
			return travelBlocked(stderr, e.Name, "can't be opened as a copy of that moment", p.Copy, "Fix what is listed, then:", travelCmd+" copy"+again)
		}
		if ok, err := confirm("copy", "Open the copy?", true); err != nil {
			return err
		} else if !ok {
			stderr.step("", gCancel, "Nothing was started")
			return nil
		}
		body["name"] = name
	} else {
		if !p.Back.OK {
			if flagJSON {
				_ = printRaw(raw)
			}
			fix, alt := "Fix what is listed, then:", travelCmd+" back"+again
			if p.Copy.OK {
				fix, alt = "Fix what is listed, or open that moment as a copy beside it:", travelCmd+" copy"+again
			}
			return travelBlocked(stderr, e.Name, "can't go back to that moment in place", p.Back, fix, alt)
		}
		why := e.Name + " stops for a while. What was written since is out of use then: an undo brings it back for " + windowText(p.UndoKeepMs) + ", after that it is deleted."
		if err := typeName(e.Name, why, travelCmd+" back"+again+" --yes"); err != nil {
			return err
		}
		body["confirm"], body["auto"] = e.Name, !wait
	}
	body["mode"], body["token"] = mode, p.Token
	var v apiTravelView
	raw, err = bdo(ctx, c, http.MethodPost, travelPath(e.ID, "/runs"), nil, body, &v.Run)
	if err != nil {
		return err
	}
	return f.follow(ctx, c, v, raw)
}

func travelUndo(cmd *cobra.Command, env string, args []string, f travelFollow) error {
	c, v, _, err := travelRunOf(cmd, env, args, func(r *apiTravelRun) bool {
		return r.State == "done" && r.UndoUntil != nil && time.Now().Before(*r.UndoUntil)
	}, &cliError{What: "has nothing to undo", Why: "It did not go back in time, or the time for the undo is over.", Fix: "See its points and runs:", Cmd: travelCmd + " list", Code: "nothing_to_undo"})
	if err != nil {
		return err
	}
	r, ctx := &v.Run, cmd.Context()
	if v.Since != nil && v.Since.Problem != nil {
		return v.Since.Problem.cli("It can't be undone now", "", "")
	}
	why := r.IntoName + " stops for a while and is again as it was right before it went back."
	if r.DownFrom != nil {
		why = r.IntoName + " stops for a while and is again as it was at " + localMoment(*r.DownFrom) + "."
	}
	if v.Since != nil {
		why += " What was written since stays in volumes beside it for " + windowText(v.Since.UndoKeepMs) + "."
	}
	if s := v.Since; s != nil && (s.Revisions > 0 || len(s.Resources) > 0) {
		var what []string
		if s.Revisions > 0 {
			what = append(what, plural(s.Revisions, "change")+" of settings")
		}
		if len(s.Resources) > 0 {
			what = append(what, "what was changed or deployed since ("+strings.Join(s.Resources, ", ")+")")
		}
		why += " Taken back with it: " + strings.Join(what, ", and ") + "."
	}
	if s := v.Since; s != nil && len(s.Added) > 0 {
		why += " Removes what was added since: " + strings.Join(s.Added, ", ") + "."
	}
	if s := v.Since; s != nil && len(s.Stays) > 0 {
		why += " Marked since, so left as it is now: " + strings.Join(s.Stays, ", ") + "."
	}
	if s := v.Since; s != nil && len(s.Drops) > 0 {
		why += " What " + strings.Join(s.Drops, ", ") + " had before is deleted after " + windowText(s.UndoKeepMs) + "."
	}
	if err := typeName(r.IntoName, sanitize(why), travelCmd+" undo "+r.ID+" --yes"); err != nil {
		return err
	}
	next := apiTravelView{}
	raw, err := bdo(ctx, c, http.MethodPost, travelRunPath(r.ID, "/undo"), nil, map[string]any{"confirm": r.IntoName}, &next.Run)
	if err != nil {
		return err
	}
	return f.follow(ctx, c, next, raw)
}

// travelOpen does something with the run that is under way.
func travelOpen(cmd *cobra.Command, env string, args []string, action string, f travelFollow) error {
	c, v, _, err := travelRunOf(cmd, env, args, (*apiTravelRun).open,
		&cliError{What: "has no run under way", Why: "Nothing goes back in time there now.", Fix: "See its points and runs:", Cmd: travelCmd + " list", Code: "nothing_open"})
	if err != nil {
		return err
	}
	next := apiTravelView{}
	raw, err := bdo(cmd.Context(), c, http.MethodPost, travelRunPath(v.Run.ID, "/"+action), nil, map[string]any{}, &next.Run)
	if err != nil {
		return err
	}
	next.Run.Auto = true // it was told to switch: waiting for that is over
	return f.follow(cmd.Context(), c, next, raw)
}

// travelPoint finds a point of the environment by name or id.
func travelPoint(cmd *cobra.Command, env, want string) (*apiClient, apiEnv, apiTravelPoint, error) {
	c, e, _, err := linkedEnv(cmd, env)
	if err != nil {
		return nil, e, apiTravelPoint{}, err
	}
	st, _, err := getTravel(cmd.Context(), c, e.ID)
	if err != nil {
		return nil, e, apiTravelPoint{}, err
	}
	p, err := pickFrom("point", "point", want, st.Points, func(p apiTravelPoint) string { return p.ID }, travelPointName,
		func(p apiTravelPoint) string { return strings.TrimSpace(localMoment(p.At) + " " + p.Name) }, func(p apiTravelPoint) string { return ago(p.At) })
	return c, e, p, err
}

// completeTravelPoints offers the points of the environment, newest first.
func completeTravelPoints(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	none := cobra.ShellCompDirectiveNoFileComp
	c := completionClient(cmd)
	if c == nil || len(args) > 0 {
		return nil, none
	}
	_, e, _, err := linkedEnv(cmd, flagStr(cmd, "env"))
	if err != nil {
		return nil, none
	}
	st, _, err := getTravel(cmd.Context(), c, e.ID)
	if err != nil {
		return nil, none
	}
	var out []string
	for _, p := range donePoints(&st) {
		out = append(out, p.ID+"\t"+strings.TrimSpace(localMoment(p.At)+" "+p.Name))
	}
	return out, none | cobra.ShellCompDirectiveKeepOrder
}

func init() {
	for _, c := range root.Commands() {
		if c.Name() == "environment" {
			c.AddCommand(travelCommand())
			return
		}
	}
	panic("cli_travel.go: the environment command is not registered (cli_envs.go)")
}

func travelCommand() *cobra.Command {
	travel := &cobra.Command{
		Use:   "travel",
		Short: "Go back to an earlier moment, with settings and data: as a copy, or in place with an undo",
		Long: `A point in time is a snapshot of every volume and a copy of every key-value store of an
environment. Kild takes them by hand, on a schedule, or before every deployment. An
environment can go back to one, or a Postgres with point-in-time recovery to any second.

copy opens that moment as a new environment; what runs is not touched. back changes the
environment itself: everything is copied and checked beside what runs, then it stops,
switches and starts again. When something does not start, it goes back to how it was by
itself. undo brings back what was there before, for timetravel.undo.keep.`,
		Example: `  kild environment travel                                # points, runs and what can go back
  kild environment travel schedule hourly --before-deploy
  kild environment travel plan --to "1h ago"
  kild environment travel copy --to "2026-12-21 14:02"
  kild environment travel back --point "before the import"
  kild environment travel undo`,
		Args: cobra.NoArgs,
	}
	envFlagOf := func(c *cobra.Command, env *string) {
		c.Flags().StringVar(env, "env", "", "environment (name or id; default: the linked one)")
		_ = c.RegisterFlagCompletionFunc("env", completeEnvs)
	}
	add := func(to *cobra.Command, cs ...*cobra.Command) {
		for _, c := range cs {
			to.AddCommand(cli(clientFlags(c)))
		}
	}

	var listEnv string
	list := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "Show the points in time, the runs, and what can go back", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return travelList(cmd, listEnv) }}
	envFlagOf(list, &listEnv)
	travel.RunE = list.RunE
	travel.Flags().AddFlagSet(list.Flags())

	var pw travelWhen
	var planData bool
	plan := &cobra.Command{
		Use: "plan", Short: "Show what going back to a moment would do; changes nothing", Args: cobra.NoArgs,
		Example: "  kild environment travel plan --to 14:02\n  kild environment travel plan --point \"before the import\" --data-only",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, pw.env)
			if err != nil {
				return err
			}
			body := map[string]any{}
			if planData {
				body["what"] = "data"
			}
			if err := pw.ask(cmd.Context(), c, e, "plan", body); err != nil {
				return err
			}
			p, raw, err := travelPlan(cmd.Context(), c, e, body)
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			printTravelPlan(stdout, e.Name, &p, false)
			again := pw.flag()
			if planData {
				again += " --data-only"
			}
			var rows [][2]string
			if p.Copy.OK {
				rows = append(rows, [2]string{travelCmd + " copy" + again, "open it as a copy; nothing that runs is touched"})
			} else {
				_ = travelBlocked(stdout, e.Name, "", p.Copy, "", "")
			}
			if p.Back.OK {
				rows = append(rows, [2]string{travelCmd + " back" + again, "go back in place (asks first)"})
			} else {
				stdout.step("in place", gFail, "It can't go back in place:")
				_ = travelBlocked(stdout, e.Name, "", p.Back, "", "")
			}
			if len(rows) > 0 {
				stdout.blank()
				stdout.panel("Next steps", stdout.cmdRows(rows))
			}
			return nil
		},
	}
	pw.flags(plan)
	plan.Flags().BoolVar(&planData, "data-only", false, "today's settings and versions with the data of then")

	var cw travelWhen
	var cf travelFollow
	var copyName string
	var copyData bool
	copied := &cobra.Command{
		Use: "copy", Short: "Open a moment as a new environment; nothing that runs is touched", Args: cobra.NoArgs,
		Example: "  kild environment travel copy --to \"1h ago\" --name before-the-bug",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return travelStart(cmd, cw, "copy", copyName, copyData, false, cf)
		},
	}
	cw.flags(copied)
	cf.flags(copied)
	copied.Flags().StringVar(&copyName, "name", "", "the new environment's name (default: this one's with the moment)")
	copied.Flags().BoolVar(&copyData, "data-only", false, "today's settings and versions with the data of then")

	var bw travelWhen
	var bf travelFollow
	var backData, wait bool
	back := &cobra.Command{
		Use: "back", Short: "Take the environment back to a moment, in place (shows the plan, asks first; undo brings it back)", Args: cobra.NoArgs,
		Example: "  kild environment travel back --to 14:02\n  kild environment travel back --point pit_… --data-only --wait",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return travelStart(cmd, bw, "back", "", backData, wait, bf)
		},
	}
	bw.flags(back)
	bf.flags(back)
	back.Flags().BoolVar(&backData, "data-only", false, "keep today's settings and versions, and take back only the data")
	back.Flags().BoolVar(&wait, "wait", false, "prepare and check everything, then wait for: "+travelCmd+" switch")

	var showEnv string
	show := &cobra.Command{Use: "show [run]", Short: "Show how far a run is (default: the newest)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, v, raw, err := travelRunOf(cmd, showEnv, args, func(*apiTravelRun) bool { return true },
				&cliError{What: "never went back in time", Why: "It has no runs.", Fix: "See its points:", Cmd: travelCmd + " list", Code: "not_found"})
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			return printTravelRun(stdout, &v)
		}}
	envFlagOf(show, &showEnv)

	var swEnv string
	var sf travelFollow
	sw := &cobra.Command{Use: "switch [run]", Short: "Switch to what back --wait prepared; the environment stops for a while", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return travelOpen(cmd, swEnv, args, "switch", sf) }}
	envFlagOf(sw, &swEnv)
	sf.flags(sw)

	var stopEnv string
	af := travelFollow{stopping: true}
	stop := &cobra.Command{Use: "stop [run]", Short: "End a run that has not switched yet; nothing was changed, and its copies are deleted", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return travelOpen(cmd, stopEnv, args, "abort", af) }}
	envFlagOf(stop, &stopEnv)
	af.flags(stop)

	var undoEnv string
	uf := travelFollow{undoing: true}
	undo := &cobra.Command{Use: "undo [run]", Short: "Bring back what was there before it went back (says what goes with it, asks first)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return travelUndo(cmd, undoEnv, args, uf) }}
	envFlagOf(undo, &undoEnv)
	uf.flags(undo)

	add(travel, list, plan, copied, back, show, sw, stop, undo, travelScheduleCmd(envFlagOf), travelPointCmd(envFlagOf, add))
	return cli(clientFlags(travel))
}

func travelPointCmd(envFlagOf func(*cobra.Command, *string), add func(*cobra.Command, ...*cobra.Command)) *cobra.Command {
	var env, name string
	var keep bool
	point := &cobra.Command{
		Use: "point", Short: "Take a point in time now", Args: cobra.NoArgs,
		Long: "A snapshot of every volume and a copy of every key-value store, as close to the same moment as the volume drivers can. Nothing stops for it. It stays until you delete it.",
		Example: `  kild environment travel point --name "before the import"
  kild environment travel point delete "before the import"`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, e, _, err := linkedEnv(cmd, env)
			if err != nil {
				return err
			}
			sp := stderr.spin("point", "Taking a point of "+e.Name+"…")
			var p apiTravelPoint
			raw, err := bdo(cmd.Context(), c, http.MethodPost, travelPath(e.ID, "/points"), nil, map[string]any{"name": name, "keep": keep}, &p)
			sp.end(gNone, "")
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			stdout.step("point", gOK, localMoment(p.At)+stdout.paint(rDim, stdout.dot()+p.ID))
			for _, m := range p.Missed {
				stdout.step("without", gWarn, sanitize(m.Name)+stdout.dot()+sanitize(m.Why))
			}
			if p.Wide {
				stdout.step("spread", gWarn, "Its parts are "+dur(p.SpreadMs)+" apart.")
			}
			return nil
		},
	}
	envFlagOf(point, &env)
	point.Flags().StringVar(&name, "name", "", "to find it again")
	point.Flags().BoolVar(&keep, "keep", true, "until you delete it (=false: no longer than the schedule's)")

	mark := func(cmd *cobra.Command, env, want string, body map[string]any, done string) error {
		c, e, p, err := travelPoint(cmd, env, want)
		if err != nil {
			return err
		}
		var raw json.RawMessage
		err = confirmDeletes(rerunLine(), func(yes bool) (err error) {
			if yes {
				body["confirmDelete"] = true
			}
			raw, err = bdo(cmd.Context(), c, http.MethodPatch, travelPath(e.ID, "/points/"+url.PathEscape(p.ID)), nil, body, &p)
			return err
		})
		if err != nil {
			return err
		}
		if flagJSON {
			return printRaw(raw)
		}
		stdout.step("point", gOK, localMoment(p.At)+" "+done)
		return nil
	}
	var nameEnv string
	rename := &cobra.Command{Use: "name <point> <name>", Short: "Name a point", Args: cobra.ExactArgs(2), ValidArgsFunction: completeTravelPoints,
		RunE: func(cmd *cobra.Command, args []string) error {
			return mark(cmd, nameEnv, args[0], map[string]any{"name": args[1]}, "is named "+args[1])
		}}
	envFlagOf(rename, &nameEnv)
	var keepEnv string
	var off bool
	keepCmd := &cobra.Command{Use: "keep <point>", Short: "Keep a point for good (--off: until the schedule drops it)", Args: cobra.ExactArgs(1), ValidArgsFunction: completeTravelPoints,
		RunE: func(cmd *cobra.Command, args []string) error {
			done := "is kept until you delete it"
			if off {
				done = "is kept as long as the schedule says"
			}
			return mark(cmd, keepEnv, args[0], map[string]any{"keep": !off}, done)
		}}
	envFlagOf(keepCmd, &keepEnv)
	keepCmd.Flags().BoolVar(&off, "off", false, "don't keep it any longer than the schedule does")
	var goneEnv string
	gone := &cobra.Command{Use: "delete <point>", Aliases: []string{"rm"}, Short: "Delete a point with its snapshots (asks first)", Args: cobra.ExactArgs(1), ValidArgsFunction: completeTravelPoints,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, e, p, err := travelPoint(cmd, goneEnv, args[0])
			if err != nil {
				return err
			}
			what := "The point of " + localMoment(p.At)
			if !flagYes && !interactive() {
				return &cliError{What: "Not deleted: this needs confirmation", Why: what + " can't be brought back. Prompts are off (no TTY, or --json).", Fix: "Confirm with --yes:", Cmd: rerunLine() + " --yes", Code: "confirmation_required"}
			}
			if ok, err := confirm("point", "Delete the point of "+localMoment(p.At)+"? This can't be undone.", false); err != nil {
				return err
			} else if !ok {
				stderr.step("point", gCancel, "Cancelled: nothing changed")
				return nil
			}
			if err := c.do(cmd.Context(), http.MethodDelete, travelPath(e.ID, "/points/"+url.PathEscape(p.ID)), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]any{"deleted": p.ID})
			}
			stdout.step("point", gOK, what+" is deleted")
			return nil
		}}
	envFlagOf(gone, &goneEnv)
	add(point, rename, keepCmd, gone)
	return point
}

func travelScheduleCmd(envFlagOf func(*cobra.Command, *string)) *cobra.Command {
	var env, undoKeep string
	var of, without []string
	var all, before bool
	var last, hourly, daily, weekly int
	c := &cobra.Command{
		Use: "schedule [hourly|daily|weekly|\"cron fields\"|off]", Short: "When points are taken, of what, and how long they stay", Args: cobra.MaximumNArgs(1),
		Long: "What is left out stays as it is. Without anything it shows what is set. A point stays as long as one of the numbers has room for it, and with all four at 0 every one stays. One you took yourself, or keep, stays until you delete it.",
		Example: `  kild environment travel schedule hourly --before-deploy
  kild environment travel schedule "*/15 * * * *" --without uploads --keep-hourly 48
  kild environment travel schedule off`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, e, _, err := linkedEnv(cmd, env)
			if err != nil {
				return err
			}
			body, typed := map[string]any{}, cmd.Flags().Changed
			if len(args) > 0 {
				if body["schedule"] = args[0]; args[0] == "off" {
					body["schedule"] = ""
				}
			}
			for name, v := range map[string]*int{"last": &last, "hourly": &hourly, "daily": &daily, "weekly": &weekly} {
				if typed("keep-" + name) {
					body["keep"+upperFirst(name)] = *v
				}
			}
			if typed("before-deploy") {
				body["beforeDeploy"] = before
			}
			if typed("undo-keep") {
				ms, err := parseWindow(undoKeep)
				if err != nil {
					var ce *cliError
					if errors.As(err, &ce) {
						ce.Cmd = "--undo-keep 7d\n--undo-keep 36h"
					}
					return err
				}
				body["undoKeepMs"] = ms
			}
			which := slices.DeleteFunc([]string{"--of", "--without", "--all"}, func(flag string) bool { return !typed(flag[2:]) })
			if len(which) > 1 {
				return usageErr("Say either "+strings.Join(which, " or "), "--of is only those, --without is all but those, --all is every resource that can have one.", travelCmd+" schedule --all")
			}
			if all {
				body["resources"] = []string{}
			}
			if typed("of") || typed("without") {
				st, _, err := getTravel(cmd.Context(), c, e.ID)
				if err != nil {
					return err
				}
				ids := []string{}
				for _, want := range append(of, without...) {
					i := slices.IndexFunc(st.Abilities, func(a apiTravelAbility) bool { return a.ID == want || strings.EqualFold(a.Name, want) })
					if i < 0 {
						names := []string{}
						for _, a := range st.Abilities {
							names = append(names, a.Name)
						}
						return &cliError{What: "No resource with data is named " + strconv.Quote(want), Why: "Those of " + e.Name + " are: " + firstNonEmpty(strings.Join(names, ", "), "none") + ".", Fix: "Check the spelling, or take all of them with --all.", Code: "not_found"}
					}
					id := st.Abilities[i].ID
					if typed("without") {
						id = "-" + id
					}
					ids = append(ids, id)
				}
				body["resources"] = ids
			}
			if len(body) == 0 {
				return travelList(cmd, env)
			}
			var raw json.RawMessage
			err = confirmDeletes(rerunLine(), func(yes bool) (err error) {
				if yes {
					body["confirmDelete"] = true
				}
				raw, err = bdo(cmd.Context(), c, http.MethodPut, travelPath(e.ID, ""), nil, body, nil)
				return err
			})
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			return travelList(cmd, env)
		},
	}
	envFlagOf(c, &env)
	f := c.Flags()
	f.StringSliceVar(&of, "of", nil, "only these resources, by name or id (repeatable)")
	f.StringSliceVar(&without, "without", nil, "all but these, also what is added later (repeatable)")
	f.BoolVar(&all, "all", false, "every resource that can have a point")
	f.IntVar(&last, "keep-last", 0, "how many of the newest points stay, however close together")
	f.IntVar(&hourly, "keep-hourly", 0, "for how many hours the newest point of each stays")
	f.IntVar(&daily, "keep-daily", 0, "for how many days the newest point of each stays")
	f.IntVar(&weekly, "keep-weekly", 0, "for how many weeks the newest point of each stays")
	f.BoolVar(&before, "before-deploy", false, "take one right before every deployment (=false: don't)")
	f.StringVar(&undoKeep, "undo-keep", "", "how long an undo is possible after going back, such as 7d or 36h")
	_ = c.RegisterFlagCompletionFunc("of", completeServices)
	_ = c.RegisterFlagCompletionFunc("without", completeServices)
	c.ValidArgs = []string{"hourly", "daily", "weekly", "off"}
	return c
}
