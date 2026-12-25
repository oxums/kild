package main

// kild db upgrade: a Postgres database to a newer major version with its data
// (core/pgupgrade, D364). One flag for each step, as the API has one action:
// rehearse on a copy, run, go back. What can cost data asks the server first,
// so the question names the measured time and the rows, not a warning in general.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiUpgradeFinding struct {
	Code  string   `json:"code"`
	Level string   `json:"level"`
	What  string   `json:"what"`
	Why   string   `json:"why"`
	Fix   string   `json:"fix"`
	Items []string `json:"items"`
}

type apiUpgradePlan struct {
	Image       string              `json:"image"`
	FromMajor   int                 `json:"fromMajor"`
	ToMajor     int                 `json:"toMajor"`
	Method      string              `json:"method"`
	Why         string              `json:"why"`
	SizeBytes   int64               `json:"sizeBytes"`
	NeedBytes   int64               `json:"needBytes"`
	FreeBytes   int64               `json:"freeBytes"`
	Findings    []apiUpgradeFinding `json:"findings"`
	SkipLimitMs int64               `json:"skipLimitMs"`
}

type apiUpgradeRun struct {
	ID              string              `json:"id"`
	Mode            string              `json:"mode"`  // rehearsal, run, revert
	State           string              `json:"state"` // running, done, failed, stopped
	ToImage         string              `json:"toImage"`
	FromMajor       int                 `json:"fromMajor"` // what ran before it
	ToMajor         int                 `json:"toMajor"`
	Method          string              `json:"method"`
	Steps           []apiRestoreStep    `json:"steps"`
	StartedAt       time.Time           `json:"startedAt"`
	EndedAt         *time.Time          `json:"endedAt"`
	WritesStoppedAt *time.Time          `json:"writesStoppedAt"`
	WritesResumedAt *time.Time          `json:"writesResumedAt"`
	EstimateMs      int64               `json:"estimateMs"`
	EstimateMaxMs   int64               `json:"estimateMaxMs"`
	Findings        []apiUpgradeFinding `json:"findings"`
	Error           *apiErr             `json:"error"`
	NoHarm          bool                `json:"noHarm"`
	Undoing         bool                `json:"undoing"`
	KeptUntil       *time.Time          `json:"keptUntil"`
	CanRevert       bool                `json:"canRevert"`
	BackupID        string              `json:"backupId"`
}

type apiUpgradeWrites struct {
	Known bool  `json:"known"`
	Rows  int64 `json:"rows"`
}

type apiUpgradeState struct {
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	Major          int               `json:"major"`
	Supported      bool              `json:"supported"`
	Reason         string            `json:"reason"`
	Phase          string            `json:"phase"`
	Rehearsal      *apiUpgradeRun    `json:"rehearsal"`
	Run            *apiUpgradeRun    `json:"run"`
	Revert         *apiUpgradeRun    `json:"revert"`
	Writes         *apiUpgradeWrites `json:"writes"`
	RevertWindowMs int64             `json:"revertWindowMs"`
	StopLimitMs    int64             `json:"stopLimitMs"`
}

func (st *apiUpgradeState) of(mode string) *apiUpgradeRun {
	return map[string]*apiUpgradeRun{"rehearsal": st.Rehearsal, "run": st.Run, "revert": st.Revert}[mode]
}

func (st *apiUpgradeState) newest() (r *apiUpgradeRun) {
	for _, x := range []*apiUpgradeRun{st.Rehearsal, st.Run, st.Revert} {
		if x != nil && (r == nil || x.StartedAt.After(r.StartedAt)) {
			r = x
		}
	}
	return r
}

func (st *apiUpgradeState) canRevert() bool { return st.Run != nil && st.Run.CanRevert }

// kept is the upgrade, or the way back, whose other volume still exists.
func (st *apiUpgradeState) kept() *apiUpgradeRun {
	for _, r := range []*apiUpgradeRun{st.Revert, st.Run} {
		if r != nil && r.State != "running" && r.KeptUntil != nil {
			return r
		}
	}
	return nil
}

// ---- words ----

var upgradeNouns = map[string]string{"rehearsal": "rehearsal", "run": "upgrade", "revert": "way back"}

func pgVersion(major int, unknown string) string {
	if major == 0 {
		return unknown
	}
	return "Postgres " + strconv.Itoa(major)
}

