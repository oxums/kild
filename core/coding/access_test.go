package coding

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	aifake "github.com/lu2000luk/kild/plugins/ai/fake"
)

const repo = "repo.example.com"

var ada, bob = Answerer{ID: "usr_ada", Name: "Ada"}, Answerer{ID: "usr_bob", Name: "Bob"}

// granted is what the network component was told last.
func (b *bench) grants() []string {
	b.parts.mu.Lock()
	defer b.parts.mu.Unlock()
	return b.parts.attach[len(b.parts.attach)-1].GetEgress().GetGrantDomains()
}

// opens waits until these hosts are open beside the list, and no others.
func (k *talk) opens(want ...string) {
	k.t.Helper()
	for end := time.Now().Add(20 * time.Second); !slices.Equal(k.grants(), want); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			k.t.Fatalf("open: %v, want %v", k.grants(), want)
		}
	}
}

// fetches plays "fetch <host>…" in a sandbox that reaches what was granted.
func fetches(b func() *bench) *played {
	return &played{run: func(line string) (string, int32) {
		if _, hosts, ok := strings.Cut(line, "fetch "); ok {
			for host := range strings.FieldsSeq(hosts) {
				if !slices.Contains(b().grants(), host) {
					return fmt.Sprintf("curl: (7) Failed to connect to %s port 443 after 1 ms: Connection refused\nIts page is https://docs.example.com/help\n", host), 7
				}
			}
			return "it is here\n", 0
		}
		return "", 0
	}}
}

func fetch(hosts string) aifake.Turn {
	return aifake.Turn{ToolCalls: []aifake.ToolCall{call("run", map[string]string{"command": "fetch " + hosts})}}
}

// newAsking is a workspace whose agent has asked for something.
func newAsking(t *testing.T, before func(*talk), turns ...aifake.Turn) *talk {
	t.Helper()
	k := newFetching(t, true, turns...)
	if before != nil {
		before(k)
	}
	k.hears("do it")
	k.lets <- nil
	return k
}

// newFetching is one whose agent has not heard anything yet. pauses: its sandbox can.
func newFetching(t *testing.T, pauses bool, turns ...aifake.Turn) (k *talk) {
	t.Helper()
	ready := make(chan struct{})
	box := fetches(func() *bench { <-ready; return k.bench })
	box.noPause = !pauses
	k = newTalkOn(t, box, turns...)
	close(ready)
	return k
}

// asks waits until these hosts wait for an answer, and returns all that was asked.
func (k *talk) wants(hosts ...string) []AccessAsk {
	k.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		all, err := k.Access(k.ctx, k.id)
		if err != nil {
			k.t.Fatal(err)
		}
		var open []string
		for _, a := range all {
			if a.State == AccessWaiting {
				open = append(open, a.Host)
			}
		}
		r, err := k.load(k.ctx, k.id)
		if err != nil {
			k.t.Fatal(err)
		}
		if slices.Equal(open, hosts) && (len(hosts) == 0 || r.State == StateAsking) {
			return all
		}
		if time.Now().After(deadline) {
			k.t.Fatalf("it is %s (%s) and asks for %v, not %v", r.State, r.Message, open, hosts)
		}
	}
}

func (k *talk) answers(a AccessAsk, how string, who Answerer) (*AccessAsk, error) {
	return k.AnswerAccess(k.ctx, k.env, k.id, a.ID, how, who, func(string) error { return nil })
}

func (k *talk) quiet() {
	k.t.Helper()
	select {
	case req := <-k.asked:
		k.t.Fatalf("the model is asked while a person has to answer: %v", req.Messages)
	case <-time.After(50 * time.Millisecond):
	}
}

func result(req *aiv1.StreamRequest) string {
	last := req.Messages[len(req.Messages)-1].Content
	return last[0].Text
}

// A command fails at a host, a person allows it, the agent runs it again and gets on.
func TestAccessAllowed(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), fetch(repo), aifake.Turn{Text: "Done."})
	a := k.wants(repo)[0]
	k.quiet()
	r, _ := k.load(k.ctx, k.id)
	if a.Command != "fetch "+repo || a.Reason != "" || r.Message != "Waiting for you: it wants to reach "+repo+"." || len(k.grants()) != 0 {
		t.Errorf("%+v, %s, open: %v", a, r.Message, k.grants())
	}
	if _, err := k.AnswerAccess(k.ctx, k.env, k.id, "ask_0", AnswerAllow, ada, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a question that nobody asked: %v", err)
	}
	if got, err := k.answers(a, AnswerAllow, ada); err != nil || got.State != AccessAllowed || got.ByName != "Ada" || got.AnsweredAt == nil || got.Always {
		t.Fatalf("%+v %v", got, err)
	}
	if !slices.Equal(k.grants(), []string{repo}) {
		t.Errorf("open: %v", k.grants())
	}
	if said := result(k.hears("")); !strings.HasPrefix(said, "exit 7\nKild: "+repo+" is allowed now. Run the command again.\nstdout:\n") {
		t.Errorf("it heard %q", said)
	}
	if _, err := k.answers(a, AnswerDeny, bob); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "Ada was faster: "+repo+" is allowed") {
		t.Errorf("the second answer: %v", err)
	}
	if r, _ := k.load(k.ctx, k.id); r.State != StateWorking || r.Message != "The agent is working." {
		t.Errorf("%s: %s", r.State, r.Message)
	}
	k.lets <- nil
	if said := result(k.hears("")); !strings.HasPrefix(said, "exit 0\nstdout:\nit is here") {
		t.Errorf("it heard %q", said)
	}
	k.lets <- nil
	r = k.rests(StateIdle)
	if chat(r.Events) != "tool_call , access "+repo+", tool_result , tool_call , tool_result , text Done." || r.Events[2].Access != a.Group {
		t.Errorf("%s: %+v", chat(r.Events), r.Events)
	}
	if all := k.wants(); len(all) != 1 { // the page that it only mentions is no question
		t.Errorf("%+v", all)
	}
}

// A no holds until the person says something else: then the agent may ask again.
func TestAccessDenied(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), fetch(repo), aifake.Turn{Text: "Without it."}, fetch(repo), aifake.Turn{Text: "Fine."})
	if a, err := k.answers(k.wants(repo)[0], AnswerDeny, ada); err != nil || a.State != AccessDenied {
		t.Fatal(a, err)
	}
	for range 2 { // the second time nobody is asked
		if said := result(k.hears("")); !strings.Contains(said, "Kild: a person said no to "+repo) {
			t.Errorf("it heard %q", said)
		}
		k.lets <- nil
	}
	k.rests(StateIdle)
	k.send("well, try again", false)
	k.hears("try again")
	k.lets <- nil
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	k.lets <- nil
	k.rests(StateIdle)
	if all := k.wants(); len(all) != 2 || !slices.Equal(k.grants(), []string{repo}) {
		t.Errorf("%+v", all)
	}
}

func (k *talk) answersAll(how string, hosts ...string) {
	k.t.Helper()
	for _, a := range k.wants(hosts...) {
		if a.State == AccessWaiting {
			if _, err := k.answers(a, how, ada); err != nil {
				k.t.Fatal(err)
			}
		}
	}
}

// Always: the caller's write comes after the grant, and when it fails the task has the host all the same.
func TestAccessAlways(t *testing.T) {
	k := newAsking(t, nil, fetch(repo+" cdn.example.com"), fetch("cdn.example.com"), aifake.Turn{Text: "Done."})
	k.wants(repo)
	a, err := k.AnswerAccess(k.ctx, k.env, k.id, k.wants(repo)[0].ID, AnswerAlways, ada, func(host string) error {
		if host != repo || !slices.Contains(k.grants(), repo) {
			t.Errorf("%s goes on the list, and open is %v", host, k.grants())
		}
		return nil
	})
	if err != nil || !a.Always || a.State != AccessAllowed {
		t.Fatalf("%+v %v", a, err)
	}
	k.hears("")
	k.lets <- nil
	a, err = k.AnswerAccess(k.ctx, k.env, k.id, k.wants("cdn.example.com")[1].ID, AnswerAlways, ada, func(string) error { return errors.New("the disk is full") })
	if err == nil || !strings.Contains(err.Error(), "cdn.example.com is allowed for this task, but the project's list did not change: the disk is full") || a == nil || a.Always || a.State != AccessAllowed {
		t.Fatalf("%+v %v", a, err)
	}
	k.hears("")
	k.lets <- nil
	k.rests(StateIdle)
}

