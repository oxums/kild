package coding

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/egress/allow"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// A limited sandbox asks for a host (D386). A command that failed at a host
// off the list becomes a question to a person, and so does what the agent asks
// for ahead (request_access). Granted is one exact name for one task, and only
// its public addresses (sandbox.SetGrants), until the task ends.
//
// It is a border, so all of it is on this side: the server finds the hosts,
// asks, and changes the network. What runs in the sandbox can make a question
// appear, with the command that the model really gave, and cannot answer one.
//
// The agent waits for coding.access.hold. After that its run ends and frees its
// slot, the task says so (StateAsking), and the answer sets it to work again.
// That is also how a question outlives a restart.
//
// An automation asks as well, and nobody may be there: its question ends by
// itself (coding.access.wait), and where a model decides, its no is the answer.
// watches ends them, and tells whoever can answer.
//
// The questions are a record of their own, for the reason the line has one
// (chat.go). Whoever writes them holds flip.

var (
	SetAccessMode = config.NewEnum("coding.access.mode", "ask", []string{"ask", modeModel, "never"}, scoped, config.GroupOf("Coding"),
		config.Desc("When a coding sandbox needs another host", "ask: the agent waits, and you decide in the chat, for this task or for the project. model: a model may allow it for this task, and asks you when it is not sure. "+
			"A model can be fooled by what a stranger wrote, and then your code can leave to that host. never: the agent is told that it cannot reach the host. Automations wait for coding.access.wait at most, and do without what a model does not allow."))
	SetAccessMax = config.NewInt("coding.access.max", 10, config.Range(0, 1000), scoped, config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Questions per task", "A task asks for at most this many hosts. After that its agent is told that it cannot reach them."))
	SetAccessListed = config.NewInt("coding.access.listed_max", 100, config.Range(0, 10_000), scoped, config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Hosts opened from the list", "A host that is put on the list while a task runs opens for it without a question, at most this many. The next task has the whole list from the start."))
	SetAccessHold = config.NewDuration("coding.access.hold", 2*time.Minute, config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped, config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Agent waits for your answer", "How long the agent stays ready while it asks for a host. After that it rests and another task may have its slot. The question stays, and the task goes on by itself once you answer."))
	SetAccessWait = config.NewDuration("coding.access.wait", 30*time.Minute, config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped, config.GroupOf("Coding"),
		config.Desc("Automations wait for your answer", "When the task of an automation asks for a host, it waits this long for somebody to answer, and then goes on without it and asks no more. 0: nobody is asked."))
	SetAccessNotify = config.NewDuration("coding.access.notify_after", 30*time.Second, config.UnitOf("ms"), config.Range(0, 24*3_600_000), scoped, config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Notify you of a question", "When a coding task has waited this long for your answer about a host, you get a notification: whoever started it, or whom its automation runs as. To get none, mute \"Coding task needs your OK\" in your notification settings."))
	SetAccessLookup = config.NewDuration("coding.access.lookup_timeout", 5*time.Second, config.UnitOf("ms"), config.Range(100, 60_000), config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Look up a host", "Before a coding sandbox may ask for a host, and again when you allow it, Kild looks up its addresses. A name that leads to a private address is refused. The lookup is given up after this long."))
	SetAccessLabel = config.NewInt("coding.access.label_max", 40, config.Range(1, 63), config.GroupOf("Coding"), config.IsAdvanced(),
		config.Desc("Longest part of a host name", "A host with a longer part between its dots is refused without asking you: code or a key can leave in a name. So is one with a part that looks like a key."))
)

const accessKind = "coding.access"

// modeModel is coding.access.mode when a model decides first (approve.go).
const modeModel = "model"

// StateAsking is a task that waits until a person allows or denies a host.
const StateAsking = "asking"

// What became of a question.
const (
	AccessWaiting = "waiting"
	AccessAllowed = "allowed"
	AccessDenied  = "denied"
	AccessRefused = "refused" // by a rule: nobody was asked
	AccessGone    = "gone"    // the task went on or ended without an answer
)

const toolAccess = "request_access"

// errAsks ends the run of an agent that has waited long enough.
var errAsks = errors.New("it waits for a person to allow a host")

// AccessAsk is a host that a coding sandbox asked for.
type AccessAsk struct {
	ID         string     `json:"id" doc:"ask_… id."`
	Group      string     `json:"group" doc:"acc_… id, the same for all hosts of one command."`
	Host       string     `json:"host" doc:"One exact name. It never stands for the names below it."`
	Command    string     `json:"command,omitempty" doc:"The command that failed at the host, with secrets masked."`
	Reason     string     `json:"reason,omitempty" doc:"Why the agent wants it, in its own words. Text in the sandbox may have made them up."`
	State      string     `json:"state" enum:"waiting,allowed,denied,refused,gone" doc:"refused: a rule said no at once, and nobody was asked. gone: the task went on or ended without an answer."`
	Always     bool       `json:"always,omitempty" doc:"Allowed for the project (coding.egress.allow), not only for this task."`
	Why        string     `json:"why,omitempty" doc:"Why it was refused, or what answered it when no person did."`
	By         string     `json:"by,omitempty" doc:"Id of the person who answered, or who took it back."`
	ByName     string     `json:"byName,omitempty"`
	Checking   bool       `json:"checking,omitempty" doc:"Of one that waits: a model looks at it now (coding.access.mode model). You may answer meanwhile, and then its answer does not count."`
	Model      string     `json:"model,omitempty" doc:"The model whose words modelSaid are; absent: they are Kild's."`
	ModelSaid  string     `json:"modelSaid,omitempty" doc:"Why the model allowed it, or why it left it to a person. Without model: why none has a say about this host, or what went wrong. Text in the sandbox may have steered a model's words, so show them in quotes: they hold no quote marks."`
	ByModel    bool       `json:"byModel,omitempty" doc:"The model decided, and no person did. It says no only to an automation's task, where nobody is asked instead."`
	TakenBack  bool       `json:"takenBack,omitempty" doc:"It was allowed until the person in by took it back."`
	At         time.Time  `json:"at"`
	Until      *time.Time `json:"until,omitempty" doc:"Of an automation's task: it goes on without the host then, when neither a person nor a model has answered."`
	AnsweredAt *time.Time `json:"answeredAt,omitempty"`
}

// ask is what is stored of a question.
type ask struct {
	AccessAsk
	Call string `json:"call,omitempty"` // the tool call that wanted it
	Told bool   `json:"told,omitempty"` // the agent knows the answer
	Old  bool   `json:"old,omitempty"`  // the user said something since: a no does not hold any more
	// Listed: it was on the project's list by then, so nobody was asked.
	Listed bool `json:"listed,omitempty"`
	// Looked: a model was asked about it, whatever came of that.
	Looked bool `json:"looked,omitempty"`
	// Notified: whoever can answer got a notification.
	Notified bool `json:"notified,omitempty"`
}

func (s *Service) asks(ctx context.Context, id string) ([]ask, error) {
	var all []ask
	rec, err := s.Store.GetRecord(ctx, accessKind, id)
	if err == nil {
		err = json.Unmarshal(rec.Data, &all)
	} else if errors.Is(err, store.ErrNotFound) {
		err = nil
	}
	return all, err
}

func (s *Service) shown(all []ask) []AccessAsk {
	out := make([]AccessAsk, 0, len(all))
	for _, a := range all {
		_, looking := s.looking.Load(a.ID)
		a.Checking = looking && a.State == AccessWaiting
		out = append(out, a.AccessAsk)
	}
	return out
}

// Access lists the hosts that a task asked for, in that order.
func (s *Service) Access(ctx context.Context, id string) ([]AccessAsk, error) {
	all, err := s.asks(ctx, id)
	return s.shown(all), err
}

// putAsks is the write that keeps all for r. what is the event's kind; "": nothing that a page shows has changed.
func (s *Service) putAsks(ctx context.Context, r *record, all []ask, what string) func(store.Tx) error {
	return func(tx store.Tx) error {
		data, err := json.Marshal(all)
		if err != nil {
			return err
		}
		if err := tx.PutRecord(ctx, &store.Record{Kind: accessKind, ID: r.ID, Scope: "environment", ScopeID: r.EnvironmentID, Data: data}); err != nil || what == "" {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(r.EnvironmentID), what, r.ID, map[string]any{"access": s.shown(all)}))
	}
}

const (
	eventAsked    = "coding.access.asked"
	eventAnswered = "coding.access.answered"
)

func waiting(all []ask) (hosts []string) {
	for _, a := range all {
		if a.State == AccessWaiting {
			hosts = append(hosts, a.Host)
		}
	}
	return hosts
}

func asksFor(hosts []string) string {
	switch len(hosts) {
	case 0:
		return "It goes on."
	case 1:
		return "Waiting for you: it wants to reach " + hosts[0] + "."
	}
	return fmt.Sprintf("Waiting for you: it wants to reach %s and %d more.", hosts[0], len(hosts)-1)
}

// wants says what the questions wait for. person: for one, and not only for a model.
func (s *Service) wants(all []ask) (message string, person bool) {
	var looks, asks []string
	for _, a := range s.shown(all) {
		if a.Checking {
			looks = append(looks, a.Host)
		} else if a.State == AccessWaiting {
			asks = append(asks, a.Host)
		}
	}
	if len(asks) > 0 || len(looks) == 0 {
		return asksFor(asks), true
	}
	return "A model decides whether it may reach " + strings.Join(looks, ", ") + ".", false
}

// closes ends the questions that nobody answered, and lets a no be asked again: the user went on. why: the task ended.
func closes(all []ask, why string) (changed bool) {
	now := time.Now().UTC()
	for i := range all {
		switch a := &all[i]; {
		case a.State == AccessWaiting:
			a.State, a.Why, a.AnsweredAt, a.Told, changed = AccessGone, why, &now, true, true
		case (a.State == AccessDenied || a.State == AccessRefused) && !a.Old:
			a.Old, changed = true, true
		}
	}
	return changed
}

// drops is the write that ends r's open questions, if there are any. The caller holds flip.
func (s *Service) drops(ctx context.Context, r *record, why string) []func(store.Tx) error {
	all, err := s.asks(ctx, r.ID)
	if err != nil {
		s.Log.Warn("coding: the questions of a task", "task", r.ID, "err", err)
	}
	if !closes(all, why) {
		return nil
	}
	return []func(store.Tx) error{s.putAsks(ctx, r, all, eventAnswered)}
}

// ---- rules ----

// hostOf reads the host out of what an agent asks for: a name, name:port or a URL.
func hostOf(text string) string {
	text = strings.TrimSpace(text)
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	if u, err := url.Parse(text); err == nil {
		text = u.Hostname()
	}
	return strings.TrimSuffix(strings.ToLower(text), ".")
}

// inside are the names that only mean something in a network of one's own.
var inside = []string{"localhost", "local", "internal", "home.arpa"}

// refusal is why nobody is asked about a host; "": a person decides.
type refusal struct {
	why     string
	passing bool // a fault and no rule: it may be gone when it is asked for again
}

// refuses says why nobody is asked about host. listed: somebody put it on the project's list, and knows it.
func (s *Service) refuses(ctx context.Context, sandboxID, host string, listed bool) refusal {
	const known = ". If you know it, add it to coding.egress.allow"
	rule := func(why string) refusal { return refusal{why: why} }
	switch {
	case allow.IsAddress(host):
		return rule("it is an address, and only a name can be allowed here" + known)
	case strings.Contains(host, "*"):
		return rule("it is a wildcard, and only one exact name can be allowed here")
	case !strings.Contains(host, "."), slices.ContainsFunc(inside, func(top string) bool { return host == top || strings.HasSuffix(host, "."+top) }):
		return rule("it is a name of your own network, and a limited coding sandbox stays out of that. The project's next tasks reach it with coding.egress.enforce set to automations")
	case !allow.ValidHost(host):
		return rule("it is not a host name")
	case s.Own != nil && s.Own(host):
		return rule("it is a name of this Kild itself")
	}
	most := SetAccessLabel.Get(s.Config, config.Instance)
	for label := range strings.SplitSeq(host, ".") {
		if len(label) > most && !listed {
			return rule(fmt.Sprintf("a part of it is longer than %d characters, and data can leave in a name"+known, most))
		}
		if slices.ContainsFunc(strings.Split(label, "-"), likeKey) && !listed {
			return rule("a part of it looks like a key, and data can leave in a name" + known)
		}
	}
	if err := s.Sandboxes.Grantable(ctx, sandboxID, host); err != nil {
		return refusal{why: err.Error(), passing: passing(err)}
	}
	return s.leadsInside(ctx, host)
}

// passing says whether what keeps a host shut (sandbox.Grantable) is a fault and no rule.
func passing(err error) bool {
	var p *sandbox.Problem
	return !errors.As(err, &p) || p.Status != 409 && p.Status != 422
}

// likeKey reports a long run of letters and digits that change as often as in a key: words with a number do not.
func likeKey(part string) bool {
	changes := 0
	for i := 1; i < len(part); i++ {
		if (part[i] <= '9') != (part[i-1] <= '9') {
			changes++
		}
	}
	return len(part) >= 20 && changes >= 4
}

// leadsInside says why host's addresses rule it out. A name whose addresses nobody can say now is asked about:
// the network looks at every answer again (sandbox.SetGrants).
func (s *Service) leadsInside(ctx context.Context, host string) refusal {
	ctx, cancel := context.WithTimeout(ctx, SetAccessLookup.Get(s.Config, config.Instance))
	defer cancel()
	ips, err := s.Lookup(ctx, host)
	if missing := (*net.DNSError)(nil); errors.As(err, &missing) && missing.IsNotFound {
		return refusal{why: "there is no such host", passing: true}
	}
	for _, ip := range ips {
		if outbound.Blocked(allow.Embedded(ip)) {
			return refusal{why: "it leads to a private address (" + ip.Unmap().String() + "), and a limited coding sandbox stays out of your network. To open it to the project's next tasks, add the name to coding.egress.allow and the address to egressAllow of the network component"}
		}
	}
	return refusal{}
}

// clean makes one shown text of what a stranger may have written: no secrets, nothing that hides or turns other text, not long.
func clean(text string, most int) string {
	text = strings.TrimSpace(strings.Map(func(c rune) rune {
		if c != '\n' && c != '\t' && unicode.In(c, unicode.C, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) {
			return -1
		}
		return c
	}, doctor.Redact(strings.ToValidUTF8(text, ""))))
	if r := []rune(text); len(r) > most {
		return string(r[:most]) + "…"
	}
	return text
}

// What a card shows of a command and of a reason.
const (
	shownCommand = 2000
	shownReason  = 300
)

// ---- asking ----

// atWork is the work that a question belongs to: how it shows there, and what the task says when nothing is asked.
type atWork struct {
	env            Env
	r              *record
	t              *transcript
	state, message string
	// still runs fn unless the work is over; nil: it is not while anybody asks. keeps notes how far the agent is, for one that goes on later.
	still func(fn func())
	keeps func()
}

func (w *atWork) do(fn func()) (live bool) {
	run := func() {
		if w.t.ctx.Err() == nil {
			fn()
			live = true
		}
	}
	if w.still == nil {
		run()
	} else {
		w.still(run)
	}
	return live
}

// step saves the task in another state. The caller holds flip.
func (w *atWork) step(state, message string) {
	w.do(func() {
		w.t.mu.Lock()
		defer w.t.mu.Unlock()
		if w.r.State == state && w.r.Message == message {
			return
		}
		if w.keeps != nil {
			w.keeps()
		}
		w.t.s.step(w.t.ctx, w.r, state, message)
	})
}

// waits says in the task what its questions wait for. The caller holds flip.
func (w *atWork) waits(all []ask) {
	message, person := w.t.s.wants(all)
	if person {
		w.step(StateAsking, message)
	} else {
		w.step(w.state, message)
	}
}

// want is what needs hosts that the sandbox does not reach.
type want struct {
	call, command, reason string
	hosts                 []string
}

// asksSomebody reports whether what r cannot reach becomes a question, to a person or to a model.
func (s *Service) asksSomebody(env Env, r *record) bool {
	mode := SetAccessMode.Get(s.Config, env.chain())
	return r.Allow != nil && mode != "never" && (r.Automation == nil || mode == modeModel || SetAccessWait.Get(s.Config, env.chain()) > 0)
}

// ask opens the questions of in, and returns what is known at once and the questions to wait for (waits).
func (s *Service) ask(ctx context.Context, w *atWork, in want) (note string, ids []string) {
	if len(in.hosts) == 0 {
		return "", nil
	}
	if !s.asksSomebody(w.env, w.r) {
		return offList(in.hosts), nil
	}
	list, _ := stringList(s.Config, SetEgressAllow.Key, w.env.chain()) // as it is now, not as the task began
	known := func(all []ask, host string) int {
		listed := allow.Within(list, host) // since a no, so that does not hold any more
		return slices.IndexFunc(all, func(a ask) bool {
			no := a.State == AccessDenied || a.State == AccessRefused
			return a.Host == host && !a.Old && a.State != AccessGone && (!no || !listed)
		})
	}
	all, err := s.asks(ctx, w.r.ID)
	why := make([]refusal, len(in.hosts))
	var wg sync.WaitGroup
	for i, host := range in.hosts {
		if err == nil && known(all, host) < 0 {
			wg.Go(func() { why[i] = s.refuses(ctx, w.r.SandboxID, host, allow.Within(list, host)) })
		}
	}
	wg.Wait()

	defer s.flip(w.r.ID)()
	if err == nil {
		all, err = s.asks(ctx, w.r.ID)
	}
	var said []QueuedMessage
	if err == nil && w.r.Step == "" { // before the agent begins nobody reads them
		said, err = s.Queue(ctx, w.r.ID)
	}
	if err != nil {
		s.Log.Warn("coding: the questions of a task", "task", w.r.ID, "err", err)
		return offList(in.hosts), nil
	}
	was := granted(all)
	group, now, most, mostListed := newID("acc"), time.Now().UTC(), SetAccessMax.Get(s.Config, w.env.chain()), SetAccessListed.Get(s.Config, w.env.chain())
	questions, rules, listed, added := 0, 0, 0, false
	for _, a := range all {
		switch {
		case a.State == AccessRefused:
			rules++
		case a.Listed:
			listed++
		default:
			questions++
		}
	}
	chain := w.env.chain()
	model := SetAccessMode.Get(s.Config, chain) == modeModel
	var until *time.Time // of an automation's, where perhaps nobody is there
	if w.r.Automation != nil {
		wait := SetAccessWait.Get(s.Config, chain)
		if model { // it is done before that, unless Kild stops meanwhile
			wait = SetModelTimeout.Get(s.Config, chain) + time.Minute
		}
		at := now.Add(wait)
		until = &at
	}
	nobody := until != nil && !model && slices.ContainsFunc(all, func(a ask) bool { return a.Why == whyNobody })
	var notes, over, full, later, alone, looks []string
	for i, host := range in.hosts {
		if k := known(all, host); k >= 0 {
			if a := all[k]; a.State == AccessWaiting || a.State == AccessAllowed {
				ids = append(ids, a.ID)
			} else {
				notes = append(notes, told([]ask{a}, false))
			}
			continue
		}
		a := ask{Call: in.call, AccessAsk: AccessAsk{ID: newID("ask"), Group: group, Host: host, State: AccessWaiting, At: now, Until: until,
			Command: clean(in.command, shownCommand), Reason: clean(in.reason, shownReason)}}
		onList := why[i].why == "" && allow.Within(list, host)
		if onList && listed >= mostListed { // a wildcard on the list stands for very many
			full = append(full, host)
			continue
		} else if onList {
			if err := s.Sandboxes.SetGrants(ctx, w.r.SandboxID, append(granted(all), host)); err != nil {
				onList, why[i] = false, refusal{err.Error(), true}
			}
		}
		switch {
		case onList:
			a.State, a.Why, a.AnsweredAt, a.Told, a.Listed = AccessAllowed, whyListed, &now, true, true
			notes = append(notes, told([]ask{a}, false))
			listed++
		case why[i].passing:
			notes = append(notes, "Kild: "+host+" cannot be allowed at the moment: "+strings.TrimSuffix(why[i].why, ".")+".")
			continue
		case why[i].why != "":
			a.State, a.Why, a.AnsweredAt, a.Told = AccessRefused, why[i].why, &now, true
			notes = append(notes, told([]ask{a}, false))
			if rules++; rules > most { // told, and not kept: a program can name very many
				continue
			}
		case len(said) > 0: // a question would keep them from the agent
			later = append(later, host)
			continue
		case nobody:
			alone = append(alone, host)
			continue
		case questions >= most:
			over = append(over, host)
			continue
		default:
			questions++
			ids = append(ids, a.ID)
			if !model {
				break
			}
			if why := s.leaves(chain, all, host, in.command); why == "" {
				a.Looked, looks = true, append(looks, a.ID)
				s.looking.Store(a.ID, true)
			} else if until == nil {
				a.ModelSaid = why
			} else { // nobody is asked instead
				a.State, a.Why, a.AnsweredAt = AccessDenied, why, &now
			}
		}
		all, added = append(all, a), true
	}
	if len(alone) > 0 {
		notes = append(notes, "Kild: this sandbox may not reach "+strings.Join(alone, ", ")+", and nobody is there to allow it. Do without it, and say so at the end if the task needs it.")
	}
	if len(over) > 0 {
		notes = append(notes, fmt.Sprintf("Kild: this sandbox may not reach %s, and this task has asked for %d hosts already, as many as it may (coding.access.max). Do without it.", strings.Join(over, ", "), most))
	}
	if len(full) > 0 {
		notes = append(notes, fmt.Sprintf("Kild: this sandbox may not reach %s. The list has that by now, but this task has opened %d hosts from it already, as many as it may (coding.access.listed_max). Do without it.", strings.Join(full, ", "), mostListed))
	}
	if len(later) > 0 {
		notes = append(notes, "Kild: this sandbox may not reach "+strings.Join(later, ", ")+". The user has said something meanwhile: read that first, and try again if you still need it.")
	}
	if !added {
		return strings.Join(notes, "\n"), ids
	}
	live := w.do(func() { err = s.Store.Tx(ctx, s.putAsks(ctx, w.r, all, eventAsked)) })
	if err != nil || !live {
		s.takesBack(ctx, w.r, was)
		for _, id := range looks {
			s.looking.Delete(id)
		}
	}
	if err != nil {
		s.Log.Warn("coding: ask for a host", "task", w.r.ID, "err", err)
		return offList(in.hosts), nil
	} else if !live {
		return "", nil
	}
	w.do(func() { w.t.add(ai.LoopEvent{Type: "access", Access: group, Text: strings.Join(in.hosts, ", ")}) })
	if len(waiting(all)) > 0 {
		w.waits(all)
		s.wg.Go(func() { s.watches(w.r.ID, group) })
	}
	for _, a := range all {
		if slices.Contains(looks, a.ID) {
			text := evidence(w, a.Host, a.Command, strings.ToLower(rand.Text()[:12]), SetModelReads.Get(s.Config, w.env.chain()))
			s.wg.Go(func() { s.looks(w, a.ID, text) })
		}
	}
	return strings.Join(notes, "\n"), ids
}

// waits returns once ids are answered, or the work has ended: then the task goes on after the answer (goOn).
func (s *Service) waits(ctx context.Context, w *atWork, ids []string) {
	if len(ids) == 0 {
		return
	}
	hold := time.NewTimer(SetAccessHold.Get(s.Config, w.env.chain()))
	defer hold.Stop()
	defer s.Sandboxes.Attach(w.r.SandboxID)() // its time does not run down meanwhile
	for late := false; ; {
		bell := s.hangs(w, ids, late)
		if bell == nil {
			return
		}
		select {
		case <-bell:
		case <-hold.C:
			late = true
		case <-ctx.Done():
			return
		case <-w.t.ctx.Done():
			return
		}
	}
}

// hangs returns what rings at the next answer while one of ids has none. late: the agent has waited long enough, so its run ends.
func (s *Service) hangs(w *atWork, ids []string, late bool) <-chan struct{} {
	defer s.flip(w.r.ID)()
	all, err := s.asks(context.WithoutCancel(w.t.ctx), w.r.ID)
	j := s.at(w.r.ID)
	if err != nil || j == nil || j.over || w.t.ctx.Err() != nil {
		return nil
	}
	if !slices.ContainsFunc(all, func(a ask) bool { return a.State == AccessWaiting && slices.Contains(ids, a.ID) }) {
		if len(waiting(all)) > 0 { // of another command
			w.waits(all)
		} else {
			w.step(w.state, w.message)
		}
		return nil
	}
	if late {
		j.over = true
		j.stop(errAsks)
		return nil
	}
	w.waits(all) // a model may have left it to a person since
	return j.bell
}

// tells is Kild's word for the agent on the questions ids, which it knows from now on. One whose run is over
// hears it when the task goes on (goOn).
func (s *Service) tells(w *atWork, ids []string) string {
	defer s.flip(w.r.ID)()
	ctx := context.WithoutCancel(w.t.ctx)
	all, err := s.asks(ctx, w.r.ID)
	if err != nil {
		return ""
	}
	j := s.at(w.r.ID)
	hears := w.t.ctx.Err() == nil && (j == nil || !j.over)
	var some []ask
	news := false
	for i := range all {
		if !slices.Contains(ids, all[i].ID) {
			continue
		}
		if hears && all[i].State != AccessWaiting && !all[i].Told {
			all[i].Told, news = true, true
		}
		if some = append(some, all[i]); !all[i].Told {
			some[len(some)-1].State = AccessWaiting // answered as its run ended: it must not hear that twice
		}
	}
	if news {
		if err = s.Store.Tx(ctx, s.putAsks(ctx, w.r, all, "")); err != nil { // it hears it once more, later
			s.Log.Warn("coding: the questions of a task", "task", w.r.ID, "err", err)
		}
	}
	return told(some, false)
}

// told words answers for the agent. later: it stopped working meanwhile, so it hears what it wanted the host for.
func told(all []ask, later bool) string {
	var lines []string
	const nobody = "denied by nobody" // the time was up, or no model allowed it and nobody is asked
	for _, state := range []string{AccessAllowed, AccessDenied, nobody, AccessRefused, AccessGone, AccessWaiting} {
		var hosts, commands []string
		for _, a := range all {
			is := a.State
			if is == AccessDenied && a.By == "" {
				is = nobody
			}
			switch {
			case is != state:
			case state == AccessRefused:
				lines = append(lines, "Kild: "+a.Host+" cannot be allowed: "+strings.TrimSuffix(a.Why, ".")+". Do without it.")
			default:
				if hosts = append(hosts, a.Host); a.Command != "" && !slices.Contains(commands, a.Command) {
					commands = append(commands, a.Command)
				}
			}
		}
		if len(hosts) == 0 {
			continue
		}
		names, is, it := strings.Join(hosts, ", "), "is", "it"
		if len(hosts) > 1 {
			is, it = "are", "them"
		}
		switch state {
		case AccessAllowed:
			line := "Kild: " + names + " " + is + " allowed now."
			if len(commands) > 0 {
				line += " Run the command again."
				if later {
					line += " It was:\n" + strings.Join(commands, "\n")
				}
			}
			lines = append(lines, line)
		case AccessDenied:
			lines = append(lines, "Kild: a person said no to "+names+". Do without "+it+", and do not look for a way around it. Say so at the end if the task needs "+it+".")
		case nobody:
			lines = append(lines, "Kild: nobody allowed "+names+". Do without "+it+", and do not look for a way around it. Say so at the end if the task needs "+it+".")
		case AccessGone:
			lines = append(lines, "Kild: nobody answered about "+names+", because the user said something else first. Read that next.")
		default:
			lines = append(lines, "Kild: a person decides about "+names+". You go on after that.")
		}
	}
	return strings.Join(lines, "\n")
}

// asked asks for in.hosts and returns what the agent hears about them, once it is known.
func (s *Service) asked(ctx context.Context, w *atWork, in want) string {
	note, ids := s.ask(ctx, w, in)
	if len(ids) == 0 {
		return note
	}
	s.waits(ctx, w, ids)
	return strings.TrimSpace(note + "\n" + s.tells(w, ids))
}

// granted are the hosts that were allowed.
func granted(all []ask) (hosts []string) {
	for _, a := range all {
		if a.State == AccessAllowed && !slices.Contains(hosts, a.Host) {
			hosts = append(hosts, a.Host)
		}
	}
	return hosts
}

// openHosts are the hosts that r's sandbox reaches beside its list.
func (s *Service) openHosts(ctx context.Context, r *record) []string {
	all, _ := s.asks(context.WithoutCancel(ctx), r.ID)
	return granted(all)
}

// failed is what the agent hears about a command that failed: at which hosts, and what a person says to them.
func (s *Service) failed(ctx context.Context, w *atWork, call, command, output string) string {
	hosts, note := s.missed(ctx, w.r, command, output)
	return strings.TrimSpace(note + "\n" + s.asked(ctx, w, want{call: call, command: command, hosts: hosts}))
}

// missed finds the hosts off the list that a command failed at. note: one that is allowed and still stays shut.
func (s *Service) missed(ctx context.Context, r *record, command, output string) (hosts []string, note string) {
	hosts = offTheList(r.Allow, command, output)
	if len(hosts) == 0 {
		return nil, ""
	}
	open := s.openHosts(ctx, r)
	hosts = slices.DeleteFunc(hosts, func(host string) bool {
		if !slices.Contains(open, host) {
			return false
		}
		if no := s.leadsInside(ctx, host); no.why != "" && note == "" {
			note = "Kild: " + host + " is allowed, but " + no.why + "."
		} else if err := s.Sandboxes.Grantable(ctx, r.SandboxID, host); err != nil && note == "" {
			how := " is allowed, and stays shut all the same: " // the project took it off its own list since, for one
			if passing(err) {
				how = " is allowed, but cannot be reached at the moment, so try again later: "
			}
			note = "Kild: " + host + how + strings.TrimSuffix(err.Error(), ".") + "."
		}
		return true
	})
	return hosts, note
}

// retry asks for the hosts that a step before the agent failed at. again: run it again. Else note is why not.
func (s *Service) retry(ctx context.Context, w *atWork, shown, command, output string) (again bool, note string) {
	hosts, note := s.missed(ctx, w.r, command, output)
	if len(hosts) == 0 {
		return false, note
	}
	was := len(s.openHosts(ctx, w.r))
	note = strings.TrimSpace(note + "\n" + s.asked(ctx, w, want{command: shown, hosts: hosts}))
	return len(s.openHosts(ctx, w.r)) > was, note
}

// accessTool is how an agent asks before a command fails.
var accessTool = &aiv1.Tool{Name: toolAccess, Description: "Ask a person to let this sandbox reach a host of the internet that it cannot reach. It returns when they have decided. Ask only for a host that the task needs.",
	InputSchema: schema(`"host":{"type":"string","description":"One exact name, such as repo.example.com. No wildcard, no path."},"reason":{"type":"string","description":"What you need from it, in one short sentence for the person who decides."}`, "host", "reason")}

// systemAccess follows the rules of an agent whose sandbox may ask.
const systemAccess = `
- This sandbox reaches package registries, the repository's own host and little else. When a command fails at another host, Kild asks a person, and you read the answer behind its result. To ask before you need one, call request_access. When the answer is no, do without it.`

// requests is the call of accessTool.
func (s *Service) requests(ctx context.Context, w *atWork, call *aiv1.Block) (string, bool) {
	var in struct{ Host, Reason string }
	if err := json.Unmarshal(call.Input, &in); err != nil || strings.TrimSpace(in.Host) == "" {
		return "Say which host: {\"host\": \"repo.example.com\", \"reason\": \"…\"}", true
	}
	host := hostOf(in.Host)
	if w.r.Allow == nil || allow.Within(w.r.Allow, host) || slices.Contains(s.openHosts(ctx, w.r), host) {
		return host + " is open already. If it does not answer, the reason is another one.", false
	}
	return s.asked(ctx, w, want{call: call.Id, reason: cmp.Or(in.Reason, "The agent gave no reason."), hosts: []string{host}}), false
}

// ---- answers ----

// Answers of a person.
const (
	AnswerAllow  = "allow"
	AnswerDeny   = "deny"
	AnswerAlways = "always"
)

// Answerer is who answers.
type Answerer struct{ ID, Name string }

// AnswerAccess is a person's answer to a question, or takes back what was allowed (AnswerRevoke). always puts the host on the project's list; the caller has checked that
// this person may, and gives it for AnswerAlways only.
func (s *Service) AnswerAccess(ctx context.Context, env Env, id, askID, answer string, by Answerer, always func(host string) error) (*AccessAsk, error) {
	if !slices.Contains([]string{AnswerAllow, AnswerDeny, AnswerAlways, AnswerRevoke}, answer) {
		return nil, fmt.Errorf("%w: answer %q is not allow, deny, always or revoke", store.ErrInvalid, answer)
	}
	ctx = context.WithoutCancel(ctx) // a page that is closed at this moment leaves nothing half done
	defer s.flip(id)()
	r, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	all, err := s.asks(ctx, id)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(all, func(a ask) bool { return a.ID == askID })
	if i < 0 {
		return nil, fmt.Errorf("%w: this task has no question %s. List them: kild agent task access %s", store.ErrNotFound, askID, id)
	}
	a := &all[i]
	if answer == AnswerRevoke || answer == AnswerDeny && a.ByModel && a.State == AccessAllowed { // a person's no beats a model's yes of a moment before
		return s.revokes(ctx, env, r, all, a, by)
	}
	who := cmp.Or(a.ByName, a.By, "Kild")
	if a.ByModel && !a.TakenBack {
		who = a.Model
	}
	switch {
	case a.State == AccessDenied && a.By == "" && a.Why != "":
		return nil, fmt.Errorf("%w: %s is denied already: %s To let the next run reach it, add it to coding.egress.allow", store.ErrConflict, a.Host, a.Why)
	case a.State == AccessAllowed || a.State == AccessDenied:
		return nil, fmt.Errorf("%w: %s was faster: %s is %s", store.ErrConflict, who, a.Host, a.State)
	case a.State == AccessRefused:
		return nil, fmt.Errorf("%w: %s cannot be allowed: %s", store.ErrConflict, a.Host, a.Why)
	case Terminal(r.State):
		return nil, fmt.Errorf("%w: the task has ended, so nothing waits for %s any more. Start it again, and it asks again", store.ErrConflict, a.Host)
	case a.State != AccessWaiting:
		return nil, fmt.Errorf("%w: the agent went on without %s. If it still needs it, tell it so, and it asks again", store.ErrConflict, a.Host)
	}
	was := granted(all)
	if answer == AnswerDeny {
		a.State = AccessDenied
		s.takesBack(ctx, r, was) // it may be open: the server died between the yes and its note
	} else if err := s.grant(ctx, r, all, a, false); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	a.By, a.ByName, a.AnsweredAt = by.ID, by.Name, &now
	var failed error
	if answer == AnswerAlways {
		if err := always(a.Host); err != nil {
			failed = fmt.Errorf("%s is allowed for this task, but the project's list did not change: %w", a.Host, err)
		}
		a.Always = failed == nil
	}
	kept, err := s.answered(ctx, env, r, all, was)
	if !kept {
		return nil, err
	}
	if err != nil && failed != nil {
		err = fmt.Errorf("%w. %w", err, failed)
	}
	return &a.AccessAsk, cmp.Or(err, failed)
}

// grant opens the host of a, one of all, for r's sandbox, after another look at what rules it out.
func (s *Service) grant(ctx context.Context, r *record, all []ask, a *ask, listed bool) error {
	if sb, err := s.Sandboxes.Get(ctx, r.SandboxID); lost(sb, err) != nil { // the task ends with that, and says so
		a.State = AccessAllowed
		return nil
	}
	if no := s.refuses(ctx, r.SandboxID, a.Host, listed); no.passing {
		return fmt.Errorf("%w: %s cannot be allowed at the moment: %s. The question stays, so try again", store.ErrConflict, a.Host, strings.TrimSuffix(no.why, "."))
	} else if no.why != "" {
		return fmt.Errorf("%w: %s cannot be allowed: %s", store.ErrConflict, a.Host, no.why)
	}
	if err := s.Sandboxes.SetGrants(ctx, r.SandboxID, append(granted(all), a.Host)); err != nil {
		return err
	}
	a.State = AccessAllowed
	return nil
}

// takesBack leaves r's sandbox with these hosts beside its list.
// When the network does not answer, the sandboxes' reaper repeats it.
func (s *Service) takesBack(ctx context.Context, r *record, hosts []string) {
	if err := s.Sandboxes.SetGrants(context.WithoutCancel(ctx), r.SandboxID, hosts); err != nil && !isNotFound(err) {
		s.Log.Warn("coding: take back what a sandbox was allowed to reach", "task", r.ID, "sandbox", r.SandboxID, "err", err)
	}
}

// persists repeats do until it works or the server stops. what says for the log what it is about.
func (s *Service) persists(what string, do func(context.Context) error) {
	for {
		err := do(s.base)
		if err == nil {
			return
		}
		s.Log.Warn("coding: "+what+"; trying again", "err", err)
		select {
		case <-s.base.Done():
			return
		case <-time.After(s.Sandboxes.ReapEvery()):
		}
	}
}

// settled leaves every sandbox with what the answers about its task say, and one whose task is over or gone with nothing:
// the server may have died between a grant and its note, or before the hosts of a task that ended were taken back.
func (s *Service) settled(ctx context.Context) error {
	boxes, err := s.Sandboxes.Granted(ctx)
	if err != nil || len(boxes) == 0 {
		return err
	}
	tasks, err := s.list(ctx, store.RecordFilter{Kind: RecordKind}) // after the sandboxes: each has its task on record by then
	if err != nil {
		return err
	}
	errs := make([]error, len(boxes))
	var wg sync.WaitGroup
	for n, box := range boxes {
		i := slices.IndexFunc(tasks, func(r *record) bool { return r.SandboxID == box })
		wg.Go(func() { // side by side: a machine that does not answer holds up nobody else's
			if i < 0 {
				s.takesBack(ctx, &record{CodingTask: CodingTask{SandboxID: box}}, nil)
			} else {
				errs[n] = s.settlesOne(ctx, tasks[i].ID)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (s *Service) settlesOne(ctx context.Context, id string) error {
	defer s.flip(id)()
	r, err := s.load(ctx, id) // it may go on by now
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	all, err := s.asks(ctx, id)
	if err != nil {
		return err
	}
	if Terminal(r.State) {
		all = nil
	}
	s.takesBack(ctx, r, granted(all))
	return nil
}

// answered saves an answer and tells who waits for it. was: what was open before, and is again when the answer is not kept.
// The caller holds flip.
func (s *Service) answered(ctx context.Context, env Env, r *record, all []ask, was []string, also ...func(store.Tx) error) (kept bool, err error) {
	if err := s.Store.Tx(ctx, func(tx store.Tx) error {
		for _, write := range append(also, s.putAsks(ctx, r, all, eventAnswered)) {
			if err := write(tx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.takesBack(ctx, r, was)
		return false, err
	}
	switch {
	case r.Parked && len(waiting(all)) == 0:
		if err := s.goOn(ctx, env, r, all); err != nil {
			return true, fmt.Errorf("%w: your answer is kept, but the task could not go on: %w. Send it a message, and it does. A headless one goes on when Kild starts again", store.ErrConflict, err)
		}
	case r.Parked:
		r.Message, _ = s.wants(all)
		if err := s.save(ctx, r); err != nil { // the answer is kept, and only this line is old
			s.Log.Warn("coding: save task", "task", r.ID, "err", err)
		}
	default:
		if j := s.at(r.ID); j != nil {
			j.ring()
		}
	}
	return true, nil
}

// goOn sets a task to work that waited for answers, which its agent hears first, and then what waits in line and more.
// The caller holds flip.
func (s *Service) goOn(ctx context.Context, env Env, r *record, all []ask, more ...QueuedMessage) error {
	var news []ask
	for i := range all {
		if all[i].State != AccessWaiting && !all[i].Told {
			news = append(news, all[i])
			all[i].Told = true
		}
	}
	q, err := s.Queue(ctx, r.ID)
	if err != nil {
		return err
	}
	q = append(q, more...)
	was := *r
	r.Parked = false
	if r.Step != "" { // it runs what failed again, and no agent has begun
		r.State, r.Message = StateCloning, waitsForSlot
		if err := s.save(ctx, r, s.putAsks(ctx, r, all, ""), putQueue(ctx, r, q)); err != nil {
			*r = was
			return err
		}
		s.lets(r.ID)
		s.spawn(r.ID, env, r.Left, func(ctx context.Context) { s.work(ctx, env, r.ID) })
		return nil
	}
	if note := told(news, true); note != "" {
		r.hears(note)
	}
	if err := s.answer(ctx, env, r, q, s.putAsks(ctx, r, all, "")); err != nil {
		*r = was
		return err
	}
	s.lets(r.ID)
	return nil
}

// whyNobody is why an automation's task goes on without a host.
const whyNobody = "Nobody answered in time (coding.access.wait)."

// EventNeedsOK is the notification about a question that waits for a person.
const EventNeedsOK = "coding.needs_ok"

func init() {
	notify.RegisterEvent(notify.EventType{Name: EventNeedsOK, Group: "Coding", Title: "Coding task needs your OK", Description: "Its sandbox asks for a host that it may not reach, and the agent waits for your answer.", Severity: notify.Warning})
}

// watches sees to the questions of a group while they wait: it tells who can answer them, and ends an automation's when nobody does.
func (s *Service) watches(id, group string) {
	for {
		next := s.due(context.WithoutCancel(s.base), id, group)
		if next.IsZero() {
			return
		}
		select {
		case <-s.base.Done(): // the next start goes on (stillAsks)
			return
		case <-time.After(time.Until(next)):
		}
	}
}

// due does what is due for the questions of a group, and says when to look again; never, once none of them waits.
func (s *Service) due(ctx context.Context, id, group string) (next time.Time) {
	defer s.flip(id)()
	again := time.Now().Add(s.Sandboxes.ReapEvery()) // when something does not answer
	r, err := s.load(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && Terminal(r.State) {
		return time.Time{}
	}
	var all []ask
	if err == nil {
		all, err = s.asks(ctx, id)
	}
	if err != nil {
		s.Log.Warn("coding: questions that wait", "task", id, "err", err)
		return again
	}
	env := Env{ID: r.EnvironmentID, ProjectID: r.ProjectID, WorkspaceID: r.WorkspaceID}
	now, was, after := time.Now().UTC(), granted(all), SetAccessNotify.Get(s.Config, env.chain())
	soon := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	var tell []*ask
	late := false
	for i := range all {
		a := &all[i]
		if a.Group != group || a.State != AccessWaiting {
			continue
		}
		if a.Until != nil {
			if !now.Before(*a.Until) {
				a.State, a.Why, a.AnsweredAt, late = AccessDenied, whyNobody, &now, true
				if a.Looked {
					a.Why, a.ModelSaid = cmp.Or(a.ModelSaid, "Kild stopped while a model looked at it."), ""
				}
				continue
			}
			soon(*a.Until)
		}
		_, looking := s.looking.Load(a.ID)
		switch at := a.At.Add(after); {
		case a.Notified, a.Until != nil && a.Looked: // nobody is asked instead of a model there
		case now.Before(at):
			soon(at)
		case looking: // perhaps nobody has to answer
			soon(now.Add(max(after, time.Second)))
		default:
			tell = append(tell, a)
		}
	}
	if len(tell) > 0 {
		if err := s.needsOK(ctx, r, tell); err != nil {
			s.Log.Warn("coding: a notification about a question; trying again", "task", id, "err", err)
			soon(again)
			tell = nil
		}
		for _, a := range tell {
			a.Notified = true
		}
	}
	switch {
	case late:
		_, err = s.answered(ctx, env, r, all, was)
	case len(tell) > 0:
		if err := s.Store.Tx(ctx, s.putAsks(ctx, r, all, "")); err != nil { // after a restart they hear it once more
			s.Log.Warn("coding: the questions of a task", "task", id, "err", err)
		}
	case next.IsZero() && r.Parked && len(waiting(all)) == 0: // the last answer was kept, and what comes after it was not
		err = s.goOn(ctx, env, r, all)
	}
	if err != nil {
		s.Log.Warn("coding: a task whose question is over; trying again", "task", id, "err", err)
		return again
	}
	return next
}

// needsOK tells whoever r works for that it waits for an answer about hosts of one group.
func (s *Service) needsOK(ctx context.Context, r *record, about []*ask) error {
	if s.Notify == nil {
		return nil
	}
	var hosts []string
	for _, a := range about {
		hosts = append(hosts, a.Host)
	}
	body, link := "The agent goes on once you answer.", "/p/"+r.ProjectID+"/e/"+r.EnvironmentID+"/coding?task="+r.ID
	if until := about[0].Until; until != nil {
		body = fmt.Sprintf("Without an answer it goes on in %d min, and does without.", int(math.Ceil(time.Until(*until).Minutes())))
		link = "/p/" + r.ProjectID + "/automations?automation=" + r.Automation.ID + "&run=" + r.Automation.RunID
	}
	return s.Notify.Send(ctx, notify.Notification{Event: EventNeedsOK, Only: true, Title: fmt.Sprintf("%q wants to reach %s", r.Title, strings.Join(hosts, ", ")), Body: body, Link: link,
		ProjectID: r.ProjectID, EnvironmentID: r.EnvironmentID, UserIDs: []string{r.CreatedBy}, DedupKey: "coding.needs_ok:" + about[0].Group + ":" + strings.Join(hosts, ",")})
}

// keeps leaves the sandbox of a parked task up when its time would delete it, and all its work with it.
func (s *Service) keeps(ctx context.Context, r *record) {
	sb, err := s.Sandboxes.Get(ctx, r.SandboxID)
	if err != nil || sb.State != sandbox.StateRunning {
		return
	}
	if sb.CanCheckpoint && (r.Headless || s.Sandboxes.Defaults(sandbox.Env{ID: r.EnvironmentID, ProjectID: r.ProjectID, WorkspaceID: r.WorkspaceID}).TimeoutAction == "pause") { // park pauses a headless one's
		return
	}
	s.lets(r.ID)
	release := s.Sandboxes.Attach(r.SandboxID)
	s.mu.Lock()
	s.kept[r.ID] = release
	s.mu.Unlock()
}

// lets ends keeps: the task goes on, or is over.
func (s *Service) lets(id string) {
	s.mu.Lock()
	release := s.kept[id]
	delete(s.kept, id)
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

// whyListed is why a host that nobody was asked about is open.
const whyListed = "It is on the list now (coding.egress.allow)."

// onList answers the questions whose host somebody put on the list meanwhile.
func (s *Service) onList(ctx context.Context) {
	var open []string
	err := s.each(ctx, store.RecordFilter{Kind: accessKind}, func(rec *store.Record) {
		var all []ask
		if json.Unmarshal(rec.Data, &all) == nil && len(waiting(all)) > 0 {
			open = append(open, rec.ID)
		}
	})
	if err != nil {
		s.Log.Warn("coding: hosts that were put on the list", "err", err)
	}
	for _, id := range open {
		s.onListOf(ctx, id)
	}
}

func (s *Service) onListOf(ctx context.Context, id string) {
	defer s.flip(id)()
	r, err := s.load(ctx, id)
	if err != nil || Terminal(r.State) {
		return
	}
	env := Env{ID: r.EnvironmentID, ProjectID: r.ProjectID, WorkspaceID: r.WorkspaceID}
	list, err := stringList(s.Config, SetEgressAllow.Key, env.chain())
	all, aerr := s.asks(ctx, id)
	if err != nil || aerr != nil {
		return
	}
	now, changed, was := time.Now().UTC(), false, granted(all)
	for i := range all {
		a := &all[i]
		if a.State != AccessWaiting || !allow.Within(list, a.Host) {
			continue
		}
		if err := s.grant(ctx, r, all, a, true); err != nil {
			s.Log.Info("coding: a host on the list stays shut", "task", id, "host", a.Host, "err", err)
			continue
		}
		a.Why, a.AnsweredAt, changed = whyListed, &now, true
	}
	if changed {
		if _, err := s.answered(ctx, env, r, all, was); err != nil {
			s.Log.Warn("coding: hosts that were put on the list", "task", id, "err", err)
		}
	}
}
