package api

// What starts workflows from outside (D382): the addresses of their webhooks, and what is wrong with their queues.
//
// A webhook's address and secrets are in Kild's own store, beside the other secrets, and not in the workflow file of the
// environment. The code only says that there is one and how its calls are checked.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/functions"
	"github.com/oxums/kild/core/secrets"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/workflows"
)

// kindHook is the record of a webhook, in the scope of its environment. Its id is the address.
const kindHook = "workflow.webhook"

// HookPath is where the calls of webhooks arrive, followed by the address.
const HookPath = "/wf/"

// hookAddress: 160 random bits, which nobody finds by trying.
var hookAddress = regexp.MustCompile(`^[a-z2-7]{32}$`)

func newHookAddress() string {
	return strings.ToLower(rand.Text() + rand.Text())[:32]
}

type hookRecord struct {
	Project  string `json:"project"`
	Service  string `json:"service"`
	Workflow string `json:"workflow"`
	// Secrets are by what they check, each time the one of now first. A version may check in another way, and the one
	// before it may come back: its sender still has the secret of then.
	Secrets map[string][]hookSecret `json:"secrets,omitempty"`
}

type hookSecret struct {
	Sealed string     `json:"sealed"`
	At     time.Time  `json:"at"`
	Until  *time.Time `json:"until,omitempty"` // of the ones before
}

// maxHookSecrets are kept for one check. Every call is compared with each.
const maxHookSecrets = 5

type hook struct {
	hookRecord
	Env, Address string
	Check        string // what the code says
}

// now is the secret that is given to the sender, or nil.
func (h *hook) now() *hookSecret {
	if l := h.Secrets[h.Check]; len(l) > 0 {
		return &l[0]
	}
	return nil
}

// before is until when a secret from before works too, or nil.
func (h *hook) before(now time.Time) (until *time.Time) {
	for _, x := range h.Secrets[h.Check] {
		if x.Until != nil && now.Before(*x.Until) && (until == nil || until.Before(*x.Until)) {
			until = x.Until
		}
	}
	return until
}

func readHook(r *store.Record) (*hook, error) {
	h := &hook{Env: r.ScopeID, Address: r.ID}
	return h, json.Unmarshal(r.Data, &h.hookRecord)
}

func hookSealedFor(address string) string { return kindHook + ":" + address }

func (s *Server) saveHook(ctx context.Context, tx store.Ops, h *hook) error {
	return tx.PutRecord(ctx, &store.Record{Kind: kindHook, ID: h.Address, Scope: "environment", ScopeID: h.Env, Data: mustJSON(h.hookRecord)})
}

// hooksOf are the webhooks of some environments, by environment, service and workflow.
func (s *Server) hooksOf(ctx context.Context, envs ...string) (map[[3]string]*hook, error) {
	out := map[[3]string]*hook{}
	if len(envs) == 0 {
		return out, nil
	}
	for p := (store.Page{Limit: 1000}); ; {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindHook, Scope: "environment", ScopeIDs: envs}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			h, err := readHook(r)
			if err != nil {
				return nil, err
			}
			out[[3]string{h.Env, h.Service, h.Workflow}] = h
		}
		if p.After = l.Next; p.After == "" {
			return out, nil
		}
	}
}

// makesSecret: Kild makes the first secret for such a check. For the others most senders make it.
func makesSecret(check string) bool {
	return check == workflows.HookSecret || check == workflows.HookGitHub
}

// hookFor is the webhook of a workflow, and makes it, or its secret, when nobody has asked for it before.
func (s *Server) hookFor(ctx context.Context, project, env, service, workflow, check string) (*hook, error) {
	w := s.workflows()
	w.hooksMu.Lock()
	defer w.hooksMu.Unlock()
	all, err := s.hooksOf(ctx, env)
	if err != nil {
		return nil, err
	}
	h := all[[3]string{env, service, workflow}]
	isNew := h == nil
	if isNew {
		h = &hook{Env: env, Address: newHookAddress(), hookRecord: hookRecord{Project: project, Service: service, Workflow: workflow}}
	}
	h.Check = check
	if h.now() == nil && makesSecret(check) {
		if err := s.setHookSecret(ctx, s.st, h, workflows.NewHookSecret(check), 0); err != nil {
			return nil, err
		}
	} else if !isNew {
		return h, nil
	}
	return h, s.saveHook(ctx, s.st, h)
}

