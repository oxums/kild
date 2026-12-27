package api

// Checks (D399): of the commands a "How to fix" card lists, those that only
// look at a machine can be run from the card. The kild agent of that machine
// runs them. It is root there already, so nobody types a password, and what a
// check starts is fixed in code (core/fixes). A command Kild does not run gets
// the same card when a person pastes what it printed. What to do about an
// output is asked in ops_fix_suggest.go.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/initsys"
	"github.com/lu2000luk/kild/core/nodes"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

var (
	setFixChecks = config.NewBool("fixes.checks.enabled", true, config.GroupOf("How to fix"),
		config.Desc("Run checks from \"How to fix\"", "Known failures list commands. Admins get a Run button on those that only look at the machine (its processor, disks, memory, ports, the kernel's log): Kild runs its own fixed list and nothing else, and notes each run in the audit log. Off: the commands are only for copying, and what they print can be pasted."))
	setFixCheckTime = config.NewDuration("fixes.checks.timeout", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 60_000), config.StepOf(1000), config.GroupOf("How to fix"), config.IsAdvanced(),
		config.Desc("Longest check", "A check that takes longer is ended, and what it printed until then is shown."))
	setFixCheckOutput = config.NewInt("fixes.checks.max_output_bytes", 64<<10, config.UnitOf("bytes"), config.Range(1024, 1<<20), config.GroupOf("How to fix"), config.IsAdvanced(),
		config.Desc("Output of a check", "How much of what a check prints is kept. The rest is cut."))
	setFixCheckParallel = config.NewInt("fixes.checks.max_parallel", 4, config.Range(1, 64), config.GroupOf("How to fix"), config.IsAdvanced(),
		config.Desc("Checks at once", "How many checks run at the same time over all machines. The same check runs once at a time on each machine."))
	setFixPaste = config.NewInt("fixes.paste.max_bytes", 64<<10, config.UnitOf("bytes"), config.Range(1024, 1<<20), config.GroupOf("How to fix"), config.IsAdvanced(),
		config.Desc("Pasted output", "How much text can be pasted as what a command printed."))
)

// agentChecks is the agent connection's part that looks at its machine (*agent.Client).
type agentChecks interface {
	RunCheck(ctx context.Context, id string, port int, limit time.Duration, size int) (*agentv1.RunCheckResponse, error)
}

// FixMachine is the machine a failure happened on, and whether its checks can run there.
type FixMachine struct {
	Node   string `json:"node,omitempty" doc:"server for this server's own machine, else a node's id. Empty: it is not known which one, or it is none of Kild's."`
	Name   string `json:"name,omitempty" doc:"The machine's name."`
	CanRun bool   `json:"canRun" doc:"You can run checks there now."`
	Code   string `json:"code,omitempty" doc:"Why not: checks_off, admin_only, token_limited, unknown_machine, node_not_found, node_unreachable or no_agent."`
	Why    string `json:"why,omitempty" doc:"The same in words, with what to do instead."`
}

// FixCheck is a look at a machine that Kild can take itself.
type FixCheck struct {
	ID       string   `json:"id" doc:"What a step of a hint names in check."`
	Title    string   `json:"title" doc:"What it looks at."`
	Root     bool     `json:"root,omitempty" doc:"It runs as root. The others run as nobody."`
	Port     bool     `json:"port,omitempty" doc:"A run needs a port."`
	Commands []string `json:"commands" nullable:"false" doc:"What it starts, as a person would type it; {1} is the port."`
	OneOf    bool     `json:"oneOf,omitempty" doc:"It starts one of the commands: which one depends on what runs that machine's services (systemd or something else), and only its agent knows that."`
}

// FixChecks is every check, and where they would run.
type FixChecks struct {
	Machine FixMachine `json:"machine"`
	Checks  []FixCheck `json:"checks" nullable:"false"`
}