func upgradeMethod(m string) string {
	if m == "dump" {
		return "dump and restore"
	}
	return m
}

func upgradePhase(st *apiUpgradeState) string {
	switch st.Phase {
	case "idle":
		return "no upgrade under way"
	case "rehearsing":
		return "a rehearsal runs on a copy"
	case "rehearsed":
		return "rehearsed, ready to upgrade"
	case "stale":
		return "its rehearsal is too old, or of something else than what runs now"
	case "running":
		return "the upgrade runs"
	case "switching":
		return "switching to the new version"
	case "upgraded":
		return "upgraded"
	case "reverting":
		return "going back"
	case "failed":
		return "the newest try did not work"
	}
	return st.Phase
}

// newerImage is the running image with the next major version in its tag, as an example to type.
func newerImage(st *apiUpgradeState) string {
	image, _, _ := strings.Cut(st.Image, "@")
	at := strings.LastIndex(image, ":")
	if st.Major == 0 || at <= strings.LastIndex(image, "/") {
		return "postgres:<version>"
	}
	re := regexp.MustCompile(`(^|pg)` + strconv.Itoa(st.Major) + `(\.\d+)*`)
	tag := re.ReplaceAllString(image[at+1:], "${1}"+strconv.Itoa(st.Major+1))
	if strings.HasSuffix(image[:at], "/postgis") { // not every PostGIS is built for every Postgres: this one is, for 14 to 19
		tag = regexp.MustCompile(`-3\.\d+`).ReplaceAllString(tag, "-3.7")
	}
	return image[:at+1] + tag
}

// lostText is what going back would lose. What nobody knows is never called nothing.
func lostText(w *apiUpgradeWrites) string {
	switch {
	case w == nil || !w.Known:
		return "How much was written since then can't be told: assume that something was, and that it would be missing."
	case w.Rows == 0:
		return "Nothing was written since then."
	case w.Rows == 1:
		return "1 changed row since then would be missing."
	}
	return fmt.Sprintf("%d changed rows since then would be missing.", w.Rows)
}

func printFinding(t *tw, f apiUpgradeFinding) {
	g := gInfo
	switch f.Level {
	case "block":
		g = gFail
	case "warn":
		g = gWarn
	}
	text := t.paint(rBold, sanitize(f.What))
	if len(f.Items) > 0 {
		text += t.dot() + sanitize(strings.Join(f.Items, ", "))
	}
	t.step("check", g, text)
	t.note("why", sanitize(f.Why))
	if f.Fix != "" {
		t.step("fix", gNone, sanitize(f.Fix))
	}
}

// ---- one database ----

type dbUpgrade struct {
	s        *service
	path     string
	cmd      string // the command as typed, up to the database's name
	poll     time.Duration
	detach   bool
	stopping bool // --stop: being stopped is what was asked for
	st       apiUpgradeState
	raw      json.RawMessage
	seen     map[string]bool // findings already shown, by code
}

func (u *dbUpgrade) again(flags string) string { return u.cmd + " " + flags }

func (u *dbUpgrade) get(ctx context.Context, writes bool) error {
	var st apiUpgradeState
	raw, err := bdo(ctx, u.s.c, http.MethodGet, u.path, url.Values{"writes": {strconv.FormatBool(writes)}}, nil, &st)
	if err == nil {
		u.st, u.raw = st, raw
	}
	return err
}

func (u *dbUpgrade) post(ctx context.Context, body map[string]any) (*apiUpgradePlan, error) {
	var raw struct {
		State json.RawMessage `json:"state"`
	}
	var out struct {
		Plan  *apiUpgradePlan `json:"plan"`
		State apiUpgradeState `json:"state"`
	}
	all, err := bdo(ctx, u.s.c, http.MethodPost, u.path, nil, body, &out)
	if err == nil {
		err = json.Unmarshal(all, &raw)
	}
	if err != nil {
		var ce *cliError
		if errors.As(err, &ce) && ce.Cmd == "" {
			switch ce.Code { // the server says what to do; this is the command for it
			case "not_rehearsed", "rehearsal_stale":
				image := newerImage(&u.st)
				if r := u.st.Rehearsal; r != nil {
					image = r.ToImage
				}
				ce.Fix, ce.Cmd = "Rehearse it:", u.again("--image "+image)
			case "upgrade_running":
				ce.Fix, ce.Cmd = "See how far it is:", u.cmd
			case "no_way_back":
				ce.Fix, ce.Cmd = "Look for a backup from before the upgrade:", "kild backup list"
			}
		}
		return nil, err
	}
	u.st, u.raw = out.State, raw.State
	return out.Plan, nil
}

