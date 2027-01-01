package coding

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/ai/gateway"
	"github.com/lu2000luk/kild/core/coding/fxlink"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/sandbox"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// fx (fx.sh) does the work of a task whose sandbox has it (D457), and asks the
// model that Kild's own agent would have asked through core/ai/gateway. How it
// is told what to do, also while it works, is in acp.go.
//
// The way there is the exec that runs fx: a small helper is its parent
// (fxlink), listens on 127.0.0.1 in the sandbox and carries fx's requests over
// its own standard input and output. fx takes plain HTTP on loopback only, and
// every other way needs something that is not always there: the public address
// (behind a proxy or Cloudflare, with a certificate of its own, or none), a
// bridge address (another node, a microVM), an open network (isolated
// sandboxes, coding.egress.enforce). An exec works wherever the sandbox does.
//
// Everything that comes back is a stranger's word: code in the sandbox can
// speak for fx. It gets to the transcript, and nowhere else.

var (
	SetAgent = config.NewEnum("coding.agent", "auto", []string{"auto", "fx", "kild"}, scoped, config.GroupOf("Coding"),
		config.Desc("Coding agent", "Who does the work. auto: fx (fx.sh) when the workspace image has it, else Kild's own agent. fx: always fx, and a task fails where it is missing. kild: always Kild's own agent. Both ask the model of coding tasks (ai.coding.model) through Kild, with the same limits."))
	SetFxTokens = config.NewInt("coding.fx.max_tokens", 20_000_000, config.Range(0, 1e12), config.UnitOf("tokens"), config.ZeroMeans("No limit"), scoped, config.GroupOf("Coding"),
		config.Desc("Tokens per run of fx", "fx may use this many model tokens for a task, or for one answer in a workspace with all that is said meanwhile. Its subagents count too. The limits of Settings → AI hold as well."))
	SetFxUSD = config.NewFloat("coding.fx.max_usd", 20, config.Range(0, 1e6), config.StepOf(1), config.UnitOf("USD"), config.ZeroMeans("No limit"), scoped, config.GroupOf("Coding"),
		config.Desc("Cost per run of fx", "fx may spend this much on a task, or on one answer in a workspace with all that is said meanwhile. Models without a price count only towards the token limit."))
	SetFxRequests = config.NewInt("coding.fx.max_requests", 4, config.Range(1, 32), scoped, config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Requests of fx at once", "Model requests that one run of fx, with its subagents, has open at the same time; more wait."))
	SetFxBody = config.NewInt("coding.fx.max_body", 16<<20, config.Range(1<<20, 256<<20), config.UnitOf("B"), config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Size of a request of fx", "Largest model request that Kild takes from fx, images included. For each task Kild's server works on up to coding.fx.max_requests of them at once: count on six times their size in memory."))
	SetFxPort = config.NewInt("coding.fx.port", 41417, config.Range(1024, 65535), config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Port of fx's model", "The port on 127.0.0.1 inside the sandbox where fx reaches its model. When something else uses it, fx gets another one, and a workspace's next message then starts a new session with a summary."))
	SetFxGrace = config.NewDuration("coding.fx.stop_grace", 5*time.Second, config.UnitOf("ms"), config.Range(0, 300_000), config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Time for fx to stop", "How long a cancelled fx may take to end by itself before it is killed with all that it started."))
	SetFxLink = config.NewDuration("coding.fx.link_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(2000, 600_000), config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Lost connection to fx", "The connection between Kild and fx is given up after this long without a sign of life, and fx ends. fx also has this long to start, and to end once it is done. Answers that were on their way when it ended have it to arrive and be counted."))
	SetFxRetry = config.NewDuration("coding.fx.retry_for", 5*time.Minute, config.UnitOf("ms"), config.Range(0, 24*3_600_000), config.ZeroMeans("Not at all"), scoped, config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Ask the model again", "A model that is overloaded or away is asked again, with a longer wait each time. When it has not answered for this long, fx stops and says why."))
)

const (
	fxOldest   = "0.0.20"
	fxTokenEnv = "KILD_FX_TOKEN"
	fxProvider = "kild"     // fx's name for the way to the model
	fxLine     = 16 << 20   // the longest line of fx that is read, far beyond what it writes
	fxUnread   = 256        // lines for fx that it has not read yet
	fxDay      = 86_400_000 // the longest wait fx can be told, in ms: Kild knows when a model is stuck (ai.turn.idle_timeout)
)

// systemFx ends the system prompt of every request that fx makes. fx has its
// own words about its tools and reads the repository's instructions itself. %s
// is coding.command.timeout: fx looks at a command that takes long every now
// and then, and leaves it to the model when it is enough.
const systemFx = `You work for Kild, in a sandbox on a checkout of a git repository: the working directory. What follows holds before everything above.

` + rules + `
- Nobody can answer a question while you work: decide, and say what you assumed.
- A command may take %s at most. Stop one that takes longer.`

//go:embed all:fxbin
var fxbin embed.FS

var fxHelper = builtHelper // tests have one of their own

// builtHelper is kild-fx for a processor as uname names it, and a name that
// changes with it.
func builtHelper(machine string) (name string, zipped []byte, err error) {
	arch := map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[machine]
	if arch == "" {
		return "", nil, fmt.Errorf("fx has no build for the sandbox's processor (%s)", machine)
	}
	if zipped, err = fxbin.ReadFile("fxbin/kild-fx-" + arch + ".gz"); err != nil {
		return "", nil, errors.New("this build of Kild lacks the helper that runs fx (just kild-fx builds it)")
	}
	sum := sha256.Sum256(zipped)
	return "kild-fx-" + hex.EncodeToString(sum[:6]), zipped, nil
}

// fxBox is fx in one sandbox.
type fxBox struct {
	path    string // of fx
	version string
	helper  string // the path of kild-fx
	home    string // FX_HOME: outside the checkout, for the sandbox's user alone
	env     map[string]string
}

// fxProbe says what the sandbox has, a "key value" a line. $1 is the checkout.
const fxProbe = `[ -n "${HOME:-}" ] || { HOME=/root; echo "nohome 1"; }
PATH=$PATH:$HOME/.local/bin
export HOME PATH FX_AUTO_UPGRADE=0 NO_COLOR=1
fx=$(command -v fx) || exit 0
echo "path $fx"
echo "version $("$fx" --version </dev/null 2>/dev/null | head -n 1)"
"$fx" acp --help </dev/null 2>&1 | grep -q -e --permission-mode && echo "acp 1"
echo "machine $(uname -m)"
for d in "$HOME" /var/tmp /tmp; do
case $d/ in "$1"/*) continue ;; esac
d=$d/.kild-fx
if mkdir -p "$d" 2>/dev/null && chmod 700 "$d" 2>/dev/null && [ -w "$d" ]; then
echo "dir $d"
for f in "$d"/kild-fx-*; do [ -x "$f" ] && echo "has $f"; done
break
fi
done
exit 0`

// fxUpload puts its input at $1 when all $2 bytes of it came, instead of older helpers.
const fxUpload = `d=${1%/*}
cat >"$d/new" && [ "$(wc -c <"$d/new")" -eq "$2" ] && chmod 700 "$d/new" && rm -f "$d"/kild-fx-* && mv "$d/new" "$1"`

var fxVersion = regexp.MustCompile(`^(\d{1,6})\.(\d{1,6})\.(\d{1,6})[0-9A-Za-z.+-]{0,40}`)

func older(a, b string) bool {
	num := func(v string) (out []int) {
		for _, s := range fxVersion.FindStringSubmatch(v)[1:] {
			n, _ := strconv.Atoi(s)
			out = append(out, n)
		}
		return out
	}
	return slices.Compare(num(a), num(b)) < 0
}

// errNoFx is a sandbox without fx: nothing is wrong with it.
var errNoFx = errors.New("this workspace image has no fx. Put it there (curl -fsSL https://fx.sh/setup.sh | bash, and /root/.local/bin in PATH), or choose an image that has it in coding.image")

// findFx looks for fx in r's sandbox and gets it ready. The error says why it cannot do the work.
func (s *Service) findFx(ctx context.Context, r *record) (*fxBox, error) {
	wait := int(SetFxLink.Get(s.Config, config.Instance) / time.Millisecond)
	res, err := s.Sandboxes.Run(ctx, r.SandboxID, sandbox.SandboxExec{Args: []string{"/bin/sh", "-c", fxProbe, "sh", s.workdir()}, TimeoutMs: wait})
	if err != nil {
		return nil, fmt.Errorf("the sandbox could not be asked for fx: %w", err)
	}
	if res.TimedOut {
		return nil, errors.New("fx did not say its version in time (coding.fx.link_timeout)")
	}
	said := map[string]string{}
	has := map[string]bool{}
	for _, l := range strings.Split(res.Stdout, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), " ")
		if k == "has" {
			has[v] = true
		}
		said[k] = v
	}
	version := fxVersion.FindString(said["version"])
	switch ok := version != ""; {
	case said["path"] == "" || ok && said["acp"] == "" && !older(version, "1.0.0"): // or another program of that name: a viewer for JSON has one too
		return nil, errNoFx
	case !ok:
		return nil, fmt.Errorf("the fx of this workspace image (%s) does not work: it did not say its version. Try fx --version in the sandbox", said["path"])
	case older(version, fxOldest):
		return nil, fmt.Errorf("the fx of this workspace image is %s, and Kild needs %s or newer. Update it in the image (fx upgrade)", version, fxOldest)
	case said["acp"] == "":
		return nil, fmt.Errorf("the fx of this workspace image (%s) has no fx acp, which Kild needs to speak with it. Install a release from fx.sh", version)
	case said["dir"] == "":
		return nil, errors.New("the sandbox's user can write neither to its home folder nor to /var/tmp or /tmp, where fx keeps its files")
	}
	name, zipped, err := fxHelper(said["machine"])
	if err != nil {
		return nil, err
	}
	box := &fxBox{path: said["path"], version: version, helper: said["dir"] + "/" + name, home: said["dir"] + "/home"}
	if said["nohome"] != "" {
		box.env = map[string]string{"HOME": "/root"}
	}
	if has[box.helper] {
		return box, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(zipped))
	if err != nil {
		return nil, err
	}
	bin, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	res, err = s.Sandboxes.Run(ctx, r.SandboxID, sandbox.SandboxExec{Args: []string{"/bin/sh", "-c", fxUpload, "sh", box.helper, strconv.Itoa(len(bin))}, Input: bytes.NewReader(bin), TimeoutMs: wait})
	if err != nil {
		return nil, fmt.Errorf("Kild's helper for fx could not be copied into the sandbox: %w", err) //nolint:staticcheck // a name
	} else if res.ExitCode != 0 {
		return nil, fmt.Errorf("Kild's helper for fx could not be copied into the sandbox (exit %d): %s", res.ExitCode, tail(res.Stderr, 500)) //nolint:staticcheck // a name
	}
	return box, nil
}

// withFx lets fx do the work. done is false when it is not to, or did nothing
// at all: Kild's own agent does it then.
func (s *Service) withFx(ctx context.Context, w *atWork, l *ai.Loop, text string) (done bool, err error) {
	env, r, t := w.env, w.r, w.t
	want := SetAgent.Get(s.Config, env.chain())
	if want == "kild" {
		return false, nil
	}
	giveUp := func(err error) (bool, error) {
		switch {
		case ctx.Err() != nil:
			return true, ctx.Err()
		case want == "fx":
			return true, fmt.Errorf("coding.agent is fx, but %w. Or set coding.agent to auto in Settings → Coding: Kild's own agent does the work then", err)
		case !errors.Is(err, errNoFx):
			if e := (ai.LoopEvent{Type: "note", Text: "Kild's own agent does this: " + err.Error()}); !slices.ContainsFunc(t.events(), func(was ai.LoopEvent) bool { return was.Text == e.Text }) { // once, not at every message
				t.add(e)
			}
		}
		return false, nil
	}
	box, err := s.findFx(ctx, r)
	if err != nil {
		return giveUp(err)
	}
	r.Agent = "fx " + box.version
	t.mu.Lock() // a page may be reading it
	s.step(ctx, r, r.State, r.Message)
	t.mu.Unlock()
	run := func(prompt, session string) (worked bool, err error) {
		f := &fxRun{s: s, env: env, r: r, t: t, l: l, box: box, prompt: prompt, session: session, silence: SetFxLink.Get(s.Config, config.Instance),
			in: make(chan []byte, fxUnread), open: map[int]func(acpAnswer){}}
		err = f.do(ctx)
		return f.worked, err
	}
	if r.Session != "" {
		more, ok := missed(l.Messages, r.Heard)
		worked, err := false, errors.New("Kild's own agent answered in between") //nolint:staticcheck // a name
		if ok {
			worked, err = run(more+text, r.Session)
		}
		if worked || ctx.Err() != nil {
			return true, err
		}
		t.note("fx could not go on with its session, so a new one starts with a summary: " + err.Error())
		r.Session = ""
	}
	began := slices.ContainsFunc(t.events(), func(e ai.LoopEvent) bool { return e.Type == "text" || e.Type == "tool_call" })
	worked, err := run(story(l.Messages, began)+text, "")
	if worked {
		return true, err
	}
	return giveUp(fmt.Errorf("fx did not start: %w", err))
}

// missed is what the user said and fx has not answered, before what they say
// now: they said more while the sandbox woke, a limit was reached first, or the
// model failed. fx may know it then, with a note to let it be unless the user
// asks again.
// ok is false when Kild's own agent answered since: fx's session is out of date.
func missed(msgs []*aiv1.Message, heard int) (said string, ok bool) {
	for _, m := range msgs[min(heard, len(msgs)-1) : len(msgs)-1] {
		if m.Role == "assistant" {
			return "", false
		}
		if text := strings.TrimSpace(ai.Text(m)); text != "" {
			said += text + "\n\n"
		}
	}
	if said != "" {
		said = "This got no answer yet:\n" + said + "The user says now:\n"
	}
	return said, true
}

// story is what was said in a workspace before the last message, for a session
// that knows nothing of it: the user's words, and what each answer came to.
// Before anything was done (began) it is the task, and what the user added.
func story(msgs []*aiv1.Message, began bool) string {
	var sb strings.Builder
	if !began {
		for _, m := range msgs[:len(msgs)-1] {
			sb.WriteString(ai.Text(m) + "\n\n")
		}
		return sb.String()
	}
	answer := ""
	flush := func() {
		if answer != "" {
			sb.WriteString("You answered:\n" + answer + "\n\n")
		}
		answer = ""
	}
	for _, m := range msgs[:len(msgs)-1] {
		text := strings.TrimSpace(ai.Text(m))
		if text == "" {
			continue
		}
		if m.Role == "assistant" {
			answer = text
			continue
		}
		flush()
		sb.WriteString("The user said:\n" + text + "\n\n")
	}
	flush()
	return "You go on with work that began before. The files are as it left them. What was said until now:\n\n" + sb.String() + "The user says now:\n"
}

// fxRun is one start of fx: a task, or an answer in a workspace.
type fxRun struct {
	s       *Service
	env     Env
	r       *record
	t       *transcript
	l       *ai.Loop
	g       *gateway.Gateway
	box     *fxBox
	prompt  string
	silence time.Duration // coding.fx.link_timeout
	alarm   *time.Timer   // rings when fx does not start, or does not end
	worked  bool          // it asked the model, or was about to; or no agent could in this sandbox

	mu       sync.Mutex // also held to touch t: after the end nobody does, whatever still comes in
	over     bool
	in       chan []byte             // lines for fx
	closed   bool                    // in is
	asked    int                     // requests that fx got
	open     map[int]func(acpAnswer) // those without an answer
	session  string                  // to go on with; then the one it works in
	talks    bool                    // it has the prompt
	answered bool                    // a turn came to its end, and
	failed   error                   // why the last one failed; or why fx did not start
	steers   []*steer
	late     []string // messages that fx has, by its own word
	heard    int      // so many of l.Messages are in its session
}

// still runs fn unless the run is over.
func (f *fxRun) still(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.over {
		fn()
	}
}

// do gives fx the prompt and waits for its end, which is one of these:
//
//   - a limit (spend, budget, tokens, turns): the gateway says which;
//   - ctx ended (cancelled, its time is up, Kild stops): fx gets SIGTERM and
//     coding.fx.stop_grace, then the backend kills it with all its processes.
//     Its session is as good after that as after an answer;
//   - its answer, or without one its exit code;
//   - a broken connection: the sandbox or its node is gone. The other side
//     notices too and ends fx.
func (f *fxRun) do(ctx context.Context) error {
	s, chain := f.s, f.env.chain()
	mine, end := context.WithCancel(ctx)
	defer end() // and with it the token
	atOnce, grace := SetFxRequests.Get(s.Config, chain), SetFxGrace.Get(s.Config, config.Instance)
	shown := ai.SetToolResultMax.Get(s.Config, chain)
	rules := fmt.Sprintf(systemFx, SetCommandTimeout.Get(s.Config, chain))
	if f.r.origin != nil {
		rules += systemAutomation
	}
	var own []*aiv1.Tool
	if s.asksSomebody(f.env, f.r) {
		rules, own = rules+systemAccess, []*aiv1.Tool{accessTool}
	}
	alive := func() { // each turn is activity, as a command of Kild's own agent is: it refills the sandbox's time
		if _, err := s.Sandboxes.KeepAlive(context.WithoutCancel(ctx), f.r.SandboxID); err != nil {
			s.Log.Debug("coding: keeping fx's sandbox", "task", f.r.ID, "err", err)
		}
	}
	var err error
	f.g, err = gateway.Ask(mine, s.AI, f.l, gateway.Options{
		Limits: gateway.Limits{AtOnce: atOnce, Body: int64(SetFxBody.Get(s.Config, config.Instance)), Write: f.silence, Tokens: uint64(SetFxTokens.Get(s.Config, chain)), //nolint:gosec // ranged
			CostMicros: uint64(SetFxUSD.Get(s.Config, chain) * 1e6), Turns: ai.SetMaxTurns.Get(s.Config, chain), Retry: SetFxRetry.Get(s.Config, chain)},
		Rules: rules, Helper: fxHelps, Asks: f.asks,
		Notes: f.notes, Own: own, Call: func(ctx context.Context, call *aiv1.Block) string {
			said, _ := s.requests(ctx, f.work(), call)
			return said
		},
		Emit: func(e ai.LoopEvent) {
			if e.Tool == "shell" {
				e.Result = shellSaid(e.Result)
			}
			if len(e.Result) > shown {
				e.Result = strings.ToValidUTF8(e.Result[:shown], "") + "\n…"
			}
			f.still(func() {
				if f.t.add(e); e.Type == "turn" {
					f.spoke()
				}
			})
			if e.Type == "turn" {
				alive()
			}
		},
		Used: func(u *ai.TokenUsage) { f.still(func() { f.t.used(u) }); alive() },
	})
	if err != nil { // Kild's own agent would not have a model either
		f.worked = true
		return err
	}

	conn, theirs := net.Pipe()
	until, kill := context.WithCancel(context.WithoutCancel(ctx))
	defer kill()
	ending, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(ending, func() { time.AfterFunc(grace, kill) })()
	f.alarm = time.AfterFunc(f.silence, func() {
		f.still(func() {
			if !f.answered {
				f.failed = errors.New("fx did not answer in time (coding.fx.link_timeout)")
			}
		})
		stop()
	})
	defer f.alarm.Stop()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+fxlink.PathRun, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.what(atOnce, grace))
	})
	once := func(fn http.HandlerFunc) http.HandlerFunc { // fx has one input and one output, and each that is read may hold a line of fxLine in memory
		var given atomic.Bool
		return func(w http.ResponseWriter, r *http.Request) {
			if given.Swap(true) {
				http.Error(w, "this is taken already", http.StatusConflict)
				return
			}
			fn(w, r)
		}
	}
	mux.HandleFunc("GET "+fxlink.PathInput, once(func(w http.ResponseWriter, r *http.Request) {
		f.still(f.begin)
		for {
			select {
			case line, more := <-f.in:
				if !more {
					return
				}
				_, _ = w.Write(line)
				_ = http.NewResponseController(w).Flush()
			case <-r.Context().Done():
				return
			}
		}
	}))
	mux.HandleFunc("POST "+fxlink.PathOutput, once(func(_ http.ResponseWriter, r *http.Request) {
		f.listen(r.Body)
		if ctx.Err() != nil { // fx is gone. The backend ends what it left running, as long as the helper is there (sdk/go/cutoff)
			kill()
			<-r.Context().Done()
		}
	}))
	mux.HandleFunc("GET "+fxlink.PathStop, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-ending.Done():
		case <-r.Context().Done():
		}
	})
	mux.Handle("/", f.g)
	// Until the exec has returned, also after kill: closed first, it would be the end of fx's input, and what has all of its input is not ended (D421).
	go func() { _ = link.Serve(context.WithoutCancel(ctx), conn, mux, f.silence, 2*atOnce+8) }()
	defer f.hearsUser(ctx)()

	// Through a shell: a helper that cannot be started is then an exit code, on every backend.
	req := sandbox.SandboxExec{Args: []string{"/bin/sh", "-c", `exec "$0" "$1"`, f.box.helper, f.silence.String()}, Env: f.box.env, Input: theirs}
	if limit, ok := ctx.Deadline(); ok {
		req.TimeoutMs = int((time.Until(limit) + grace + f.silence) / time.Millisecond)
	}
	var errs []byte // the end of what it says on stderr
	code, _, err := s.Sandboxes.Exec(until, f.r.SandboxID, req, func(stream string, b []byte) error {
		if stream == "stdout" {
			_, err := theirs.Write(b)
			return err
		}
		if errs = append(errs, b...); len(errs) > 16<<10 {
			errs = append([]byte(nil), errs[len(errs)-8<<10:]...)
		}
		return nil
	})
	_ = theirs.Close()
	f.g.Drain(f.silence)
	return f.end(ctx, code, err, tail(gateway.Blot(string(errs)), 2000))
}

