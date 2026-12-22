package dataapi

// A function's own token (D358). What is pinned, as attacks on it:
//
//   - outside its function (the public address): refused, and the answer does not repeat it
//   - in another function on the same runner: refused, and the answer names neither
//   - a resource nothing connects it to, by name or by id, in its environment or another: refused, in the same words as one that does not exist
//   - signed with another environment's key, edited, or made for a function of another project: refused
//   - ended, its function deleted, a fork's preview: refused
//   - more than the connection allows, or a resource of another kind: refused
//   - the connections cannot be read: refused, and the error stays in Kild's log
//   - the connection goes while a request is open: cut within the re-check time, and the caller gets the reason if nothing was answered yet
//   - in text that is kept or shown: masked

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
)

// functionRig is a rig with functions; edges is function id → what it calls a resource → its id.
func functionRig(t *testing.T) (r *rig, edges map[string]map[string]string) {
	t.Helper()
	r = newRig(t)
	r.res["res_f"] = Resource{ID: "res_f", Env: "env_1", Project: "prj_1", Kind: domain.KindFunction, Name: "hook"}
	r.res["res_g"] = Resource{ID: "res_g", Env: "env_9", Project: "prj_9", Kind: domain.KindFunction, Name: "foreign"}
	edges = map[string]map[string]string{"res_f": {"orders": "res_a", "res_a": "res_a", "web": "res_s"}}
	r.srv.o.Log = slog.New(slog.DiscardHandler)
	r.srv.o.Grant = func(_ context.Context, fn Resource, ref string) (Resource, []string, error) {
		switch id := edges[fn.ID][ref]; {
		case ref == "broken":
			return Resource{}, nil, errors.New("dial tcp 10.0.0.9: password=hunter2")
		case ref == "fork":
			return Resource{}, nil, ErrNoTokens
		case id == "":
			return Resource{}, nil, ErrNoEdge
		default:
			return r.res[id], []string{VerbPublish}, nil
		}
	}
	return r, edges
}

func (r *rig) function(id string, ttl time.Duration) string {
	return MintFunction(EnvKey(r.root, r.res[id].Env), id, r.now.Add(ttl))
}

// inside is do through the function runner's door, by the token's own function.
func (r *rig) inside(t *testing.T, method, path, tok string) (int, map[string]any) {
	t.Helper()
	at, err := Parse(tok)
	if err != nil {
		t.Fatal(err)
	}
	return r.by(t, at.Resource, method, path, tok)
}

// by is inside, by function id.
func (r *rig) by(t *testing.T, id, method, path, tok string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	r.srv.ServeHTTP(w, req.WithContext(FromFunction(req.Context(), id)))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if strings.Contains(w.Body.String(), "kdt_") && !strings.Contains(w.Body.String(), "kdt_…") {
		t.Errorf("%s %s: the answer has a token in it: %s", method, path, w.Body)
	}
	return w.Code, out
}

func TestFunctionToken(t *testing.T) {
	r, edges := functionRig(t)
	tok := r.function("res_f", time.Minute)
	for _, ref := range []string{"orders", "res_a"} {
		if code, body := r.inside(t, "POST", "/v1/data/queues/"+ref+"/messages", tok); code != http.StatusCreated {
			t.Errorf("connected, called %s: %d %v", ref, code, body)
		}
	}

	parts := strings.SplitN(strings.TrimPrefix(tok, tokenPrefix), ".", 2)
	payload, _ := base64.RawURLEncoding.DecodeString(parts[0])
	edited := tokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(payload), "res_f", "res_g", 1))) + "." + parts[1]
	otherKey := MintFunction(EnvKey(r.root, "env_9"), "res_f", r.now.Add(time.Minute))

	for name, c := range map[string]struct {
		path, tok string
		status    int
		code      string
	}{
		"not connected, by name":           {"/v1/data/queues/emails/messages", tok, 403, "not_connected"},
		"not connected, by id":             {"/v1/data/queues/res_b/messages", tok, 403, "not_connected"},
		"another environment's, by id":     {"/v1/data/queues/res_c/messages", tok, 403, "not_connected"},
		"itself":                           {"/v1/data/queues/res_f/messages", tok, 403, "not_connected"},
		"more than the connection allows":  {"/v1/data/queues/orders/pull", tok, 403, "token_verb"},
		"connected, of another kind":       {"/v1/data/queues/web/messages", tok, 404, "not_found"},
		"a function of another project":    {"/v1/data/queues/res_a/messages", r.function("res_g", time.Minute), 403, "not_connected"},
		"edited to be another function":    {"/v1/data/queues/orders/messages", edited, 401, "token_invalid"},
		"signed by another environment":    {"/v1/data/queues/orders/messages", otherKey, 401, "token_invalid"},
		"signed by another Kild":           {"/v1/data/queues/orders/messages", MintFunction(EnvKey(Key{ID: "r1", Secret: []byte("another secret of 32 bytes......")}, "env_1"), "res_f", r.now.Add(time.Minute)), 401, "token_invalid"},
		"ended this second":                {"/v1/data/queues/orders/messages", r.function("res_f", 0), 401, "token_expired"},
		"a preview of a fork":              {"/v1/data/queues/fork/messages", tok, 403, "no_function_tokens"},
		"its connections cannot be read":   {"/v1/data/queues/broken/messages", tok, 503, "unavailable"},
		"a path that climbs":               {"/v1/data/queues/orders/../../../../v1/projects", tok, 0, ""},
		"the rest of the API, on the door": {"/v1/projects", tok, 404, "not_found"},
	} {
		code, body := r.inside(t, "POST", c.path, c.tok)
		if c.status == 0 && code >= 400 {
			continue
		}
		if code != c.status || body["code"] != c.code {
			t.Errorf("%s: %d %v, want %d %s", name, code, body, c.status, c.code)
		}
		if s, _ := json.Marshal(body); strings.Contains(string(s), "hunter2") {
			t.Errorf("%s: the answer has the internal error: %s", name, s)
		}
	}

	// What exists and what does not cannot be told apart.
	_, exists := r.inside(t, "POST", "/v1/data/queues/res_b/messages", tok)
	_, not := r.inside(t, "POST", "/v1/data/queues/res_z/messages", tok)
	a, _ := json.Marshal(exists)
	b, _ := json.Marshal(not)
	if strings.ReplaceAll(string(a), "res_b", "res_z") != string(b) {
		t.Errorf("a resource that exists answers\n%s\nand one that does not\n%s", a, b)
	}

	// From anywhere but the function's runner.
	code, body, _ := r.do(t, "POST", "/v1/data/queues/orders/messages", tok, "{}")
	if raw, _ := json.Marshal(body); code != 403 || body["code"] != "token_inside_only" || strings.Contains(string(raw), tok) {
		t.Errorf("at the public address: %d %s", code, raw)
	}

	// From another function: this one's own token opens nothing there, and the other way round.
	for _, id := range []string{"res_g", "res_nobody"} {
		code, body := r.by(t, id, "POST", "/v1/data/queues/orders/messages", tok)
		if raw, _ := json.Marshal(body); code != 403 || body["code"] != "token_other_function" || strings.Contains(string(raw), "hook") || strings.Contains(string(raw), "res_") {
			t.Errorf("replayed by %s: %d %s", id, code, raw)
		}
	}

	// Removed and deleted.
	delete(edges["res_f"], "orders")
	if code, body := r.inside(t, "POST", "/v1/data/queues/orders/messages", tok); code != 403 || body["code"] != "not_connected" {
		t.Errorf("the request after the connection went: %d %v", code, body)
	}
	delete(r.res, "res_f")
	if code, body := r.inside(t, "POST", "/v1/data/queues/res_a/messages", tok); code != 401 {
		t.Errorf("a deleted function's token: %d %v", code, body)
	}
}