// act sends what needs a confirmation. The server is asked without one first:
// what is in the way comes before the question, not after the answer.
func (u *dbUpgrade) act(ctx context.Context, body map[string]any, why, retry string) error {
	name := u.st.Name
	_, err := u.post(ctx, body)
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != "confirm_mismatch" {
		return err
	}
	if err := typeName(name, why, retry); err != nil {
		return err
	}
	body["confirm"] = name
	_, err = u.post(ctx, body)
	return err
}

// typeName has a person type the name of what is about to change; --yes stands for that.
func typeName(name, why, retry string) error {
	if !flagYes && !interactive() {
		return &cliError{What: "Not started: this needs confirmation", Why: why + " Prompts are off (no TTY, or --json).", Fix: "Confirm with --yes:", Cmd: retry, Code: "confirmation_required"}
	}
	if !flagJSON {
		stderr.step("note", gWarn, why)
	}
	if flagYes {
		return nil
	}
	var typed string
	return ask("", "Type "+name+" to confirm", name, &typed, false, func(v string) error {
		if strings.TrimSpace(v) != name {
			return errors.New("type " + name + " exactly")
		}
		return nil
	})
}

// status prints where it stands and what to type next.
func (u *dbUpgrade) status() error {
	if flagJSON {
		return printRaw(u.raw)
	}
	t, st := stdout, &u.st
	g := gActive
	switch st.Phase {
	case "idle":
		g = gInfo
	case "rehearsed", "upgraded":
		g = gOK
	case "stale":
		g = gWarn
	case "failed":
		g = gFail
	}
	t.step("db", g, t.paint(rBold, st.Name)+t.paint(rDim, t.dot()+st.Image+t.dot()+upgradePhase(st)))

	r := st.newest()
	if st.Phase == "upgraded" {
		r = st.Run
	}
	var rows [][2]string
	if r != nil && st.Phase != "idle" {
		text := pgVersion(r.FromMajor, "the old version") + " to " + cmp.Or(strings.TrimPrefix(pgVersion(r.ToMajor, ""), "Postgres "), "a newer one") + t.dot() + r.ToImage
		if r.Method != "" {
			text += t.dot() + upgradeMethod(r.Method)
		}
		t.step("change", gNone, text)
		if r.State == "running" || r.State == "failed" {
			for _, s := range r.Steps {
				switch {
				case s.State == "running":
					t.step("step", gActive, upperFirst(s.Name)+t.paint(rDim, t.dot()+cmp.Or(sanitize(s.Message), "running")))
				case stepFinal(s.State):
					stepLine(t, s)
				}
			}
		}
		if r.State == "running" && r.WritesStoppedAt != nil && r.WritesResumedAt == nil {
			text := "Writes stopped at " + localMoment(*r.WritesStoppedAt)
			if r.EstimateMs > 0 {
				text += ", for about " + dur(r.EstimateMs)
			}
			t.step("writes", gWarn, text)
		}
		switch {
		case r.State == "running":
			rows = append(rows, [2]string{"kild backup restores logs -f " + r.ID, "follow its output"})
			if st.Phase != "switching" {
				rows = append(rows, [2]string{u.again("--stop"), "end it; what ran before goes on"})
			}
		case r.State == "failed":
			t.problem("error", u.failed(r))
		case st.Phase == "rehearsed":
			t.step("writes", gNone, "Writes would stop for about "+dur(r.EstimateMs)+t.paint(rDim, t.dot()+"measured "+ago(cmp.Or(r.EndedAt, &r.StartedAt).Local())))
			rows = append(rows, [2]string{u.again("--run"), "upgrade (asks first)"})
		case st.Phase == "stale":
			rows = append(rows, [2]string{u.again("--image " + r.ToImage), "rehearse again"})
		case r.EndedAt != nil:
			t.step("since", gNone, localMoment(*r.EndedAt))
		}
	}
	busy := r != nil && r.State == "running"
	if !busy && !st.Supported {
		t.step("note", gWarn, "It can't be upgraded now. "+sanitize(st.Reason))
	}
	if !busy && st.Supported {
		image := ""
		switch {
		case st.Phase == "failed" && r.Mode != "revert":
			image = r.ToImage
		case st.Phase == "idle":
			image = newerImage(st)
		}
		if image != "" {
			rows = append(rows, [2]string{u.again("--image " + image), "rehearse on a copy; nothing stops"})
		}
	}
	if k := st.kept(); k != nil && !busy {
		what := "delete the other version's volume now"
		if st.canRevert() {
			old := pgVersion(k.FromMajor, "the old version")
			t.step("back", gInfo, "It can go back to "+old+" until "+localMoment(*k.KeptUntil))
			rows = append(rows, [2]string{u.again("--back"), "go back to " + old + " (says what would be missing)"})
			what = "delete the old volume now; no way back then"
		} else {
			t.step("kept", gInfo, "The other version's volume is kept until "+localMoment(*k.KeptUntil))
		}
		rows = append(rows, [2]string{u.again("--keep"), what})
	}
	if len(rows) > 0 {
		t.blank()
		t.panel("Next steps", t.cmdRows(rows))
	}
	return nil
}