// FixOutput is what a command printed: run by Kild, or pasted by a person.
type FixOutput struct {
	Check     string    `json:"check,omitempty" doc:"The check, when it is one."`
	Commands  []string  `json:"commands,omitempty" nullable:"false" doc:"What ran."`
	Line      string    `json:"line" doc:"The line that matters: for lscpu \"x86-64-v2, no AVX2\", else the first one. Empty when nothing was printed."`
	Output    string    `json:"output" doc:"All of it, as plain text: without a terminal's colours and control characters, and with secrets masked."`
	ExitCode  int       `json:"exitCode,omitempty" doc:"Of the first program that failed; -1 when it was ended."`
	Truncated bool      `json:"truncated,omitempty" doc:"There was more than the limit (fixes.checks.max_output_bytes, fixes.paste.max_bytes)."`
	TimedOut  bool      `json:"timedOut,omitempty" doc:"It took longer than fixes.checks.timeout and was ended."`
	Missing   string    `json:"missing,omitempty" doc:"A program is not installed on the machine: which, and the command that installs it."`
	Masked    int       `json:"masked,omitempty" doc:"How many secrets were masked in it."`
	Pasted    bool      `json:"pasted,omitempty" doc:"A person pasted it."`
	Node      string    `json:"node,omitempty" doc:"The machine it ran on."`
	NodeName  string    `json:"nodeName,omitempty"`
	At        time.Time `json:"at"`
}

// failedOn is the machine a deployment failed on, or where all of it runs. ""
// when that is not one machine of Kild's, or nobody wrote it down.
func (s *Server) failedOn(d *domain.Deployment) string {
	snap := deploy.ReadSnapshot(d)
	node := snap.Node
	switch {
	case snap.Foreign:
		return "" // in a cluster
	case node != "":
		return node
	case !s.fleet.On():
		return nodes.ServerID // there is no other machine
	}
	for _, r := range s.fleet.Book.Of(d.ID) {
		if node != "" && r.Node != node {
			return ""
		}
		node = r.Node
	}
	return node
}

// fixMachine says whether p can run checks on a machine now, without asking the machine.
func (s *Server) fixMachine(ctx context.Context, node string) FixMachine {
	m := FixMachine{Node: node}
	no := func(code, why string) FixMachine { m.Code, m.Why = code, why; return m }
	var pb *Problem
	if _, err := s.instanceAdmin(ctx, authz.Manage); errors.As(err, &pb) {
		if pb.Code == "token_limited" {
			return no(pb.Code, pb.Detail)
		}
		return no("admin_only", "Only admins of this Kild can look at its machines. Ask one, or run the command there yourself and paste what it prints.")
	}
	switch node { // after that: which machines there are is for admins
	case "":
	case nodes.ServerID:
		m.Name = thisHost
	default:
		m.Name = s.nodes.Name(node)
	}
	switch {
	case !setFixChecks.Get(s.cfg, config.Instance):
		return no("checks_off", "Checks are turned off (fixes.checks.enabled). Turn them on in Settings, or run the command yourself and paste what it prints.")
	case node == "":
		return no("unknown_machine", "It is not known which machine this failed on: it ran on several, in a cluster, or before Kild wrote that down. Run the command on the right one and paste what it prints.")
	case node == nodes.ServerID:
		if _, ok := s.agentOf("").(agentChecks); !ok {
			return no("no_agent", "This Kild runs without the kild agent, which runs the checks (deploy.agent is off, or this is not Linux). Run the command yourself and paste what it prints.")
		}
		return ran(m)
	case !s.nodes.Has(node):
		n, err := s.nodes.Get(ctx, node) // by its name
		if err != nil {
			return no("node_not_found", "This machine is not part of Kild: it was removed, or it has another name (Settings › Nodes lists them). Run the command there yourself and paste what it prints, or deploy again and look at the new one.")
		}
		node, m.Node, m.Name = n.ID, n.ID, n.Name
	}
	if err := s.nodes.Reach(node); err != nil {
		var away *nodes.Unreachable
		if errors.As(err, &away) {
			err = away
		}
		return no("node_unreachable", strings.TrimSuffix(err.Error(), ".")+". Until it is back: run the command on it yourself and paste what it prints.")
	}
	return ran(m)
}

func ran(m FixMachine) FixMachine { m.CanRun = true; return m }

