package main

// kild inspector [service] | show | curl | replay | record | stop | urls: the
// CLI side of the webhook inspector (core/api/ops_inspector.go, D210, D275 to
// D278). A replay to your machine (--to http://localhost:3000) is sent by
// the CLI itself, so it needs no tunnel.

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiCaptureRule struct {
	Path      string `json:"path"`
	KeepCount int    `json:"keepCount,omitempty"`
	KeepAge   int64  `json:"keepAge,omitempty"`
}

type apiCapture struct {
	ID            string    `json:"id"`
	At            time.Time `json:"at"`
	ReplayOf      string    `json:"replayOf"`
	Method        string    `json:"method"`
	Path          string    `json:"path"`
	Status        int       `json:"status"`
	DurationMs    int64     `json:"durationMs"`
	RequestBytes  int64     `json:"requestBytes"`
	ResponseBytes int64     `json:"responseBytes"`
	Truncated     bool      `json:"truncated"`
	Incomplete    bool      `json:"incomplete"`
	Streamed      bool      `json:"streamed"`
	Failed        bool      `json:"failed"`
	Loop          bool      `json:"loop"`
	Replay        bool      `json:"replay"`
	Hops          int       `json:"hops"`
	Error         string    `json:"error"`
	Target        string    `json:"target"`
}

type apiCaptureList struct {
	Items   []apiCapture     `json:"items"`
	Next    string           `json:"next"`
	Dropped int64            `json:"dropped"`
	Rules   []apiCaptureRule `json:"rules"`
	Enabled bool             `json:"enabled"`
}

type apiCaptureHeader struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Masked bool   `json:"masked"`
}