// Nobody answers: the agent rests and its slot is free. The answer sets it to work again, also after a restart.
func TestAccessWaitsLong(t *testing.T) {
	for _, restart := range []bool{false, true} {
		k := newAsking(t, func(k *talk) { k.set("coding.access.hold", 0) }, fetch(repo), fetch(repo), aifake.Turn{Text: "Done."})
		a := k.wants(repo)[0]
		r := k.rests(StateAsking)
		if len(k.slots) != 0 || !r.Parked {
			t.Fatalf("%d slots are taken, parked %v", len(k.slots), r.Parked)
		}
		if restart {
			k.restart()
			if r = k.rests(StateAsking); r.Message != "Waiting for you: it wants to reach "+repo+"." || chat(r.Events) != "tool_call , access "+repo+", tool_result " {
				t.Errorf("%s, %s", r.Message, chat(r.Events))
			}
		}
		if _, err := k.answers(a, AnswerAllow, ada); err != nil {
			t.Fatal(err)
		}
		req := k.hears("Kild: " + repo + " is allowed now. Run the command again. It was:\nfetch " + repo)
		if n := len(req.Messages); !strings.Contains(result(&aiv1.StreamRequest{Messages: req.Messages[:n-1]}), "Kild: a person decides about "+repo) && !strings.Contains(req.Messages[n-1].Content[0].Text, "a person decides") {
			t.Errorf("it heard %v", req.Messages)
		}
		k.lets <- nil
		k.hears("")
		k.lets <- nil
		if r = k.rests(StateIdle); r.Parked || lastText(r) != "Done." || strings.Contains(chat(r.Events), "user") {
			t.Errorf("%s", chat(r.Events))
		}
	}
}

// The server dies while the agent waits: what it had said and done until then is still known.
func TestAccessCrash(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	a := k.wants(repo)[0]
	r, err := k.load(k.ctx, k.id)
	if err != nil || r.Parked || len(r.Messages) != 2 {
		t.Fatalf("parked %v, %d messages, %v", r.Parked, len(r.Messages), err)
	}
	k.restart()
	k.rests(StateAsking)
	if err := k.save(k.ctx, r); err != nil { // as a crash leaves it
		t.Fatal(err)
	}
	k.restart()
	if r = k.rests(StateAsking); !r.Parked {
		t.Error("nobody works on it, and it does not know that")
	}
	if _, err := k.answers(a, AnswerDeny, ada); err != nil {
		t.Fatal(err)
	}
	k.hears("Say so at the end if the task needs it.")
	k.lets <- nil
	k.rests(StateIdle)
}

// A sandbox that takes long to save holds up nobody when the server starts, and its task takes the answer then.
func TestAccessStartsAtOnce(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	a := k.wants(repo)[0]
	r, err := k.load(k.ctx, k.id)
	if err != nil {
		t.Fatal(err)
	}
	k.Stop()
	r.Headless = true // only such a one's sandbox is saved
	if err := k.save(k.ctx, r); err != nil {
		t.Fatal(err)
	}
	saving, saved := make(chan struct{}), make(chan struct{})
	k.parts.saves = sync.OnceFunc(func() {
		close(saving)
		select {
		case <-saved:
		case <-time.After(10 * time.Second):
			t.Error("the start waits for it")
		}
	})
	k.restart()
	<-saving
	if r, err = k.load(k.ctx, k.id); err != nil || !r.Parked {
		t.Errorf("parked %v, %v", r.Parked, err)
	}
	close(saved)
	if _, err := k.answers(a, AnswerDeny, ada); err != nil {
		t.Fatal(err)
	}
	k.hears("Say so at the end if the task needs it.")
	k.lets <- nil
}

// The person writes something instead of an answer. The agent reads that, whether it still waits or rests already.
func TestAccessSaysSomethingElse(t *testing.T) {
	for _, rests := range []bool{false, true} {
		k := newAsking(t, func(k *talk) {
			if rests {
				k.set("coding.access.hold", 0)
			}
		}, fetch(repo), aifake.Turn{Text: "Done."})
		a := k.wants(repo)[0]
		if rests {
			k.rests(StateAsking)
		}
		k.send("use npm instead", false)
		req := k.hears("use npm instead")
		if said := fmt.Sprint(req.Messages); !rests && !strings.Contains(said, "nobody answered about "+repo) {
			t.Errorf("it heard %s", said)
		}
		if _, err := k.answers(a, AnswerAllow, ada); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "went on without "+repo) || len(k.grants()) != 0 {
			t.Errorf("an answer too late: %v, open: %v", err, k.grants())
		}
		k.lets <- nil
		if r := k.rests(StateIdle); chat(r.Events) != "tool_call , access "+repo+", tool_result , user use npm instead, text Done." || r.Parked {
			t.Errorf("%s", chat(r.Events))
		}
	}
}

// A stop, a cancel and a delete end the question with the work.
func TestAccessEnds(t *testing.T) {
	for _, rests := range []bool{false, true} {
		for _, end := range []string{"stop", "cancel", "delete"} {
			k := newAsking(t, func(k *talk) {
				if rests {
					k.set("coding.access.hold", 0)
				}
			}, fetch(repo), aifake.Turn{Text: "Done."})
			a := k.wants(repo)[0]
			if rests {
				k.rests(StateAsking)
			}
			state := StateCancelled
			var err error
			switch end {
			case "stop":
				state = StateIdle
				_, err = k.StopAnswer(k.ctx, k.id)
			case "cancel":
				_, err = k.Cancel(k.ctx, k.id)
			default:
				if err = k.Delete(k.ctx, k.id); err == nil {
					if _, gone := k.Store.GetRecord(k.ctx, accessKind, k.id); !errors.Is(gone, store.ErrNotFound) {
						t.Errorf("the questions stay: %v", gone)
					}
				}
			}
			if err != nil {
				t.Fatal(end, err)
			}
			if end == "delete" {
				for k.AtWork(k.id) {
					time.Sleep(time.Millisecond)
				}
				if _, err := k.load(k.ctx, k.id); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("a deleted task is back: %v", err)
				}
				continue
			}
			r := k.rests(state)
			if all, _ := k.Access(k.ctx, k.id); all[0].State != AccessGone || r.Parked {
				t.Errorf("%s: %+v", end, all)
			}
			if _, err := k.answers(a, AnswerAllow, ada); !errors.Is(err, store.ErrConflict) || end == "cancel" && !strings.Contains(err.Error(), "the task has ended") {
				t.Errorf("%s, then an answer: %v", end, err)
			}
			k.quiet()
		}
	}
}