// setHookSecret makes this the secret of the check that h has. The ones before go on for keep.
func (s *Server) setHookSecret(ctx context.Context, ks secrets.KeyStore, h *hook, secret string, keep time.Duration) error {
	sealed, err := s.st.Sealer().Seal(ctx, ks, secrets.Project(h.Project), hookSealedFor(h.Address), []byte(secret))
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	l := []hookSecret{{Sealed: sealed, At: now}}
	if keep > 0 {
		for _, x := range h.Secrets[h.Check] {
			if until := now.Add(keep); x.Until == nil {
				x.Until = &until
			}
			if now.Before(*x.Until) && len(l) < maxHookSecrets {
				l = append(l, x)
			}
		}
	}
	if h.Secrets == nil {
		h.Secrets = map[string][]hookSecret{}
	}
	h.Secrets[h.Check] = l
	return nil
}

func (s *Server) openHook(ctx context.Context, h *hook, sealed string) (string, error) {
	b, err := s.st.Sealer().Open(ctx, s.st, hookSealedFor(h.Address), sealed)
	return string(b), err
}

// hookSecrets are those that a call may be made with now: the current one, and the ones before for a while.
func (s *Server) hookSecrets(ctx context.Context, h *hook, now time.Time) (out []string, err error) {
	for _, x := range h.Secrets[h.Check] {
		if x.Until != nil && !now.Before(*x.Until) {
			continue
		}
		secret, err := s.openHook(ctx, h, x.Sealed)
		if err != nil {
			return nil, err
		}
		out = append(out, secret)
	}
	return out, nil
}

// dropHooks forgets the webhooks of a service, or of a whole environment, that was deleted.
func (s *Server) dropHooks(ctx context.Context, env, service string) error {
	w := s.workflows()
	w.hooksMu.Lock()
	defer w.hooksMu.Unlock()
	all, err := s.hooksOf(ctx, env)
	if err != nil {
		return err
	}
	for _, h := range all {
		if service != "" && h.Service != service {
			continue
		}
		if err := s.st.DeleteRecord(ctx, kindHook, h.Address); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		w.hookLogs.Delete(h.Address)
	}
	return nil
}

// ---- what comes in ----

// WorkflowWebhookCall is what became of one call. It never says what was in it.
type WorkflowWebhookCall struct {
	At     time.Time `json:"at"`
	Status int       `json:"status" doc:"What the sender got: 202 when it started a run, 200 when there was nothing to start, anything else when it was refused."`
	Reason string    `json:"reason,omitempty" doc:"Why it started nothing. The sender is not told when its call was refused for its secret or signature."`
	Run    string    `json:"run,omitempty" doc:"The run it started, now or when it was sent before."`
	Bytes  int       `json:"bytes" doc:"Of its body."`
	Test   bool      `json:"test,omitempty" doc:"Somebody tried it out from here."`
	Times  int       `json:"times,omitempty" doc:"How many calls were refused for this reason. At is the last of them."`
}

// hookLog is what one address did since Kild was started.
type hookLog struct {
	mu    sync.Mutex
	calls []WorkflowWebhookCall // the newest first
	full  time.Time             // until when its calls are spoken for
	told  time.Time             // when open pages last heard of a call that was refused
}

func (s *Server) hookLog(address string) *hookLog {
	v, _ := s.workflows().hookLogs.LoadOrStore(address, &hookLog{})
	return v.(*hookLog)
}

// take counts one call, or says how long there is no room for it: perSecond of them may come at once, and as many in every second.
func (l *hookLog) take(perSecond int, now time.Time) (wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	each := time.Second / time.Duration(perSecond)
	next := l.full
	if next.Before(now) {
		next = now
	}
	if next = next.Add(each); next.Sub(now) > time.Second {
		return next.Sub(now) - time.Second
	}
	l.full = next
	return 0
}

// toldEvery is how often pages hear of calls that were refused like one before them.
const toldEvery = 5 * time.Second

// add keeps a call, and says whether open pages should hear of it. Anyone with the address can make calls that are
// refused: they are one line for each reason and at most half of all, so that they hide none of the sender's.
func (l *hookLog) add(c WorkflowWebhookCall, most int) (tell bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	tell = true
	if c.Status >= 400 && !c.Test {
		c.Times = 1
		if i := slices.IndexFunc(l.calls, func(x WorkflowWebhookCall) bool { return x.Times > 0 && x.Status == c.Status && x.Reason == c.Reason }); i >= 0 {
			c.Times += l.calls[i].Times
			l.calls = slices.Delete(l.calls, i, i+1)
			tell = c.At.Sub(l.told) >= toldEvery
		}
		if tell {
			l.told = c.At
		}
	}
	l.calls = slices.Insert(l.calls, 0, c)
	for len(l.calls) > most {
		refused, oldest := 0, 0
		for i, x := range l.calls {
			if x.Times > 0 {
				refused, oldest = refused+1, i
			}
		}
		if refused <= most/2 {
			oldest = len(l.calls) - 1
		}
		l.calls = slices.Delete(l.calls, oldest, oldest+1)
	}
	return tell
}

