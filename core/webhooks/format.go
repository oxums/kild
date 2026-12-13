package webhooks

import (
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/notify"
)

// EffectiveFormat resolves auto from the URL: Slack incoming webhooks
// (hooks.slack.com) and Discord webhooks ((canary.|ptb.)discord(app).com/api/webhooks/…)
// get their native message format; everything else gets Standard Webhooks JSON.
func EffectiveFormat(format, raw string) string {
	if format != "" && format != FormatAuto {
		return format
	}
	u, err := url.Parse(raw)
	if err != nil {
		return FormatStandard
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "hooks.slack.com" || host == "hooks.slack-gov.com":
		return FormatSlack
	case slices.Contains([]string{"discord.com", "discordapp.com", "canary.discord.com", "ptb.discord.com", "canary.discordapp.com", "ptb.discordapp.com"}, host) &&
		strings.Contains(u.Path, "/api/") && strings.Contains(u.Path, "/webhooks/"):
		return FormatDiscord
	}
	return FormatStandard
}

// render builds the request body for one event. Slack and Discord messages
// come from core/notify's Format, so webhooks and notification channels look
// the same; standard is the Standard Webhooks envelope with the event's data.
func render(cfg *config.Resolver, format string, ev *event) ([]byte, error) {
	if format == FormatSlack || format == FormatDiscord {
		_, body, err := notify.Format(cfg, format, notify.Notification{Event: ev.Type, Severity: ev.Severity,
			Title: cut(nonEmpty(ev.Title, ev.Type), 200), Body: cut(ev.Body, 4000), Link: ev.Link, ProjectID: ev.ProjectID,
			EnvironmentID: ev.EnvID, Fields: ev.Fields, Time: ev.Time})
		return body, err
	}
	return json.Marshal(Envelope{Type: ev.Type, Timestamp: ev.Time.UTC().Truncate(time.Millisecond), Data: ev.Data})
}

// cut shortens s to n runes, with an ellipsis.
func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func sortStrings(s []string) { slices.Sort(s) }