// work is what a question of fx belongs to.
func (f *fxRun) work() *atWork {
	return &atWork{env: f.env, r: f.r, t: f.t, state: StateWorking, message: "The agent is working.", still: f.still, keeps: func() { // under mu, by still
		if f.heard > 0 {
			f.r.Session, f.r.Heard = f.session, f.heard
		}
		f.r.keeps(f.l.Messages)
	}}
}

// notes says what kept fx's commands from the network, and asks a person for the hosts (access.go): later waits for them.
func (f *fxRun) notes(ctx context.Context, results []gateway.Result) (notes []string, later func() []string) {
	s, w := f.s, f.work()
	all, _ := s.asks(ctx, f.r.ID)
	notes, open := make([]string, len(results)), make([][]string, len(results))
	for i, res := range results {
		text := shellSaid(res.Text)
		if res.Tool == "web_fetch" && len(text) > 4096 || res.Tool == "shell" && strings.HasPrefix(text, "exit 0\n") || res.Tool != "web_fetch" && res.Tool != "shell" { // that long it is a page, whose words are not a failure
			continue
		}
		if !res.New { // the same words as then, or the model reads all of it anew
			mine := slices.DeleteFunc(slices.Clone(all), func(a ask) bool { return a.Call != res.ID })
			if notes[i] = told(mine, false); len(mine) > 0 {
				continue
			}
		}
		var in struct{ Command, URL string }
		_ = json.Unmarshal(res.Input, &in)
		hosts, note := s.missed(ctx, f.r, firstNonEmpty(in.Command, in.URL), text)
		more := ""
		if res.New {
			more, open[i] = s.ask(ctx, w, want{call: res.ID, command: firstNonEmpty(in.Command, in.URL), hosts: hosts})
		} else if len(hosts) > 0 {
			more = offList(hosts)
		}
		notes[i] = strings.TrimSpace(note + "\n" + more)
	}
	ids := slices.Concat(open...)
	if len(ids) == 0 {
		return notes, nil
	}
	return notes, func() []string {
		s.waits(ctx, w, ids)
		more := make([]string, len(results))
		for i := range results {
			if len(open[i]) > 0 {
				more[i] = s.tells(w, open[i])
			}
		}
		return more
	}
}