func (l *hookLog) last() []WorkflowWebhookCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]WorkflowWebhookCall{}, l.calls...)
}

// hookGate bounds the calls that are in memory at the same time.
type hookGate struct {
	mu  sync.Mutex
	all int
	of  map[string]int // by address
}

// enter waits for a place for a call, for at most within. One address has at most a quarter of them, so that whoever
// knows one cannot close the others.
func (g *hookGate) enter(ctx context.Context, address string, most int, within time.Duration) bool {
	try := func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.all >= most || g.of[address] >= max(1, most/4) {
			return false
		}
		if g.of == nil {
			g.of = map[string]int{}
		}
		g.all++
		g.of[address]++
		return true
	}
	for end := time.Now().Add(within); !try(); {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond): // shortcut: who comes first is not always first
		}
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

func (g *hookGate) leave(address string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.all--
	if g.of[address]--; g.of[address] == 0 {
		delete(g.of, address)
	}
}

// hookAnswer is what a call gets.
type hookAnswer struct {
	status              int
	code, title, detail string
	why                 string // for the last calls, if that is not detail
	run                 string
	retry               time.Duration // when it may come again
}

// hookLater is for what goes away by itself, or when somebody does something here. Senders try again.
func hookLater(code, title, detail, why string) hookAnswer {
	return hookAnswer{status: http.StatusServiceUnavailable, code: code, title: title, detail: detail, why: why, retry: time.Minute}
}

// serveHook takes in a call of a webhook. Nothing of its body, its headers or its secrets is ever logged.
func (s *Server) serveHook(w http.ResponseWriter, r *http.Request) {
	ctx, address := r.Context(), r.PathValue("address")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeProblem(w, http.StatusMethodNotAllowed, "method_not_allowed", "This is the address of a webhook", "It takes POST requests only. Put it in at the service that is to call it.")
		return
	}
	h, err := s.hookAt(ctx, address)
	if err != nil {
		s.log.Error("workflows: the webhook of a call could not be read", "err", err)
		s.answerHook(w, hookLater("unavailable", "Not possible right now", "Kild could not read its own data. Try again later.", ""))
		return
	}
	if h == nil {
		writeProblem(w, http.StatusNotFound, "not_found", "No webhook has this address", "Copy the address again from the page of the workflow: it may have a new one.")
		return
	}
	now := time.Now()
	chain := s.envChain(ctx, &domain.Environment{ID: h.Env, ProjectID: h.Project})
	gate, most := &s.workflows().hookGate, workflows.SetHookOnce.Get(s.cfg, config.Instance)
	if !gate.enter(ctx, h.Address, most, workflows.SetHookRead.Get(s.cfg, config.Instance)) {
		a := hookAnswer{status: http.StatusTooManyRequests, code: "rate_limited", title: "Too many calls", retry: time.Second,
			detail: fmt.Sprintf("This address takes %d calls at the same time (a quarter of workflows.webhook.at_once). Try again in a moment.", max(1, most/4))}
		s.noteHook(h, a, 0, now, false)
		s.answerHook(w, a)
		return
	}
	defer gate.leave(h.Address)
	body, a := s.readHookBody(w, r, chain)
	if a.status == 0 {
		a = s.callHook(ctx, chain, h, r.Header, body, time.Now(), false)
	}
	s.noteHook(h, a, len(body), now, false)
	s.answerHook(w, a)
}

func (s *Server) hookAt(ctx context.Context, address string) (*hook, error) {
	if !hookAddress.MatchString(address) {
		return nil, nil
	}
	r, err := s.st.GetRecord(ctx, kindHook, address)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readHook(r)
}