// rehearse plans, shows the plan, and does all of it on a copy.
// skip: the upgrade itself, without trying it on a copy first.
func (u *dbUpgrade) rehearse(ctx context.Context, image, method string, skip bool) error {
	body := map[string]any{"action": "plan", "image": image}
	retry := "--image " + image
	if method != "" {
		body["method"] = method
		retry += " --method " + method
	}
	if skip {
		retry += " --skip-rehearsal"
	}
	p, err := u.post(ctx, body)
	if err != nil {
		return err
	}
	if p == nil {
		return &cliError{What: "Unexpected answer from the server", Why: "It sent no plan.", Fix: "Check that the CLI and server versions match:", Cmd: "kild status", Code: "bad_response"}
	}
	var blocks []apiUpgradeFinding
	for _, f := range p.Findings {
		if f.Level == "block" {
			blocks = append(blocks, f)
		}
	}
	if !flagJSON {
		stderr.brand("Upgrade " + u.st.Name + " from " + pgVersion(p.FromMajor, "the old version") + " to " + pgVersion(p.ToMajor, p.Image))
		stderr.step("image", gInfo, p.Image)
		stderr.step("method", gInfo, upgradeMethod(p.Method)+stderr.paint(rDim, stderr.dot()+p.Why))
		free := "how much is free is unknown"
		if p.FreeBytes > 0 {
			free = sizeText(p.FreeBytes) + " free"
		}
		stderr.step("disk", gInfo, sizeText(p.SizeBytes)+" of data; it takes up to "+sizeText(p.NeedBytes)+" more while it works, "+free)
		u.findings(p.Findings, "")
	}
	if len(blocks) > 0 {
		if flagJSON {
			_ = printRaw(u.raw)
			f := blocks[0]
			why := f.Why
			if len(f.Items) > 0 {
				why += " (" + strings.Join(f.Items, ", ") + ")"
			}
			return &cliError{What: f.What, Why: why, Fix: strings.TrimSpace(f.Fix + " Then:"), Cmd: u.again(retry), Code: f.Code}
		}
		return &cliError{What: "The upgrade can't start yet", Why: "In the way: " + plural(len(blocks), "thing") + ", marked " + stderr.glyph(gFail) + " above. Nothing was started or changed.",
			Fix: "Fix what is listed, then:", Cmd: u.again(retry), Code: blocks[0].Code}
	}
	if skip {
		body["action"], body["skipRehearsal"] = "run", true
		why := "Without a rehearsal nobody knows how long writes to " + u.st.Name + " stop, nor whether its data loads into " + pgVersion(p.ToMajor, "the new version") + ". You find out while it is stopped. " +
			"If it does not work"
		if p.SkipLimitMs > 0 {
			why += ", or takes longer than " + windowText(p.SkipLimitMs)
		}
		why += ", " + pgVersion(p.FromMajor, "the old version") + " starts again with all its data. A rehearsal finds both out while the database runs: leave --skip-rehearsal out."
		if err := u.act(ctx, body, why, u.again(retry+" --yes")); err != nil {
			return err
		}
		return u.follow(ctx, "run")
	}
	if !flagJSON {
		stderr.step("", gInfo, "The rehearsal does all of it on a copy. "+u.st.Name+" keeps running, and nothing in it changes.")
	}
	body["action"] = "rehearse"
	if _, err := u.post(ctx, body); err != nil {
		return err
	}
	return u.follow(ctx, "rehearsal")
}

