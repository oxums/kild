package api

// Superuser setup (D77, docs/templates.md "Superuser setup"): how to get into
// an app the first time. config.superuserSetup lists sources tried in order:
// the service's variables, the first line of the current deployment's logs a
// regex matches, or a command run in a replica when someone clicks Run.
//
// Security: the values open the whole app, so reading them needs edit on the
// environment (as the database explorer and the shell do), every reveal and
// every run is audited (never with the values), and the values travel only in
// the answer: never in live events, activity, notifications or URLs. Stored
// logs are redacted when they are written (logBuffer.redact), which can mask
// a setup token, so log sources are matched on the raw lines as they arrive
// (suState.capture) and kept in memory for the deployment; the stored lines
// are read only when the live capture has nothing (after a Kild restart).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/superuser"
	"github.com/lu2000luk/kild/core/vars"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

var (
	setSUMaxLines = config.NewInt("superuser.logs.max_lines", 5000,
		config.Desc("Superuser setup: log lines read", "When a setup line wasn't seen as it was printed (Kild restarted since), at most this many of the deployment's newest stored lines are searched."),
		config.Range(100, 100_000), config.IsAdvanced())
	setSULookback = config.NewDuration("superuser.logs.lookback", 7*24*time.Hour,
		config.Desc("Superuser setup: log lookback", "Stored log lines older than this are not searched for a setup line."),
		config.Range(60_000, 90*86_400_000), config.UnitOf("ms"), config.IsAdvanced())
	setSUTimeout = config.NewDuration("superuser.command.timeout", 30*time.Second,
		config.Desc("Superuser setup: command timeout", "A setup command still running after this long is stopped; what it printed so far is still searched."),
		config.Range(1000, 600_000), config.UnitOf("ms"))
	setSUMaxOutput = config.NewInt("superuser.command.max_bytes", 64<<10,
		config.Desc("Superuser setup: command output", "Output of a setup command past this size is not read."),
		config.Range(1024, 4<<20), config.UnitOf("bytes"), config.IsAdvanced())
	setSURateCount = config.NewInt("superuser.rate.count", 60,
		config.Desc("Superuser setup: requests per user", "Superuser lookups and runs one user may make within superuser.rate.window (each reads logs or runs a command)."),
		config.Range(1, 10_000), config.IsAdvanced())
	setSURateWindow = config.NewDuration("superuser.rate.window", 10*time.Minute,
		config.Desc("Superuser setup: request window", "The window for superuser.rate.count."),
		config.Range(1000, 24*3_600_000), config.UnitOf("ms"), config.IsAdvanced())
)

// suKeep is how many deployments of one resource keep their captured values.
const suKeep = 3

// suState holds what log sources matched as lines arrived, before redaction.
type suState struct {
	mu    sync.Mutex
	envs  map[string]*suEnv                // environment → log sources of its head document
	got   map[string]map[string]*suCapture // resource → deployment → values by source index
	limit shareLimiter
	seq   uint64
}

type suEnv struct {
	doc *domain.Document
	res map[string][]suLogSource
}

type suLogSource struct {
	idx   int
	build bool
	kind  string
	m     superuser.Match
	re    *regexp.Regexp
}

type suCapture struct {
	seq    uint64 // capture order (wall clocks can tie)
	fields map[int]superuser.Fields
}

// setupOf reads a resource's config.superuserSetup (nil: none; an error: not valid).
func setupOf(r *domain.Resource) (*superuser.Setup, error) {
	raw := specOf(r).Config["superuserSetup"]
	if raw == nil {
		return nil, nil
	}
	var su superuser.Setup
	if err := remarshal(raw, &su); err != nil {
		return nil, err
	}
	if err := su.Check("config.superuserSetup"); err != nil {
		return nil, err
	}
	return &su, nil
}

// logSources is the compiled log sources of resID's setup (nil: none).
func (st *suState) logSources(s *Server, resID string) []suLogSource {
	ctx := context.Background()
	envID, err := s.index.env(ctx, resID)
	if err != nil {
		return nil
	}
	doc, _, err := s.envState(ctx, envID)
	if err != nil || doc == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.envs == nil {
		st.envs = map[string]*suEnv{} // shortcut: entries of deleted environments stay until restart (a few bytes each)
	}
	e := st.envs[envID]
	if e == nil || e.doc != doc {
		e = &suEnv{doc: doc, res: map[string][]suLogSource{}}
		for id, r := range doc.Resources {
			su, err := setupOf(r)
			if err != nil || su == nil {
				continue
			}
			for i, src := range su.From {
				if src.Logs == nil {
					continue
				}
				re, _ := src.Logs.Compile() // Check compiled it
				e.res[id] = append(e.res[id], suLogSource{idx: i, build: src.Logs.Stream == "build", kind: su.Kind, m: src.Logs.Match, re: re})
			}
		}
		st.envs[envID] = e
	}
	return e.res[resID]
}

