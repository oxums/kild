package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/plugins/chat/fake"
)

// server.public_url is registered by cmd/kild, which these tests do not
// import; links from chat need it.
func init() {
	if _, ok := config.Lookup("server.public_url"); !ok {
		config.NewString("server.public_url", "")
	}
}

// chatFake starts a chat/fake instance whose bot is in channel and returns
// its id and the platform behind it.
func (h *harness) chatFake(channel string) (string, *fake.Memory) {
	h.t.Helper()
	ctx := store.WithActor(context.Background(), "system")
	snap, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "chat/fake", Name: "Fake chat",
		Config: json.RawMessage(`{"channels":"` + channel + `"}`)})
	if err != nil {
		h.t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		s, err := h.host.Get(snap.ID)
		if err == nil && s.State == component.StateServing {
			break
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("chat/fake not serving: %+v %v", s, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return snap.ID, fake.Shared("", channel)
}

// chatSay posts a signed interaction to the public interactions URL, as the platform does.
func (h *harness) chatSay(instance string, q fake.Request, sign bool) (int, string) {
	h.t.Helper()
	body, _ := json.Marshal(q)
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/v1/chat/"+instance+"/interactions", bytes.NewReader(body))
	if sign {
		ts := time.Now().Unix()
		req.Header.Set("X-Fake-Timestamp", strconv.FormatInt(ts, 10))
		req.Header.Set("X-Fake-Signature", fake.Sign("", ts, body))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var b bytes.Buffer
	_, _ = b.ReadFrom(res.Body)
	return res.StatusCode, b.String()
}

// chatReply waits for the answer to interaction id.
func chatReply(t *testing.T, m *fake.Memory, id string) fake.Reply {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range m.Replies() {
			if r.Token == "rt_"+id {
				return r
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no answer to %s", id)
	return fake.Reply{}
}

// Every chat route (D209), called once: the Huma embedded-input gotcha
// answers 404 for a route whose inputs are not plain fields.
func TestChatAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "server.public_url", "https://kild.example.com", ""); err != nil {
		t.Fatal(err)
	}
	id, mem := h.chatFake("apitest")

	var ov struct {
		Instances []struct {
			ID, InteractionsURL string
			NeedsPublicURL      bool `json:"needsPublicUrl"`
			Running             bool
		}
	}
	owner.ok("GET", "/v1/chat", nil, &ov)
	if len(ov.Instances) != 1 || ov.Instances[0].ID != id || !ov.Instances[0].Running || ov.Instances[0].NeedsPublicURL ||
		ov.Instances[0].InteractionsURL != "https://kild.example.com/v1/chat/"+id+"/interactions" {
		t.Fatalf("overview %+v", ov)
	}

	var tested struct {
		Ok        bool
		MessageID string `json:"messageId"`
	}
	owner.ok("POST", "/v1/chat/instances/"+id+"/test", map[string]string{"channel": "apitest"}, &tested)
	if !tested.Ok || tested.MessageID == "" || len(mem.Posted("apitest")) != 1 {
		t.Fatalf("test %+v", tested)
	}
	member := h.user(owner, "bea@example.com", "user")
	member.fails(403, "", "POST", "/v1/chat/instances/"+id+"/test", map[string]string{})

	// The public interactions URL: unsigned is refused, signed is acknowledged.
	carl := fake.Request{Type: "command", ID: "a1", User: fake.Who{ID: "u-carl", Name: "carl"}, Channel: fake.Who{ID: "apitest", Name: "apitest"}, Text: "link"}
	if st, _ := h.chatSay(id, carl, false); st != 401 {
		t.Fatalf("unsigned: %d", st)
	}
	if st, body := h.chatSay(id, fake.Request{Type: "ping"}, true); st != 200 || !strings.Contains(body, "pong") {
		t.Fatalf("ping: %d %s", st, body)
	}
	if st, body := h.chatSay(id, carl, true); st != 200 || !strings.Contains(body, "deferred") {
		t.Fatalf("command: %d %s", st, body)
	}
	link, err := url.Parse(chatReply(t, mem, "a1").Message.Link)
	if err != nil || link.Query().Get("token") == "" {
		t.Fatalf("link answer: %v %v", link, err)
	}
	tok := link.Query().Get("token")

	// The confirmation page: viewing binds nothing; confirming binds once.
	var view struct{ ChatUserName string }
	owner.ok("GET", "/v1/chat/link?token="+url.QueryEscape(tok), nil, &view)
	if view.ChatUserName != "carl" {
		t.Fatalf("view %+v", view)
	}
	h.client().fails(401, "", "POST", "/v1/chat/link/confirm", map[string]string{"token": tok})
	var ident struct{ ID, UserID string }
	owner.ok("POST", "/v1/chat/link/confirm", map[string]string{"token": tok}, &ident)
	if ident.ID == "" {
		t.Fatalf("identity %+v", ident)
	}
	owner.fails(404, "link_gone", "POST", "/v1/chat/link/confirm", map[string]string{"token": tok})
	owner.fails(404, "link_gone", "GET", "/v1/chat/link?token=nope", nil)

	var links []struct{ ID string }
	owner.ok("GET", "/v1/chat/links", nil, &links)
	if len(links) != 1 || links[0].ID != ident.ID {
		t.Fatalf("links %+v", links)
	}
	owner.ok("GET", "/v1/chat/links?all=true", nil, &links)
	member.fails(403, "", "GET", "/v1/chat/links?all=true", nil)
	member.ok("GET", "/v1/chat/links", nil, &links)
	if len(links) != 0 {
		t.Fatal("a member sees another user's link")
	}

	// Subscriptions are the project's chat notification channels.
	p := owner.project("chatty")
	subs := "/v1/projects/" + p.Project.ID + "/chat/subscriptions"
	var list []struct {
		ID, Instance, Channel string
		Deployments           bool
	}
	owner.fails(422, "", "PUT", subs, map[string]any{"subscriptions": []map[string]any{{"instance": "nope", "channel": "apitest", "enabled": true}}})
	owner.ok("PUT", subs, map[string]any{"subscriptions": []map[string]any{{"instance": id, "channel": "apitest", "channelName": "apitest", "deployments": true, "enabled": true}}}, &list)
	if len(list) != 1 || list[0].ID == "" || !list[0].Deployments {
		t.Fatalf("put %+v", list)
	}
	owner.ok("GET", subs, nil, &list)
	if len(list) != 1 || list[0].Channel != "apitest" {
		t.Fatalf("get %+v", list)
	}
	member.fails(404, "not_found", "GET", subs, nil) // not a member: the project is not there for them

	// A command runs as the linked user through the API: the subscribed
	// channel names the project.
	st, _ := h.chatSay(id, fake.Request{Type: "command", ID: "a2", User: fake.Who{ID: "u-carl", Name: "carl"}, Channel: fake.Who{ID: "apitest"}, Text: "status production"}, true)
	if st != 200 {
		t.Fatalf("status: %d", st)
	}
	if r := chatReply(t, mem, "a2"); !strings.Contains(r.Message.Title+r.Message.Text, "production") {
		t.Fatalf("status answer %+v", r.Message)
	}

	member.fails(403, "", "DELETE", "/v1/chat/links/"+url.PathEscape(ident.ID), nil)
	owner.ok("DELETE", "/v1/chat/links/"+url.PathEscape(ident.ID), nil, nil)
	owner.ok("GET", "/v1/chat/links", nil, &links)
	if len(links) != 0 {
		t.Fatal("still linked")
	}
}
