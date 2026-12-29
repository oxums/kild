package main

// kild issues: the errors in the services' logs, grouped (core/api
// ops_issues.go, D375). The dashboard calls the page Errors.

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

type apiIssueDeployment struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	CommitSha string `json:"commitSha"`
}

func (d *apiIssueDeployment) name() string {
	if len(d.CommitSha) >= 7 {
		return d.CommitSha[:7]
	}
	return oneLine(d.Title, 40)
}

type apiIssue struct {
	ID          string                 `json:"id"`
	ServiceName string                 `json:"serviceName"`
	EnvName     string                 `json:"environmentName"`
	Type        string                 `json:"type"`
	Message     string                 `json:"message"`
	Function    string                 `json:"function"`
	File        string                 `json:"file"`
	Line        int                    `json:"line"`
	Status      string                 `json:"status"`
	Count       int64                  `json:"count"`
	FirstSeen   time.Time              `json:"firstSeen"`
	LastSeen    time.Time              `json:"lastSeen"`
	IgnoreUntil *time.Time             `json:"ignoreUntil"`
	IgnoreLeft  int64                  `json:"ignoreLeft"`
	Assignee    *struct{ Name string } `json:"assignee"`
	FirstIn     *apiIssueDeployment    `json:"firstIn"`
	LastIn      *apiIssueDeployment    `json:"lastIn"`
	ResolvedIn  *apiIssueDeployment    `json:"resolvedIn"`
	ReturnedIn  *apiIssueDeployment    `json:"returnedIn"`
	Day         []float64              `json:"day"`
}

func (i *apiIssue) title(n int) string {
	if i.Type != "" && i.Message != "" {
		return oneLine(i.Type+": "+i.Message, n)
	}
	return oneLine(i.Type+i.Message, n)
}

func (i *apiIssue) place() string {
	at := i.File
	if at != "" && i.Line > 0 {
		at += ":" + strconv.Itoa(i.Line)
	}
	return oneLine(i.Function+" "+at, 120)
}

type apiIssueHealth struct {
	Enabled bool                     `json:"enabled"`
	OffBy   string                   `json:"offBy"`
	Dropped uint64                   `json:"dropped"`
	Problem *struct{ Reason string } `json:"problem"`
}

func (h apiIssueHealth) say(project, env string) {
	switch {
	case h.OffBy == "issues.enabled":
		stderr.step("off", gWarn, "Errors are not grouped on this server. An admin turns it on: kild config set issues.enabled true")
	case h.OffBy != "" && env != "":
		stderr.step("off", gWarn, "Errors are not grouped in this environment. Turn it on: kild config set "+h.OffBy+" true --scope environment --id "+env)
	case h.OffBy != "":
		stderr.step("off", gWarn, "Errors are not grouped in this project. Turn it on: kild config set "+h.OffBy+" true --scope project --id "+project)
	}
	if h.Problem != nil {
		stderr.step("problem", gWarn, oneLine(h.Problem.Reason, 600))
	}
	if h.Dropped > 0 {
		stderr.step("skipped", gWarn, fmt.Sprintf("%d log lines came faster than they could be read for errors (issues.queue.max)", h.Dropped))
	}
}

func issuePath(project, id, rest string) string {
	p := "/v1/projects/" + url.PathEscape(project) + "/issues"
	if id != "" {
		p += "/" + url.PathEscape(id)
	}
	return p + rest
}

// issueArgs are the project and the ids a verb is about.
func issueArgs(cmd *cobra.Command, args []string) (*scope, apiProject, error) {
	s, err := newScope(cmd)
	if err != nil {
		return nil, apiProject{}, err
	}
	for _, id := range args {
		if !strings.HasPrefix(id, "iss_") {
			return nil, apiProject{}, &cliError{What: oneLine(id, 60) + " is not the id of an error", Why: "Ids start with iss_.", Fix: "List them with:", Cmd: "kild issues", Code: "usage"}
		}
	}
	p, err := s.project("")
	return s, p, err
}