// hearsUser gives fx what the user says from now on, until enough is called.
func (f *fxRun) hearsUser(ctx context.Context) (enough func()) {
	defer f.s.flip(f.r.ID)()
	j := f.s.at(f.r.ID)
	j.fx = f
	q, _ := f.s.Queue(ctx, f.r.ID) // said since the answer began; when it cannot be read, the next answer does that
	for _, m := range q {
		f.steer(m)
	}
	return func() {
		defer f.s.flip(f.r.ID)()
		j.fx = nil
	}
}

// what tells the helper what to run. The token goes this way alone: into fx's
// environment, not onto a disk or a command line.
func (f *fxRun) what(atOnce int, grace time.Duration) fxlink.Run {
	g := f.g
	model := map[string]any{"supports_tool_use": true}
	if n := g.Info.GetContextTokens(); n > 0 {
		model["context_window"] = n
	}
	if slices.Contains(g.Info.GetInputs(), "image") {
		model["supports_vision"] = true
	}
	settings, _ := json.MarshalIndent(map[string]any{
		"provider": fxProvider, "models": map[string]any{fxProvider: g.Model}, "auto_upgrade": false, "session_titles": false, "cache_warming": false,
		"providers": map[string]any{fxProvider: map[string]any{
			"protocol": "openai-chat-completions", "base_url": fxlink.Base, "auth": map[string]any{"type": "bearer", "env": fxTokenEnv},
			"timeouts": map[string]any{"first_response_ms": fxDay, "stall_ms": fxDay}, "model_metadata": map[string]any{g.Model: model},
		}},
	}, "", "  ")
	return fxlink.Run{Args: []string{f.box.path, "acp", "--permission-mode", "full-access", "--provider", fxProvider, "--model", g.Model},
		Dir: f.s.workdir(), Files: map[string]string{path.Join(f.box.home, "settings.json"): string(settings)},
		Env:  []string{fxTokenEnv + "=" + g.Token, "FX_HOME=" + f.box.home, "FX_AUTO_UPGRADE=0", "FX_MAX_AGENT_STEPS=0", "FX_NO_OPEN_BROWSER=1", "NO_COLOR=1"},
		Port: SetFxPort.Get(f.s.Config, config.Instance), AtOnce: atOnce, GraceMs: int(grace / time.Millisecond)}
}

