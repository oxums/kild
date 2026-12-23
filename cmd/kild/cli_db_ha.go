package main

// kild db ha: a Postgres database as a group of several that fails over by
// itself (core/pgha, D360). One flag for each thing a person can do with one,
// as the API has one action. The server says what each would do, so the
// question names what this group loses, not a warning in general.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiHAOffer struct {
	Level    string `json:"level"`
	Replicas int    `json:"replicas"`
	Most     int    `json:"most"`
	Why      string `json:"why"`
}

type apiHAMember struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	NodeName string `json:"nodeName"`
	NodeGone bool   `json:"nodeGone"`
	Role     string `json:"role"`
	Sync     bool   `json:"sync"`
	State    string `json:"state"`
	LagBytes *int64 `json:"lagBytes"`
	OK       bool   `json:"ok"` // of a voter
}

type apiHAStep struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Message string `json:"message"`
}

type apiHAOp struct {
	Kind      string      `json:"kind"`
	Title     string      `json:"title"`
	To        string      `json:"to"`
	Steps     []apiHAStep `json:"steps"`
	StartedAt time.Time   `json:"startedAt"`
	Undoing   bool        `json:"undoing"`
	Trouble   string      `json:"trouble"`
	Error     *apiErr     `json:"error"`
}

type apiHAState struct {
	Enabled      bool          `json:"enabled"`
	Group        bool          `json:"group"`
	Offer        *apiHAOffer   `json:"offer"`
	Level        string        `json:"level"`
	Health       string        `json:"health"`
	Headline     string        `json:"headline"`
	Detail       string        `json:"detail"`
	WriteAddress string        `json:"writeAddress"`
	ReadAddress  string        `json:"readAddress"`
	Synchronous  bool          `json:"synchronous"`
	MaxLagBytes  int64         `json:"maxLagBytes"`
	Members      []apiHAMember `json:"members"`
	Voters       []apiHAMember `json:"voters"`
	Needed       int           `json:"needed"`
	Failover     *struct {
		At       time.Time `json:"at"`
		From, To string
	} `json:"failover"`
	Op     *apiHAOp `json:"op"`
	Last   *apiHAOp `json:"last"`
	Revert *struct {
		Allowed bool       `json:"allowed"`
		Until   *time.Time `json:"until"`
	} `json:"revert"`
	Improve string `json:"improve"`
}

type apiHAPart struct {
	NodeName string `json:"nodeName"`
}

type apiHAPlan struct {
	Level     string       `json:"level"`
	Members   []apiHAPart  `json:"members"`
	Voters    []apiHAPart  `json:"voters"`
	Image     string       `json:"image"`
	SizeBytes int64        `json:"sizeBytes"`
	Restarts  bool         `json:"restarts"`
	Findings  []apiHAFinds `json:"findings"`
}

type apiHAFinds struct {
	Code   string `json:"code"`
	What   string `json:"what"`
	Why    string `json:"why"`
	Fix    string `json:"fix"`
	Blocks bool   `json:"blocks"`
}

// haLevel says what a group survives, never more than that.
func haLevel(level string) string {
	switch level {
	case "automatic":
		return "fails over by itself"
	case "manual":
		return "survives the loss of a machine when somebody promotes the other member"
	case "process":
		return "survives a crashed process, not a dead machine"
	}
	return level
}

type dbHA struct {
	s      *service
	path   string
	cmd    string // the command as typed, up to the database's name
	poll   time.Duration
	detach bool
	st     apiHAState
	raw    json.RawMessage
}

func (h *dbHA) again(flags string) string { return h.cmd + " " + flags }

func (h *dbHA) get(ctx context.Context) error {
	var st apiHAState
	raw, err := bdo(ctx, h.s.c, http.MethodGet, h.path, nil, nil, &st)
	if err == nil {
		h.st, h.raw = st, raw
	}
	return err
}

func (h *dbHA) post(ctx context.Context, body map[string]any) (*apiHAPlan, error) {
	var out struct {
		Plan  *apiHAPlan      `json:"plan"`
		State json.RawMessage `json:"state"`
	}
	if _, err := bdo(ctx, h.s.c, http.MethodPost, h.path, nil, body, &out); err != nil {
		return nil, err
	}
	h.st, h.raw = apiHAState{}, out.State
	return out.Plan, json.Unmarshal(out.State, &h.st)
}