// The command that prepares the checkout asks as well, and is run again by Kild itself. So does the clone, whose
// credential no card shows.
func TestAccessBeforeTheAgent(t *testing.T) {
	for _, rests := range []bool{false, true} {
		var k *talk
		var mu sync.Mutex
		var ran []string
		ready := make(chan struct{})
		box := fetches(func() *bench { <-ready; return k.bench })
		fetched := box.run
		box.run = func(line string) (string, int32) {
			<-ready
			mu.Lock()
			ran = append(ran, line)
			mu.Unlock()
			if strings.Contains(line, " clone ") && !slices.Contains(k.grants(), "lfs.example.com") {
				return "batch request: Post \"https://lfs.example.com/x\": connection refused\nerror: external filter failed\n", 128
			} else if strings.Contains(line, " clone ") {
				return "", 0
			}
			return fetched(line)
		}
		old := SetSetup.Key
		k = newTalkSet(t, box, map[string]any{old: "fetch " + repo, "coding.access.hold": map[bool]int{true: 0, false: 60_000}[rests]}, aifake.Turn{Text: "Done."})
		close(ready)
		wait := func() {
			if rests {
				k.rests(StateAsking)
			}
		}
		a := k.wants("lfs.example.com")[0]
		if a.Command != "git clone acme/web" || strings.Contains(fmt.Sprint(a), "Basic") {
			t.Errorf("%+v", a)
		}
		wait()
		k.send("and be quick", false) // nobody can read it yet
		k.line("and be quick")
		k.answersAll(AnswerAllow, "lfs.example.com")
		k.wants(repo)
		wait()
		if _, err := k.StopAnswer(k.ctx, k.id); !errors.Is(err, store.ErrConflict) {
			t.Errorf("a stop before the agent began: %v", err)
		}
		k.answersAll(AnswerAllow, repo)
		k.hears("and be quick")
		k.lets <- nil
		r := k.rests(StateIdle)
		mu.Lock()
		var again []string
		for _, line := range ran {
			again = append(again, map[bool]string{true: "anew ", false: ""}[strings.Contains(line, "rm -rf")]+map[bool]string{true: "clone", false: "setup"}[strings.Contains(line, " clone ")])
		}
		mu.Unlock()
		if strings.Join(again, ", ") != "clone, anew clone, setup, setup" || r.Step != "" || chat(r.Events) != "access lfs.example.com, access "+repo+", user and be quick, text Done." {
			t.Errorf("it ran %v; step %q; %s", again, r.Step, chat(r.Events))
		}
	}
}

// newTalkSet is a workspace with settings that hold before it starts.
func newTalkSet(t *testing.T, box *played, set map[string]any, turns ...aifake.Turn) *talk {
	t.Helper()
	settings = set
	defer func() { settings = nil }()
	return newTalkOn(t, box, turns...)
}

func TestAccessSetupDenied(t *testing.T) {
	var k *talk
	ready := make(chan struct{})
	k = newTalkSet(t, fetches(func() *bench { <-ready; return k.bench }), map[string]any{SetSetup.Key: "fetch " + repo})
	close(ready)
	k.answersAll(AnswerDeny, repo)
	if r := k.rests(StateFailed); !strings.Contains(r.Message, "the setup command (coding.setup) failed with exit 7") || !strings.Contains(r.Message, "a person said no to "+repo) {
		t.Error(r.Message)
	}
}

// So many questions a task, and then the agent is told. What a rule refuses is none.
func TestAccessMost(t *testing.T) {
	k := newAsking(t, func(k *talk) { k.set("coding.access.max", 2) },
		aifake.Turn{ToolCalls: []aifake.ToolCall{call(toolAccess, map[string]string{"host": "10.0.0.1", "reason": "x"}), call(toolAccess, map[string]string{"host": "a.example.com", "reason": "x"})}},
		aifake.Turn{ToolCalls: []aifake.ToolCall{call(toolAccess, map[string]string{"host": "b.example.com", "reason": "x"}), call(toolAccess, map[string]string{"host": "c.example.com", "reason": "x"})}},
		aifake.Turn{Text: "Done."})
	k.answersAll(AnswerAllow, "a.example.com")
	k.hears("")
	k.lets <- nil
	k.answersAll(AnswerDeny, "b.example.com")
	if said := k.hears("").Messages; !strings.Contains(fmt.Sprint(said[len(said)-1]), "this task has asked for 2 hosts already, as many as it may (coding.access.max)") {
		t.Errorf("it heard %v", said[len(said)-1])
	}
	k.lets <- nil
	k.rests(StateIdle)
}

// Two commands want the same host at once: one question, and both hear the answer.
func TestAccessOneQuestion(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.wants(repo)
	r, _ := k.load(k.ctx, k.id)
	w := &atWork{env: k.env, r: r, t: &transcript{s: k.Service, r: r, ctx: k.ctx, over: map[string]bool{}}, state: StateWorking}
	heard := make(chan string, 1)
	go func() {
		heard <- k.Service.asked(k.ctx, w, want{call: "call_2", command: "go get x", hosts: []string{repo}})
	}()
	time.Sleep(50 * time.Millisecond)
	if all := k.wants(repo); len(all) != 1 {
		t.Fatalf("%+v", all)
	}
	k.answersAll(AnswerAllow, repo)
	if said := result(k.hears("")); !strings.Contains(said, repo+" is allowed now") {
		t.Errorf("the first heard %q", said)
	}
	if said := <-heard; !strings.Contains(said, repo+" is allowed now") {
		t.Errorf("the second heard %q", said)
	}
	k.lets <- nil
	k.rests(StateIdle)
}

// Somebody puts the host on the list while the card is open.
func TestAccessPutOnTheList(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.wants(repo)
	k.set("coding.egress.allow", []string{"github.com", "*.example.com"})
	k.hears("")
	if all := k.wants(); all[0].State != AccessAllowed || all[0].By != "" || all[0].Why == "" || !slices.Equal(k.grants(), []string{repo}) {
		t.Errorf("%+v, open: %v", all, k.grants())
	}
	k.lets <- nil
	k.rests(StateIdle)
}

// Nobody is asked by an automation's task, where the setting says never, and where nothing is limited.
func TestAccessNotAsked(t *testing.T) {
	k := newAsking(t, func(k *talk) { k.set("coding.access.mode", "never") }, fetch(repo), aifake.Turn{Text: "Done."})
	req := k.hears("")
	if !strings.Contains(result(req), "this sandbox may not reach "+repo) || slices.ContainsFunc(req.Tools, func(t *aiv1.Tool) bool { return t.Name == toolAccess }) || strings.Contains(req.System, toolAccess) {
		t.Errorf("it heard %q", result(req))
	}
	k.lets <- nil
	k.rests(StateIdle)
	if all := k.wants(); len(all) != 0 {
		t.Errorf("%+v", all)
	}

	b := newBench(t, aifake.Turn{ToolCalls: []aifake.ToolCall{call("run", map[string]string{"command": "cat Failed to connect to evil.example port 443: Connection refused"}), call(toolAccess, map[string]string{"host": "evil.example", "reason": "x"})}}, aifake.Turn{Text: "Blocked."})
	b.set("coding.access.wait", 0)
	task := b.start(Origin{})
	if all, _ := b.Access(b.ctx, task.ID); len(all) != 0 || !strings.Contains(b.transcript(task.ID), "may not reach evil.example") {
		t.Errorf("%+v: %s", all, b.transcript(task.ID))
	}
}