// fxHelps knows fx's requests that are not the conversation itself: a
// subagent's, and the notes that take the place of a long conversation.
func fxHelps(system, lastUser string) bool {
	const notes = "You write compaction notes on an AI coding assistant's work with a user."
	return strings.Contains(system, "<subagent_role>") || strings.HasPrefix(system, notes) || strings.HasPrefix(lastUser, notes)
}

// shellSaid is the result of fx's shell tool as the page shows a command of
// Kild's own agent: how it ended, then what it printed. fx writes JSON there.
func shellSaid(result string) string {
	var r struct {
		State  string  `json:"state"`
		Exit   *int    `json:"exit_code"`
		Signal any     `json:"signal"`
		Error  string  `json:"error"`
		Output *string `json:"output_delta"`
		Cut    bool    `json:"output_truncated"`
	}
	dec := json.NewDecoder(strings.NewReader(result))
	if dec.Decode(&r) != nil || r.Output == nil {
		return result
	}
	head := r.State
	switch {
	case r.Exit != nil:
		head = fmt.Sprintf("exit %d", *r.Exit)
	case r.Signal != nil:
		head = fmt.Sprintf("ended by signal %v", r.Signal)
	case r.State == "running":
		head = "still running"
	}
	if r.Error != "" {
		head += ": " + r.Error
	}
	if r.Cut {
		*r.Output += "\n…"
	}
	return strings.TrimRight(head+"\n"+*r.Output, "\n") + result[dec.InputOffset():] // what follows is Kild's (notes)
}