// capture is logBuffer.capture: the first raw line each log source matches, per deployment.
func (st *suState) capture(s *Server) func(resID, depID, stream string, texts []string) {
	return func(resID, depID, stream string, texts []string) {
		build := stream == "build"
		if depID == "" || (!build && stream != "stdout" && stream != "stderr") {
			return
		}
		if srcs := st.logSources(s, resID); len(srcs) > 0 {
			st.record(resID, depID, build, texts, srcs)
		}
	}
}

// record keeps the first line of texts each source matches, unless it already has one for depID.
func (st *suState) record(resID, depID string, build bool, texts []string, srcs []suLogSource) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.got == nil {
		st.got = map[string]map[string]*suCapture{}
	}
	for _, src := range srcs {
		if src.build != build {
			continue
		}
		if c := st.got[resID][depID]; c != nil {
			if _, done := c.fields[src.idx]; done {
				continue
			}
		}
		for _, t := range texts {
			f, ok := src.m.Find(src.re, src.kind, t)
			if !ok {
				continue
			}
			deps := st.got[resID]
			if deps == nil {
				deps = map[string]*suCapture{}
				st.got[resID] = deps
			}
			c := deps[depID]
			if c == nil {
				if len(deps) >= suKeep { // forget the oldest deployment's
					oldest := ""
					for id, x := range deps {
						if oldest == "" || x.seq < deps[oldest].seq {
							oldest = id
						}
					}
					delete(deps, oldest)
				}
				st.seq++
				c = &suCapture{seq: st.seq, fields: map[int]superuser.Fields{}}
				deps[depID] = c
			}
			c.fields[src.idx] = f
			break
		}
	}
}

func (st *suState) captured(resID, depID string, idx int) (superuser.Fields, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c := st.got[resID][depID]
	if c == nil {
		return superuser.Fields{}, false
	}
	f, ok := c.fields[idx]
	return f, ok
}

// SuperuserView is what a service's superuser setup gives.
type SuperuserView struct {
	Configured bool                  `json:"configured" doc:"The service has a superuser setup (config.superuserSetup)."`
	Title      string                `json:"title,omitempty"`
	Kind       string                `json:"kind,omitempty" enum:"url,credentials," doc:"url: a setup link to open; credentials: a user and password."`
	Hint       string                `json:"hint,omitempty"`
	Found      bool                  `json:"found"`
	Revealed   bool                  `json:"revealed" doc:"The values are included: reveal=true, or a command run. Without it only has says what was found, plus the user name."`
	Has        []string              `json:"has" doc:"Which of url, user and password were found."`
	URL        string                `json:"url,omitempty"`
	User       string                `json:"user,omitempty"`
	Password   string                `json:"password,omitempty"`
	Source     *SuperuserSourceView  `json:"source,omitempty" doc:"The source that gave the values."`
	Sources    []SuperuserSourceView `json:"sources" doc:"Every source in the order tried, with what each gave."`
	Note       string                `json:"note,omitempty" doc:"About the values: the link was moved onto the public domain, or why it could not be."`
	Reason     string                `json:"reason,omitempty" doc:"Nothing found: what happened and what to do."`
}

// SuperuserSourceView is one source of a setup.
type SuperuserSourceView struct {
	Index  int    `json:"index"`
	Type   string `json:"type" enum:"env,logs,command"`
	Label  string `json:"label" doc:"The source in words: Variables PB_SUPERUSER_EMAIL, PB_SUPERUSER_PASSWORD; Runtime logs; the command's title."`
	Status string `json:"status" enum:"found,empty,error,manual,skipped" doc:"found; empty (nothing yet); error (it can't work as configured); manual (a command: run it); skipped (an earlier source answered)."`
	Reason string `json:"reason,omitempty" doc:"Why it gave nothing, and what to do."`
}

