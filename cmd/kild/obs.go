package main

// kild traces, kild monitors, kild otel: P2 observability from the terminal
// (core/api/ops_traces.go, ops_monitors.go).

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cliTrace struct {
	TraceID, RootName, Service, ResourceID string
	StartMs, DurationUs                    int64
	Spans                                  int
	Error                                  bool
	Services                               []string
	Run                                    *cliTraceRun
}

// cliTraceRun is the run of a workflow that a trace shows.
type cliTraceRun struct {
	ID, Workflow, Status string
	Running              bool
}

type cliSpan struct {
	SpanID, ParentSpanID, Name, Service, Kind, StatusMessage string
	StartUs, DurationUs                                      int64
	Error, Running                                           bool
	Attributes                                               map[string]string
}

func usDur(us int64) string {
	switch {
	case us < 1000:
		return fmt.Sprintf("%dµs", us)
	case us < 1_000_000:
		return fmt.Sprintf("%.1fms", float64(us)/1000)
	}
	if us >= 60e6 { // runs of workflows last hours and days
		return workflowTime(time.Duration(us) * time.Microsecond)
	}
	return fmt.Sprintf("%.2fs", float64(us)/1e6)
}

// waterfall orders spans depth-first under their parents (orphans as roots) with their depth.
func waterfall(spans []cliSpan) ([]cliSpan, []int) {
	ids := map[string]bool{}
	for _, s := range spans {
		ids[s.SpanID] = true
	}
	kids := map[string][]cliSpan{}
	for _, s := range spans {
		p := s.ParentSpanID
		if !ids[p] {
			p = ""
		}
		kids[p] = append(kids[p], s)
	}
	var out []cliSpan
	var depth []int
	var walk func(id string, d int)
	walk = func(id string, d int) {
		k := kids[id]
		sort.SliceStable(k, func(i, j int) bool { return k[i].StartUs < k[j].StartUs })
		for _, s := range k {
			out, depth = append(out, s), append(depth, d)
			if s.SpanID != "" && s.SpanID != id {
				walk(s.SpanID, d+1)
			}
		}
	}
	walk("", 0)
	return out, depth
}

