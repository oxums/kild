package parity

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// P3b chat (D209, D259 to D262) through the public API on the dev instance:
// a chat/fake instance (its echoUrl shows this test what the bot sends) is
// set up, a chat user links to the owner with the link command and its one-time
// link, a channel subscribes to the project, a gated deployment shows up in
// it as one message with an Approve button, and pressing that button
// approves the deployment as the linked owner. Discord's and Slack's own
// signatures and payloads are tested against recorded requests in
// plugins/chat/discord and plugins/chat/slack.

type chatEcho struct {
	Kind      string `json:"kind"`
	Channel   string `json:"channel"`
	MessageID string `json:"messageId"`
	Token     string `json:"token"`
	Message   struct {
		Title   string `json:"title"`
		Text    string `json:"text"`
		Link    string `json:"link"`
		Footer  string `json:"footer"`
		Buttons []struct {
			ActionID string `json:"action_id"`
			Label    string `json:"label"`
		} `json:"buttons"`
	} `json:"message"`
}

type chatEchoes struct {
	mu   sync.Mutex
	seen []chatEcho
}

func (e *chatEchoes) find(fn func(chatEcho) bool) (chatEcho, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := len(e.seen) - 1; i >= 0; i-- {
		if fn(e.seen[i]) {
			return e.seen[i], true
		}
	}
	return chatEcho{}, false
}

// chatSay sends a signed interaction as the fake platform does (its default signing secret).
func chatSay(t *testing.T, c *client, instance string, q map[string]any) {
	t.Helper()
	body, _ := json.Marshal(q)
	ts := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte("fake-signing-secret"))
	_, _ = fmt.Fprintf(mac, "%d.", ts)
	_, _ = mac.Write(body)
	req, _ := http.NewRequest(http.MethodPost, c.base+"/v1/chat/"+instance+"/interactions", strings.NewReader(string(body)))
	req.Header.Set("X-Fake-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Fake-Signature", hex.EncodeToString(mac.Sum(nil)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("interaction %v: %d", q["id"], res.StatusCode)
	}
}

func TestChatApproveDeploy(t *testing.T) {
	c := item(t, "chat.approve-deploy")
	echoes := &chatEchoes{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e chatEcho
		if json.NewDecoder(r.Body).Decode(&e) == nil {
			echoes.mu.Lock()
			echoes.seen = append(echoes.seen, e)
			echoes.mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)

	var cfg struct {
		Values []struct {
			Key   string `json:"key"`
			Value any    `json:"value"`
		} `json:"values"`
	}
	c.ok(t, "GET", "/v1/config", nil, &cfg)
	for _, v := range cfg.Values {
		if s, _ := v.Value.(string); v.Key == "server.public_url" && s == "" {
			envsSetting(t, c, "server.public_url", c.base) // the one-time link needs it
		}
	}

	p := newProject(t, c)
	channel := "parity-" + strings.ToLower(p.ID[len(p.ID)-6:])
	var inst struct{ ID string }
	c.ok(t, "POST", "/v1/components", map[string]any{"component": "chat/fake", "name": "Parity chat " + channel,
		"config": map[string]any{"channels": channel, "echoUrl": srv.URL}}, &inst)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+inst.ID+"?confirm=true", nil, nil) })
	eventually(t, func() string { return "the chat/fake instance never answered" }, func() bool {
		var ov struct {
			Instances []struct {
				ID      string
				Running bool
			}
		}
		c.ok(t, "GET", "/v1/chat", nil, &ov)
		for _, i := range ov.Instances {
			if i.ID == inst.ID && i.Running {
				return true
			}
		}
		return false
	})

	// The link command answers privately with a one-time link; the owner confirms it.
	user := map[string]any{"id": "u-" + channel, "name": "parity-chat-user"}
	where := map[string]any{"id": channel, "name": channel}
	chatSay(t, c, inst.ID, map[string]any{"type": "command", "id": "link-" + channel, "user": user, "channel": where, "text": "link"})
	var linkEcho chatEcho
	eventually(t, func() string { return "the link command was never answered" }, func() bool {
		var ok bool
		linkEcho, ok = echoes.find(func(e chatEcho) bool { return e.Kind == "respond" && e.Token == "rt_link-"+channel })
		return ok
	})
	u, err := url.Parse(linkEcho.Message.Link)
	if err != nil || u.Query().Get("token") == "" {
		t.Fatalf("the link answer has no one-time link: %s", toJSON(linkEcho))
	}
	c.ok(t, "POST", "/v1/chat/link/confirm", map[string]any{"token": u.Query().Get("token")}, nil)

	// The channel follows the project's deployments.
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/chat/subscriptions", map[string]any{"subscriptions": []map[string]any{
		{"instance": inst.ID, "channel": channel, "channelName": channel, "deployments": true, "enabled": true}}}, nil)

	web := p.service(t, "web", nil, nil)
	p.deployOne(t, web)
	gatesPut(t, p, map[string]any{"approval": map[string]any{"enabled": true, "required": 1, "allowSelf": true}})
	p.setVars(t, web, map[string]string{"CHAT": "1"})
	dep := waitingDeploy(t, p, web, "approv")
	r := openDeployRequest(t, p, dep)

	// One message for the deployment, with an Approve button for its request.
	action := ""
	eventually(t, func() string { return "no message with an Approve button for " + r.ID + " in " + channel }, func() bool {
		_, ok := echoes.find(func(e chatEcho) bool {
			if e.Channel != channel {
				return false
			}
			for _, b := range e.Message.Buttons {
				if b.ActionID == "approve:"+r.ID {
					action = b.ActionID
					return true
				}
			}
			return false
		})
		return ok
	})
	chatSay(t, c, inst.ID, map[string]any{"type": "button", "id": "press-" + channel, "user": user, "channel": where, "action": action, "message": "m1"})
	eventually(t, func() string { return "pressing Approve was never answered" }, func() bool {
		e, ok := echoes.find(func(e chatEcho) bool { return e.Kind == "respond" && e.Token == "rt_press-"+channel })
		return ok && e.Message.Title == "Approved"
	})
	p.waitActive(t, web)
	var got deployRequest
	c.ok(t, "GET", "/v1/change-requests/"+r.ID, nil, &got)
	if got.State != "approved" || len(got.Approvals) != 1 {
		t.Fatalf("after approving from chat: %+v", got)
	}
	// The deployment's message was edited in place, not posted again.
	sends := 0
	echoes.mu.Lock()
	for _, e := range echoes.seen {
		if e.Kind == "send" && e.Channel == channel && e.Message.Footer == dep {
			sends++
		}
	}
	echoes.mu.Unlock()
	if sends > 1 {
		t.Errorf("the deployment was posted %d times, want one message edited in place", sends)
	}
}