// checkRun is one run of a check.
type checkRun struct {
	Deployment string `json:"deployment,omitempty" doc:"Run it on the machine this deployment failed on."`
	Node       string `json:"node,omitempty" doc:"Or on this machine: a node's id or name, or server (the default) for this server's own."`
	Port       int    `json:"port,omitempty" minimum:"0" maximum:"65535" doc:"The port, for a check that needs one."`
}

// where resolves the machine of a run, and the environment whose secrets are masked in what it prints.
func (s *Server) where(ctx context.Context, p *auth.Principal, deployment, node string) (at, env string, err error) {
	if deployment == "" {
		if node == "" {
			node = nodes.ServerID
		}
		return node, "", nil
	}
	d, err := s.deployment(ctx, p, authz.Read, deployment)
	if err != nil {
		return "", "", err
	}
	return s.failedOn(d), d.EnvironmentID, nil
}

func (s *Server) runCheck(ctx context.Context, id string, in checkRun) (*FixOutput, error) {
	p, err := s.instanceAdmin(ctx, authz.Manage)
	if err != nil {
		return nil, err
	}
	c, ok := fixes.CheckByID(id)
	if !ok {
		return nil, problem(http.StatusNotFound, "check_not_found", "No such check", fmt.Sprintf("Kild has no check called %q. GET /v1/fixes/checks lists them, and so does: kild fixes checks", id))
	}
	if _, err := c.Programs(initsys.Systemd, strconv.Itoa(in.Port)); err != nil {
		return nil, problem(http.StatusUnprocessableEntity, "port_needed", "This check needs a port", "Say which port to look at, a whole number from 1 to 65535.")
	}
	at, env, err := s.where(ctx, p, in.Deployment, in.Node)
	if err != nil {
		return nil, err
	}
	m := s.fixMachine(ctx, at)
	if !m.CanRun {
		status := http.StatusConflict
		switch m.Code {
		case "node_not_found":
			status = http.StatusNotFound
		case "node_unreachable", "no_agent":
			status = http.StatusServiceUnavailable
		}
		return nil, problem(status, m.Code, "Kild can't run this check now", m.Why)
	}
	limit := setFixCheckParallel.Get(s.cfg, config.Instance)
	if n := s.fixRuns.Add(1); int(n) > limit {
		s.fixRuns.Add(-1)
		return nil, problem(http.StatusTooManyRequests, "too_many_checks", "Too many checks at once",
			fmt.Sprintf("%d checks run right now, which is the most (fixes.checks.max_parallel). They take seconds: try again in a moment.", limit))
	}
	defer s.fixRuns.Add(-1)
	meta := map[string]any{"check": c.ID, "root": c.Root}
	if c.Port {
		meta["port"] = in.Port
	}
	if in.Deployment != "" {
		meta["deployment"] = in.Deployment
	}
	// Written down first, and nothing runs unwritten.
	if err := audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "fix.check.run", TargetKind: "node", TargetID: m.Node, TargetName: m.Name, Meta: meta}); err != nil {
		s.log.Error("audit a check", "check", c.ID, "err", err)
		return nil, problem(http.StatusServiceUnavailable, "not_recorded", "The check was not run", "Kild notes every check in the audit log before it runs, and that failed. Look at Kild's own log for the reason, then try again.")
	}
	most := setFixCheckTime.Get(s.cfg, config.Instance)
	node := m.Node
	if node == nodes.ServerID {
		node = ""
	}
	cctx, cancel := context.WithTimeout(ctx, most+5*time.Second)
	defer cancel()
	size := setFixCheckOutput.Get(s.cfg, config.Instance)
	res, err := s.agentOf(node).(agentChecks).RunCheck(cctx, c.ID, in.Port, most, size)
	if err != nil {
		if ctx.Err() != nil { // the sheet was closed
			return nil, ctx.Err()
		}
		return nil, checkErr(err, m)
	}
	// The machine may be somebody else's by now: what it sends is held to the same limits here.
	raw := res.Output[:min(len(res.Output), 2*size)]
	text, cut := fixes.Clip(fixes.Clean(raw), size, c.Log())
	out := s.fixOutput(c.ID, text, env)
	for _, l := range res.Commands[:min(len(res.Commands), 8)] {
		out.Commands = append(out.Commands, nodes.Clean(l, 500))
	}
	out.ExitCode, out.TimedOut, out.Missing = int(res.ExitCode), res.TimedOut, nodes.Clean(res.Missing, 500)
	out.Truncated = res.Truncated || cut || len(raw) < len(res.Output)
	out.Node, out.NodeName = m.Node, m.Name
	return out, nil
}