type suRequest struct {
	reveal bool
	run    int // index of the command source to run; -1: none
}

func (s *Server) registerSuperuser() {
	tags := []string{"Superuser setup"}
	const authNote = " Needs edit on the environment (the values open the whole app), as the database explorer and the shell do. Every reveal and run is audited, without the values. Limited to superuser.rate.count per user per superuser.rate.window."
	type getIn struct {
		ID     string `path:"id"`
		Reveal bool   `query:"reveal" doc:"Include the values (audited). Without it the answer says only what was found."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-superuser", Method: http.MethodGet, Path: "/v1/resources/{id}/superuser", Tags: tags,
		Summary: "A service's superuser setup link or login",
		Description: "Tries the sources of config.superuserSetup in order: variables (resolved as the next deployment gets them; sealed ones are never shown), " +
			"then the first line of the current deployment's logs that the regex matches (seen as printed, before log redaction; else the newest superuser.logs.max_lines stored lines within superuser.logs.lookback). " +
			"Command sources run only through POST …/superuser/run. A link with rewrite: public is moved onto the service's first public domain." + authNote},
		func(ctx context.Context, in *getIn) (*struct{ Body SuperuserView }, error) {
			v, err := s.superuser(ctx, in.ID, suRequest{reveal: in.Reveal, run: -1})
			if err != nil {
				return nil, err
			}
			return &struct{ Body SuperuserView }{*v}, nil
		})
	type runIn struct {
		ID   string `path:"id"`
		Body struct {
			Index *int `json:"index,omitempty" minimum:"0" doc:"Which source to run (its index in from); default: the first command source."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "run-superuser-command", Method: http.MethodPost, Path: "/v1/resources/{id}/superuser/run", Tags: tags,
		Summary: "Run a superuser setup command and read its value",
		Description: "Runs a command source of config.superuserSetup in the first running replica (stopped after superuser.command.timeout; output past superuser.command.max_bytes is not read) " +
			"and matches its output with the source's regex. The answer carries the values. The output is never stored." + authNote},
		func(ctx context.Context, in *runIn) (*struct{ Body SuperuserView }, error) {
			idx := -2 // the first command source
			if in.Body.Index != nil {
				idx = *in.Body.Index
			}
			v, err := s.superuser(ctx, in.ID, suRequest{reveal: true, run: idx})
			if err != nil {
				return nil, err
			}
			return &struct{ Body SuperuserView }{*v}, nil
		})
}