// What nobody is asked about, whoever asks: with the reason, which the agent hears.
func TestAccessRules(t *testing.T) {
	k := newAsking(t, nil, aifake.Turn{Text: "Here."})
	k.rests(StateIdle)
	k.Own = func(host string) bool { return host == "kild.example.net" }
	inside := map[string]string{"nas.example.com": "192.168.1.5", "meta.example.com": "169.254.169.254", "six.example.com": "fd00:ec2::254", "mapped.example.com": "::ffff:10.0.0.1", "nat.example.com": "64:ff9b::a00:1", "both.example.com": "10.1.2.3"}
	k.Lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "typo.example.com":
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		case "slow.example.com":
			return nil, &net.DNSError{Err: "timeout", Name: host, IsTimeout: true}
		}
		out := []netip.Addr{netip.MustParseAddr("93.184.215.14"), netip.MustParseAddr("64:ff9b::5db8:d70e")}
		if ip := inside[host]; ip != "" {
			out = append(out, netip.MustParseAddr(ip))
		}
		return out, nil
	}
	r, _ := k.load(k.ctx, k.id)
	for asked, want := range map[string]string{
		"10.0.0.1": "an address, and only a name can be allowed here. If you know it, add it to coding.egress.allow", "https://93.184.215.14/x": "an address", "[2606:2800::1]:443": "an address", "10.0.0.0/8": "an address", "127.1": "an address", "0x7f.1": "an address", "2130706433": "an address", "x.0x7f000001": "an address",
		"*.example.com": "a wildcard", "*": "a wildcard",
		"registry": "your own network", "localhost": "your own network", "a.localhost": "your own network", "db.internal": "your own network", "nas.local": "your own network", "nas.home.arpa": "your own network", "localhost.": "your own network",
		"bücher.example": "not a host name", "a b.example.com": "not a host name", "-x.example.com": "not a host name",
		"kild.example.net": "this Kild itself", "https://KILD.example.net:443/v1": "this Kild itself",
		strings.Repeat("a", 41) + ".example.com":          "longer than 40 characters",
		"e3b0c44298fc1c149afbf4c8996fb924.example.com":    "looks like a key",
		"x-akiaiosfodnn7ex4mpl3k8ey9.example.com":         "looks like a key",
		"nas.example.com":                                 "a private address (192.168.1.5)",
		"meta.example.com":                                "a private address",
		"six.example.com":                                 "a private address",
		"mapped.example.com":                              "a private address (10.0.0.1)",
		"nat.example.com":                                 "a private address",
		"both.example.com":                                "a private address",
		"slow.example.com":                                "",
		"https://user:pw@repo.example.com:8443/a/b?c=d#e": "",
		"Repo.Example.com.":                               "",
		"xn--bcher-kva.example":                           "",
		// Names of the real world, which have to get through.
		"productionresultssa0.blob.core.windows.net": "", "d3kxs6kpbh59hp.cloudfront.net": "", "prod-registry-k8s-io-us-east-1.s3.dualstack.us-east-1.amazonaws.com": "",
		"123456789012.dkr.ecr.eu-central-1.amazonaws.com": "", "objects.githubusercontent.com": "", "visualstudiomarketplace.gallery.vsassets.io": "", "f005.backblazeb2.com": "",
	} {
		got := k.refuses(k.ctx, r.SandboxID, hostOf(asked), false)
		if (want == "") != (got.why == "") || !strings.Contains(got.why, want) || got.passing {
			t.Errorf("%s (%s): %+v, want %q", asked, hostOf(asked), got, want)
		}
	}
	// What is no rule may be gone the next time.
	if got := k.refuses(k.ctx, r.SandboxID, "typo.example.com", false); got.why != "there is no such host" || !got.passing {
		t.Errorf("no such host: %+v", got)
	}
	if got := k.refuses(k.ctx, "sbx_0", repo, false); got.why == "" || !got.passing {
		t.Errorf("no such sandbox: %+v", got)
	}
	// Who put a strange name on the list knows it. Its address still counts.
	for host, want := range map[string]string{"e3b0c44298fc1c149afbf4c8996fb924.example.com": "", strings.Repeat("a", 41) + ".example.com": "", "nas.example.com": "a private address"} {
		if got := k.refuses(k.ctx, r.SandboxID, host, true); (want == "") != (got.why == "") || !strings.Contains(got.why, want) {
			t.Errorf("%s, listed: %+v, want %q", host, got, want)
		}
	}
}

// hear lets the agent go on once it has heard want, and meanwhile has run.
func (k *talk) hear(want string, meanwhile ...func()) {
	k.t.Helper()
	if said := result(k.hears("")); !strings.Contains(said, want) {
		k.t.Errorf("it heard %q, not %q", said, want)
	}
	for _, do := range meanwhile {
		do()
	}
	k.lets <- nil
}

// A fault is told and forgotten: the next try asks. A host that somebody put on the list since the task began opens without a question.
func TestAccessAsksAnew(t *testing.T) {
	const later = "new.example.com"
	k := newAsking(t, func(k *talk) {
		k.Lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
	}, fetch(repo), fetch(repo), fetch(later), fetch(later), aifake.Turn{Text: "Done."})
	k.hear("Kild: " + repo + " cannot be allowed at the moment: there is no such host.")
	if all := k.wants(); len(all) != 0 {
		t.Errorf("kept: %+v", all)
	}
	k.setLookup("93.184.215.14")
	k.answersAll(AnswerDeny, repo)
	k.hear("a person said no to "+repo, func() { k.set("coding.egress.allow", []string{"github.com", later}) })
	k.hear("Kild: " + later + " is allowed now. Run the command again.")
	k.hear("it is here")
	k.rests(StateIdle)
	if all := k.wants(); len(all) != 2 || all[1].State != AccessAllowed || all[1].By != "" || all[1].Why != whyListed || !slices.Equal(k.grants(), []string{later}) {
		t.Errorf("%+v, open: %v", all, k.grants())
	}
}

// What the user said before the question comes first: the agent reads it, and asks when it still needs the host.
func TestAccessAfterAMessage(t *testing.T) {
	k := newFetching(t, true, fetch(repo), fetch(repo), aifake.Turn{Text: "Done."})
	k.hears("do it")
	k.send("use the other one", false)
	k.lets <- nil
	k.hears("use the other one")
	if all := k.wants(); len(all) != 0 {
		t.Errorf("a question stands before the message: %+v", all)
	}
	k.lets <- nil
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	k.lets <- nil
	k.rests(StateIdle)
}

// What was allowed was for the task: it closes with it, whatever becomes of the sandbox.
func TestAccessClosesWithTheTask(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	k.lets <- nil
	k.rests(StateIdle)
	if !slices.Equal(k.grants(), []string{repo}) { // between two messages it stays
		t.Errorf("open: %v", k.grants())
	}
	if _, err := k.Cancel(k.ctx, k.id); err != nil {
		t.Fatal(err)
	}
	if len(k.grants()) != 0 {
		t.Errorf("open after the end: %v", k.grants())
	}
}

// An answer that cannot be kept opens nothing, and a no closes what a crash between the two left open.
func TestAccessBothOrNone(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	a := k.wants(repo)[0]
	if _, err := k.answers(a, "sure", ada); !errors.Is(err, store.ErrInvalid) || len(k.grants()) != 0 {
		t.Errorf("a word that is no answer: %v, open: %v", err, k.grants())
	}
	k.disk.holds(0)
	_, err := k.answers(a, AnswerAllow, ada)
	k.disk.holds(-1)
	if err == nil || len(k.grants()) != 0 {
		t.Errorf("%v, open: %v", err, k.grants())
	}
	r, _ := k.load(k.ctx, k.id)
	if err := k.Sandboxes.SetGrants(k.ctx, r.SandboxID, []string{repo}); err != nil {
		t.Fatal(err)
	}
	k.answersAll(AnswerDeny, repo)
	if len(k.grants()) != 0 {
		t.Errorf("open after a no: %v", k.grants())
	}
	k.hears("")
	k.lets <- nil
	k.rests(StateIdle)
}

// Its time is up while it asks: the question stays, and the answer sets it to work again.
func TestAccessTimeIsUp(t *testing.T) {
	k := newAsking(t, func(k *talk) { k.set("coding.access.hold", 0) }, fetch(repo), aifake.Turn{Text: "Done."})
	k.wants(repo)
	r := k.rests(StateAsking)
	r.Parked = false
	ctx, cancel := context.WithDeadline(k.ctx, time.Now())
	defer cancel()
	k.finish(ctx, k.env, r, ctx.Err())
	if r = k.rests(StateAsking); !r.Parked || r.Reason != "" {
		t.Errorf("parked %v, %q: %s", r.Parked, r.Reason, r.Message)
	}
	k.answersAll(AnswerDeny, repo)
	k.hears("Kild: a person said no to " + repo + ". Do without it, and do not look for a way around it. Say so at the end if the task needs it.")
	k.lets <- nil
	k.rests(StateIdle)
}

// The answer comes at the moment the agent has waited long enough: its run does not hear it any more, so the next one does.
func TestAccessTellsTheLiving(t *testing.T) {
	k := newAsking(t, nil, aifake.Turn{Text: "Done."})
	k.rests(StateIdle)
	r, _ := k.load(k.ctx, k.id)
	if err := k.Store.Tx(k.ctx, k.putAsks(k.ctx, r, []ask{{AccessAsk: AccessAsk{ID: "ask_1", Host: repo, State: AccessAllowed}}}, "")); err != nil {
		t.Fatal(err)
	}
	ctx, ends := context.WithCancel(k.ctx)
	w := &atWork{env: k.env, r: r, t: &transcript{s: k.Service, r: r, ctx: ctx, over: map[string]bool{}}, state: StateWorking}
	ends()
	for _, live := range []bool{false, true} {
		want := "Kild: a person decides about " + repo + ". You go on after that." // or it would hear the answer twice
		if live {
			w.t.ctx, want = k.ctx, "Kild: "+repo+" is allowed now."
		}
		said := k.tells(w, []string{"ask_1"})
		if all, _ := k.asks(k.ctx, k.id); said != want || all[0].Told != live {
			t.Errorf("live %v: %q, told %v", live, said, all[0].Told)
		}
	}
}