func (s *scope) changeIssues(ctx context.Context, p apiProject, ids []string, change map[string]any) error {
	var raw json.RawMessage
	if err := s.c.do(ctx, http.MethodPost, issuePath(p.ID, "", "/bulk"), nil, map[string]any{"ids": ids, "change": change}, &raw); err != nil {
		return err
	}
	var list []apiIssue
	if done, err := rawOut(raw, &list); done || err != nil {
		return err
	}
	for _, i := range list {
		say := i.Status
		switch {
		case i.Status == "resolved" && i.ResolvedIn != nil:
			say = "resolved in " + i.ResolvedIn.name() + ". It comes back if a newer deployment still has it"
		case i.Status == "resolved":
			say = "resolved. It comes back if it occurs again"
		case i.Status == "ignored" && i.IgnoreLeft > 0:
			say = fmt.Sprintf("ignored until it occurred %d times more", i.IgnoreLeft)
		case i.Status == "ignored" && i.IgnoreUntil != nil:
			say = "ignored until " + i.IgnoreUntil.Local().Format("Mon Jan 2 15:04")
		}
		if i.Assignee != nil {
			say += stdout.dot() + "assigned to " + oneLine(i.Assignee.Name, 60)
		}
		stdout.step(i.ID, gOK, i.title(80)+stdout.dot()+say)
	}
	return nil
}