func (s *Server) superuser(ctx context.Context, id string, req suRequest) (*SuperuserView, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, s.fail(err)
	}
	e, pr, head, r, err := s.resource(ctx, p, authz.Read, id)
	if err != nil {
		return nil, s.fail(err)
	}
	if ok, err := s.Authz.Can(ctx, p, authz.Edit, authz.EnvResource(e, pr)); err != nil || !ok {
		if err != nil {
			return nil, s.fail(err)
		}
		return nil, problem(http.StatusForbidden, "forbidden", "Superuser setup needs edit access",
			fmt.Sprintf("%s's superuser login or setup link opens the whole app, so it is shown to people who can edit %s (as the database explorer and the shell are). Ask a project owner to make you an editor of this project.", r.Name, e.Name))
	}
	v := &SuperuserView{Has: []string{}, Sources: []SuperuserSourceView{}}
	su, err := setupOf(r)
	if err != nil {
		v.Configured, v.Reason = true, fmt.Sprintf("Its superuser setup is not valid: %v. Fix it in Settings › Superuser setup.", err)
		return v, nil
	}
	if su == nil {
		v.Reason = fmt.Sprintf("%s has no superuser setup. Add one in Settings › Superuser setup (templates add it for apps that need a first admin).", r.Name)
		if req.run != -1 {
			return nil, problem(http.StatusNotFound, "no_superuser_setup", "No superuser setup", v.Reason)
		}
		return v, nil
	}
	v.Configured, v.Title, v.Kind, v.Hint = true, su.Title, su.Kind, su.Hint
	chain := accessChain(e, pr)
	if wait := s.su.limit.take(p.User.ID, setSURateCount.Get(s.cfg, chain), setSURateWindow.Get(s.cfg, chain), time.Now()); wait > 0 {
		retry := int(wait.Seconds()) + 1
		pb := problem(http.StatusTooManyRequests, "rate_limited", "Too many superuser lookups",
			fmt.Sprintf("You looked up superuser setups %d times within %s (superuser.rate.count, superuser.rate.window). Try again in %d s, or ask an admin to raise the limit.",
				setSURateCount.Get(s.cfg, chain), setSURateWindow.Get(s.cfg, chain), retry))
		pb.RetryAfter = retry
		return nil, huma.ErrorWithHeaders(pb, http.Header{"Retry-After": {strconv.Itoa(retry)}})
	}
	if req.run == -2 {
		for i, src := range su.From {
			if src.Command != nil {
				req.run = i
				break
			}
		}
	}
	if req.run != -1 && (req.run < 0 || req.run >= len(su.From) || su.From[req.run].Command == nil) {
		return nil, problem(http.StatusUnprocessableEntity, "not_a_command", "No command to run",
			fmt.Sprintf("%s's superuser setup has no command source at that index. Add one ({\"command\": {\"run\": [\"sh\", \"-c\", \"…\"], \"regex\": \"…\"}}) in Settings › Superuser setup.", r.Name))
	}

	var serving *domain.Deployment
	if deps, err := s.st.ServingDeployments(ctx, e.ID); err == nil {
		serving = deps[id]
	}
	var resolved *vars.Resolved
	var found superuser.Fields
	var rewrite string
	var runMeta map[string]any
	for i, src := range su.From {
		sv := SuperuserSourceView{Index: i, Type: src.Type(), Label: src.Label()}
		switch {
		case src.Command != nil && i != req.run: // listed as runnable even when an earlier source answered
			sv.Status, sv.Reason = "manual", "Run it to read the value: it runs in a replica only when you ask."
		case v.Found || (req.run != -1 && i != req.run):
			sv.Status = "skipped"
		case src.Env != nil:
			if resolved == nil {
				if resolved, err = s.suVars(ctx, e, pr, head.Document, id); err != nil {
					return nil, s.fail(err)
				}
			}
			found, sv.Status, sv.Reason = suEnvSource(src.Env, su.Kind, resolved)
		case src.Logs != nil:
			found, sv.Status, sv.Reason = s.suLogs(ctx, chain, id, i, su.Kind, src.Logs, serving)
		case src.Value != nil:
			found, sv.Status = *src.Value, "found"
		case src.Command != nil:
			found, sv.Status, sv.Reason, runMeta = s.suRun(ctx, chain, e, r, id, su.Kind, src.Command)
		}
		if sv.Status == "found" {
			v.Found, v.Source = true, &sv
			if src.Logs != nil {
				rewrite = src.Logs.Rewrite
			} else if src.Command != nil {
				rewrite = src.Command.Rewrite
			}
		} else if v.Reason == "" && sv.Reason != "" && sv.Status != "skipped" && sv.Status != "manual" {
			v.Reason = sv.Reason
		}
		v.Sources = append(v.Sources, sv)
	}
	if v.Found && found.URL != "" && (rewrite == "public" || strings.HasPrefix(found.URL, "/")) {
		base, public := suBase(r, head.Document, id, found.URL)
		switch {
		case !public:
			v.Note = "It has no public domain yet, so this is its private address, reachable only from other services. Add a domain in Settings › Networking (Generate), then refresh."
		case !strings.HasPrefix(found.URL, "/"):
			v.Note = "The app printed the address it listens on; Kild moved the link onto " + strings.TrimPrefix(base, "https://") + "."
		}
		found.URL = superuser.Rewrite(found.URL, base)
	}
	v.Has = append(v.Has, found.Has()...)
	if !v.Found && v.Reason == "" {
		v.Reason = "Nothing found yet. Run its command, or check the sources below."
	}
	// The user name always comes back (only editors get here): it opens nothing on its own.
	// The password and the link (which may carry a setup token) need reveal, which is audited.
	v.User = found.User
	if req.reveal {
		v.Revealed = true
		v.URL, v.Password = found.URL, found.Password
	}
	meta := map[string]any{"environmentId": e.ID, "found": v.Found, "fields": v.Has}
	if v.Source != nil {
		meta["source"], meta["sourceIndex"] = v.Source.Type, v.Source.Index
	}
	switch {
	case req.run != -1:
		for k, x := range runMeta {
			meta[k] = x
		}
		s.auditAccess(ctx, "superuser.command_run", id, r.Name, pr.ID, meta)
	case req.reveal && v.Found:
		s.auditAccess(ctx, "superuser.revealed", id, r.Name, pr.ID, meta)
	}
	return v, nil
}