// fixOutput is an output as every caller gets it. text is clean (fixes.Clean).
func (s *Server) fixOutput(check, text, env string) *FixOutput {
	text, masked := s.redactorOf(env).redact(text)
	return &FixOutput{Check: check, Line: fixes.Line(check, text), Output: text, Masked: masked, At: time.Now().UTC()}
}

// checkErr is what a machine's agent answered instead of an output.
func checkErr(err error, m FixMachine) error {
	const paste = " Or run the command there yourself and paste what it prints."
	remote := m.Node != nodes.ServerID
	said := nodes.Clean(connectMsg(err), 500)
	var away *nodes.Unreachable
	var unknown *nodes.Unknown
	switch {
	case errors.As(err, &unknown):
		return problem(http.StatusBadGateway, "node_went_away", "The machine went away",
			"The connection to "+m.Name+" ended while the check ran. A check changes nothing, so once the machine is back (Settings › Nodes) you can simply run it again."+paste)
	case errors.As(err, &away):
		return problem(http.StatusServiceUnavailable, "node_unreachable", "The machine is not reachable", strings.TrimSuffix(away.Detail, ".")+"."+paste)
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented:
		fix := "Restart the agent, so that it runs this server's version: " + initsys.Host().Restart("kild-agent") + "."
		if remote {
			fix = "Update it: kild nodes update " + m.Name + "."
		}
		return problem(http.StatusConflict, "agent_too_old", "The kild agent of this machine is older", "The agent on "+m.Name+" does not know this check yet. "+fix+paste)
	case connect.CodeFailedPrecondition:
		return problem(http.StatusConflict, "check_refused", "The machine does not run this check", sentence(said)+paste)
	case connect.CodeAborted:
		return problem(http.StatusConflict, "check_running", "This check runs already", "Somebody started it on "+m.Name+" a moment ago, and each check runs once at a time. Wait a few seconds and run it again.")
	case connect.CodeUnavailable:
		return problem(http.StatusServiceUnavailable, "agent_unreachable", "The kild agent does not answer",
			"The kild agent on "+m.Name+" runs the checks, and it did not answer ("+said+"). Look at it: "+initsys.Host().Hint("status", "kild-agent")+", start it: "+initsys.Host().Hint("start", "kild-agent")+"."+paste)
	}
	if errors.Is(err, context.DeadlineExceeded) || connect.CodeOf(err) == connect.CodeDeadlineExceeded {
		return problem(http.StatusGatewayTimeout, "check_timeout", "The machine took too long to answer", m.Name+" is overloaded, or something the check reads hangs, such as a disk. Try again, or raise fixes.checks.timeout in Settings."+paste)
	}
	return err
}