func init() {
	var project, q, since, minDur, workflow string
	var errorsOnly bool
	var limit int
	traces := &cobra.Command{
		Use:   "traces [service]",
		Short: "Search traces: requests of your services, and runs of workflows",
		Long: `Traces come from OpenTelemetry SDKs in your services: every deployment gets
OTEL_EXPORTER_OTLP_ENDPOINT and the other OTEL_* variables, so an instrumented app
reports with no setup. Every run of a durable workflow is a trace too, without
OpenTelemetry in the app. The filter is Kild's syntax over spans: name=GET,
@http.route=/orders, status=error, kind=server, or words in the span name.`,
		Example: `  kild traces                         # recent traces of the linked project
  kild traces web --errors --since 6h
  kild traces -q '@http.route=/orders' --min 250ms
  kild traces --workflow order        # its runs, also those in progress; '*' for all workflows
  kild traces show 4bf92f3577b34da6a3ce929d0e0e4736`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			pid, err := linkedProject(project)
			if err != nil {
				return err
			}
			v := url.Values{"q": {q}, "limit": {strconv.Itoa(limit)}}
			if len(args) == 1 {
				s, err := resolveService(cmd, args[0])
				if err != nil {
					return err
				}
				v.Set("service", s.id)
			}
			if workflow != "" {
				v.Set("workflow", workflow)
			}
			if errorsOnly {
				v.Set("errors", "true")
			}
			if minDur != "" {
				d, err := time.ParseDuration(minDur)
				if err != nil {
					return &cliError{What: "Bad --min " + minDur, Why: err.Error(), Fix: "Use a Go duration:", Cmd: "--min 250ms", Code: "usage"}
				}
				v.Set("minDurationMs", strconv.FormatInt(d.Milliseconds(), 10))
			}
			if since != "" {
				d, err := time.ParseDuration(since)
				if err != nil {
					return &cliError{What: "Bad --since " + since, Why: err.Error(), Fix: "Use a Go duration:", Cmd: "--since 6h", Code: "usage"}
				}
				v.Set("start", strconv.FormatInt(time.Now().Add(-d).UnixMilli(), 10))
			}
			var out struct{ Items []cliTrace }
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(pid)+"/traces", v, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Items)
			}
			if len(out.Items) == 0 {
				stdout.step("traces", gInfo, "No traces match. Instrument a service with an OpenTelemetry SDK and redeploy it; to send from your machine:")
				stdout.printf("%s   %s\n", stdout.label(""), stdout.paint(rAccent, "kild otel <service>"))
				return nil
			}
			for _, t := range out.Items {
				g := gOK
				if t.Error {
					g = gFail
				}
				run := ""
				if t.Run != nil {
					run = stdout.dot() + "run " + t.Run.ID
					if t.Run.Running {
						g, run = gInfo, stdout.dot()+t.Run.Status+run
					}
				}
				stdout.step(time.UnixMilli(t.StartMs).Local().Format("15:04:05"), g, fmt.Sprintf("%-9s %s", usDur(t.DurationUs), stdout.paint(rBold, t.RootName))+
					stdout.paint(rDim, stdout.dot()+strings.Join(t.Services, ",")+stdout.dot()+strconv.Itoa(t.Spans)+" spans"+run+stdout.dot()+t.TraceID))
			}
			return nil
		}}
	f := traces.Flags()
	f.StringVar(&project, "project", "", "project id (default: the linked project)")
	f.StringVarP(&q, "query", "q", "", "span filter, e.g. '@http.route=/orders status=error'")
	f.StringVar(&workflow, "workflow", "", "only runs of this workflow ('*' for all workflows)")
	f.BoolVar(&errorsOnly, "errors", false, "only traces with a failed span")
	f.StringVar(&minDur, "min", "", "only traces with a span at least this long, e.g. 250ms")
	f.StringVar(&since, "since", "", "how far back, e.g. 6h (default: traces.search.default_range)")
	f.IntVar(&limit, "limit", 30, "most traces")

	show := &cobra.Command{Use: "show <trace id>", Short: "A trace as a waterfall", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			pid, err := linkedProject(project)
			if err != nil {
				return err
			}
			var out struct{ Spans []cliSpan }
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(pid)+"/traces/"+url.PathEscape(args[0]), nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Spans)
			}
			spans, depth := waterfall(out.Spans)
			t0, t1 := spans[0].StartUs, int64(0)
			for _, s := range spans {
				t0, t1 = min(t0, s.StartUs), max(t1, s.StartUs+s.DurationUs)
			}
			const width = 32
			total := max(t1-t0, 1)
			for i, s := range spans {
				from := int((s.StartUs - t0) * width / total)
				n := max(int(s.DurationUs*width/total), 1)
				bar := strings.Repeat(" ", from) + strings.Repeat("█", min(n, width-from))
				g := gOK
				if s.Error {
					g = gFail
				}
				name := strings.Repeat("  ", depth[i]) + s.Name
				line := fmt.Sprintf("%-40.40s %-9s %s", name, usDur(s.DurationUs), stdout.paint(map[bool]role{true: rRed, false: rAccent}[s.Error], fmt.Sprintf("%-*s", width, bar)))
				if s.Running {
					line += stdout.paint(rDim, stdout.dot()+"goes on")
				}
				if s.Error && s.StatusMessage != "" {
					line += stdout.paint(rDim, stdout.dot()+s.StatusMessage)
				}
				stdout.step(s.Service, g, line)
			}
			return nil
		}}
	show.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
	traces.AddCommand(show)
	root.AddCommand(cli(clientFlags(traces)))

	var otelProject string
	otel := &cobra.Command{Use: "otel [service]", Short: "OTEL_* variables to send telemetry as a service from your machine",
		Long: `Prints the OpenTelemetry variables (with the service's ingest token) as shell exports.
Deployments get them automatically; use this to run the app locally and still see its
traces, logs and metrics in Kild. Set telemetry.otlp.public_endpoint if the server's
OTLP port is behind a proxy.`,
		Example: `  eval "$(kild otel web)" && go run .`,
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) == 1 {
				arg = args[0]
			}
			s, err := resolveService(cmd, arg)
			if err != nil {
				return err
			}
			var out struct {
				Endpoint string
				Enabled  bool
				Env      map[string]string
			}
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/resources/"+url.PathEscape(s.id)+"/otlp", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if !out.Enabled {
				return &cliError{What: "The OTLP receiver is off", Why: "telemetry.otlp.enabled is false, or telemetry.otlp.http_listen is empty, on this server.",
					Fix: "Turn it on and restart Kild:", Cmd: "kild config set telemetry.otlp.enabled true", Code: "otlp_off"}
			}
			keys := make([]string, 0, len(out.Env))
			for k := range out.Env {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Printf("export %s=%s\n", k, shellQuote(out.Env[k]))
			}
			return nil
		}}
	otel.Flags().StringVar(&otelProject, "project", "", "unused: the service decides the project")
	_ = otel.Flags().MarkHidden("project")
	root.AddCommand(cli(clientFlags(otel)))

	initMonitorsCLI()
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func alertGlyph(st *alertState) glyph {
	if st == nil {
		return gInfo
	}
	switch st.State {
	case alertFiring, alertResolving:
		return gFail
	case alertPending:
		return gWarn
	case alertPaused:
		return gNone
	}
	return gOK
}