// act sends what may need a confirmation. The server is asked without one
// first: what is in the way comes before the question, and what it answers says what will happen.
func (h *dbHA) act(ctx context.Context, body map[string]any, retry string) error {
	_, err := h.post(ctx, body)
	var ce *cliError
	if errors.As(err, &ce) && ce.Code == "confirm_mismatch" {
		why, _, _ := strings.Cut(ce.Why, " Fix: ") // that fix is for API clients
		if err := typeName(h.s.name, why, h.again(retry+" --yes")); err != nil {
			return err
		}
		body["confirm"] = h.s.name
		_, err = h.post(ctx, body)
	}
	if err != nil {
		return err
	}
	if h.st.Op == nil && h.st.Last == nil { // nothing that takes time
		return h.status()
	}
	return h.follow(ctx)
}

func (h *dbHA) convert(ctx context.Context, body map[string]any, retry string) error {
	body["action"] = "plan"
	p, err := h.post(ctx, body)
	if err != nil {
		return err
	}
	if p == nil {
		return &cliError{What: "Unexpected answer from the server", Why: "It sent no plan.", Fix: "Check that the CLI and server versions match:", Cmd: "kild status", Code: "bad_response"}
	}
	var first *apiHAFinds
	blocks := 0
	for i, f := range p.Findings {
		if f.Blocks {
			if blocks++; first == nil {
				first = &p.Findings[i]
			}
		}
	}
	if !flagJSON {
		where := func(ps []apiHAPart) string {
			var names []string
			for _, x := range ps {
				names = append(names, x.NodeName)
			}
			return strings.Join(names, ", ")
		}
		stderr.brand("Make " + h.s.name + " highly available")
		stderr.step("level", gInfo, upperFirst(haLevel(p.Level)))
		stderr.step("data", gInfo, map[bool]string{true: "One copy", false: strconv.Itoa(len(p.Members)) + " copies"}[len(p.Members) == 1]+stderr.paint(rDim, stderr.dot()+where(p.Members)))
		if len(p.Voters) > 0 {
			stderr.step("voters", gInfo, strconv.Itoa(len(p.Voters))+stderr.paint(rDim, stderr.dot()+where(p.Voters)))
		}
		stderr.step("image", gInfo, p.Image)
		if p.SizeBytes > 0 && len(p.Members) > 1 {
			stderr.step("size", gInfo, sizeText(p.SizeBytes)+" to copy to each replica, while the database serves")
		}
		for _, f := range p.Findings {
			level := "info"
			if f.Blocks {
				level = "block"
			}
			printFinding(stderr, apiUpgradeFinding{Code: f.Code, Level: level, What: f.What, Why: f.Why, Fix: f.Fix})
		}
	}
	if first != nil {
		if flagJSON {
			_ = printRaw(h.raw)
			return &cliError{What: first.What, Why: first.Why, Fix: strings.TrimSpace(first.Fix + " Then:"), Cmd: h.again(retry), Code: first.Code}
		}
		return &cliError{What: "It can't be made highly available yet", Why: "In the way: " + plural(blocks, "thing") + ", marked " + stderr.glyph(gFail) + " above. Nothing was started or changed.", Fix: "Fix what is listed, then:", Cmd: h.again(retry), Code: first.Code}
	}
	body["action"] = "convert"
	return h.act(ctx, body, retry)
}