type apiCaptureBody struct {
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated"`
	Encoding  string `json:"encoding"`
	Decoded   bool   `json:"decoded"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	Base64    string `json:"base64"`
	Note      string `json:"note"`
	Raw       string `json:"raw"`
	Parts     []struct {
		Name     string `json:"name"`
		Filename string `json:"filename"`
		Size     int    `json:"size"`
	} `json:"parts"`
}

type apiCaptureDetail struct {
	apiCapture
	Host            string             `json:"host"`
	Remote          string             `json:"remote"`
	Query           []apiCaptureHeader `json:"query"`
	RequestHeaders  []apiCaptureHeader `json:"requestHeaders"`
	Request         apiCaptureBody     `json:"request"`
	ResponseHeaders []apiCaptureHeader `json:"responseHeaders"`
	Response        apiCaptureBody     `json:"response"`
	Signature       *struct {
		Provider string `json:"provider"`
		Note     string `json:"note"`
	} `json:"signature"`
	Replayable    bool   `json:"replayable"`
	NotReplayable string `json:"notReplayable"`
	Forwards      []struct {
		Target   string `json:"target"`
		State    string `json:"state"`
		Attempts int    `json:"attempts"`
		Status   int    `json:"status"`
		Error    string `json:"error"`
	} `json:"forwards"`
}

type apiCaptureURL struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Masked  bool   `json:"masked"`
	Targets []struct {
		Service string `json:"service"`
		Path    string `json:"path"`
		URL     string `json:"url"`
	} `json:"targets"`
	Status  int    `json:"status"`
	Warning string `json:"warning"`
}

func captureFlags(c apiCapture) string {
	var f []string
	for _, x := range []struct {
		on   bool
		name string
	}{{c.Replay, "replay"}, {c.Truncated, "cut"}, {c.Incomplete, "incomplete"}, {c.Streamed, "stream"}, {c.Failed, "unreachable"}, {c.Loop, "loop"}} {
		if x.on {
			f = append(f, x.name)
		}
	}
	return strings.Join(f, ",")
}

func printCaptures(items []apiCapture) {
	rows := [][]string{}
	for _, c := range items {
		st := strconv.Itoa(c.Status)
		if c.Status == 0 {
			st = "-"
		}
		rows = append(rows, []string{c.ID, c.At.Local().Format("Jan 02 15:04:05"), c.Method, c.Path, st, fmt.Sprintf("%d ms", c.DurationMs), humanBytes(c.RequestBytes), captureFlags(c)})
	}
	table(stdout, []string{"ID", "TIME", "METHOD", "PATH", "STATUS", "TOOK", "SIZE", ""}, rows)
}

func init() {
	var limit int
	var status, method string
	insp := &cobra.Command{
		Use:     "inspector [service]",
		Aliases: []string{"hooks"},
		Short:   "Recorded webhooks: list, show, copy as curl, replay; capture rules and capture URLs",
		Long: "A service records requests on the paths of its capture rules (kild inspector record web /webhooks/*); they still reach it untouched. " +
			"Secret headers are masked unless you may edit the environment and pass --reveal. The service defaults to the linked one.",
		Example: "  kild inspector record web '/webhooks/*'\n  kild inspector web\n  kild inspector show <id> web\n" +
			"  kild inspector replay <id> web --to http://localhost:3000\n  kild inspector urls create --forward https://example.com/hook",
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			q := url.Values{"limit": {strconv.Itoa(limit)}}
			if status != "" {
				q.Set("status", status)
			}
			if method != "" {
				q.Set("method", method)
			}
			var l apiCaptureList
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/services/"+url.PathEscape(r.ID)+"/captures", q, nil, &l); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(l)
			}
			if len(l.Rules) == 0 {
				stdout.step("capture", gInfo, r.Name+" records nothing yet")
				stdout.step("", gNone, "Start with: kild inspector record "+r.Name+" '/webhooks/*'")
				return nil
			}
			paths := make([]string, len(l.Rules))
			for i, ru := range l.Rules {
				paths[i] = ru.Path
			}
			stdout.step("capture", gOK, strings.Join(paths, ", "))
			if l.Dropped > 0 {
				stdout.step("dropped", gWarn, fmt.Sprintf("%d requests reached the service but were not recorded (the queue or the file was full)", l.Dropped))
			}
			if len(l.Items) == 0 {
				stdout.step("", gNone, "No requests recorded yet.")
				return nil
			}
			printCaptures(l.Items)
			return nil
		},
	}
	insp.Flags().IntVar(&limit, "limit", 30, "how many, newest first")
	insp.Flags().StringVar(&status, "status", "", "only 2xx, 3xx, 4xx, 5xx or failed")
	insp.Flags().StringVar(&method, "method", "", "only this method")
	insp = verb(insp)

	var reveal, raw bool
	show := &cobra.Command{
		Use: "show <id> [service]", Short: "One recorded request with its answer", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, _, err := s.service(firstOr(args[1:], ""))
			if err != nil {
				return err
			}
			var d apiCaptureDetail
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/captures/"+url.PathEscape(args[0])), url.Values{"reveal": {strconv.FormatBool(reveal)}, "raw": {strconv.FormatBool(raw)}}, nil, &d); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(d)
			}
			printCaptureDetail(d)
			return nil
		},
	}
	show.Flags().BoolVar(&reveal, "reveal", false, "show masked headers and query values (needs Edit; audited)")
	show.Flags().BoolVar(&raw, "raw", false, "with --json: the request body as stored, base64")
	insp.AddCommand(verb(show))

	var curlReveal bool
	var curlBase string
	curl := &cobra.Command{
		Use: "curl <id> [service]", Short: "A recorded request as a curl command", Args: cobra.RangeArgs(1, 2),
		Example: "  kild inspector curl <id> web --base http://localhost:3000",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, _, err := s.service(firstOr(args[1:], ""))
			if err != nil {
				return err
			}
			var out struct {
				Command string `json:"command"`
			}
			q := url.Values{"reveal": {strconv.FormatBool(curlReveal)}}
			if curlBase != "" {
				q.Set("base", curlBase)
			}
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/captures/"+url.PathEscape(args[0])+"/curl"), q, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.printf("%s\n", out.Command)
			return nil
		},
	}
	curl.Flags().BoolVar(&curlReveal, "reveal", false, "put masked values in the command (needs Edit; audited)")
	curl.Flags().StringVar(&curlBase, "base", "", "the address to call (default: https:// and the host it came on)")
	insp.AddCommand(verb(curl))

	var to, toEnv, toService, signatures, scheme, secretEnv string
	replay := &cobra.Command{
		Use: "replay <id> [service]", Short: "Send a recorded request again: to the service, another environment, or your machine", Args: cobra.RangeArgs(1, 2),
		Long: "Without --to, Kild sends it to the service (or --service, or the service of the same name in --env). With --to, this CLI sends it from your machine, " +
			"so http://localhost works with no tunnel. Signature and credential headers are left out unless --signatures keep (needs Edit) or resign with --scheme and --secret-env.",
		Example: "  kild inspector replay <id> web\n  kild inspector replay <id> web --to http://localhost:3000\n" +
			"  kild inspector replay <id> web --env staging\n  STRIPE_SECRET=whsec_... kild inspector replay <id> web --signatures resign --scheme stripe --secret-env STRIPE_SECRET",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, _, err := s.service(firstOr(args[1:], ""))
			if err != nil {
				return err
			}
			if to != "" {
				return replayLocal(cmd.Context(), s, e, args[0], to, signatures)
			}
			body := map[string]any{"target": "service", "signatures": signatures}
			if toService != "" {
				body["service"] = toService
			}
			if toEnv != "" {
				_, other, err := s.env(toEnv)
				if err != nil {
					return err
				}
				body["target"], body["environment"] = "environment", other.ID
			}
			if signatures == "resign" {
				sec := ""
				if secretEnv != "" {
					sec = strings.TrimSpace(os.Getenv(secretEnv))
				}
				if scheme == "" || sec == "" {
					return &cliError{What: "Signing again needs a scheme and a secret", Why: "--signatures resign signs the body with the endpoint's secret, read from an environment variable so it stays out of your shell history.",
						Fix: "For example:", Cmd: "STRIPE_SECRET=whsec_... kild inspector replay " + args[0] + " --signatures resign --scheme stripe --secret-env STRIPE_SECRET", Code: "missing_input"}
				}
				body["scheme"], body["secret"] = scheme, sec
			}
			var d apiCaptureDetail
			if err := s.c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/captures/"+url.PathEscape(args[0])+"/replay"), nil, body, &d); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(d)
			}
			printReplay(d.apiCapture)
			return nil
		},
	}
	replay.Flags().StringVar(&to, "to", "", "send it from this machine to this address (e.g. http://localhost:3000)")
	replay.Flags().StringVar(&toEnv, "env", "", "send it to the service of the same name in this environment")
	replay.Flags().StringVar(&toService, "service", "", "send it to another service of the same environment")
	replay.Flags().StringVar(&signatures, "signatures", "strip", "strip, keep (needs Edit) or resign")
	replay.Flags().StringVar(&scheme, "scheme", "", "resign: stripe, github, slack or standard")
	replay.Flags().StringVar(&secretEnv, "secret-env", "", "resign: the environment variable holding the signing secret")
	insp.AddCommand(verb(replay))

	var keepCount int
	var keepAge time.Duration
	var recO editOpts
	record := &cobra.Command{
		Use: "record <service> <path>", Short: "Record requests on a path (a capture rule)", Args: cobra.ExactArgs(2), ValidArgsFunction: completeServices,
		Example: "  kild inspector record web '/webhooks/*'\n  kild inspector record web /stripe --keep 100 --keep-for 72h",
		RunE: func(cmd *cobra.Command, args []string) error {
			return editCaptureRules(cmd, args[0], recO, func(rs []apiCaptureRule) ([]apiCaptureRule, error) {
				for _, r := range rs {
					if r.Path == args[1] {
						return nil, &cliError{What: args[1] + " is recorded already", Why: "Each path is one capture rule.", Fix: "See them with:", Cmd: "kild inspector " + args[0], Code: "exists"}
					}
				}
				return append(rs, apiCaptureRule{Path: args[1], KeepCount: keepCount, KeepAge: keepAge.Milliseconds()}), nil
			})
		},
	}
	record.Flags().IntVar(&keepCount, "keep", 0, "recordings kept (0: inspector.keep.count)")
	record.Flags().DurationVar(&keepAge, "keep-for", 0, "how long they are kept (0: inspector.keep.age)")
	addEditFlags(record, &recO)
	insp.AddCommand(verb(record))

	var stopO editOpts
	stop := &cobra.Command{
		Use: "stop <service> [path]", Short: "Stop recording a path (or every path); recordings are kept until they age out", Args: cobra.RangeArgs(1, 2), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			return editCaptureRules(cmd, args[0], stopO, func(rs []apiCaptureRule) ([]apiCaptureRule, error) {
				if len(args) == 1 {
					return []apiCaptureRule{}, nil
				}
				out := []apiCaptureRule{}
				for _, r := range rs {
					if r.Path != args[1] {
						out = append(out, r)
					}
				}
				if len(out) == len(rs) {
					return nil, &cliError{What: args[1] + " is not recorded", Why: "No capture rule has this path.", Fix: "See them with:", Cmd: "kild inspector " + args[0], Code: "not_found"}
				}
				return out, nil
			})
		},
	}
	addEditFlags(stop, &stopO)
	insp.AddCommand(verb(stop))

	insp.AddCommand(captureURLCommands())
	root.AddCommand(insp)
}

// editCaptureRules changes a service's config.capture and applies it.
func editCaptureRules(cmd *cobra.Command, svc string, o editOpts, change func([]apiCaptureRule) ([]apiCaptureRule, error)) error {
	s, err := newScope(cmd)
	if err != nil {
		return err
	}
	_, e, r, err := s.service(svc)
	if err != nil {
		return err
	}
	var l apiCaptureList
	if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/services/"+url.PathEscape(r.ID)+"/captures", url.Values{"limit": {"1"}}, nil, &l); err != nil {
		return err
	}
	next, err := change(l.Rules)
	if err != nil {
		return err
	}
	res, err := s.edit(e, r.ID, map[string]any{"op": "update", "resourceId": r.ID, "patch": map[string]any{"config": map[string]any{"capture": next}}}, false, o)
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(res)
	}
	if res.Staged {
		stdout.step("capture", gInfo, "staged; apply it with kild service apply")
		return nil
	}
	if len(next) == 0 {
		stdout.step("capture", gOK, r.Name+" records nothing now")
		return nil
	}
	paths := make([]string, len(next))
	for i, ru := range next {
		paths[i] = ru.Path
	}
	stdout.step("capture", gOK, r.Name+" records "+strings.Join(paths, ", ")+" (the router picks it up in a moment; no redeploy)")
	return nil
}

func printCaptureDetail(d apiCaptureDetail) {
	q := ""
	if len(d.Query) > 0 {
		parts := make([]string, len(d.Query))
		for i, p := range d.Query {
			parts[i] = p.Name + "=" + p.Value
		}
		q = "?" + strings.Join(parts, "&")
	}
	stdout.step("request", gNone, d.Method+" "+d.Host+d.Path+q)
	stdout.step("from", gNone, d.Remote+stdout.dot()+d.At.Local().Format(time.RFC1123))
	for _, h := range d.RequestHeaders {
		stdout.printf("  %s: %s\n", h.Name, h.Value)
	}
	printCaptureBody(d.Request)
	st := strconv.Itoa(d.Status)
	if d.Failed {
		st += " (Kild could not reach the service: " + d.Error + ")"
	}
	stdout.step("answer", gNone, st+stdout.dot()+strconv.FormatInt(d.DurationMs, 10)+" ms")
	for _, h := range d.ResponseHeaders {
		stdout.printf("  %s: %s\n", h.Name, h.Value)
	}
	printCaptureBody(d.Response)
	if d.Signature != nil {
		stdout.step("signed", gInfo, d.Signature.Note)
	}
	for _, f := range d.Forwards {
		g := gOK
		if f.State != "done" {
			g = gWarn
		}
		stdout.step("forward", g, fmt.Sprintf("%s: %s after %d attempts %s", f.Target, f.State, f.Attempts, f.Error))
	}
	if !d.Replayable {
		stdout.step("replay", gWarn, d.NotReplayable)
	}
}

func printCaptureBody(b apiCaptureBody) {
	switch b.Kind {
	case "", "empty":
		return
	case "binary":
		stdout.printf("\n  (binary, %s; --json shows it as base64)\n\n", humanBytes(b.Size))
	case "multipart":
		for _, p := range b.Parts {
			stdout.printf("  part %s %s (%s)\n", p.Name, p.Filename, humanBytes(int64(p.Size)))
		}
	default:
		stdout.printf("\n%s\n\n", b.Text)
	}
	if b.Truncated {
		stdout.step("", gWarn, fmt.Sprintf("cut: %s on the wire (inspector.body.max_bytes)", humanBytes(b.Size)))
	}
	if b.Note != "" {
		stdout.step("", gInfo, b.Note)
	}
}

func printReplay(c apiCapture) {
	if c.Failed {
		stdout.step("replay", gFail, "sent to "+c.Target+" but it did not answer: "+c.Error)
		return
	}
	g := gOK
	if c.Status >= 400 {
		g = gWarn
	}
	stdout.step("replay", g, fmt.Sprintf("%s answered %d in %d ms (recorded as %s)", c.Target, c.Status, c.DurationMs, c.ID))
}

// replayLocal sends a recording from this machine: the server is asked for
// the stored body, masked values stay out unless --signatures keep.
func replayLocal(ctx context.Context, s *scope, e apiEnv, id, to, signatures string) error {
	u, err := url.Parse(to)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return &cliError{What: "Not an address", Why: "--to needs http:// or https:// and a host.", Fix: "For example:", Cmd: "kild inspector replay " + id + " --to http://localhost:3000", Code: "bad_input"}
	}
	keep := signatures == "keep"
	if signatures == "resign" {
		return &cliError{What: "Signing again is done by Kild", Why: "A replay from this machine sends the request as stored; Kild signs on its side.", Fix: "Replay through Kild, or keep the original signature:", Cmd: "kild inspector replay " + id + " --to " + to + " --signatures keep", Code: "unsupported"}
	}
	var d apiCaptureDetail
	if err := s.c.do(ctx, http.MethodGet, envPath(e.ID, "/captures/"+url.PathEscape(id)), url.Values{"reveal": {strconv.FormatBool(keep)}, "raw": {"true"}}, nil, &d); err != nil {
		return err
	}
	if !d.Replayable {
		return &cliError{What: "This recording can't be replayed", Why: d.NotReplayable, Code: "not_replayable"}
	}
	body, err := base64.StdEncoding.DecodeString(d.Request.Raw)
	if err != nil {
		return err
	}
	target := strings.TrimRight(to, "/") + d.Path
	if len(d.Query) > 0 {
		vs := url.Values{}
		for _, p := range d.Query {
			vs.Add(p.Name, p.Value)
		}
		target += "?" + vs.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, d.Method, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	skip := map[string]bool{"Host": true, "Content-Length": true, "Connection": true, "Keep-Alive": true, "Transfer-Encoding": true, "Te": true, "Trailer": true, "Upgrade": true,
		"Forwarded": true, "X-Forwarded-For": true, "X-Forwarded-Host": true, "X-Forwarded-Proto": true, "X-Real-Ip": true}
	for _, h := range d.RequestHeaders {
		if skip[http.CanonicalHeaderKey(h.Name)] || h.Masked {
			continue
		}
		req.Header.Add(h.Name, h.Value)
	}
	req.Header.Set("X-Kild-Replay", strconv.Itoa(d.Hops+1))
	req.Header.Set("X-Kild-Replay-Of", d.ID)
	start := time.Now()
	resp, err := (&http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return &cliError{What: "Nothing answered at " + to, Why: err.Error(), Fix: "Start your app there, or point --to at where it listens.", Code: "unreachable"}
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if flagJSON {
		return printJSON(map[string]any{"status": resp.StatusCode, "durationMs": time.Since(start).Milliseconds(), "body": string(answer)})
	}
	g := gOK
	if resp.StatusCode >= 400 {
		g = gWarn
	}
	stdout.step("replay", g, fmt.Sprintf("%s answered %d in %d ms", u.Host, resp.StatusCode, time.Since(start).Milliseconds()))
	if len(answer) > 0 {
		stdout.printf("\n%s\n", strings.TrimSpace(string(answer)))
	}
	return nil
}

func captureURLCommands() *cobra.Command {
	urls := &cobra.Command{
		Use: "urls [environment]", Short: "Capture URLs: addresses that record any request and forward it with retries", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env(firstOr(args, ""))
			if err != nil {
				return err
			}
			var us []apiCaptureURL
			if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/capture-urls"), nil, nil, &us); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(us)
			}
			if len(us) == 0 {
				stdout.step("urls", gInfo, "none yet; create one: kild inspector urls create --forward https://example.com/hook")
				return nil
			}
			rows := [][]string{}
			for _, u := range us {
				rows = append(rows, []string{u.ID, u.Name, u.Address, strconv.Itoa(len(u.Targets))})
			}
			table(stdout, []string{"ID", "NAME", "ADDRESS", "TARGETS"}, rows)
			return nil
		},
	}
	urls = verb(urls)

	var name, envRef string
	var forward []string
	create := &cobra.Command{
		Use: "create", Short: "Create a capture URL", Args: cobra.NoArgs,
		Example: "  kild inspector urls create --name stripe --forward https://example.com/hook\n  kild inspector urls create --forward service:web/webhooks",
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env(envRef)
			if err != nil {
				return err
			}
			targets := []map[string]string{}
			for _, f := range forward {
				if rest, ok := strings.CutPrefix(f, "service:"); ok {
					svc, path, _ := strings.Cut(rest, "/")
					_, _, r, err := s.service(svc)
					if err != nil {
						return err
					}
					t := map[string]string{"service": r.ID}
					if path != "" {
						t["path"] = "/" + path
					}
					targets = append(targets, t)
				} else {
					targets = append(targets, map[string]string{"url": f})
				}
			}
			var u apiCaptureURL
			if err := s.c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/capture-urls"), nil, map[string]any{"name": name, "targets": targets}, &u); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(u)
			}
			stdout.step("created", gOK, u.Address)
			if u.Warning != "" {
				stdout.step("", gWarn, u.Warning)
			}
			return nil
		},
	}
	create.Flags().StringVar(&name, "name", "", "a name to tell it apart")
	create.Flags().StringVar(&envRef, "env", "", "the environment (default: the linked one)")
	create.Flags().StringArrayVar(&forward, "forward", nil, "forward each request here: a URL, or service:<name>[/path] (repeatable)")
	urls.AddCommand(verb(create))

	var rotEnv string
	rotate := &cobra.Command{
		Use: "rotate <id>", Short: "Give a capture URL a new address (the old one stops at once)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env(rotEnv)
			if err != nil {
				return err
			}
			if err := confirmDanger("the old address of "+args[0]+" stops working", args[0], "kild inspector urls rotate "+args[0]); err != nil {
				return err
			}
			var u apiCaptureURL
			if err := s.c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/capture-urls/"+url.PathEscape(args[0])+"/rotate"), nil, nil, &u); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(u)
			}
			stdout.step("rotated", gOK, u.Address)
			return nil
		},
	}
	rotate.Flags().StringVar(&rotEnv, "env", "", "the environment (default: the linked one)")
	urls.AddCommand(verb(rotate))

	var delEnv string
	del := &cobra.Command{
		Use: "delete <id>", Short: "Delete a capture URL and its recordings", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env(delEnv)
			if err != nil {
				return err
			}
			if err := confirmDanger("deleting capture URL "+args[0]+" and its recordings", args[0], "kild inspector urls delete "+args[0]); err != nil {
				return err
			}
			if err := s.c.do(cmd.Context(), http.MethodDelete, envPath(e.ID, "/capture-urls/"+url.PathEscape(args[0])), nil, nil, nil); err != nil {
				return err
			}
			stdout.step("deleted", gOK, args[0])
			return nil
		},
	}
	del.Flags().StringVar(&delEnv, "env", "", "the environment (default: the linked one)")
	urls.AddCommand(verb(del))
	return urls
}