func init() {
	var service, status, deployment, search, sort, assignee, kind string
	var limit int
	cmd := &cobra.Command{
		Use: "issues", Aliases: []string{"errors", "issue"},
		Short: "Errors in your services' logs, grouped and counted",
		Long: "Kild finds stack traces and errors in what your services print, joins their lines and counts equal ones as one. " +
			"This lists them for the attached project: what is open, how often it occurs and which deployment brought it.",
		Example: `  kild issues
  kild issues --service api --status all
  kild issues --deployment dep_01jx  # what occurred in this deployment
  kild issues show iss_01jx
  kild issues resolve iss_01jx`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			q := url.Values{"status": {status}, "sort": {map[string]string{"last": "last", "count": "count", "": "last"}[sort]}}
			var p apiProject
			where := ""
			switch {
			case service != "":
				var r treeRes
				var e apiEnv
				if p, e, r, err = s.service(service); err == nil {
					q.Set("service", r.ID)
					q.Set("environment", e.ID) // grouping can be off in it alone
					where = e.Name + "/" + r.Name
				}
			case flagStr(cmd, "env") != "":
				var e apiEnv
				if p, e, err = s.env(""); err == nil {
					q.Set("environment", e.ID)
					where = e.Name
				}
			default:
				p, err = s.project("")
			}
			if err != nil {
				return err
			}
			if q.Get("sort") == "" {
				return &cliError{What: "--sort takes last or count", Why: "last shows what was seen last first, count what occurs most.", Fix: "For example:", Cmd: "kild issues --sort count", Code: "usage"}
			}
			for k, v := range map[string]string{"deployment": deployment, "kind": kind, "q": search, "assignee": assignee} {
				if v != "" {
					q.Set(k, v)
				}
			}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, issuePath(p.ID, "", ""), q, nil, &raw); err != nil {
				return err
			}
			var pg struct {
				Items  []apiIssue `json:"items"`
				Next   string     `json:"next"`
				Counts struct{ Open, Resolved, Ignored int64 }
				apiIssueHealth
			}
			if done, err := rawOut(raw, &pg); done || err != nil {
				return err
			}
			pg.say(p.ID, q.Get("environment"))
			if len(pg.Items) == 0 {
				if pg.Enabled {
					what := "No " + status + " errors"
					if status == "all" {
						what = "No errors"
					}
					if where != "" {
						what += " in " + where
					}
					stdout.step("errors", gOK, what+". Kild reads what your services print and groups stack traces here")
				}
				return nil
			}
			rows := make([][]string, 0, len(pg.Items))
			for _, i := range pg.Items {
				since := ago(i.FirstSeen)
				if i.FirstIn != nil {
					since += " in " + i.FirstIn.name()
				}
				rows = append(rows, []string{i.ID, i.title(60), i.EnvName + "/" + i.ServiceName, spark(stdout, i.Day), strconv.FormatInt(i.Count, 10), ago(i.LastSeen), since})
			}
			table(stdout, []string{"ID", "ERROR", "SERVICE", "LAST DAY", "COUNT", "LAST SEEN", "FIRST SEEN"}, rows)
			more := ""
			if pg.Next != "" {
				more = stdout.dot() + "more: --limit, or --json with the API's cursor"
			}
			stdout.note("", fmt.Sprintf("%d open, %d resolved, %d ignored%s", pg.Counts.Open, pg.Counts.Resolved, pg.Counts.Ignored, more))
			return nil
		}}
	cmd.Flags().StringVarP(&service, "service", "s", "", "only this service: name, env/name or id")
	cmd.Flags().StringVar(&status, "status", "open", "open, resolved, ignored or all")
	cmd.Flags().StringVar(&deployment, "deployment", "", "only errors that occurred in this deployment (id)")
	cmd.Flags().StringVarP(&search, "query", "q", "", "text in the type, the message, the file or the function")
	cmd.Flags().StringVar(&kind, "kind", "", "log (the logs have it), sdk (only SDKs reported it) or noise (browser extensions, scripts from other sites)")
	cmd.Flags().StringVar(&assignee, "assignee", "", "a user id, or me")
	cmd.Flags().StringVar(&sort, "sort", "last", "last (seen last first) or count (most occurrences first)")
	cmd.Flags().IntVarP(&limit, "limit", "n", 0, "how many (default: issues.page.size)")
	envRefFlags(cmd)

	show := &cobra.Command{Use: "show <id>", Short: "One error: its newest stack trace, where it came from and what Kild knows about it", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, issuePath(p.ID, args[0], ""), nil, nil, &raw); err != nil {
				return err
			}
			var i struct {
				apiIssue
				Trace *struct {
					Exceptions []struct {
						Type, Message string
						Frames        []struct {
							App      bool
							Text     string
							Line     int
							NoMap    string
							Code     []string
							CodeLine int
						}
					}
				}
				Latest *struct {
					Text, Replica, TraceID string
					Report                 *struct{ Page, Browser, OS, Release string }
				}
				Hint *struct {
					Title, Why string
					Steps      []struct{ Text, Command string }
				}
				Deployments []struct {
					apiIssueDeployment
					Count int64
				}
			}
			if done, err := rawOut(raw, &i); done || err != nil {
				return err
			}
			stdout.printf("%s  %s\n", stdout.paint(rBold, i.title(300)), stdout.paint(rDim, i.ID))
			g := map[string]glyph{"open": gFail, "resolved": gOK, "ignored": gInfo}[i.Status]
			stdout.step("state", g, i.Status+stdout.dot()+i.EnvName+"/"+i.ServiceName)
			stdout.step("seen", gNone, fmt.Sprintf("%d times%sfirst %s%slast %s", i.Count, stdout.dot(), ago(i.FirstSeen), stdout.dot(), ago(i.LastSeen)))
			for _, d := range []struct {
				label string
				in    *apiIssueDeployment
			}{{"brought by", i.FirstIn}, {"resolved in", i.ResolvedIn}, {"back in", i.ReturnedIn}, {"last in", i.LastIn}} {
				if d.in != nil {
					stdout.step(d.label, gNone, d.in.name()+stdout.paint(rDim, stdout.dot()+d.in.ID))
				}
			}
			if i.Assignee != nil {
				stdout.step("assigned", gNone, oneLine(i.Assignee.Name, 60))
			}
			if at := i.place(); at != "" {
				stdout.step("at", gNone, at)
			}
			if i.Latest != nil && i.Latest.Report != nil {
				r := i.Latest.Report
				for _, x := range [][2]string{{"page", r.Page}, {"browser", strings.TrimSpace(r.Browser + " " + r.OS)}, {"release", r.Release}} {
					if x[1] != "" {
						stdout.step(x[0], gNone, oneLine(x[1], 300))
					}
				}
			}
			if i.Hint != nil {
				stdout.step("why", gInfo, oneLine(i.Hint.Title+". "+i.Hint.Why, 600))
				for _, st := range i.Hint.Steps {
					stdout.step("", gNone, oneLine(st.Text, 300))
					if st.Command != "" {
						stdout.note("", oneLine(st.Command, 300))
					}
				}
			}
			if i.Trace == nil {
				return nil
			}
			stdout.blank()
			code, reasons := false, []string{}
			for _, e := range i.Trace.Exceptions {
				stdout.printf("%s\n", stdout.paint(rBold, plainText(strings.Trim(e.Type+": "+e.Message, ": "))))
				lib := 0
				rest := func() {
					if lib > 0 {
						stdout.printf("%s\n", stdout.paint(rDim, "    … "+plural(lib, "line")+" of libraries"))
					}
					lib = 0
				}
				for _, f := range e.Frames {
					if !f.App {
						lib++
						continue
					}
					rest()
					stdout.printf("%s\n", plainText(f.Text))
					if f.NoMap != "" && !slices.Contains(reasons, f.NoMap) {
						reasons = append(reasons, f.NoMap)
					}
					if len(f.Code) > 0 && !code { // of the first place in the app's own code
						code = true
						for k, l := range f.Code {
							mark := " "
							if f.CodeLine+k == f.Line {
								mark = ">"
							}
							stdout.printf("%s\n", stdout.paint(rDim, fmt.Sprintf("  %s %5d  %s", mark, f.CodeLine+k, oneLine(l, 200))))
						}
					}
				}
				rest()
			}
			if len(reasons) > 0 {
				stdout.note("", "Some places are of the built files, because of their source maps: "+oneLine(strings.Join(reasons, ", "), 100)+". What Kild has: kild issues sourcemaps list")
			}
			return nil
		}}

	var next bool
	resolve := &cobra.Command{Use: "resolve <id>...", Short: "Mark errors as fixed: they come back when a newer deployment still has them",
		Example: "  kild issues resolve iss_01jx\n  kild issues resolve iss_01jx --next   # the fix is not deployed yet", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			in := "running"
			if next {
				in = "next"
			}
			return s.changeIssues(cmd.Context(), p, args, map[string]any{"status": "resolved", "resolvedIn": in})
		}}
	resolve.Flags().BoolVar(&next, "next", false, "the fix comes with the next deployment (default: it is live)")

	var times int64
	var during time.Duration
	ignore := &cobra.Command{Use: "ignore <id>...", Short: "Stop listing errors as open: forever, for a time, or until they occur more often",
		Example: "  kild issues ignore iss_01jx\n  kild issues ignore iss_01jx --for 24h\n  kild issues ignore iss_01jx --times 100", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			change := map[string]any{"status": "ignored"}
			if times < 0 || during < 0 {
				return &cliError{What: "--times and --for take something above zero", Fix: "For example:", Cmd: "kild issues ignore " + oneLine(args[0], 40) + " --for 24h", Code: "usage"}
			}
			if times > 0 {
				change["ignoreCount"] = times
			}
			if during > 0 {
				change["ignoreUntil"] = time.Now().Add(during)
			}
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			return s.changeIssues(cmd.Context(), p, args, change)
		}}
	ignore.Flags().Int64Var(&times, "times", 0, "until it occurred this many times more")
	ignore.Flags().DurationVar(&during, "for", 0, "for this long, such as 24h")

	reopen := &cobra.Command{Use: "reopen <id>...", Short: "List resolved or ignored errors as open again", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			return s.changeIssues(cmd.Context(), p, args, map[string]any{"status": "open"})
		}}

	var to string
	assign := &cobra.Command{Use: "assign <id>...", Short: "Give errors to somebody (default: you)", Example: "  kild issues assign iss_01jx\n  kild issues assign iss_01jx --to usr_01jx\n  kild issues assign iss_01jx --to nobody", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			who := to
			if who == "nobody" {
				who = ""
			} else if strings.Contains(who, "@") {
				var pr struct{ WorkspaceID string }
				if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(p.ID), nil, nil, &pr); err != nil {
					return err
				}
				var ms []struct{ UserID, Email string }
				for _, base := range []string{"/v1/projects/" + url.PathEscape(p.ID), "/v1/workspaces/" + url.PathEscape(pr.WorkspaceID)} {
					var part []struct{ UserID, Email string }
					if err := s.c.do(cmd.Context(), http.MethodGet, base+"/members", nil, nil, &part); err != nil {
						return err
					}
					ms = append(ms, part...)
				}
				for _, m := range ms {
					if strings.EqualFold(m.Email, who) {
						who = m.UserID
					}
				}
				if who == to {
					return &cliError{What: oneLine(to, 80) + " is not a member of this project or its workspace", Why: "Only somebody who may see the project can be assigned.", Fix: "Add them first, or pick somebody else. Who is there:", Cmd: "kild members", Code: "not_a_member"}
				}
			}
			return s.changeIssues(cmd.Context(), p, args, map[string]any{"assignee": who})
		}}
	assign.Flags().StringVar(&to, "to", "me", "me, nobody, a member's mail address or a user id")

	del := &cobra.Command{Use: "delete <id>...", Aliases: []string{"rm"}, Short: "Delete errors with their count and history (if they occur again they are new)", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			what, name := "deleting "+plural(len(args), "error")+" with its history", args[0]
			if len(args) > 1 {
				name = "delete"
			}
			if err := confirmDanger(what, name, "kild issues delete "+strings.Join(args, " ")); err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, issuePath(p.ID, "", "/bulk"), nil, map[string]any{"ids": args, "delete": true, "confirm": true}, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]any{"deleted": args})
			}
			stdout.step("deleted", gOK, plural(len(args), "error"))
			return nil
		}}

	merge := &cobra.Command{Use: "merge <id> <other id>...", Short: "Make several errors of one service one: the first stays (can't be undone)", Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			if err := confirmDanger("merging "+plural(len(args), "error")+" into "+args[0], "merge", "kild issues merge "+strings.Join(args, " ")); err != nil {
				return err
			}
			return s.shapeIssue(cmd.Context(), p, args[0], "/merge", map[string]any{"from": args[1:]})
		}}
	split := &cobra.Command{Use: "split <id>", Short: "These are different: tell an error's occurrences apart by one more stack frame", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := issueArgs(cmd, args)
			if err != nil {
				return err
			}
			return s.shapeIssue(cmd.Context(), p, args[0], "/split", nil)
		}}

	for _, c := range []*cobra.Command{show, resolve, ignore, reopen, assign, del, merge, split, issueKeyCmd()} {
		envRefFlags(c)
		cmd.AddCommand(verb(c))
	}
	cmd.AddCommand(issueMapsCmd())
	root.AddCommand(cli(clientFlags(cmd)))
}

func (s *scope) shapeIssue(ctx context.Context, p apiProject, id, what string, body any) error {
	var raw json.RawMessage
	if err := s.c.do(ctx, http.MethodPost, issuePath(p.ID, id, what), nil, body, &raw); err != nil {
		return err
	}
	var i apiIssue
	if done, err := rawOut(raw, &i); done || err != nil {
		return err
	}
	if i.ID == "" {
		return errors.New("the server answered without the error; list them with kild issues")
	}
	say := "New occurrences that differ are listed on their own from now on"
	if what == "/merge" {
		say = fmt.Sprintf("One error now, seen %d times", i.Count)
	}
	stdout.step(i.ID, gOK, i.title(80)+stdout.dot()+say)
	return nil
}