// follow prints each step as it ends, until the operation is over.
func (h *dbHA) follow(ctx context.Context) error {
	op := h.st.Op
	if h.detach && op != nil {
		if flagJSON {
			return printRaw(h.raw)
		}
		stderr.step("", gOK, op.Title+" started")
		stderr.note("", "See how far it is: "+h.cmd)
		return nil
	}
	var sp *spinner
	say := func(print func()) { // a line of its own, above the spinner
		if sp != nil {
			sp.end(gNone, "")
			sp = nil
		}
		if !flagJSON && print != nil {
			print()
		}
	}
	printed, undoing, began, step := 0, false, time.Now(), ""
	for h.st.Op != nil {
		op = h.st.Op
		for ; printed < len(op.Steps) && op.Steps[printed].State == "done"; printed++ {
			say(func() { stderr.step("step", gOK, op.Steps[printed].Title) })
		}
		if op.Undoing && !undoing {
			undoing = true
			say(func() { stderr.step("undo", gWarn, "A step did not work. Going back to what was") })
		}
		if !flagJSON {
			now := op.Title
			if undoing {
				now = "Going back"
			} else if printed < len(op.Steps) {
				now = op.Steps[printed].Title
				if m := op.Steps[printed].Message; m != "" {
					now += stderr.dot() + sanitize(m)
				}
			}
			if name, _, _ := strings.Cut(now, stderr.dot()); name != step {
				step, began = name, time.Now()
			}
			if op.Trouble != "" {
				now += stderr.dot() + sanitize(op.Trouble)
			}
			now += stderr.dot() + time.Since(began).Round(time.Second).String()
			if sp == nil {
				sp = stderr.spin("step", now)
			} else {
				sp.set(now)
			}
		}
		var err error
		select {
		case <-ctx.Done():
		case <-time.After(h.poll):
			err = h.get(ctx)
		}
		if ctx.Err() != nil || err != nil {
			say(nil)
			stderr.step("", gInfo, "Stopped following. It continues on the server. See how far it is: "+h.cmd)
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	say(nil)
	l := h.st.Last
	if op == nil || l != nil && !l.StartedAt.Equal(op.StartedAt) { // nothing that takes time was started, or it is another one's
		l = nil
	}
	if l != nil && !flagJSON {
		for ; printed < len(l.Steps) && l.Steps[printed].State == "done"; printed++ { // since the last look
			stderr.step("step", gOK, l.Steps[printed].Title)
		}
	}
	if l != nil && l.Error != nil {
		if flagJSON {
			_ = printRaw(h.raw)
		}
		return l.Error.cli(upperFirst(l.Title)+" did not work", "See where it stands:", h.cmd)
	}
	if !flagJSON && op != nil {
		stderr.step("", gOK, "Done"+stderr.paint(rDim, stderr.dot()+time.Since(op.StartedAt).Round(time.Second).String()))
	}
	return h.status()
}

// status prints what the database is, how each part does, and what to type next.
func (h *dbHA) status() error {
	if flagJSON {
		return printRaw(h.raw)
	}
	t, st := stdout, &h.st
	var rows [][2]string
	defer func() {
		if len(rows) > 0 {
			t.blank()
			t.panel("Next steps", t.cmdRows(rows))
		}
	}()
	if op := st.Op; op != nil {
		t.step("db", gActive, t.paint(rBold, h.s.name)+t.paint(rDim, t.dot()+op.Title))
		for _, s := range op.Steps {
			if s.State == "running" || s.State == "done" {
				t.step("step", bglyph(s.State), s.Title+t.paint(rDim, strings.TrimSuffix(t.dot()+sanitize(s.Message), t.dot())))
			}
		}
		if op.Trouble != "" {
			t.note("again", sanitize(op.Trouble))
		}
		return nil
	}
	if !st.Group {
		t.step("db", gInfo, t.paint(rBold, h.s.name)+t.paint(rDim, t.dot()+"a single Postgres"))
		if l := st.Last; l != nil && l.Error != nil {
			t.problem("error", l.Error.cli(upperFirst(l.Title)+" did not work", "Try again:", h.again("--convert")))
		}
		switch {
		case !st.Enabled:
			t.note("note", "High availability is turned off on this server (pgha.enabled).")
			rows = append(rows, [2]string{"kild config set pgha.enabled true", "turn it on"})
		case st.Offer != nil:
			t.step("offer", gNone, sanitize(st.Offer.Why))
			rows = append(rows, [2]string{h.again("--convert"), "make it highly available (shows the plan, asks first)"})
		}
		return nil
	}
	g := map[string]glyph{"ok": gOK, "degraded": gWarn, "unprotected": gWarn, "moving": gActive, "down": gFail}[st.Health]
	if st.Health == "unknown" {
		g = gInfo
	}
	t.step("db", g, t.paint(rBold, h.s.name)+t.paint(rDim, t.dot()+sanitize(st.Headline)))
	t.note("", sanitize(st.Detail))
	t.step("level", gNone, upperFirst(haLevel(st.Level)))
	if st.Synchronous {
		t.step("commits", gNone, "Wait for a replica, so a failover loses nothing that was acknowledged")
	} else {
		t.step("commits", gNone, "Don't wait for a replica: a failover may lose up to "+sizeText(st.MaxLagBytes)+", and what was written since that was measured")
	}
	t.step("writes", gNone, st.WriteAddress)
	t.step("reads", gNone, st.ReadAddress)
	t.blank()
	lines := make([][]string, 0, len(st.Members)+len(st.Voters))
	for _, m := range st.Members {
		state := m.State
		if m.NodeGone {
			state = "its machine does not answer"
		} else if m.Role != "primary" && m.LagBytes != nil && *m.LagBytes > 0 {
			state += ", lacks " + sizeText(*m.LagBytes)
		}
		role := m.Role
		if m.Sync {
			role += " (synchronous)"
		}
		lines = append(lines, []string{m.Name, role, m.NodeName, sanitize(state)})
	}
	for _, v := range st.Voters {
		lines = append(lines, []string{v.Name, "voter", v.NodeName, map[bool]string{true: "ok", false: "silent"}[v.OK]})
	}
	table(t, []string{"Part", "Role", "Machine", "State"}, lines)
	if f := st.Failover; f != nil {
		t.step("failover", gInfo, "The last one: "+f.From+" to "+f.To+", "+localMoment(f.At))
	}
	if l := st.Last; l != nil && l.Error != nil {
		t.problem("error", l.Error.cli(upperFirst(l.Title)+" did not work", "See the members' logs:", "kild logs "+quoteArg(h.s.name)))
	}
	if st.Health == "down" {
		rows = append(rows, [2]string{h.again("--promote"), "make another member the primary without the old one (says what may be lost)"})
	} else if len(st.Members) > 1 {
		rows = append(rows, [2]string{h.again("--switchover"), "another member becomes the primary; nothing is lost"})
	}
	if st.Improve != "" {
		t.step("better", gInfo, sanitize(st.Improve))
		rows = append(rows, [2]string{h.again("--convert"), "arrange it again for the machines there are now"})
	}
	if st.Revert != nil && st.Revert.Allowed && st.Health != "down" {
		until := "go back to a single Postgres"
		if st.Revert.Until != nil {
			until += ", until " + localMoment(*st.Revert.Until)
		}
		rows = append(rows, [2]string{h.again("--revert"), until})
	}
	return nil
}

var haActions = []string{"convert", "switchover", "promote", "revert"}

// haUsage finds flags that don't go together. given are the names of the flags on the command line.
func haUsage(given []string, base string) error {
	var acts []string
	for _, a := range haActions {
		if slices.Contains(given, a) {
			acts = append(acts, a)
		}
	}
	if len(acts) > 1 {
		return &cliError{What: "--" + strings.Join(acts, " and --") + " can't be used together", Why: "Each changes the group in its own way.", Fix: "Take one at a time:", Cmd: base + " --" + strings.Join(acts, "\n"+base+" --"), Code: "usage"}
	}
	if slices.Contains(given, "sync") && slices.Contains(given, "async") {
		return &cliError{What: "--sync and --async can't be used together", Why: "Either a commit waits for a replica or it does not.", Fix: "Take one:", Cmd: base + " --convert --sync\n" + base + " --convert --async", Code: "usage"}
	}
	for _, d := range []struct {
		flag, example, why string
		with               []string
	}{
		{"replicas", "--replicas 2", "It is how many copies there are besides the primary.", []string{"convert"}},
		{"sync", "--sync", "It has a commit wait for a replica.", []string{"convert"}},
		{"async", "--async", "It has a commit not wait for a replica.", []string{"convert"}},
		{"to", "--to <member>", "It names the member that becomes the primary.", []string{"switchover", "promote"}},
		{"machine-is-off", "--machine-is-off", "It says that you switched off the machine of the old primary.", []string{"promote"}},
		{"detach", "--detach", "Nothing is followed without something that takes time.", haActions},
	} {
		if slices.Contains(given, d.flag) && (len(acts) == 0 || !slices.Contains(d.with, acts[0])) {
			return &cliError{What: "--" + d.flag + " goes with --" + strings.Join(d.with, ", --") + " only", Why: d.why, Fix: "For example:", Cmd: base + " --" + d.with[0] + " " + d.example, Code: "usage"}
		}
	}
	return nil
}

func dbHACmd() *cobra.Command {
	var replicas int
	var to string
	var convert, sync, async, switchover, promote, off, revert, detach bool
	var poll time.Duration
	c := &cobra.Command{
		Use:   "ha [database]",
		Short: "Make a Postgres database highly available, and look after its group",
		Long: `Turns a Postgres database into a group of several on several machines, with one
address that always goes to the primary. With three machines it fails over by itself.
With two, one of them can't tell whether the other is dead or only out of reach, so
a person promotes. The data stays on its volume, and --revert goes back.

Without a flag it shows how the database or its group is and what to type next.
Ctrl+C stops following; what runs on the server continues.`,
		Example: `  kild db ha db
  kild db ha db --convert --replicas 2 --sync
  kild db ha db --switchover --to db-2
  kild db ha db --promote --machine-is-off
  kild db ha db --revert`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Only what is typed changes something: a KILD_PROMOTE in the environment does not.
			var given []string
			for _, n := range append([]string{"replicas", "sync", "async", "to", "machine-is-off", "detach"}, haActions...) {
				if f := cmd.Flags().Lookup(n); f.Changed && f.Value.String() != "false" {
					given = append(given, n)
				}
			}
			has := func(n string) bool { return slices.Contains(given, n) }
			base := "kild db ha"
			if len(args) > 0 {
				base += " " + quoteArg(args[0])
			}
			if err := haUsage(given, base); err != nil {
				return err
			}
			s, err := resolveService(cmd, firstArg(args))
			if err != nil {
				return err
			}
			if len(args) == 0 {
				base += " " + quoteArg(s.name)
			}
			h := &dbHA{s: s, path: "/v1/databases/" + url.PathEscape(s.id) + "/ha", cmd: base, poll: poll, detach: detach}
			ctx, body, retry := cmd.Context(), map[string]any{}, ""
			if has("to") {
				body["to"], retry = to, " --to "+quoteArg(to)
			}
			switch {
			case has("convert"):
				retry = "--convert"
				if has("replicas") {
					body["replicas"] = replicas
					retry += " --replicas " + strconv.Itoa(replicas)
				}
				if has("sync") || has("async") {
					body["synchronous"] = has("sync")
					retry += map[bool]string{true: " --sync", false: " --async"}[has("sync")]
				}
				return h.convert(ctx, body, retry)
			case has("switchover"):
				body["action"] = "switchover"
				return h.act(ctx, body, "--switchover"+retry)
			case has("promote"):
				body["action"], body["machineIsOff"] = "promote", has("machine-is-off")
				if has("machine-is-off") {
					retry += " --machine-is-off"
				}
				return h.act(ctx, body, "--promote"+retry)
			case has("revert"):
				body["action"] = "revert"
				return h.act(ctx, body, "--revert")
			}
			if err := h.get(ctx); err != nil {
				return err
			}
			return h.status()
		},
	}
	f := c.Flags()
	f.BoolVar(&convert, "convert", false, "make it a group, or arrange a group again for the machines there are now (shows the plan, asks first)")
	f.IntVar(&replicas, "replicas", 0, "with --convert: copies besides the primary (default: the setting pgha.replicas)")
	f.BoolVar(&sync, "sync", false, "with --convert: a commit waits for a replica, so a failover loses nothing")
	f.BoolVar(&async, "async", false, "with --convert: a commit does not wait for a replica")
	f.BoolVar(&switchover, "switchover", false, "make another member the primary, without losing anything (asks first)")
	f.BoolVar(&promote, "promote", false, "make another member the primary when the old one is gone (says what may be lost, asks first)")
	f.StringVar(&to, "to", "", "with --switchover or --promote: the member, such as db-2 (default: the one that is furthest)")
	f.BoolVar(&off, "machine-is-off", false, "with --promote: the machine of the old primary is switched off, you made sure of it")
	f.BoolVar(&revert, "revert", false, "make it a single Postgres again, with the primary's data (asks first)")
	f.BoolVar(&detach, "detach", false, "start it and don't follow it")
	f.DurationVar(&poll, "poll", 2*time.Second, "how often to check progress; env KILD_POLL")
	return cli(clientFlags(c))
}