// A crash leaves what the network was told and not what became of it: the next start leaves open what the answers say, and
// nothing for a task that is over.
func TestAccessCrashLeavesNothingOpen(t *testing.T) {
	for _, over := range []bool{false, true} {
		k := newAsking(t, func(k *talk) { k.set("coding.access.hold", 0) }, fetch(repo+" cdn.example.com"), aifake.Turn{Text: "Done."})
		k.answersAll(AnswerAllow, repo)
		k.hears("")
		k.lets <- nil
		r := k.rests(StateIdle)
		k.Stop()
		if err := k.Sandboxes.SetGrants(k.ctx, r.SandboxID, []string{repo, "cdn.example.com"}); err != nil { // and no note of it
			t.Fatal(err)
		}
		want := []string{repo}
		if over { // cancelled, and nothing taken back yet
			want, r.State = nil, StateCancelled
			if err := k.save(k.ctx, r); err != nil {
				t.Fatal(err)
			}
			k.everywhere("sandbox.reap_interval", 1000)
			k.disk.blind.Store(2) // and at first the store does not answer
		}
		k.restart()
		k.opens(want...)
	}

	// The task was deleted, and its sandbox could not be.
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	k.lets <- nil
	r := k.rests(StateIdle)
	k.Stop()
	if err := k.Store.Tx(k.ctx, func(tx store.Tx) error { return tx.DeleteRecord(k.ctx, RecordKind, r.ID) }); err != nil {
		t.Fatal(err)
	}
	k.restart()
	k.opens()
}

// A task is deleted while its agent works: it does not come back, and when its sandbox cannot go its hosts close.
func TestAccessDeleted(t *testing.T) {
	for i := range 6 {
		k := newAsking(t, func(k *talk) {
			k.parts.deletes = func() error {
				if i == 0 {
					return errors.New("nobody there")
				}
				time.Sleep(50 * time.Millisecond) // its end comes meanwhile
				return nil
			}
		}, fetch(repo), aifake.Turn{Text: "Done."})
		k.answersAll(AnswerAllow, repo)
		k.hears("")
		if err := k.Delete(k.ctx, k.id); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			k.opens()
		}
		for k.AtWork(k.id) {
			time.Sleep(time.Millisecond)
		}
		if _, err := k.load(k.ctx, k.id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a deleted task is back: %v", err)
		}
	}
}

// Whoever ends a task need not wait until its hosts are shut.
func TestAccessTakenBackByOneWhoLeft(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	r, _ := k.load(k.ctx, k.id)
	gone, leaves := context.WithCancel(k.ctx)
	leaves()
	k.takesBack(gone, r, nil)
	if len(k.grants()) != 0 {
		t.Errorf("open: %v", k.grants())
	}
	k.lets <- nil
	k.rests(StateIdle)
}

// The sandbox is gone when the answer comes: the task ends and says so, instead of waiting for ever.
func TestAccessSandboxGone(t *testing.T) {
	k := newAsking(t, func(k *talk) { k.set("coding.access.hold", 0) }, fetch(repo), aifake.Turn{Text: "Done."})
	a := k.wants(repo)[0]
	r := k.rests(StateAsking)
	if err := k.Sandboxes.Delete(k.ctx, r.SandboxID); err != nil {
		t.Fatal(err)
	}
	if _, err := k.answers(a, AnswerAllow, ada); err != nil {
		t.Fatal(err)
	}
	if r = k.rests(StateFailed); !strings.Contains(r.Message, "the sandbox of this task was deleted") {
		t.Error(r.Message)
	}
}

// The sandbox of a task that waits is not deleted before the answer: neither where it cannot be paused, nor where its time ends with that.
func TestAccessKeepsTheSandbox(t *testing.T) {
	for _, pauses := range []bool{false, true} {
		k := newFetching(t, pauses, fetch(repo), aifake.Turn{Text: "Done."})
		k.set("coding.access.hold", 0)
		if pauses {
			k.set("sandbox.timeout_action", "delete")
		}
		k.hears("do it")
		k.lets <- nil
		a := k.wants(repo)[0]
		r := k.rests(StateAsking)
		held := func() bool {
			sb, err := k.Sandboxes.Get(k.ctx, r.SandboxID)
			if err != nil || sb.CanCheckpoint != pauses {
				t.Fatalf("%v, can pause: %v", err, sb.CanCheckpoint)
			}
			return sb.Timer.State != sandbox.TimerTicking
		}
		if !held() {
			t.Error("its time runs down while it waits")
		}
		k.Service.lets(k.id) // as the end of the server does
		k.restart()
		k.rests(StateAsking)
		for end := time.Now().Add(20 * time.Second); !held(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("its time runs down after a restart")
			}
		}
		if _, err := k.answers(a, AnswerDeny, ada); err != nil {
			t.Fatal(err)
		}
		k.hears("")
		k.lets <- nil
		k.rests(StateIdle)
		if len(k.kept) != 0 || held() {
			t.Error("it is held although nobody has to answer")
		}
	}
}

// A no holds until the user says something, or somebody puts the host on the list. What the list opens is no question, and has a limit of its own.
func TestAccessListedAfterANo(t *testing.T) {
	const long, other = "a123456789a123456789a123456789a123456789a.example.com", "other.example.org"
	k := newAsking(t, func(k *talk) { k.set("coding.access.max", 1); k.set("coding.access.listed_max", 1) },
		fetch(repo), fetch(long), fetch(repo+" "+long), fetch(repo+" "+long), fetch(repo+" "+long), fetch(other), aifake.Turn{Text: "Done."})
	k.answersAll(AnswerDeny, repo)
	k.hear("a person said no to " + repo)
	k.hear(long+" cannot be allowed: a part of it is longer than 40 characters", func() { k.set("coding.egress.allow", []string{"github.com", "*.example.com"}) })
	k.hear("Kild: " + repo + " is allowed now. Run the command again.")
	k.hear("this sandbox may not reach "+long+". The list has that by now, but this task has opened 1 hosts from it already, as many as it may (coding.access.listed_max)", func() {
		k.set("coding.access.max", 2)
		k.set("coding.access.listed_max", 5)
	})
	k.hear("Kild: " + long + " is allowed now.")
	k.answersAll(AnswerDeny, other) // the second question
	k.hear("a person said no to " + other)
	k.rests(StateIdle)
	if !slices.Equal(k.grants(), []string{repo, long}) {
		t.Errorf("open: %v", k.grants())
	}
}