func (s *Server) readHookBody(w http.ResponseWriter, r *http.Request, chain config.Chain) ([]byte, hookAnswer) {
	limit, key := workflows.SetHookBody.Get(s.cfg, config.Instance), workflows.SetHookBody.Key
	if most := workflows.SetMaxResult.Get(s.cfg, chain); most < limit {
		limit, key = most, workflows.SetMaxResult.Key
	}
	left := limit
	for name, l := range r.Header { // they are kept with the run too
		for _, v := range l {
			left -= len(name) + len(v)
		}
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(workflows.SetHookRead.Get(s.cfg, config.Instance))) // a connection without one is bounded by the server's own
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(max(left, 0))))
	switch {
	case errors.As(err, new(*http.MaxBytesError)):
		return nil, hookAnswer{status: http.StatusRequestEntityTooLarge, code: "too_large", title: "Too large",
			detail: fmt.Sprintf("A call has at most %s with its headers (%s).", workflows.Bytes(int64(limit)), key)}
	case err != nil:
		return nil, hookAnswer{status: http.StatusRequestTimeout, code: "incomplete", title: "Not complete",
			detail: fmt.Sprintf("The whole call has to arrive within %s (workflows.webhook.read_timeout).", workflows.SetHookRead.Get(s.cfg, config.Instance))}
	}
	return body, hookAnswer{}
}

// callHook checks a call and starts its run. The answer is good only once the run is stored: until then the sender has to try again.
func (s *Server) callHook(ctx context.Context, chain config.Chain, h *hook, header http.Header, body []byte, now time.Time, test bool) hookAnswer {
	eng := s.workflows().eng
	check, err := eng.Webhook(ctx, h.Project, h.Env, h.Service, h.Workflow)
	if err != nil {
		return s.hookFailed(h, err)
	}
	h.Check = check
	secrets, err := s.hookSecrets(ctx, h, now)
	if err != nil {
		s.log.Error("workflows: the secret of a webhook could not be opened", "service", h.Service, "workflow", h.Workflow, "err", err)
		return hookLater("unavailable", "Not possible right now", "Kild could not read its own data. Try again later.", "Its secret could not be opened: "+err.Error()+". Make a new one.")
	}
	key, err := workflows.CheckHook(check, secrets, header, body, workflows.SetHookTolerance.Get(s.cfg, chain), now)
	if err != nil {
		return hookAnswer{status: http.StatusUnauthorized, code: "unauthenticated", title: "Refused", detail: "The call is not signed the way this address needs it.", why: err.Error()}
	}
	if !test { // only now, or calls that anyone can make would use up the room of the sender's
		most := workflows.SetHookRate.Get(s.cfg, chain)
		if wait := s.hookLog(h.Address).take(most, now); wait > 0 {
			return hookAnswer{status: http.StatusTooManyRequests, code: "rate_limited", title: "Too many calls", retry: wait,
				detail: fmt.Sprintf("This address takes %d calls in a second (workflows.webhook.rate). Try again in a moment.", most)}
		}
	}
	if check == workflows.HookGitHub && header.Get("X-GitHub-Event") == "ping" {
		return hookAnswer{status: http.StatusOK, why: "GitHub only asked whether somebody is here. The secret is right."}
	}
	data := json.RawMessage(body)
	if len(body) == 0 {
		data = nil
	} else if !json.Valid(body) {
		data = mustJSON(string(body))
	}
	if test {
		key = workflows.OnWebhook + ":test:" + rand.Text() // the same one may be tried twice
	}
	id, created, err := eng.Start(workflows.Input{Project: h.Project, Env: h.Env, Service: h.Service, Name: h.Workflow, Data: data, Key: key,
		On: workflows.Event{Name: workflows.OnWebhook, ID: strings.TrimPrefix(key, workflows.OnWebhook+":"), Headers: workflows.HookHeaders(header)}})
	switch {
	case err != nil:
		return s.hookFailed(h, err)
	case !created:
		return hookAnswer{status: http.StatusOK, run: id, why: "It came before, and started this run then."}
	}
	return hookAnswer{status: http.StatusAccepted, run: id}
}