// fxSession is the name of a session, far longer than fx's own are: it is kept with the task.
var fxSession = regexp.MustCompile(`^[0-9A-Za-z._-]{1,128}$`)

// end is what became of a run: nil when fx did the work.
func (f *fxRun) end(ctx context.Context, code int32, execErr error, errs string) error {
	defer f.s.flip(f.r.ID)()
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, tool := range f.g.Unanswered() {
		f.t.add(ai.LoopEvent{Type: "tool_result", ToolID: id, Tool: tool, Result: "No result: the task ended first.", IsError: true})
	}
	f.reads(f.late)
	f.over = true
	for _, m := range f.steers {
		m.goes()
	}
	st := f.g.State()
	f.worked = st.Asked || execErr != nil || f.answered && f.failed == nil // it does /rename without a model

	if f.heard > 0 { // else the session that was there still is the one to go on with, or there is none yet
		f.r.Session, f.r.Heard = f.session, f.heard
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case st.Cause != nil:
		return st.Cause
	case st.Failed != nil: // in Kild's words, which name the setting: fx only knows that it was refused, and calls that an answer
		return st.Failed
	case f.failed != nil || f.answered:
		return f.failed
	case execErr != nil:
		return fmt.Errorf("the connection to fx in the sandbox broke: %w", execErr)
	case errs == "" && code == 137:
		errs = "it was killed, most likely because the sandbox had no memory left (sandbox.memory.default)"
	case errs == "":
		errs = "it said nothing about it"
	}
	return fmt.Errorf("fx ended with exit code %d: %s", code, errs)
}