func initMonitorsCLI() {
	var project string
	mons := &cobra.Command{
		Use:     "monitors",
		Aliases: []string{"monitor", "alerts"},
		Short:   "Monitors and alerts: states, acknowledge, silence, test",
		Long: `Monitors watch metrics, log volume, missing data and HTTP uptime. An alert is
pending until its condition held for 'for', fires, and resolves once the value passes
the recovery threshold (and keep-firing-for ran out). Acknowledge to stop repeat
notifications; silence to mute it for a while. Create and edit monitors in the
dashboard or through POST /v1/projects/{id}/monitors.`,
		Example: `  kild monitors
  kild monitors ack "API errors"
  kild monitors silence "API errors" --for 2h
  kild monitors test "API errors"
  kild monitors history "API errors"`,
		Args: cobra.NoArgs,
	}
	list := func(cmd *cobra.Command) (*apiClient, string, []*monitor, error) {
		c, err := newClient(cmd, true)
		if err != nil {
			return nil, "", nil, err
		}
		pid, err := linkedProject(project)
		if err != nil {
			return nil, "", nil, err
		}
		var out struct{ Items []*monitor }
		err = c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(pid)+"/monitors", nil, nil, &out)
		return c, pid, out.Items, err
	}
	resolve := func(cmd *cobra.Command, arg string) (*apiClient, string, *monitor, error) {
		c, pid, ms, err := list(cmd)
		if err != nil {
			return nil, "", nil, err
		}
		m, err := match("monitor", arg, ms, func(m *monitor) string { return m.ID }, func(m *monitor) string { return m.Name })
		return c, pid, m, err
	}
	path := func(pid string, m *monitor, rest string) string {
		return "/v1/projects/" + url.PathEscape(pid) + "/monitors/" + url.PathEscape(m.ID) + rest
	}
	mons.RunE = func(cmd *cobra.Command, _ []string) error {
		_, _, ms, err := list(cmd)
		if err != nil {
			return err
		}
		if flagJSON {
			return printJSON(ms)
		}
		if len(ms) == 0 {
			stdout.step("monitors", gInfo, "No monitors in this project yet. Add one in the dashboard (Monitors → New monitor).")
			return nil
		}
		for _, m := range ms {
			state := m.State.State
			facts := []string{m.Kind, state + " " + ago(m.State.Since)}
			if m.State.AckBy != "" {
				facts = append(facts, "acknowledged")
			}
			if time.Now().Before(m.State.SilencedUntil) {
				facts = append(facts, "silenced until "+m.State.SilencedUntil.Local().Format("Jan 2 15:04"))
			}
			stdout.step("", alertGlyph(m.State), stdout.paint(rBold, m.Name)+stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot())))
			if m.State.Message != "" || m.State.Error != "" {
				stdout.step("", gNone, stdout.paint(rDim, strings.TrimSpace(m.State.Message+" "+m.State.Error)))
			}
		}
		return nil
	}
	act := func(use, short, method, rest string, body func() any) *cobra.Command {
		return &cobra.Command{Use: use + " <monitor>", Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, pid, m, err := resolve(cmd, args[0])
				if err != nil {
					return err
				}
				var b any
				if body != nil {
					if b = body(); b == nil {
						return &cliError{What: "Bad --for", Why: "It must be a positive duration.", Fix: "For example:", Cmd: "kild monitors silence \"" + m.Name + "\" --for 2h", Code: "usage"}
					}
				}
				var st alertState
				if err := c.do(cmd.Context(), method, path(pid, m, rest), nil, b, &st); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(st)
				}
				stdout.step("monitors", gOK, short+": "+stdout.paint(rBold, m.Name)+stdout.paint(rDim, stdout.dot()+st.State))
				return nil
			}}
	}
	var silenceFor time.Duration
	silence := act("silence", "Silenced", http.MethodPost, "/silence", func() any {
		if silenceFor <= 0 {
			return nil
		}
		return map[string]int{"durationSeconds": int(silenceFor.Seconds())}
	})
	silence.Flags().DurationVar(&silenceFor, "for", time.Hour, "how long")
	mons.AddCommand(act("ack", "Acknowledged", http.MethodPost, "/ack", nil), act("unack", "Acknowledgement removed", http.MethodDelete, "/ack", nil),
		silence, act("unsilence", "Silence ended", http.MethodDelete, "/silence", nil))

	addCronMonitorCLI(mons, resolve, path) // runs, ping-url (cli_cronmon.go)

	mons.AddCommand(&cobra.Command{Use: "test <monitor>", Short: "Evaluate a monitor now and show what it sees", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, pid, m, err := resolve(cmd, args[0])
			if err != nil {
				return err
			}
			var r checkResult
			if err := c.do(cmd.Context(), http.MethodPost, path(pid, m, "/test"), nil, struct{}{}, &r); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(r)
			}
			g, verdict := gOK, "would not fire"
			if r.Breach {
				g, verdict = gFail, "condition met"
			}
			if r.Error != "" {
				g, verdict = gWarn, r.Error
			}
			stdout.step(m.Name, g, verdict+stdout.paint(rDim, stdout.dot()+r.Message))
			return nil
		}})

	mons.AddCommand(&cobra.Command{Use: "history <monitor>", Short: "State changes, acknowledgements and silences", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, pid, m, err := resolve(cmd, args[0])
			if err != nil {
				return err
			}
			var out struct{ Items []*alertEvent }
			if err := c.do(cmd.Context(), http.MethodGet, path(pid, m, "/history"), url.Values{"limit": {"50"}}, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Items)
			}
			for _, e := range out.Items {
				text := e.Kind
				if e.Kind == "state" {
					text = e.From + " → " + e.To
				}
				stdout.step(e.Time.Local().Format("Jan 2 15:04:05"), gInfo, text+stdout.paint(rDim, stdout.dot()+e.Message))
			}
			return nil
		}})

	mons.AddCommand(&cobra.Command{Use: "delete <monitor>", Aliases: []string{"rm"}, Short: "Delete a monitor and its alert history (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, pid, m, err := resolve(cmd, args[0])
			if err != nil {
				return err
			}
			if !flagYes {
				if !interactive() {
					return &cliError{What: "Deleting a monitor needs confirmation", Why: "Its alert history goes too, and there is no terminal to ask in.",
						Fix: "Confirm with --yes, or pause it instead in the dashboard:", Cmd: "kild monitors delete " + m.ID + " --yes", Code: "confirmation_required"}
				}
				ok, err := confirm("delete", fmt.Sprintf("Delete monitor %s and its alert history?", m.Name), false)
				if err != nil || !ok {
					return err
				}
			}
			if err := c.do(cmd.Context(), http.MethodDelete, path(pid, m, ""), url.Values{"confirm": {m.Name}}, nil, nil); err != nil {
				return err
			}
			stdout.step("monitors", gOK, "Deleted "+stdout.paint(rBold, m.Name))
			return nil
		}})
	for _, sub := range append(mons.Commands(), mons) {
		sub.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
	}
	root.AddCommand(cli(clientFlags(mons)))
}