// hookFailed says what a sender gets for an error. What is wrong here is for the people here, and is not told to it.
func (s *Server) hookFailed(h *hook, err error) hookAnswer {
	var p *Problem
	if !errors.As(s.failWorkflows(err), &p) {
		p = &Problem{ErrorModel: huma.ErrorModel{Detail: "Kild could not store it. Its own log says why."}}
	}
	switch {
	case errors.Is(err, workflows.ErrNotFound), errors.Is(err, workflows.ErrGone):
		return hookAnswer{status: http.StatusNotFound, code: "not_found", title: "Nothing takes this call", detail: "The workflow of this address has no webhook any more.",
			why: "The version of the app that runs has no workflow " + h.Workflow + " with a webhook. Deploy one that has it, or remove the address at the sender."}
	case errors.As(err, new(workflows.Invalid)):
		return hookAnswer{status: http.StatusRequestEntityTooLarge, code: "too_large", title: "Too large", detail: p.Detail}
	case errors.As(err, new(workflows.Conflict)), errors.Is(err, workflows.ErrOff):
	default:
		s.log.Warn("workflows: a call of a webhook started nothing, and its sender is told to try again", "service", h.Service, "workflow", h.Workflow, "err", err)
	}
	return hookLater("busy", "Not possible right now", "No run can start at the moment. Try again later.", p.Detail)
}

func (s *Server) noteHook(h *hook, a hookAnswer, bytes int, now time.Time, test bool) WorkflowWebhookCall {
	c := WorkflowWebhookCall{At: now.UTC(), Status: a.status, Reason: cmp.Or(a.why, a.detail), Run: a.run, Bytes: bytes, Test: test}
	if s.hookLog(h.Address).add(c, workflows.SetHookCalls.Get(s.cfg, config.Instance)) {
		s.workflows().eng.Touch(h.Project, h.Env)
	}
	return c
}

func (s *Server) answerHook(w http.ResponseWriter, a hookAnswer) {
	if a.retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(a.retry.Seconds()))))
	}
	if a.status >= 300 {
		writeProblem(w, a.status, a.code, a.title, a.detail)
		return
	}
	writeWorkflowData(w, a.status, struct {
		Run string `json:"run,omitempty"`
	}{a.run})
}

// ---- what people see ----

// WorkflowWebhook is the webhook of a workflow for those who may deploy.
type WorkflowWebhook struct {
	Address   string                `json:"address" doc:"Where the sender posts to. Nobody can guess it, but it is no secret: senders and proxies write it into their logs."`
	Reachable bool                  `json:"reachable" doc:"False: this is an address in a private network, so nobody on the internet can call it. Set build.webhook_url or server.public_url."`
	Check     string                `json:"check" enum:"open,secret,github,stripe,standard" doc:"How a call is checked. The code says it. open: not at all, so anyone with the address can start the workflow."`
	Secret    bool                  `json:"secret" doc:"There is a secret to check calls with. Without one every call is refused, unless check is open."`
	SecretAt  *time.Time            `json:"secretAt,omitempty" doc:"Since when it is the one."`
	PrevUntil *time.Time            `json:"prevUntil,omitempty" doc:"Until then the secret before it works too."`
	Calls     []WorkflowWebhookCall `json:"calls" nullable:"false" doc:"The last calls since Kild was started, the newest first (workflows.webhook.calls_kept). Those that were refused for the same reason are one entry."`
}

// WorkflowWebhookSecret is the secret as it goes to the sender.
type WorkflowWebhookSecret struct {
	Secret    string     `json:"secret" doc:"Put it in at the sender."`
	PrevUntil *time.Time `json:"prevUntil,omitempty" doc:"Until then the secret before it works too."`
}

func (s *Server) hookURL(ctx context.Context, address string) string {
	return s.forgeWebhookBase(ctx) + HookPath + address
}

func (s *Server) hookView(ctx context.Context, h *hook) *WorkflowWebhook {
	out := &WorkflowWebhook{Address: s.hookURL(ctx, h.Address), Check: h.Check, PrevUntil: h.before(time.Now()), Calls: s.hookLog(h.Address).last()}
	out.Reachable = isPublicURL(out.Address)
	if x := h.now(); x != nil {
		out.Secret, out.SecretAt = true, &x.At
	}
	return out
}