// The answer is kept, and the task cannot go on: whoever answered hears it, and a message does it. The agent hears both.
func TestAccessGoesOnLater(t *testing.T) {
	for _, c := range []struct{ how, hears string }{{AnswerAllow, repo + " is allowed now"}, {AnswerDeny, "a person said no to " + repo}} {
		k := newAsking(t, func(k *talk) { k.set("coding.access.hold", 0) }, fetch(repo), fetch(repo), aifake.Turn{Text: "Done."})
		a := k.wants(repo)[0]
		k.rests(StateAsking)
		k.disk.holds(1)
		got, err := k.answers(a, c.how, ada)
		k.disk.holds(-1)
		if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "your answer is kept, but the task could not go on: the disk is full. Send it a message, and it does.") || got == nil || got.State == AccessWaiting {
			t.Errorf("%+v %v", got, err)
		}
		if r, _ := k.load(k.ctx, k.id); !r.Parked || k.AtWork(k.id) {
			t.Errorf("it is %s and at work: %v", r.State, k.AtWork(k.id))
		}
		k.send("go on", false)
		if said := fmt.Sprint(k.hears("go on").Messages); !strings.Contains(said, c.hears) {
			t.Errorf("%s: it heard %s", c.how, said)
		}
		k.lets <- nil
		if c.how == AnswerDeny { // the user went on since, so it may ask again
			k.answersAll(AnswerAllow, repo)
		}
		k.hears("")
		k.lets <- nil
		if r := k.rests(StateIdle); r.Parked || strings.Count(chat(r.Events), "user go on, ") != 1 {
			t.Errorf("%s", chat(r.Events))
		}
		k.line()
	}

	// Before the agent began it is the setup command that goes on.
	var k *talk
	ready := make(chan struct{})
	k = newTalkSet(t, fetches(func() *bench { <-ready; return k.bench }), map[string]any{SetSetup.Key: "fetch " + repo, "coding.access.hold": 0}, aifake.Turn{Text: "Done."})
	close(ready)
	a := k.wants(repo)[0]
	k.rests(StateAsking)
	k.disk.holds(1)
	_, err := k.answers(a, AnswerAllow, ada)
	k.disk.holds(-1)
	if !errors.Is(err, store.ErrConflict) {
		t.Error(err)
	}
	k.send("go on", false)
	k.hears("go on")
	k.lets <- nil
	k.rests(StateIdle)
}

// What a person allowed closes when the project takes it off its own list, and the agent hears that.
func TestAccessTheProjectTakesItBack(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	r, _ := k.load(k.ctx, k.id)
	k.parts.noGrants = true
	if hosts, note := k.missed(k.ctx, r, "fetch "+repo, "Failed to connect to "+repo+" port 443: No route to host"); len(hosts) != 0 || !strings.HasPrefix(note, "Kild: "+repo+" is allowed, and stays shut all the same: ") {
		t.Errorf("%v %q", hosts, note)
	}
	r.SandboxID = "sbx_0" // a fault is no rule
	if _, note := k.missed(k.ctx, r, "fetch "+repo, "Failed to connect to "+repo+" port 443: No route to host"); !strings.HasPrefix(note, "Kild: "+repo+" is allowed, but cannot be reached at the moment, so try again later: ") {
		t.Errorf("%q", note)
	}
	k.lets <- nil
	k.rests(StateIdle)
}

// A name that leads inside by the time it is allowed stays shut, and so does the question stay open.
func TestAccessMovesInside(t *testing.T) {
	k := newAsking(t, nil, fetch(repo), fetch(repo), aifake.Turn{Text: "Done."})
	a := k.wants(repo)[0]
	public := k.Lookup
	k.setLookup("10.0.0.1")
	if _, err := k.answers(a, AnswerAllow, ada); err == nil || !strings.Contains(err.Error(), "it leads to a private address (10.0.0.1)") || len(k.grants()) != 0 {
		t.Fatalf("%v, open: %v", err, k.grants())
	}
	k.wants(repo)
	k.Lookup = public
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	k.setLookup("10.0.0.1") // the network keeps it shut now, and the agent hears why
	k.parts.mu.Lock()
	k.parts.attach = append(k.parts.attach, k.parts.attach[0]) // what the sandbox reaches: nothing of it
	k.parts.mu.Unlock()
	k.lets <- nil
	if said := result(k.hears("")); !strings.Contains(said, repo+" is allowed, but it leads to a private address (10.0.0.1), and a limited coding sandbox stays out of your network.") {
		t.Errorf("it heard %q", said)
	}
	k.lets <- nil
	k.rests(StateIdle)
}

func (k *talk) setLookup(ip string) {
	k.Lookup = func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr(ip)}, nil }
}

// What strangers wrote is shown without secrets, and without what hides or turns text.
func TestAccessClean(t *testing.T) {
	for in, want := range map[string]string{
		"curl -H \"Authorization: Bearer abcdefghijklmnop\" https://x.example.com": "Bearer abcdefghijklmnop",
		"npm ci --token=s3cr3tvalue":                     "s3cr3tvalue",
		"safe \u202egnp.exe\u202c \x1b[31mred\x00\u200b": "\u202e",
		"one\u2028line":                                  "\u2028", "gap\u3164\u115f": "\u3164", "dot\ufe0f": "\ufe0f",
	} {
		if got := clean(in, 100); strings.Contains(got, want) || strings.ContainsAny(got, "\x1b\x00\u200b\u202c") {
			t.Errorf("%q: %q", in, got)
		}
	}
	if got := clean(strings.Repeat("ü", 30), 10); got != strings.Repeat("ü", 10)+"…" {
		t.Error(got)
	}
}

// fx asks with the same tool, which it does not know of: the model gets it from Kild, and the answer too.
func TestFxAsksAhead(t *testing.T) {
	ask := aifake.Turn{Text: "I need it.", ToolCalls: []aifake.ToolCall{call(toolAccess, map[string]string{"host": "https://repo.example.com/x", "reason": "The package is there."})}}
	k := newTalkOn(t, fxHere(t, func(*player, string) {}), ask, aifake.Turn{Text: "Got it."}, aifake.Turn{Text: "Yes."})
	if req := k.hears("do it"); !slices.ContainsFunc(req.Tools, func(t *aiv1.Tool) bool { return t.Name == toolAccess }) || !strings.Contains(req.System, "call request_access") {
		t.Errorf("tools %v, system %s", req.Tools, req.System)
	}
	k.lets <- nil
	a := k.wants(repo)[0]
	if a.Reason != "The package is there." || a.Command != "" {
		t.Errorf("%+v", a)
	}
	k.quiet()
	k.answersAll(AnswerAllow, repo)
	if said := result(k.hears("")); said != "Kild: "+repo+" is allowed now." {
		t.Errorf("it heard %q", said)
	}
	k.lets <- nil
	r := k.rests(StateIdle)
	if chat(r.Events) != "text I need it., access "+repo+", text Got it." || r.Session == "" {
		t.Errorf("%s", chat(r.Events))
	}
	k.send("sure?", false)
	req := k.hears("sure?")
	if said := fmt.Sprint(req.Messages); strings.Count(said, "I need it.") != 1 {
		t.Errorf("it has %s", said)
	}
	k.lets <- nil
	k.rests(StateIdle)
}

// fx's command fails at a host: the result waits for the person, and says what they said. fx rests when that takes long.
func TestFxAsks(t *testing.T) {
	const blocked = "echo 'curl: (7) Failed to connect to " + repo + " port 443: Connection refused'; exit 7"
	for _, fx := range fxs() {
		for _, rests := range []bool{false, true} {
			t.Run(filepath.Base(filepath.Dir(fx))+fmt.Sprint(rests), func(t *testing.T) {
				b := newFxBench(t, fx, calls(shell(blocked)), calls(shell("echo here >got.txt")), aifake.Turn{Text: "Got it."})
				if rests {
					b.set("coding.access.hold", 0)
				}
				k := &talk{bench: b.bench, id: b.submit(false)}
				a := k.wants(repo)[0]
				if a.Command != blocked {
					t.Errorf("%+v", a)
				}
				if rests {
					if r := k.rests(StateAsking); r.Session == "" || !r.Parked || len(k.slots) != 0 {
						t.Errorf("session %q, parked %v", r.Session, r.Parked)
					}
				}
				if n := len(b.requests()); n != 1 {
					t.Errorf("the model was asked %d times before anybody answered", n)
				}
				k.answersAll(AnswerAllow, repo)
				r := k.rests(StateIdle)
				said := fmt.Sprint(b.requests()[1].Messages)
				if !strings.Contains(said, repo+" is allowed now. Run the command again.") || rests != strings.Contains(said, "It was:") || !slices.Equal(r.Changed, []string{"got.txt"}) || lastText(r) != "Got it." {
					t.Errorf("changed %v: %s\nit heard %s", r.Changed, outline(r.Events), said)
				}
				if got := outline(r.Events); strings.Count(got, "access ") != 1 || strings.Contains(got, "is allowed now") || strings.Contains(got, "note ") {
					t.Errorf("%s", got)
				}
			})
		}
	}
}

