package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// conversation is a file of sdk/workflows/conversations; sdk/workflows/PROTOCOL.md explains its fields.
type conversation struct {
	About      string
	Code       []string
	Definition json.RawMessage
	Event      Event
	Others     map[string]json.RawMessage
	Kild       *bool
	Turns      []struct {
		Ask     map[string]any
		Answer  json.RawMessage
		Advance int64
		Send    *Event
	}
	Ends struct {
		Status Status
		Result json.RawMessage
		Error  map[string]any
	}
}

// recorded is an app that answers as the file says, and compares what it is asked with it.
type recorded struct {
	*fakeApp
	c    *conversation
	name string
	mu   sync.Mutex
	turn int
}

var anyRun = regexp.MustCompile(`run_[0-9a-z]{26}`)

func (a *recorded) Call(_ context.Context, _ Place, p Post) (*Raw, error) {
	_, made, err := p.Open()
	if err != nil {
		return nil, err
	}
	body := made.Bytes()
	_ = made.Close()
	say := func(b []byte) (*Raw, error) {
		var x struct{ Status int }
		if err := json.Unmarshal(b, &x); err != nil {
			a.t.Error(err)
		}
		return &Raw{Status: x.Status, Header: http.Header{Mark: {"1"}}, Body: b}, nil
	}
	var req Request
	got := map[string]any{}
	if err := errors.Join(json.Unmarshal(body, &req), json.Unmarshal(anyRun.ReplaceAll(body, []byte("run_*")), &got)); err != nil {
		a.t.Error(err)
	}
	if req.Type == "describe" {
		defs := []json.RawMessage{a.c.Definition}
		for _, n := range slices.Sorted(maps.Keys(a.c.Others)) {
			defs = append(defs, json.RawMessage(`{"name":"`+n+`"}`))
		}
		b, _ := json.Marshal(map[string]any{"status": 200, "workflows": defs})
		return say(b)
	}
	if res, ok := a.c.Others[req.Workflow]; ok {
		return say([]byte(`{"status":200,"result":` + string(res) + `}`))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turn >= len(a.c.Turns) || a.c.Turns[a.turn].Ask == nil {
		a.t.Errorf("turn %d is not a request, and Kild asks: %s", a.turn+1, body)
		return nil, errors.New("not now")
	}
	turn := a.c.Turns[a.turn]
	a.turn++
	if want := a.fill(turn.Ask); !reflect.DeepEqual(tidy(got), want) {
		g, _ := json.MarshalIndent(got, "", "  ")
		w, _ := json.MarshalIndent(want, "", "  ")
		a.t.Errorf("turn %d: Kild asks\n%s\nand the file says\n%s", a.turn, g, w)
	}
	if string(turn.Answer) == "null" {
		return nil, errors.New("EOF")
	}
	return say(turn.Answer)
}

// fill adds to a request of a file what it leaves out.
func (a *recorded) fill(ask map[string]any) map[string]any {
	var def struct{ Retries *float64 }
	_ = json.Unmarshal(a.c.Definition, &def)
	if def.Retries == nil {
		def.Retries = ref(5.0)
	}
	var data any
	_ = json.Unmarshal(a.c.Event.Data, &data)
	at := "2026-12-28T10:00:00Z"
	out := map[string]any{"protocol": 1.0, "type": "run", "workflow": a.name, "run": map[string]any{"id": "run_*", "startedAt": at},
		"event": map[string]any{"name": a.c.Event.Name, "data": data, "at": at}, "attempt": 1.0, "retries": *def.Retries}
	maps.Copy(out, ask)
	for i, s := range out["steps"].([]any) {
		if s := s.(map[string]any); s["position"] == nil {
			s["position"] = float64(i + 1)
		}
	}
	return out
}

// tidy leaves out what is up to Kild, and adds what it leaves out itself.
func tidy(got map[string]any) map[string]any {
	for _, k := range []string{"asked", "validMs", "timeoutMs", "patienceMs", "beatMs", "nameMs", "maxBytes"} {
		delete(got, k)
	}
	if got["steps"] == nil {
		got["steps"] = []any{}
	}
	if got["retries"] == nil {
		got["retries"] = 0.0
	}
	delete(got["event"].(map[string]any), "id")
	return got
}

// The recorded conversations are the contract between Kild and every SDK: here Kild has to ask what
// they say, and in the tests of an SDK the code of the file has to answer what they say.
func TestConversations(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("../../sdk/workflows/conversations/*.json")
	if err != nil || len(files) < 10 {
		t.Fatalf("%d conversations: %v", len(files), err)
	}
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".json"), func(t *testing.T) {
			t.Parallel()
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var c conversation
			d := json.NewDecoder(strings.NewReader(string(b)))
			d.DisallowUnknownFields()
			if err := d.Decode(&c); err != nil {
				t.Fatal(err)
			}
			if c.Kild != nil && !*c.Kild {
				t.Skip("only for SDKs")
			}
			var def Definition
			if err := json.Unmarshal(c.Definition, &def); err != nil {
				t.Fatal(err)
			}
			w := newWorld(t, 0, map[string]any{"workflows.service.concurrency": 1})
			app := &recorded{fakeApp: w.app, c: &c, name: def.Name}
			w.apps = app
			w.up().describe()
			var id string
			if c.Event.Name == "start" {
				id = w.start(def.Name, c.Event.Data)
			} else if s := w.send(c.Event.Name, c.Event.Match, c.Event.Data); len(s.Started) == 1 {
				id = s.Started[0]
			} else {
				t.Fatalf("the event started %v", s.Started)
			}
			at := func() int { app.mu.Lock(); defer app.mu.Unlock(); return app.turn }
			for i, turn := range c.Turns {
				if turn.Ask != nil {
					w.until("turn "+string(rune('1'+i))+" and the ones before it", func() bool { return at() > i })
					continue
				}
				w.quiet() // nothing is asked before this
				if n := at(); n != i {
					t.Fatalf("Kild is at turn %d, and %d is next", n+1, i+1)
				}
				app.mu.Lock()
				app.turn++
				app.mu.Unlock()
				if turn.Send != nil {
					if _, err := w.e.Send(prj, env, *turn.Send, ""); err != nil {
						t.Fatal(err)
					}
				} else {
					w.pass(time.Duration(turn.Advance) * time.Millisecond)
				}
			}
			end := w.wait(id, c.Ends.Status)
			if string(compact(end.Result)) != string(compact(c.Ends.Result)) {
				t.Errorf("result %s, and the file says %s", end.Result, c.Ends.Result)
			}
			if c.Ends.Error != nil {
				var got map[string]any
				b, _ := json.Marshal(end.Error)
				_ = json.Unmarshal(b, &got)
				for k, v := range c.Ends.Error {
					if got[k] != v {
						t.Errorf("error %s, and the file says %v", b, c.Ends.Error)
					}
				}
			}
			w.quiet()
			w.check()
			if n := at(); n != len(c.Turns) {
				t.Errorf("only %d of %d turns were played", n, len(c.Turns))
			}
		})
	}
}

func compact(b json.RawMessage) []byte {
	if len(b) == 0 {
		return nil
	}
	b, _ = json.Marshal(b)
	return b
}