// workflowTriggers completes what starts the workflows: the addresses of webhooks for those who may deploy, and what is wrong with queues.
func (s *Server) workflowTriggers(ctx context.Context, project string, o *workflows.Overview, may func(env string) bool) error {
	var hooked []string
	reads := map[string]map[string]workflows.WorkflowQueue{} // by environment and name
	for _, w := range o.Workflows {
		if w.Webhook != nil && !slices.Contains(hooked, w.EnvironmentID) {
			hooked = append(hooked, w.EnvironmentID)
		}
		for _, q := range w.Queues {
			if reads[w.EnvironmentID] == nil {
				reads[w.EnvironmentID] = map[string]workflows.WorkflowQueue{}
			}
			reads[w.EnvironmentID][q.Name] = q
		}
	}
	hooks, err := s.hooksOf(ctx, hooked...)
	if err != nil {
		return err
	}
	for env, l := range reads {
		if err := s.lookAtQueues(ctx, env, l); err != nil {
			return err
		}
	}
	for i := range o.Workflows {
		w := &o.Workflows[i]
		for j := range w.Queues {
			w.Queues[j] = reads[w.EnvironmentID][w.Queues[j].Name]
		}
		if w.Webhook == nil {
			continue
		}
		h := hooks[[3]string{w.EnvironmentID, w.ServiceID, w.Name}]
		if h != nil {
			h.Check = w.Webhook.Check
		}
		if may(w.EnvironmentID) && (h == nil || h.now() == nil && makesSecret(h.Check)) {
			if h, err = s.hookFor(ctx, project, w.EnvironmentID, w.ServiceID, w.Name, w.Webhook.Check); err != nil {
				return err
			}
		}
		w.Webhook.NoSecret = w.Webhook.Check != workflows.HookOpen && (h == nil || h.now() == nil)
		if h != nil && may(w.EnvironmentID) {
			w.Webhook.Address = s.hookURL(ctx, h.Address)
		}
	}
	return nil
}

// lookAtQueues finds the queues that start workflows of an environment, and says why one does not do what somebody expects.
func (s *Server) lookAtQueues(ctx context.Context, env string, l map[string]workflows.WorkflowQueue) error {
	doc, _, err := s.index.state(ctx, env)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(doc.Resources))
	for id := range doc.Resources {
		ids = append(ids, id)
	}
	slices.Sort(ids) // of two queues with one name it is the oldest, as in queues.Router
	shared := map[string]string{}
	for _, id := range ids {
		switch r := doc.Resources[id]; {
		case r == nil:
		case r.Kind == domain.KindQueue:
			if q, ok := l[r.Name]; ok && q.ID == "" {
				q.ID = id
				l[r.Name] = q
			}
		case r.Kind == domain.KindFunction:
			if sp := functions.Of(r); sp != nil {
				for _, c := range sp.Queues {
					shared[c.Queue] = r.Name
				}
			}
		}
	}
	var old map[string]bool // queues from before they were resources: a message makes one
	for name, q := range l {
		if q.ID == "" && old == nil {
			old = map[string]bool{}
			stats, err := s.st.QueueStats(ctx, env+"/", time.Now())
			if err != nil {
				return err
			}
			for _, x := range stats {
				old[strings.TrimPrefix(x.Queue, env+"/")] = true
			}
		}
		switch {
		case shared[name] != "":
			q.Problem = fmt.Sprintf("The function %s reads this queue too, and each message goes to only one of the two. Give one of them a queue of its own.", shared[name])
		case q.ID == "" && !old[name]:
			q.Problem = fmt.Sprintf("There is no queue named %s in this environment. Create it, or correct the name in the code and deploy.", name)
		}
		l[name] = q
	}
	return nil
}

type workflowHookIn struct {
	ID       string `path:"id" doc:"Service id."`
	Workflow string `path:"workflow" doc:"Name of the workflow."`
}

type workflowHookSecretIn struct {
	ID       string `path:"id" doc:"Service id."`
	Workflow string `path:"workflow" doc:"Name of the workflow."`
	Body     struct {
		Secret string `json:"secret,omitempty" maxLength:"500" doc:"The one that the sender made, as Stripe and most senders of Standard Webhooks do. Empty: Kild makes one."`
		Now    bool   `json:"now,omitempty" doc:"The secrets before it stop working at once, and not after workflows.webhook.secret_overlap. For when one got into the wrong hands."`
	}
}

type workflowHookRevealIn struct {
	ID       string `path:"id" doc:"Service id."`
	Workflow string `path:"workflow" doc:"Name of the workflow."`
	Confirm  bool   `query:"confirm" doc:"true, to confirm that the secret should be shown."`
}

type workflowHookTestIn struct {
	ID       string `path:"id" doc:"Service id."`
	Workflow string `path:"workflow" doc:"Name of the workflow."`
	Body     struct {
		Data    json.RawMessage   `json:"data,omitempty" doc:"The body of the call: any JSON."`
		Headers map[string]string `json:"headers,omitempty" maxProperties:"50" doc:"More headers, such as X-GitHub-Event."`
	}
}