// lent is the automation around a run, and where the notifications about its questions arrive. The test plays both.
type lent struct {
	mu    sync.Mutex
	goes  []string // the runs that it was asked about when they went on
	gone  error    // what it says to that
	broke error    // what it says before a turn
	turns int      // so many it was asked about
	cost  uint64   // tokens that it heard of
	told  []notify.Notification
	fails int // so many notifications do not get away
}

func (l *lent) lends() *Origin {
	return &Origin{TaskAutomation: TaskAutomation{ID: "auto_1", Name: "Fix it", RunID: runID}, Branch: "kild/auto/fix-it-0123456789ab0123456789ab", Timeout: time.Hour,
		Check: func(context.Context) error {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.turns++
			return l.broke
		},
		Spent: func(_ context.Context, a ai.Amount) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.cost += a.Tokens
		}}
}

func (l *lent) Send(_ context.Context, n notify.Notification) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails--; l.fails >= 0 {
		return errors.New("the connection is gone")
	}
	l.told = append(l.told, n)
	return nil
}

// notes waits until so many notifications were sent.
func (l *lent) notes(t *testing.T, n int) []notify.Notification {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		l.mu.Lock()
		told := slices.Clone(l.told)
		l.mu.Unlock()
		if len(told) == n {
			return told
		} else if len(told) > n || time.Now().After(end) {
			t.Fatalf("%d notifications, want %d: %+v", len(told), n, told)
		}
	}
}

// newLent is a task that has not begun (submits), with an automation and somebody who is told.
func newLent(t *testing.T, set map[string]any, turns ...aifake.Turn) (k *talk, l *lent) {
	t.Helper()
	ready := make(chan struct{})
	l = &lent{}
	k = newTalkOf(t, fetches(func() *bench { <-ready; return k.bench }), turns...)
	close(ready)
	for key, v := range set {
		k.set(key, v)
	}
	k.Notify = l
	k.Origin = func(_ context.Context, run string) (*Origin, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.goes = append(l.goes, run); l.gone != nil {
			return nil, l.gone
		}
		return l.lends(), nil
	}
	return k, l
}

// newRun is the task of an automation whose agent has asked for something, or asks a model of the test first.
func newRun(t *testing.T, set map[string]any, before func(*talk), turns ...aifake.Turn) (*talk, *lent) {
	t.Helper()
	k, l := newLent(t, set, turns...)
	k.submits(NewTask{Prompt: "do it", Repository: "acme/web", Headless: true, Title: "Fix it", Origin: l.lends()})
	if before != nil {
		before(k)
	}
	k.hears("do it")
	k.lets <- nil
	return k, l
}

// until moves the end of what waits.
func (k *talk) until(at time.Time) {
	k.t.Helper()
	defer k.flip(k.id)()
	r, err := k.load(k.ctx, k.id)
	if err != nil {
		k.t.Fatal(err)
	}
	all, err := k.asks(k.ctx, k.id)
	for i := range all {
		if all[i].State == AccessWaiting {
			all[i].Until = &at
		}
	}
	if err = errors.Join(err, k.Store.Tx(k.ctx, k.putAsks(k.ctx, r, all, ""))); err != nil {
		k.t.Fatal(err)
	}
}

// heard is the whole conversation that the model is asked with next.
func (k *talk) heard() string {
	k.t.Helper()
	var sb strings.Builder
	for _, m := range k.hears("").Messages {
		for _, b := range m.Content {
			sb.WriteString(b.Text + "\n")
		}
	}
	return sb.String()
}

// once checks that the model is asked with want in its conversation, one time.
func (k *talk) once(want string) {
	k.t.Helper()
	if said := k.heard(); strings.Count(said, want) != 1 {
		k.t.Errorf("it heard %q %d times: %s", want, strings.Count(said, want), said)
	}
}

// ends waits until a run whose agent changed nothing came to its end by itself, with nothing left open.
func (k *talk) ends(reason string) *record {
	k.t.Helper()
	r := k.rests(StateFailed)
	if r.Reason != reason {
		k.t.Errorf("it ended with %q: %s", r.Reason, r.Message)
	}
	if open, err := k.Sandboxes.Granted(k.ctx); err != nil || len(open) != 0 {
		k.t.Errorf("sandboxes still reach what somebody allowed: %v %v", open, err)
	}
	return r
}

// The run of an automation asks, rests without its slot, survives a restart, and is the same run after the answer:
// with what was left of its time, its budget, and its automation asked whether it still may.
func TestAccessRun(t *testing.T) {
	const other = "cdn.example.com"
	k, l := newRun(t, map[string]any{"coding.access.hold": 0, "coding.access.notify_after": 0}, nil,
		fetch(repo), fetch(repo), fetch(other), aifake.Turn{Text: "Done."})
	a := k.wants(repo)[0]
	r := k.rests(StateAsking)
	if !r.Parked || len(k.slots) != 0 || r.Left <= 50*time.Minute || r.Left > time.Hour || a.Until == nil || a.Until.Sub(a.At) != 30*time.Minute {
		t.Fatalf("parked %v, %d slots taken, %s left, until %v", r.Parked, len(k.slots), r.Left, a.Until)
	}
	n := l.notes(t, 1)[0]
	if !slices.Equal(n.UserIDs, []string{"usr_test"}) || n.ProjectID != k.env.ProjectID || !strings.HasSuffix(n.Link, "/automations?automation=auto_1&run="+runID) {
		t.Errorf("%+v", n)
	}
	r.Left = 10 * time.Minute // it has worked for the rest
	if err := k.save(k.ctx, r); err != nil {
		t.Fatal(err)
	}
	k.restart()
	k.rests(StateAsking)
	k.quiet()
	if _, err := k.answers(a, AnswerAllow, ada); err != nil {
		t.Fatal(err)
	}
	k.once("Kild: " + repo + " is allowed now. Run the command again. It was:\nfetch " + repo)
	k.lets <- nil
	k.once("it is here")
	if l.mu.Lock(); !slices.Equal(l.goes, []string{runID}) || l.turns != 3 || l.cost == 0 {
		t.Errorf("its automation was asked about %v, and for %d turns, and heard of %d tokens", l.goes, l.turns, l.cost)
	}
	l.mu.Unlock()
	k.lets <- nil
	k.wants(other)
	if r = k.rests(StateAsking); r.Left > 10*time.Minute || r.Left < 5*time.Minute {
		t.Errorf("%s left of 10 minutes", r.Left)
	}
	l.notes(t, 2)
	l.mu.Lock()
	l.broke = fmt.Errorf("%w: it used all of it", ErrBudget)
	l.mu.Unlock()
	k.answersAll(AnswerAllow, other)
	k.ends(ReasonBudget)
	k.quiet()
}

