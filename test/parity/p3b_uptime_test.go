package parity

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// P3b uptime (docs/30, uptime builder, D218, D283-D286): someone subscribes
// to the status page by email, confirms through the mailed link, gets the
// next incident update with an RFC 8058 one-click unsubscribe, and that
// one POST removes them.

var (
	confirmLink = regexp.MustCompile(`https?://[^\s"<>]+/confirm\?t=[A-Za-z0-9_.%-]+`)
	unsubHeader = regexp.MustCompile(`(?i)List-Unsubscribe:\s*<([^>]+)>`)
)

// unfold undoes quoted-printable soft breaks and header folding so links match.
func unfold(m string) string {
	r := strings.NewReplacer("=\r\n", "", "=\n", "", "=3D", "=", "\r\n\t", "", "\r\n ", " ")
	return r.Replace(m)
}

func TestUptimeSubscribeConfirmUpdate(t *testing.T) {
	c := item(t, "uptime.subscribe-update")
	var cfg struct {
		Values []struct {
			Key   string `json:"key"`
			Value any    `json:"value"`
		} `json:"values"`
	}
	c.ok(t, "GET", "/v1/config", nil, &cfg)
	for _, v := range cfg.Values {
		if s, _ := v.Value.(string); v.Key == "server.public_url" && s == "" {
			envsSetting(t, c, "server.public_url", c.base) // links in mail need it
		}
	}
	mail := newOpsSMTP(t)
	opsSet(t, c, "notify.smtp.host", "127.0.0.1")
	opsSet(t, c, "notify.smtp.port", mail.port)
	opsSet(t, c, "notify.smtp.tls", "none")
	opsSet(t, c, "notify.smtp.from", "Kild <kild@parity.test>")
	envsSetting(t, c, "statuspage.page.enabled", true)
	envsSetting(t, c, "statuspage.publish.debounce", 0)

	addr := fmt.Sprintf("reader%d@parity.test", time.Now().UnixNano())
	c.ok(t, "POST", "/v1/status-page/subscribe", map[string]any{"email": addr}, nil)
	var link string
	eventually(t, func() string { return "no confirmation mail reached " + addr }, func() bool {
		for _, m := range mail.all() {
			if strings.Contains(m, addr) {
				if l := confirmLink.FindString(unfold(m)); l != "" {
					link = l
					return true
				}
			}
		}
		return false
	})
	u, _ := url.Parse(link)
	res, err := http.PostForm(c.base+u.Path, url.Values{"t": {u.Query().Get("t")}})
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("confirming answered %d", res.StatusCode)
	}

	title := fmt.Sprintf("Parity outage %d", time.Now().UnixNano())
	var inc struct{ ID string }
	c.ok(t, "POST", "/v1/status-page/incidents", map[string]any{"title": title, "body": "Checkout is slow; we are looking."}, &inc)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/status-page/incidents/"+inc.ID, nil, nil) })
	var update string
	eventually(t, func() string { return "the incident update never reached the subscriber" }, func() bool {
		for _, m := range mail.all() {
			if strings.Contains(m, addr) && strings.Contains(m, title) {
				update = unfold(m)
				return true
			}
		}
		return false
	})
	if !strings.Contains(update, "List-Unsubscribe-Post: List-Unsubscribe=One-Click") {
		t.Fatalf("the update has no RFC 8058 one-click header:\n%s", update)
	}
	m := unsubHeader.FindStringSubmatch(update)
	if m == nil || !strings.HasPrefix(m[1], "http") {
		t.Fatalf("no List-Unsubscribe URL:\n%s", update)
	}
	uu, _ := url.Parse(m[1])
	res, err = http.Post(c.base+uu.RequestURI(), "application/x-www-form-urlencoded", strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("one-click unsubscribe answered %d", res.StatusCode)
	}
	var subs struct{ Items []struct{ Email string } }
	c.ok(t, "GET", "/v1/status-page/subscribers?limit=500", nil, &subs)
	for _, s := range subs.Items {
		if s.Email == addr {
			t.Fatal("still subscribed after the one-click unsubscribe")
		}
	}
}