// suVars resolves the resource's variables as a deployment gets them; sealed ones stay masked.
func (s *Server) suVars(ctx context.Context, e *domain.Environment, pr *domain.Project, doc *domain.Document, id string) (*vars.Resolved, error) {
	platform := func(rid string) map[string]string {
		if doc.Resources[rid] == nil {
			return nil
		}
		out := map[string]string{}
		for _, pv := range vars.PlatformVars(s.platform(pr, e, doc, rid)) {
			out[pv.Name] = pv.Value
		}
		return out
	}
	masked := func(context.Context, string, string, string) (string, error) { return "", nil } // sealed values are never shown
	return vars.Resolve(ctx, vars.Input{Doc: doc, ResourceID: id, Platform: platform, Open: masked, RailwayAliases: deploy.RailwayAliases(s.cfg, pr.ID)})
}

// suEnvSource reads an env source from the resolved variables.
func suEnvSource(src *superuser.Env, kind string, res *vars.Resolved) (superuser.Fields, string, string) {
	var f superuser.Fields
	var missing []string
	for _, x := range []struct {
		name string
		to   *string
	}{{src.URL, &f.URL}, {src.User, &f.User}, {src.Password, &f.Password}} {
		if x.name == "" {
			continue
		}
		if res.Secret[x.name] {
			return superuser.Fields{}, "error", fmt.Sprintf("%s is sealed (write-only), and Kild never shows a sealed value. Set a new value in the Variables tab as a plain variable and redeploy, or use the value you sealed.", x.name)
		}
		val, ok := res.Run[x.name]
		if !ok {
			val = res.Build[x.name]
		}
		if val == "" {
			missing = append(missing, x.name)
			continue
		}
		*x.to = val
	}
	if len(missing) > 0 { // every variable it names: a login without its user is no login
		return superuser.Fields{}, "empty", strings.Join(missing, " and ") + " " + plural(len(missing), "is", "are") + " empty or not set. Set " + plural(len(missing), "it", "them") + " in the Variables tab and redeploy."
	}
	if !f.Complete(kind) {
		return superuser.Fields{}, "empty", "The variables give no " + map[bool]string{true: "link", false: "password"}[kind == superuser.KindURL] + "."
	}
	return f, "found", ""
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// suLogs reads a logs source: the raw capture of the current deployment, else its stored lines.
func (s *Server) suLogs(ctx context.Context, chain config.Chain, id string, idx int, kind string, src *superuser.Logs, serving *domain.Deployment) (superuser.Fields, string, string) {
	what := "runtime"
	streams := map[string]bool{"stdout": true, "stderr": true}
	if src.Stream == "build" {
		what, streams = "build", map[string]bool{"build": true}
	}
	if serving == nil {
		return superuser.Fields{}, "empty", "It isn't running yet, so there are no " + what + " logs to read. Deploy it; the app prints its setup line when it starts."
	}
	if f, ok := s.su.captured(id, serving.ID, idx); ok {
		return f, "found", ""
	}
	re, _ := src.Compile()
	limit := setSUMaxLines.Get(s.cfg, chain)
	lines := s.logs.lines(ctx, id, 0, limit, &logFilter{deploymentID: serving.ID, streams: streams, since: time.Now().Add(-setSULookback.Get(s.cfg, chain))})
	mask := setRedactMask.Get(s.cfg, config.Instance)
	for _, l := range lines { // oldest first: the first matching line wins
		f, ok := src.Find(re, kind, l.Text)
		if !ok {
			continue
		}
		if mask != "" && strings.Contains(f.URL+f.User+f.Password, mask) {
			return superuser.Fields{}, "empty", "The line is in the " + what + " logs, but Kild masked a secret in it when it was stored (log redaction) and didn't see it printed (Kild restarted since). " +
				"Restart the service so the app prints it again, then refresh."
		}
		return f, "found", ""
	}
	return superuser.Fields{}, "empty", fmt.Sprintf("No line of the current deployment's %s logs matches yet (%d read). The app prints it when it starts without an admin; check the %s logs, or restart it to print it again.",
		what, len(lines), strings.ToUpper(what[:1])+what[1:])
}

// suRun runs a command source in the first running replica and matches its output.
func (s *Server) suRun(ctx context.Context, chain config.Chain, e *domain.Environment, r *domain.Resource, id, kind string, src *superuser.Command) (superuser.Fields, string, string, map[string]any) {
	meta := map[string]any{"command": strings.Join(src.Run, " ")}
	wl, err := s.access.workloads.Find(ctx, e.ID, r, id, -1)
	if err != nil {
		var pe interface {
			Problem() (int, string, string, string)
		}
		if errors.As(err, &pe) {
			_, _, title, detail := pe.Problem()
			return superuser.Fields{}, "error", title + ": " + detail, meta
		}
		return superuser.Fields{}, "error", "Kild couldn't reach a running replica: " + err.Error(), meta
	}
	meta["replica"] = wl.Replica.Index
	timeout, maxOut := setSUTimeout.Get(s.cfg, chain), setSUMaxOutput.Get(s.cfg, chain)
	out, code, runErr := suExec(ctx, wl.Backend.Exec, wl.Replica.Handle, src.Run, timeout, maxOut)
	meta["exitCode"] = code
	re, _ := src.Compile()
	if f, ok := src.Find(re, kind, out); ok {
		return f, "found", "", meta
	}
	tail := strings.TrimSpace(out)
	if len(tail) > 400 {
		tail = "…" + tail[len(tail)-400:]
	}
	if tail != "" {
		tail = " It printed: " + tail
	}
	switch {
	case errors.Is(runErr, context.DeadlineExceeded):
		return superuser.Fields{}, "error", fmt.Sprintf("The command didn't finish within %s (superuser.command.timeout) and its output so far doesn't match.%s", timeout, tail), meta
	case runErr != nil:
		return superuser.Fields{}, "error", "The command could not run: " + runErr.Error() + ". Check that the program exists in the image (open the Shell tab and try it).", meta
	case code == 126 || code == 127:
		return superuser.Fields{}, "error", fmt.Sprintf("The image has no %s (exit %d). Fix command.run in Settings › Superuser setup.%s", src.Run[0], code, tail), meta
	case code != 0:
		return superuser.Fields{}, "error", fmt.Sprintf("The command failed (exit %d) and its output doesn't match the regex.%s", code, tail), meta
	}
	return superuser.Fields{}, "empty", "The command ran, but its output doesn't match the regex: fix command.regex in Settings › Superuser setup." + tail, meta
}

type execStream interface {
	Send(*containerv1.ExecRequest) error
	Receive() (*containerv1.ExecResponse, error)
	CloseRequest() error
	CloseResponse() error
}

// suExec runs argv in handle and returns stdout and stderr together (the
// first max bytes), the exit code (-1 when it didn't exit) and why it stopped early.
func suExec[S execStream](ctx context.Context, open func(context.Context) S, handle string, argv []string, timeout time.Duration, max int) (string, int32, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	st := open(ctx)
	defer func() { _ = st.CloseResponse() }()
	if err := st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: handle, Command: argv}}}); err != nil {
		return "", -1, err
	}
	if st.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}) == nil {
		_ = st.CloseRequest()
	}
	var out []byte
	add := func(b []byte) {
		if room := max - len(out); room > 0 {
			out = append(out, b[:min(len(b), room)]...)
		}
	}
	for {
		m, err := st.Receive()
		if err != nil {
			if ctx.Err() != nil {
				return string(out), -1, context.DeadlineExceeded
			}
			if errors.Is(err, io.EOF) {
				return string(out), -1, errors.New("the command's stream ended without an exit code (the replica stopped)")
			}
			return string(out), -1, err
		}
		switch x := m.Msg.(type) {
		case *containerv1.ExecResponse_Stdout:
			add(x.Stdout)
		case *containerv1.ExecResponse_Stderr:
			add(x.Stderr)
		case *containerv1.ExecResponse_ExitCode:
			return string(out), x.ExitCode, nil
		}
	}
}

// suBase is where a link goes: the first public domain of the applied
// configuration (true), else the private address.
func suBase(r *domain.Resource, doc *domain.Document, id, raw string) (string, bool) {
	for _, d := range appliedDomains(r) {
		if !strings.HasPrefix(d.Host, "*.") {
			return "https://" + d.Host, true
		}
	}
	host := domain.EffectiveHostnames(doc)[id] + ".internal"
	if p := superuser.Port(raw); p != "" {
		host += ":" + p
	}
	return "http://" + host, false
}