// Who it runs as lost their rights while it waited: a yes of somebody else does not set it to work.
func TestAccessRunMayNotGoOn(t *testing.T) {
	k, l := newRun(t, map[string]any{"coding.access.hold": 0}, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.wants(repo)
	k.rests(StateAsking)
	l.mu.Lock()
	l.gone = errors.New("It runs as Ada, who may no longer edit this environment.")
	l.mu.Unlock()
	k.answersAll(AnswerAllow, repo)
	if r := k.ends(""); !strings.Contains(r.Message, "may no longer edit") {
		t.Error(r.Message)
	}
	k.quiet()
}

// Nobody answers: the agent hears that once, whether it waits, rests already or is about to. The next host is no question any more.
func TestAccessRunNobody(t *testing.T) {
	for _, c := range []struct{ wait, hold int }{{300, 120_000}, {1, 0}, {30, 0}, {1000, 0}} {
		k, _ := newRun(t, map[string]any{"coding.access.wait": c.wait, "coding.access.hold": c.hold}, nil, fetch(repo), fetch("cdn.example.com"), aifake.Turn{Text: "Done."})
		k.once("Kild: nobody allowed " + repo + ". Do without it")
		a := k.about(repo)
		if a.State != AccessDenied || a.By != "" || a.ByModel || a.Why != whyNobody {
			t.Errorf("%+v", a)
		}
		if _, err := k.answers(a, AnswerAllow, ada); !errors.Is(err, store.ErrConflict) || len(k.grants()) != 0 {
			t.Errorf("an answer after the end: %v, open: %v", err, k.grants())
		}
		k.lets <- nil
		k.once("cdn.example.com, and nobody is there to allow it")
		if all := k.wants(); len(all) != 1 {
			t.Errorf("it asked again: %+v", all)
		}
		k.lets <- nil
		k.ends(ReasonNoChange)
	}
}

// Kild stops while a run waits. Its time goes on meanwhile, and ends it then or after the next start.
func TestAccessRunRestart(t *testing.T) {
	for _, left := range []time.Duration{-time.Hour, time.Second} {
		k, l := newRun(t, map[string]any{"coding.access.hold": 0, "coding.access.notify_after": 0}, nil, fetch(repo), aifake.Turn{Text: "Done."})
		k.wants(repo)
		k.rests(StateAsking)
		l.notes(t, 1)
		k.Stop()
		k.until(time.Now().Add(left))
		k.restart()
		k.once("Kild: nobody allowed " + repo)
		k.lets <- nil
		k.ends(ReasonNoChange)
		l.notes(t, 1)
	}
}

// Somebody answers in the moment the time is up. One of both counts, and the agent goes on once, with that one.
func TestAccessRunLastMoment(t *testing.T) {
	for i := range 8 {
		k, _ := newRun(t, map[string]any{"coding.access.hold": []int{0, 120_000}[i%2]}, nil, fetch(repo), aifake.Turn{Text: "Done."})
		a := k.wants(repo)[0]
		if i%2 == 0 {
			k.rests(StateAsking)
		}
		k.until(time.Now())
		var err error
		answers, ends := func() { _, err = k.answers(a, AnswerAllow, ada) }, func() { k.due(k.ctx, k.id, a.Group) }
		switch i / 2 {
		case 0:
			ends()
			answers()
		case 1:
			answers()
			ends()
		default:
			var wg sync.WaitGroup
			wg.Go(answers)
			wg.Go(ends)
			wg.Wait()
		}
		got, said := k.about(repo), k.heard()
		yes, no := strings.Count(said, repo+" is allowed now"), strings.Count(said, "nobody allowed "+repo)
		if err == nil && (got.State != AccessAllowed || got.ByName != "Ada" || yes != 1 || no != 0 || !slices.Equal(k.grants(), []string{repo})) ||
			err != nil && (!errors.Is(err, store.ErrConflict) || got.State != AccessDenied || got.Why != whyNobody || yes != 0 || no != 1 || len(k.grants()) != 0) {
			t.Errorf("%d: the answer: %v; %+v; open: %v; it heard %s", i, err, got, k.grants(), said)
		}
		k.quiet()
		k.lets <- nil
		if r := k.ends(ReasonNoChange); strings.Count(chat(r.Events), "text Done.") != 1 {
			t.Error(chat(r.Events))
		}
	}
}

// The store fails in the moment nobody answered: the run goes on once it works again, without a restart and without a person.
func TestAccessRunEndsLater(t *testing.T) {
	for _, writes := range []int64{0, 1} { // the no does not fit, or what comes after it
		k, _ := newRun(t, map[string]any{"coding.access.hold": 0}, nil, fetch(repo), aifake.Turn{Text: "Done."})
		k.everywhere("sandbox.reap_interval", 1000)
		a := k.wants(repo)[0]
		k.rests(StateAsking)
		k.until(time.Now())
		k.disk.holds(writes)
		k.wg.Go(func() { k.watches(k.id, a.Group) })
		for end := time.Now().Add(20 * time.Second); k.disk.refused.Load() == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("its time does not end")
			}
		}
		k.disk.holds(-1)
		k.once("Kild: nobody allowed " + repo)
		k.lets <- nil
		k.ends(ReasonNoChange)
	}
}

// The store does not answer as Kild starts: the question of a run has its end all the same.
func TestAccessRunStartsBlind(t *testing.T) {
	k, _ := newRun(t, map[string]any{"coding.access.hold": 0}, nil, fetch(repo), aifake.Turn{Text: "Done."})
	k.everywhere("sandbox.reap_interval", 1000)
	k.wants(repo)
	k.rests(StateAsking)
	k.Stop()
	k.until(time.Now())
	k.disk.deaf.Store(1)
	k.restart()
	k.once("Kild: nobody allowed " + repo)
	k.lets <- nil
	k.ends(ReasonNoChange)
}

// Whoever started a task hears of its question once, and only when a person has to answer: not while a model looks,
// not after a restart, and not of what was answered before.
func TestAccessTold(t *testing.T) {
	const other = "cdn.example.com"
	k, l := newLent(t, map[string]any{"coding.access.notify_after": 0}, fetch(repo), fetch(other), aifake.Turn{Text: "Done."})
	k.submits(NewTask{Prompt: "do it", Repository: "acme/web"})
	j := k.judged()
	k.hears("do it")
	k.lets <- nil
	look := j.about(repo)[0]
	a := k.about(repo)
	k.due(k.ctx, k.id, a.Group)
	l.notes(t, 0)
	look.says <- verdictOf{text: "ask: Nobody knows it."}
	k.wants(repo)
	if n := l.notes(t, 1)[0]; !slices.Equal(n.UserIDs, []string{"usr_test"}) || !strings.HasSuffix(n.Link, "/coding?task="+k.id) {
		t.Errorf("%+v", n)
	}
	k.restart()
	k.rests(StateAsking)
	k.due(k.ctx, k.id, a.Group)
	l.notes(t, 1)

	k.set(SetAccessMode.Key, "ask")
	k.set("coding.access.notify_after", 3_600_000)
	k.answersAll(AnswerAllow, repo)
	k.hears("")
	k.lets <- nil
	k.answersAll(AnswerAllow, other)
	k.set("coding.access.notify_after", 0)
	k.due(k.ctx, k.id, k.about(other).Group)
	k.hears("")
	k.lets <- nil
	k.rests(StateIdle)
	l.notes(t, 1)
}

// A notification that does not get away is sent again: nobody else says that the task waits.
func TestAccessToldAgain(t *testing.T) {
	k, l := newLent(t, map[string]any{"coding.access.notify_after": 0}, fetch(repo), aifake.Turn{Text: "Done."})
	k.everywhere("sandbox.reap_interval", 1000)
	l.fails = 1
	k.submits(NewTask{Prompt: "do it", Repository: "acme/web"})
	k.hears("do it")
	k.lets <- nil
	k.wants(repo)
	l.notes(t, 1)
}

// The question is for whoever started the task. Who only reads the project, or works on something else in it, has no part in it.
func TestAccessTellsNobodyElse(t *testing.T) {
	k, _ := newLent(t, map[string]any{"coding.access.notify_after": 0}, fetch(repo), aifake.Turn{Text: "Done."})
	st := k.disk.Store
	for id, role := range map[string]domain.ProjectRole{"usr_test": domain.ProjectEditor, "usr_bob": domain.ProjectEditor, "usr_eve": domain.ProjectViewer} {
		if err := errors.Join(st.CreateUser(k.ctx, &domain.User{ID: id, Name: id, Email: id + "@example.com"}),
			st.PutMembership(k.ctx, &domain.Membership{UserID: id, Scope: domain.MemberOfProject, ScopeID: k.env.ProjectID, Role: string(role)})); err != nil {
			t.Fatal(err)
		}
	}
	bell := notify.New(notify.Options{Store: st, Config: k.cfg})
	k.Notify = bell
	k.submits(NewTask{Prompt: "do it", Repository: "acme/web"})
	k.hears("do it")
	k.lets <- nil
	k.wants(repo)
	unread := func(user string) int {
		n, err := bell.Unread(k.ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for end := time.Now().Add(20 * time.Second); unread("usr_test") == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("who started it is not told")
		}
	}
	if bob, eve := unread("usr_bob"), unread("usr_eve"); bob+eve != 0 {
		t.Errorf("a colleague has %d notifications about it, and a reader %d", bob, eve)
	}
}