// findings prints those not shown yet, except the one an error is about.
func (u *dbUpgrade) findings(fs []apiUpgradeFinding, but string) {
	for _, f := range fs {
		if f.Code != but && !u.seen[f.Code] {
			u.seen[f.Code] = true
			printFinding(stderr, f)
		}
	}
}

func (u *dbUpgrade) run(ctx context.Context) error {
	if err := u.get(ctx, false); err != nil {
		return err
	}
	st := &u.st
	why := "Writes to " + st.Name + " stop while its data is copied, upgraded and compared."
	if r := st.Rehearsal; r != nil && r.EstimateMs > 0 {
		why = "Writes to " + st.Name + " stop for about " + dur(r.EstimateMs) + " while its data is copied, upgraded and compared."
	}
	if st.StopLimitMs > 0 {
		why += " After " + windowText(st.StopLimitMs) + " Kild gives up by itself and starts " + pgVersion(st.Major, "the old version") + " again."
	}
	why += " You can go back for " + windowText(st.RevertWindowMs) + "."
	if err := u.act(ctx, map[string]any{"action": "run"}, why, u.again("--run --yes")); err != nil {
		return err
	}
	return u.follow(ctx, "run")
}

func (u *dbUpgrade) back(ctx context.Context, saveFirst bool) error {
	if err := u.get(ctx, true); err != nil {
		return err
	}
	why := "The data goes back to what it was before the upgrade. "
	if u.st.canRevert() {
		if at := u.st.Run.WritesStoppedAt; at != nil {
			why = "The data goes back to what it was at " + localMoment(*at) + ". "
		}
		if w := u.st.Writes; !saveFirst && interactive() && (w == nil || !w.Known || w.Rows > 0) {
			stderr.step("note", gInfo, lostText(w))
			var err error
			if saveFirst, err = confirm("save", "Back up the newer data first?", true); err != nil {
				return err
			}
		}
	}
	why += lostText(u.st.Writes)
	body, retry := map[string]any{"action": "revert"}, u.again("--back --save-first --yes")+"\n"+u.again("--back --yes")
	if saveFirst {
		body["saveFirst"] = true
		why += " It is backed up first."
		retry = u.again("--back --save-first --yes")
	}
	if err := u.act(ctx, body, why, retry); err != nil {
		return err
	}
	return u.follow(ctx, "revert")
}

func (u *dbUpgrade) stop(ctx context.Context) error {
	if err := u.get(ctx, false); err != nil {
		return err
	}
	r := u.st.newest()
	if r == nil || r.State != "running" {
		if flagJSON {
			return printRaw(u.raw)
		}
		stderr.step("", gInfo, "Nothing runs that could be stopped"+stderr.paint(rDim, stderr.dot()+u.st.Name+": "+upgradePhase(&u.st)))
		return nil
	}
	if _, err := u.post(ctx, map[string]any{"action": "stop"}); err != nil {
		return err
	}
	u.stopping = true
	return u.follow(ctx, r.Mode)
}

func (u *dbUpgrade) keep(ctx context.Context) error {
	if err := u.get(ctx, false); err != nil {
		return err
	}
	what := "The volume with the other version's data is deleted now. After that there is no way back."
	if u.st.canRevert() {
		what = "The volume with the data of " + pgVersion(u.st.Run.FromMajor, "the old version") + " is deleted now. After that there is no way back."
	}
	if err := u.act(ctx, map[string]any{"action": "keep"}, what, u.again("--keep --yes")); err != nil {
		return err
	}
	if flagJSON {
		return printRaw(u.raw)
	}
	stderr.step("", gOK, "The kept volume is deleted. "+u.st.Name+" stays as it is.")
	return nil
}

// ---- following ----