func (s *Server) registerFixChecks() {
	tags := []string{"Errors"}
	type checksIn struct {
		Deployment string `query:"deployment" doc:"The machine this deployment failed on."`
		Node       string `query:"node" doc:"Or this machine: a node's id or name, or server (the default) for this server's own."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-fix-checks", Method: http.MethodGet, Path: "/v1/fixes/checks", Tags: tags,
		Summary: "Checks Kild can run",
		Description: "The commands of GET /v1/fixes that Kild can run itself, because they only look at a machine: each reads, is quick, and installs and changes nothing. " +
			"A step of a hint names its check in check. The answer also says on which machine they would run and whether you can run them there now, else why not. " +
			"The machine itself is not asked: a run can still find its agent stopped or too old."},
		func(ctx context.Context, in *checksIn) (*struct{ Body FixChecks }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			at, _, err := s.where(ctx, p, in.Deployment, in.Node)
			if err != nil {
				return nil, s.fail(err)
			}
			out := FixChecks{Machine: s.fixMachine(ctx, at), Checks: []FixCheck{}}
			for _, c := range fixes.Checks() {
				v := FixCheck{ID: c.ID, Title: c.Title, Root: c.Root, Port: c.Port, Commands: c.Commands(initsys.Host(), "")}
				if out.Machine.Node != nodes.ServerID {
					v.Commands, v.OneOf = c.Anywhere()
				}
				out.Checks = append(out.Checks, v)
			}
			return &struct{ Body FixChecks }{out}, nil
		})

	type runCheckIn struct {
		ID   string `path:"id" doc:"The check's id."`
		Body checkRun
	}
	type outputOut struct {
		CacheControl string `header:"Cache-Control"`
		Body         *FixOutput
	}
	huma.Register(s.api, huma.Operation{OperationID: "run-fix-check", Method: http.MethodPost, Path: "/v1/fixes/checks/{id}/run", Tags: tags,
		Summary: "Run a check (admins)",
		Description: "Runs one check on the machine a deployment failed on, or on the given one, and returns what it printed. The kild agent there runs it: a check that needs root as root, without a password, the others as nobody. " +
			"What it starts is fixed in Kild's code, no shell is involved, and only the port can be chosen. " +
			"It takes at most fixes.checks.timeout and prints at most fixes.checks.max_output_bytes; each check runs once at a time on a machine, and fixes.checks.max_parallel run in all. Closing the request ends it. " +
			"Each run is noted in the audit log (fix.check.run) with the check, the machine and who ran it, never with what it printed, and nothing is stored: an Idempotency-Key is ignored. " +
			"A machine that can not run it answers with why, and what to do: checks_off, no_agent, agent_too_old, agent_unreachable, node_unreachable, node_went_away, unknown_machine, check_refused, check_running, check_timeout."},
		func(ctx context.Context, in *runCheckIn) (*outputOut, error) {
			out, err := s.runCheck(ctx, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return &outputOut{"no-store", out}, nil
		})

	type readFixOutputIn struct {
		Body struct {
			Text       string `json:"text" doc:"What the command printed. Longest: fixes.paste.max_bytes."`
			Check      string `json:"check,omitempty" maxLength:"64" doc:"The step's check, when it has one: then the line that matters is found the same way as for a run."`
			Deployment string `json:"deployment,omitempty" doc:"The deployment it is about: for people who can change it, the secrets of its environment are masked in the text. What looks like a password or a token always is."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "read-fix-output", Method: http.MethodPost, Path: "/v1/fixes/outputs", Tags: tags, MaxBodyBytes: 8 << 20, // so that fixes.paste.max_bytes speaks first
		Summary: "Read a pasted output",
		Description: "Takes what a person copied from a terminal and returns it as a run of a check would: as plain text, with secrets masked, and with the line that matters. " +
			"For commands Kild does not run, and machines it can not reach. Nothing is stored."},
		func(ctx context.Context, in *readFixOutputIn) (*outputOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, env, err := s.where(ctx, p, in.Body.Deployment, "")
			if err != nil {
				return nil, s.fail(err)
			}
			if env != "" && !s.can(ctx, p, authz.Stage, env) {
				env = "" // what is masked would tell a reader which of their guesses is a secret
			}
			text := fixes.Clean([]byte(in.Body.Text))
			if strings.TrimSpace(text) == "" {
				return nil, problem(http.StatusUnprocessableEntity, "empty", "Nothing to read", "The text is empty. Run the command, select what it prints and paste that.")
			}
			most := setFixPaste.Get(s.cfg, config.Instance)
			if len(text) > most {
				return nil, problem(http.StatusRequestEntityTooLarge, "too_large", "Too much text",
					fmt.Sprintf("It is %d KB, and at most %d KB can be pasted (fixes.paste.max_bytes). Paste the part that matters, such as the last lines.", len(text)>>10, most>>10))
			}
			out := s.fixOutput(in.Body.Check, text, env)
			out.Pasted = true
			return &outputOut{"no-store", out}, nil
		})
}