func (s *Server) registerWorkflowTriggers(tags []string) {
	s.mux.HandleFunc(HookPath+"{address}", s.serveHook)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "call-workflow-webhook", Method: http.MethodPost, Path: HookPath + "{address}", Tags: tags,
		Summary: "Start a workflow through its webhook",
		Description: "For services outside that send events, such as GitHub and Stripe. Needs no token: the address is the one from get-workflow-webhook, and the workflow's code says how a call is checked. " +
			"The body, as JSON or else as text, becomes the data of the run. 202 means that the run is stored. A call that is sent again starts nothing and answers 200. At most workflows.webhook.rate calls in a second.",
		Parameters: []*huma.Param{{Name: "address", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"200": {Description: "It came before, or there is nothing to start"}, "202": {Description: "A run was started"}, "401": {Description: "The secret or the signature is missing or wrong"},
			"404": {Description: "No webhook has this address"}, "413": {Description: "Larger than workflows.webhook.max_body"}, "429": {Description: "Too many calls: see Retry-After"}, "503": {Description: "No run can start right now: see Retry-After"}}})

	eng := s.workflows().eng
	find := func(ctx context.Context, service, workflow string) (*hook, *domain.Project, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, nil, s.fail(err)
		}
		e, pr, _, _, err := s.resource(ctx, p, authz.Deploy, service)
		if err != nil {
			return nil, nil, s.fail(err)
		}
		check, err := eng.Webhook(ctx, pr.ID, e.ID, service, workflow)
		if err != nil {
			return nil, nil, s.failWorkflows(err)
		}
		h, err := s.hookFor(ctx, pr.ID, e.ID, service, workflow, check)
		return h, pr, s.fail(err)
	}
	// change does something to a webhook that is there, while nobody else does.
	change := func(ctx context.Context, h *hook, fn func(h *hook, tx store.Tx) error) (*hook, error) {
		w := s.workflows()
		w.hooksMu.Lock()
		defer w.hooksMu.Unlock()
		var now *hook
		err := s.st.Tx(ctx, func(tx store.Tx) error {
			r, err := tx.GetRecord(ctx, kindHook, h.Address)
			if err != nil {
				return err
			}
			if now, err = readHook(r); err != nil {
				return err
			}
			now.Check = h.Check
			return fn(now, tx)
		})
		if err == nil {
			eng.Touch(now.Project, now.Env)
		}
		return now, err
	}
	note := func(ctx context.Context, pr *domain.Project, h *hook, what string) {
		s.auditWorkflows(ctx, pr, audit.Entry{Action: "workflow.webhook_" + what, TargetKind: "service", TargetID: h.Service, TargetName: h.Workflow, Meta: map[string]any{"environment": h.Env}})
	}
	const path = "/v1/services/{id}/workflows/{workflow}/webhook"

	huma.Register(s.api, huma.Operation{OperationID: "get-workflow-webhook", Method: http.MethodGet, Path: path, Tags: tags,
		Summary:     "The address of a workflow's webhook, and its last calls",
		Description: "For a workflow whose code says webhook. It is made the first time somebody asks for it, and stays the same over deployments. Needs the deployer role. Live: project.<id>.workflows without ids, when a call came."},
		func(ctx context.Context, in *workflowHookIn) (*struct{ Body *WorkflowWebhook }, error) {
			h, _, err := find(ctx, in.ID, in.Workflow)
			if err != nil {
				return nil, err
			}
			return &struct{ Body *WorkflowWebhook }{s.hookView(ctx, h)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "set-workflow-webhook-secret", Method: http.MethodPost, Path: path + "/secret", Tags: tags,
		Summary: "Change the secret of a workflow's webhook",
		Description: "Kild makes one for you to put in at the sender, or you give the one that the sender made. Calls with the one before it are taken for workflows.webhook.secret_overlap more, " +
			"so that none is lost in between. Audited."},
		func(ctx context.Context, in *workflowHookSecretIn) (*struct{ Body WorkflowWebhookSecret }, error) {
			h, pr, err := find(ctx, in.ID, in.Workflow)
			if err != nil {
				return nil, err
			}
			secret := strings.TrimSpace(in.Body.Secret)
			if secret == "" {
				if secret = workflows.NewHookSecret(h.Check); secret == "" && h.Check == workflows.HookStripe {
					return nil, problem(http.StatusUnprocessableEntity, "secret_required", "Stripe makes the secret", "Add the address as an endpoint at Stripe, and give Kild the signing secret that Stripe shows for it. It begins with whsec_.")
				}
			}
			if err := workflows.UsableHookSecret(h.Check, secret); err != nil {
				return nil, s.failWorkflows(err)
			}
			keep := workflows.SetHookOverlap.Get(s.cfg, s.envChain(ctx, &domain.Environment{ID: h.Env, ProjectID: h.Project}))
			h, err = change(ctx, h, func(h *hook, tx store.Tx) error {
				if in.Body.Now {
					keep = 0
				}
				if err := s.setHookSecret(ctx, tx, h, secret, keep); err != nil {
					return err
				}
				return s.saveHook(ctx, tx, h)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			note(ctx, pr, h, "secret_changed")
			return &struct{ Body WorkflowWebhookSecret }{WorkflowWebhookSecret{secret, h.before(time.Now())}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "reveal-workflow-webhook-secret", Method: http.MethodPost, Path: path + "/reveal-secret", Tags: tags,
		Summary: "Show the secret of a workflow's webhook", Description: "To put it in at the sender. Needs ?confirm=true. Audited."},
		func(ctx context.Context, in *workflowHookRevealIn) (*struct{ Body WorkflowWebhookSecret }, error) {
			h, pr, err := find(ctx, in.ID, in.Workflow)
			if err != nil {
				return nil, err
			}
			if !in.Confirm {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", "Whoever sees the secret can start the workflow. Repeat the request with ?confirm=true to confirm.")
			}
			x := h.now()
			if x == nil {
				return nil, problem(http.StatusNotFound, "no_secret", "There is no secret", "Calls of this webhook are not checked, or the sender's secret was not given to Kild yet.")
			}
			secret, err := s.openHook(ctx, h, x.Sealed)
			if err != nil {
				return nil, s.fail(err)
			}
			note(ctx, pr, h, "secret_revealed")
			return &struct{ Body WorkflowWebhookSecret }{WorkflowWebhookSecret{secret, h.before(time.Now())}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "renew-workflow-webhook-address", Method: http.MethodPost, Path: path + "/address", Tags: tags,
		Summary: "Give a workflow's webhook a new address", Description: "For when too many know it. Calls to the address before it are refused at once. The secrets stay. Audited."},
		func(ctx context.Context, in *workflowHookIn) (*struct{ Body *WorkflowWebhook }, error) {
			h, pr, err := find(ctx, in.ID, in.Workflow)
			if err != nil {
				return nil, err
			}
			was := h.Address
			h, err = change(ctx, h, func(h *hook, tx store.Tx) error {
				was := *h
				h.Address = newHookAddress()
				for _, l := range h.Secrets { // they are sealed for one address
					for i := range l {
						secret, err := s.openHook(ctx, &was, l[i].Sealed)
						if err == nil {
							l[i].Sealed, err = s.st.Sealer().Seal(ctx, tx, secrets.Project(h.Project), hookSealedFor(h.Address), []byte(secret))
						}
						if err != nil {
							return err
						}
					}
				}
				if err := tx.DeleteRecord(ctx, kindHook, was.Address); err != nil {
					return err
				}
				return s.saveHook(ctx, tx, h)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.workflows().hookLogs.Delete(was)
			note(ctx, pr, h, "address_changed")
			return &struct{ Body *WorkflowWebhook }{s.hookView(ctx, h)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "test-workflow-webhook", Method: http.MethodPost, Path: path + "/test", Tags: tags,
		Summary:     "Try out a workflow's webhook",
		Description: "Kild signs a call the way the sender does and takes it in as one from outside, so it starts a real run. Answers with what became of it. Audited."},
		func(ctx context.Context, in *workflowHookTestIn) (*struct{ Body WorkflowWebhookCall }, error) {
			h, pr, err := find(ctx, in.ID, in.Workflow)
			if err != nil {
				return nil, err
			}
			now := time.Now()
			l, err := s.hookSecrets(ctx, h, now)
			if err != nil {
				return nil, s.fail(err)
			}
			header := http.Header{}
			for k, v := range in.Body.Headers {
				header.Set(k, v)
			}
			if len(l) > 0 || h.Check == workflows.HookOpen {
				for k, v := range workflows.SignHook(h.Check, append(l, "")[0], in.Body.Data, now) {
					header[k] = v
				}
			}
			chain := s.envChain(ctx, &domain.Environment{ID: h.Env, ProjectID: h.Project})
			c := s.noteHook(h, s.callHook(ctx, chain, h, header, in.Body.Data, now, true), len(in.Body.Data), now, true)
			note(ctx, pr, h, "tested")
			return &struct{ Body WorkflowWebhookCall }{c}, nil
		})
}