// follow prints each step as it ends, until the newest run of that mode is over.
func (u *dbUpgrade) follow(ctx context.Context, mode string) error {
	r := u.st.of(mode)
	id, noun := "", upgradeNouns[mode]
	if r != nil {
		id = r.ID
	}
	if u.detach && r != nil && r.State == "running" {
		if flagJSON {
			return printRaw(u.raw)
		}
		verb := " started"
		if u.stopping {
			verb = " is being stopped"
		}
		stderr.step("", gOK, "The "+noun+verb+stderr.paint(rDim, stderr.dot()+id))
		stderr.note("", "See how far it is: "+u.cmd)
		stderr.note("", "Follow its output: kild backup restores logs -f "+id)
		return nil
	}

	var sp *spinner
	spin := func(text string) {
		if sp == nil {
			sp = stderr.spin("step", text)
		} else {
			sp.set(text)
		}
	}
	say := func(print func()) { // a line of its own, above the spinner
		if sp != nil {
			sp.end(gNone, "")
			sp = nil
		}
		if !flagJSON && print != nil {
			print()
		}
	}
	var stopped, began time.Time // by this computer's clock: the server's may differ
	printed, step := 0, ""
	undoing, late := false, false
	for {
		if r = u.st.of(mode); r == nil || r.ID != id {
			say(nil)
			return &cliError{What: "This " + noun + " can't be followed any more", Why: "Something newer was started for " + u.st.Name + " meanwhile.", Fix: "See where it stands:", Cmd: u.cmd, Code: "superseded"}
		}
		for ; printed < len(r.Steps) && stepFinal(r.Steps[printed].State); printed++ {
			say(func() { stepLine(stderr, r.Steps[printed]) })
		}
		if r.State != "running" {
			say(nil)
			return u.finish(r)
		}
		if stopped.IsZero() && r.WritesStoppedAt != nil && r.WritesResumedAt == nil {
			stopped = time.Now()
			text := "Writes to " + u.st.Name + " are stopped now"
			if r.EstimateMs > 0 {
				text += ", for about " + dur(r.EstimateMs)
			}
			say(func() { stderr.step("writes", gWarn, text) })
		}
		if r.Undoing && !undoing {
			undoing = true
			say(func() {
				what := "It did not work"
				if r.Error != nil {
					what = r.Error.What
				}
				stderr.step("undo", gWarn, sanitize(what)+". Starting "+pgVersion(r.FromMajor, "what ran before")+" again")
			})
		}
		if !late && !undoing && !stopped.IsZero() && r.EstimateMaxMs > 0 && time.Since(stopped).Milliseconds() > r.EstimateMaxMs {
			late = true
			text := "It takes longer than the rehearsal did."
			if u.st.StopLimitMs > 0 {
				text += " After " + windowText(u.st.StopLimitMs) + " of stopped writes Kild gives up by itself and starts " + pgVersion(r.FromMajor, "the old version") + " again."
			}
			say(func() { stderr.step("writes", gWarn, text) })
		}
		if now := "Waiting to start"; !flagJSON {
			if undoing {
				now = "Going back"
			} else if printed < len(r.Steps) && r.Steps[printed].State == "running" {
				now = upperFirst(r.Steps[printed].Name)
				if m := r.Steps[printed].Message; m != "" {
					now += stderr.dot() + sanitize(m)
				}
			}
			if name, _, _ := strings.Cut(now, stderr.dot()); name != step {
				step, began = name, time.Now()
			}
			now += stderr.dot() + time.Since(began).Round(time.Second).String()
			if !stopped.IsZero() {
				now += stderr.dot() + "writes stopped for " + time.Since(stopped).Round(time.Second).String()
			}
			spin(now)
		}

		var err error
		select {
		case <-ctx.Done():
		case <-time.After(u.poll):
			err = u.get(ctx, false)
		}
		if ctx.Err() != nil || err != nil {
			say(nil)
			stderr.step("", gInfo, "Stopped following. The "+noun+" continues on the server. See how far it is: "+u.cmd)
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

// failed says what went wrong and, first of all, what runs now.
func (u *dbUpgrade) failed(r *apiUpgradeRun) *cliError {
	ce := r.Error.cli("The "+upgradeNouns[r.Mode]+" failed", "Its output says more:", "")
	if ce.Why != "" && !strings.HasSuffix(ce.Why, ".") {
		ce.Why += "."
	}
	log := "kild backup restores logs " + r.ID
	switch {
	case r.Mode == "rehearsal":
		ce.Why += " Only a copy was used: " + u.st.Name + " runs as before."
	case r.NoHarm:
		ce.Why += " " + pgVersion(r.FromMajor, "What ran before") + " runs again with all its data. Nothing was lost."
	default:
		ce.Why += " " + pgVersion(r.FromMajor, "What ran before") + " was not brought back, so " + u.st.Name + " may be down. Its data was not deleted."
		log = "kild logs " + quoteArg(u.st.Name) + "\n" + log
	}
	ce.Why, ce.Cmd = strings.TrimSpace(ce.Why), log
	return ce
}

func (u *dbUpgrade) finish(r *apiUpgradeRun) error {
	if flagJSON {
		if err := printRaw(u.raw); err != nil {
			return err
		}
	}
	now := pgVersion(r.ToMajor, r.ToImage)
	if r.State == "stopped" && r.NoHarm {
		if !u.stopping {
			return &cliError{What: "The " + upgradeNouns[r.Mode] + " was stopped", Why: "Someone stopped it. " + u.st.Name + " runs as before, with all its data.", Fix: "See where it stands:", Cmd: u.cmd, Code: "stopped"}
		}
		if !flagJSON {
			stderr.step("", gOK, "Stopped. "+u.st.Name+" runs as before, with all its data.")
		}
		return nil
	}
	if r.State != "done" {
		but := ""
		if r.Error != nil {
			but = r.Error.Code
		}
		if !flagJSON {
			u.findings(r.Findings, but)
		}
		return u.failed(r)
	}
	if flagJSON {
		return nil
	}
	took := ""
	if r.WritesStoppedAt != nil && r.WritesResumedAt != nil {
		took = " Writes had stopped for " + cmp.Or(dur(r.WritesResumedAt.Sub(*r.WritesStoppedAt).Milliseconds()), "a moment") + "."
	}
	var rows [][2]string
	switch r.Mode {
	case "rehearsal":
		u.findings(r.Findings, "")
		stderr.step("", gOK, "The rehearsal worked. Writes would stop for about "+dur(r.EstimateMs)+".")
		rows = append(rows, [2]string{u.again("--run"), "upgrade to " + now + " (asks first)"})
	case "run":
		stderr.step("", gOK, u.st.Name+" runs "+now+", with all its data."+took)
		if r.CanRevert && r.KeptUntil != nil {
			rows = append(rows, [2]string{u.again("--back"), "go back, until " + localMoment(*r.KeptUntil)}, [2]string{u.again("--keep"), "delete the old volume now; no way back then"})
		}
	case "revert":
		stderr.step("", gOK, u.st.Name+" is back on "+now+"."+took)
		if r.BackupID != "" {
			stderr.step("saved", gOK, "The newer data is in backup "+r.BackupID)
		}
		if r.KeptUntil != nil {
			stderr.step("kept", gInfo, "The volume with the newer data is kept until "+localMoment(*r.KeptUntil))
			rows = append(rows, [2]string{u.again("--keep"), "delete it now and free its space"})
		}
	}
	if len(rows) > 0 {
		stderr.blank()
		stderr.panel("Next steps", stderr.cmdRows(rows))
	}
	return nil
}

// ---- the command ----

// upgradeUsage finds flags that don't go together. given are the names of the flags on the command line.
func upgradeUsage(given []string, base, method string) error {
	var acts []string
	for _, a := range []string{"image", "run", "back", "stop", "keep"} {
		if slices.Contains(given, a) {
			acts = append(acts, a)
		}
	}
	line := func(a string) string {
		if a == "image" {
			a = "image postgres:18"
		}
		return base + " --" + a
	}
	if len(acts) > 1 {
		e := &cliError{What: "--" + strings.Join(acts, " and --") + " can't be used together", Why: "Each is a step of its own.", Fix: "Take one at a time:", Code: "usage"}
		if slices.Equal(acts, []string{"image", "run"}) {
			e.Why = "--image rehearses on a copy, and --run then does what was rehearsed."
		}
		for _, a := range acts {
			e.Cmd = strings.TrimPrefix(e.Cmd+"\n"+line(a), "\n")
		}
		return e
	}
	for _, d := range []struct {
		flag, why string
		with      []string
	}{
		{"method", "The method is chosen for the rehearsal, and the upgrade repeats what was rehearsed.", []string{"image"}},
		{"skip-rehearsal", "It upgrades to that image at once.", []string{"image"}},
		{"save-first", "It backs up the newer data before going back.", []string{"back"}},
		{"detach", "Nothing is followed without a step that takes time.", []string{"image", "run", "back", "stop"}},
	} {
		if slices.Contains(given, d.flag) && (len(acts) == 0 || !slices.Contains(d.with, acts[0])) {
			return &cliError{What: "--" + d.flag + " goes with --" + strings.Join(d.with, ", --") + " only", Why: d.why, Fix: "For example:", Cmd: line(d.with[0]) + " --" + strings.TrimSpace(d.flag+" "+method), Code: "usage"}
		}
	}
	if method != "" && method != "dump" && method != "pg_upgrade" {
		return &cliError{What: "There is no method " + strconv.Quote(method), Why: "dump writes everything anew and works between any two images. pg_upgrade is faster for large databases and needs images built alike.",
			Fix: "Use one of them, or leave --method out and Kild chooses:", Cmd: line("image") + " --method dump\n" + line("image") + " --method pg_upgrade", Code: "usage"}
	}
	return nil
}

func dbUpgradeCmd() *cobra.Command {
	var image, method string
	var run, skip, back, saveFirst, stop, keep, detach bool
	var poll time.Duration
	c := &cobra.Command{
		Use:   "upgrade [database]",
		Short: "Upgrade a Postgres database to a newer major version, with its data",
		Long: `Moves a Postgres database to a newer major version in two steps. --image rehearses:
everything is done on a copy while the database keeps running, compared, and measured.
--run then stops writes, does it again on a fresh copy, and switches only when the
comparison finds no difference. The old volume is never written to, and it is kept
for a while so that --back can return to it.

--image with --skip-rehearsal upgrades at once. Then nobody knows beforehand how long
writes stop, or whether the data loads into the new version.

Without a flag it shows where the database stands and what to type next.
Ctrl+C stops following; what runs on the server continues.`,
		Example: `  kild db upgrade db
  kild db upgrade db --image postgres:18
  kild db upgrade db --run
  kild db upgrade db --back --save-first`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Only what is typed starts something: a KILD_IMAGE or KILD_RUN in the environment does not.
			var given []string
			for _, n := range []string{"image", "method", "skip-rehearsal", "run", "back", "save-first", "stop", "keep", "detach"} {
				if f := cmd.Flags().Lookup(n); f.Changed && f.Value.String() != "false" {
					given = append(given, n)
				}
			}
			has := func(n string) bool { return slices.Contains(given, n) }
			base := "kild db upgrade"
			if len(args) > 0 {
				base += " " + quoteArg(args[0])
			}
			if err := upgradeUsage(given, base, method); err != nil {
				return err
			}
			s, err := resolveService(cmd, firstArg(args))
			if err != nil {
				return err
			}
			if len(args) == 0 {
				base += " " + quoteArg(s.name)
			}
			u := &dbUpgrade{s: s, path: "/v1/databases/" + url.PathEscape(s.id) + "/upgrade", cmd: base, poll: poll, detach: detach, seen: map[string]bool{}}
			ctx := cmd.Context()
			switch {
			case has("image"):
				return u.rehearse(ctx, image, method, has("skip-rehearsal"))
			case has("run"):
				return u.run(ctx)
			case has("back"):
				return u.back(ctx, saveFirst)
			case has("stop"):
				return u.stop(ctx)
			case has("keep"):
				return u.keep(ctx)
			}
			if err := u.get(ctx, false); err != nil {
				return err
			}
			return u.status()
		},
	}
	f := c.Flags()
	f.StringVar(&image, "image", "", "rehearse the upgrade to this image on a copy, such as postgres:18")
	f.StringVar(&method, "method", "", "with --image: dump or pg_upgrade (default: Kild chooses by size, the setting pgupgrade.dump_max_bytes)")
	f.BoolVar(&run, "run", false, "do the upgrade that was rehearsed (asks first; writes stop meanwhile)")
	f.BoolVar(&skip, "skip-rehearsal", false, "with --image: upgrade at once, without trying it on a copy (says what that costs, asks first)")
	f.BoolVar(&back, "back", false, "go back to the old version and its data (says what would be missing, asks first)")
	f.BoolVar(&saveFirst, "save-first", false, "with --back: back up the newer data first")
	f.BoolVar(&stop, "stop", false, "end the rehearsal or upgrade that runs; what ran before goes on")
	f.BoolVar(&keep, "keep", false, "keep the new version for good: delete the old volume now (asks first)")
	f.BoolVar(&detach, "detach", false, "start it and don't follow it")
	f.DurationVar(&poll, "poll", 2*time.Second, "how often to check progress; env KILD_POLL")
	_ = c.RegisterFlagCompletionFunc("method", cobra.FixedCompletions([]string{"dump", "pg_upgrade"}, cobra.ShellCompDirectiveNoFileComp))
	return cli(clientFlags(c))
}
