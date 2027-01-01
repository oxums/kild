package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
)

// logLine is the stream's NDJSON shape; GET /logs sends time_ms/deployment_id
// (protobuf names), so both are accepted. Older servers send no level there.
type logLine struct {
	Seq          uint64 `json:"seq"`
	TimeMs       int64  `json:"timeMs"`
	Stream       string `json:"stream"`
	Text         string `json:"text"`
	DeploymentID string `json:"deploymentId,omitempty"`
	Level        string `json:"level,omitempty"`
	Marker       string `json:"marker,omitempty"` // [kild:…] line marker, without brackets
}

func (l *logLine) UnmarshalJSON(b []byte) error {
	type plain logLine
	var raw struct {
		plain
		TimeMsPB int64  `json:"time_ms"`
		DepPB    string `json:"deployment_id"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*l = logLine(raw.plain)
	if l.TimeMs == 0 {
		l.TimeMs = raw.TimeMsPB
	}
	if l.DeploymentID == "" {
		l.DeploymentID = raw.DepPB
	}
	return nil
}

type logOpts struct {
	follow, regex, caseSens, build, runtime, utc bool
	lines                                        int
	query, since, until, deployment              string
	levels, streams                              []string
	reconnectMax                                 time.Duration
}

func init() {
	var o logOpts
	cmd := &cobra.Command{
		Use:   "logs [service]",
		Short: "Show a service's logs, or follow them live",
		Long: `Prints the newest log lines of the linked service (or the one named), oldest first.
With -f it keeps the stream open, prints lines as they arrive and reconnects on its
own (resuming after the last line it printed) if the connection drops.

Levels come from the line itself (a JSON or logfmt level field, words like ERROR),
else stderr counts as an error. Filters combine with AND.`,
		Example: `  kild logs
  kild logs -f
  kild logs api --level error,warn --since 1h
  kild logs -q timeout -n 500
  kild logs -q "5[0-9]{2} " --regex
  kild logs --build --deployment dep_01…
  kild logs -f --json | jq -r .text`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) == 1 {
				arg = args[0]
			}
			return runLogs(cmd, arg, o)
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&o.follow, "follow", "f", false, "keep streaming new lines")
	f.IntVarP(&o.lines, "lines", "n", 100, "how many recent lines to show first; env KILD_LINES")
	f.StringVarP(&o.query, "query", "q", "", "only lines containing this text")
	f.BoolVar(&o.regex, "regex", false, "treat --query as a regular expression (RE2)")
	f.BoolVar(&o.caseSens, "case-sensitive", false, "match --query case-sensitively")
	f.StringSliceVarP(&o.levels, "level", "l", nil, "only these levels: error, warn, info, debug (repeat or comma-separate)")
	f.StringVar(&o.since, "since", "", "only lines at or after this time: a duration back (30m, 2h, 7d) or RFC 3339")
	f.StringVar(&o.until, "until", "", "only lines before this time: a duration back or RFC 3339")
	f.StringVar(&o.deployment, "deployment", "", "only lines of this deployment (dep_…)")
	f.BoolVar(&o.build, "build", false, "only build output")
	f.BoolVar(&o.runtime, "runtime", false, "only the running app's stdout and stderr")
	f.StringSliceVar(&o.streams, "stream", nil, "only these streams: stdout, stderr, build, system, http")
	f.BoolVar(&o.utc, "utc", false, "show times in UTC instead of local time")
	f.DurationVar(&o.reconnectMax, "reconnect-max", 30*time.Second, "longest wait between reconnect attempts with -f; env KILD_RECONNECT_MAX")
	_ = cmd.RegisterFlagCompletionFunc("level", cobra.FixedCompletions([]string{"error", "warn", "info", "debug"}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("stream", cobra.FixedCompletions([]string{"stdout", "stderr", "build", "system", "http"}, cobra.ShellCompDirectiveNoFileComp))
	root.AddCommand(cli(clientFlags(cmd)))
}

// logTime turns "30m"/"7d" into an RFC 3339 time that far back; other values pass through.
func logTime(v string, now time.Time) (string, error) {
	if v == "" {
		return "", nil
	}
	s := v
	mult := time.Duration(1)
	if strings.HasSuffix(s, "d") {
		s, mult = strings.TrimSuffix(s, "d")+"h", 24
	}
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(-d * mult).UTC().Format(time.RFC3339Nano), nil
	}
	if _, err := time.Parse(time.RFC3339, v); err == nil {
		return v, nil
	}
	if _, err := strconv.ParseInt(v, 10, 64); err == nil {
		return v, nil // epoch milliseconds
	}
	return "", &cliError{What: "Can't read the time " + strconv.Quote(v), Why: "Use a duration back from now or an RFC 3339 time.", Fix: "For example:", Cmd: "--since 30m\n--since 2026-12-13T09:00:00Z", Code: "usage"}
}

func (o logOpts) values(now time.Time) (url.Values, error) {
	q := url.Values{}
	if o.query != "" {
		q.Set("q", o.query)
	}
	if o.regex {
		q.Set("regex", "true")
	}
	if o.caseSens {
		q.Set("case", "true")
	}
	for _, l := range o.levels {
		q.Add("levels", strings.ToLower(l))
	}
	streams := o.streams
	if o.build {
		streams = append(streams, "build")
	}
	if o.runtime {
		streams = append(streams, "stdout", "stderr")
	}
	for _, s := range streams {
		q.Add("streams", s)
	}
	for k, v := range map[string]string{"since": o.since, "until": o.until} {
		t, err := logTime(v, now)
		if err != nil {
			return nil, err
		}
		if t != "" {
			q.Set(k, t)
		}
	}
	if o.deployment != "" {
		q.Set("deploymentId", o.deployment)
	}
	return q, nil
}

func runLogs(cmd *cobra.Command, arg string, o logOpts) error {
	s, err := resolveService(cmd, arg)
	if err != nil {
		return err
	}
	q, err := o.values(time.Now())
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	p := &logPrinter{t: stdout, utc: o.utc}
	path := "/v1/resources/" + url.PathEscape(s.id) + "/logs"
	if !o.follow {
		q.Set("limit", strconv.Itoa(o.lines))
		var lines []logLine
		if err := s.c.do(ctx, http.MethodGet, path, q, nil, &lines); err != nil {
			return err
		}
		for i := range lines {
			p.print(&lines[i])
		}
		if len(lines) == 0 && !flagJSON {
			stderr.step("logs", gInfo, "No log lines"+filterNote(q)+" for "+s.name+".")
		}
		return nil
	}
	return followLogs(ctx, s, q, o, p)
}

func filterNote(q url.Values) string {
	if len(q) > 1 || (len(q) == 1 && q.Get("limit") == "") {
		return " match the filters"
	}
	return ""
}

// followLogs streams NDJSON and reconnects with exponential backoff, resuming after the last seq.
func followLogs(ctx context.Context, s *service, q url.Values, o logOpts, p *logPrinter) error {
	path := "/v1/resources/" + url.PathEscape(s.id) + "/logs/stream"
	q.Set("limit", strconv.Itoa(o.lines))
	backoff, attempt := 500*time.Millisecond, 0
	var last uint64
	if !flagJSON {
		stderr.step("logs", gInfo, "Following "+s.name+stderr.paint(rDim, stderr.dot()+"Ctrl+C to stop"))
	}
	for {
		if last > 0 {
			q.Set("fromSeq", strconv.FormatUint(last, 10))
			q.Set("limit", "0")
		}
		res, err := s.c.stream(ctx, path, q, "application/x-ndjson")
		if err == nil {
			if attempt > 0 && !flagJSON {
				stderr.step("logs", gOK, "Reconnected")
			}
			attempt, backoff = 0, 500*time.Millisecond
			sc := bufio.NewScanner(res.Body)
			sc.Buffer(make([]byte, 64<<10), 4<<20)
			for sc.Scan() {
				if len(strings.TrimSpace(sc.Text())) == 0 {
					continue // heartbeat
				}
				var l logLine
				if json.Unmarshal(sc.Bytes(), &l) != nil {
					continue
				}
				last = max(last, l.Seq)
				p.print(&l)
			}
			err = sc.Err()
			_ = res.Body.Close()
			if err == nil {
				err = errors.New("the server closed the stream")
			}
		}
		if ctx.Err() != nil {
			return nil // Ctrl+C
		}
		var ce *cliError
		if errors.As(err, &ce) && (ce.Code == "unauthenticated" || ce.Code == "not_found" || ce.Code == "forbidden" || strings.HasPrefix(ce.Code, "tls") || ce.Code == "invalid" || ce.Code == "validation_failed") {
			return err // retrying won't help
		}
		attempt++
		if !flagJSON {
			why := "connection lost"
			if ce != nil {
				why = ce.What
			}
			stderr.step("logs", gWarn, fmt.Sprintf("Stream dropped (%s)%sreconnecting in %s, attempt %d", why, stderr.dot(), backoff.Round(100*time.Millisecond), attempt))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, o.reconnectMax)
	}
}

// logPrinter prints lines as NDJSON (--json) or coloured by level.
type logPrinter struct {
	t   *tw
	utc bool
	enc *json.Encoder
}

func (p *logPrinter) print(l *logLine) {
	if flagJSON {
		if p.enc == nil {
			p.enc = json.NewEncoder(os.Stdout)
		}
		_ = p.enc.Encode(l)
		return
	}
	t := p.t
	ts := time.UnixMilli(l.TimeMs)
	if p.utc {
		ts = ts.UTC()
	} else {
		ts = ts.Local()
	}
	lvl := l.Level
	if lvl == "" && l.Stream == "stderr" {
		lvl = "error"
	}
	r := map[string]role{"error": rRed, "warn": rYellow, "debug": rDim}[lvl]
	tag := lvl
	if l.Stream == "build" || l.Stream == "system" || l.Stream == "http" {
		tag = l.Stream
	}
	text := sanitize(l.Text)
	// Line markers (docs/09-observability.md): the terminal's nearest colour.
	mr, marked := map[string]role{"killed": rRed, "done": rGreen, "red": rRed, "step": rAccent, "blue": rAccent, "green": rGreen, "yellow": rYellow, "orange": rYellow,
		"gray": rDim, "healthcheck": rYellow, "ci": rAccent}[strings.SplitN(l.Marker, ":", 2)[0]]
	switch {
	case marked:
		switch l.Marker {
		case "killed":
			text = "☠ " + text
		case "done":
			text = "✓ " + text
		}
		text = t.paint(mr, text)
	case lvl == "error" || lvl == "warn" || lvl == "debug":
		text = t.paint(r, text)
	}
	t.printf("%s %s %s\n", t.paint(rDim, ts.Format("15:04:05.000")), t.paint(r, fmt.Sprintf("%-6s", firstNonEmpty(tag, "info"))), text)
}

// sanitize drops control characters (escape sequences in a log line must not
// drive the terminal, nor direction marks reorder the line), keeping tabs.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || (r >= 0x20 && r != 0x7f && (r < 0x80 || r > 0x9f) && !unicode.Is(unicode.Bidi_Control, r)) {
			return r
		}
		return -1
	}, s)
}