// TestFunctionRequestCut: an open request ends within the re-check time once
// the connection is gone or the token has ended, and says why.
func TestFunctionRequestCut(t *testing.T) {
	for name, c := range map[string]struct {
		code string
		do   func(gone *atomic.Bool, now *atomic.Int64)
	}{
		"the connection goes": {"not_connected", func(gone *atomic.Bool, _ *atomic.Int64) { gone.Store(true) }},
		"the token ends":      {"token_expired", func(_ *atomic.Bool, now *atomic.Int64) { now.Add(3600) }},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := functionRig(t)
			var gone atomic.Bool
			var now atomic.Int64
			now.Store(r.now.Unix())
			r.srv.o.Now = func() time.Time { return time.Unix(now.Load(), 0) }
			r.srv.o.Recheck = func() time.Duration { return 10 * time.Millisecond }
			r.srv.o.Grant = func(context.Context, Resource, string) (Resource, []string, error) {
				if gone.Load() {
					return Resource{}, nil, ErrNoEdge
				}
				return r.res["res_a"], []string{VerbConsume}, nil
			}
			open := make(chan struct{})
			why := make(chan *Refusal, 1)
			r.srv.Handle("queues", http.MethodGet, "watch", VerbConsume, func(_ http.ResponseWriter, req *http.Request, _ Resource) {
				if fn, ok := Caller(req.Context()); !ok || fn.ID != "res_f" {
					t.Errorf("caller %+v %v", fn, ok)
				}
				close(open)
				select {
				case <-req.Context().Done():
					why <- Refused(req.Context())
				case <-time.After(10 * time.Second):
					why <- nil
				}
			})
			answered := make(chan string, 1)
			go func(tok string) {
				code, body := r.by(t, "res_f", "GET", "/v1/data/queues/orders/watch", tok)
				answered <- fmt.Sprint(code/100, " ", body["code"])
			}(r.function("res_f", time.Minute))
			<-open
			time.Sleep(50 * time.Millisecond) // several checks that change nothing
			select {
			case w := <-why:
				t.Fatalf("cut without a reason to: %+v", w)
			default:
			}
			c.do(&gone, &now)
			if w := <-why; w == nil || w.Code != c.code {
				t.Errorf("cut with %+v, want %s", w, c.code)
			}
			if got := <-answered; got != "4 "+c.code {
				t.Errorf("the caller got %q, want the reason %s", got, c.code)
			}
		})
	}
}

func TestMask(t *testing.T) {
	r, _ := functionRig(t)
	tok := r.function("res_f", time.Minute)
	for _, text := range []string{
		"KILD_TOKEN=" + tok, `{"authorization":"Bearer ` + tok + `"}`, "a " + tok + " b " + r.token("res_a", 0, VerbPublish), "url?t=" + tok + "&x=1",
		tok[:len(tok)-20], // cut short by a limit on the line's length
	} {
		got := Mask(text)
		if strings.Contains(got, tok[8:24]) || !strings.Contains(got, "kdt_***") {
			t.Errorf("Mask(%q) = %q", text, got)
		}
	}
	if got := Mask("a " + tok + " b, kept"); got != "a kdt_*** b, kept" {
		t.Errorf("the text around it: %q", got)
	}
	if got := Mask("nothing here"); got != "nothing here" {
		t.Errorf("%q", got)
	}
}
