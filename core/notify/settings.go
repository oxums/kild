package notify

import (
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Every tunable of notifications. After changing this file run
// `bun run gen:settings` in web/.
var (
	setDedupWindow = config.NewDuration("notify.dedup_window", 10*time.Minute,
		config.Desc("Duplicate window", "Notifications with the same dedup key (an alert that keeps firing, the same update notice) are sent once within this window."),
		config.UnitOf("ms"), config.Range(0, 7*24*3_600_000))
	setInappDefault = config.NewEnum("notify.inapp.default_min_severity", string(Warning), []string{string(Info), string(Warning), string(Critical)},
		config.Desc("In-app inbox: minimum severity", "Everyone who may read a project gets its notifications at or above this severity in the dashboard's inbox, unless they set up their own in-app channel (which then decides). To change it for themselves, people add an in-app channel."))
	setInboxRetention = config.NewDuration("notify.inbox.retention", 90*24*time.Hour,
		config.Desc("Inbox retention", "Inbox entries older than this are deleted."),
		config.UnitOf("ms"), config.Range(3_600_000, 3650*24*3_600_000))
	setInboxUnreadCap = config.NewInt("notify.inbox.unread_cap", 100,
		config.Desc("Unread count cap", "The unread badge counts up to this many (the dashboard shows 99+ beyond 99), so counting stays one cheap query."),
		config.Range(1, 10_000), config.IsAdvanced())
	setPruneEvery = config.NewDuration("notify.prune.interval", time.Hour,
		config.Desc("Inbox cleanup interval", "How often expired inbox entries and old duplicate markers are deleted."),
		config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), config.IsAdvanced())
	setMaxAttempts = config.NewInt("notify.delivery.max_attempts", 10,
		config.Desc("Delivery attempts", "Tries per email, Slack, Discord or webhook delivery before giving up. Retries back off exponentially (jobs.retry.*)."),
		config.Range(1, 100))
	setMaxChannels = config.NewInt("notify.channels.max", 50,
		config.Desc("Channels per person or project", "The most notification channels one person or one project may have."),
		config.Range(1, 10_000), config.IsAdvanced())
	setAllowHTTP = config.NewBool("notify.allow_http", false,
		config.Desc("Allow plain http channel URLs", "Let Slack, Discord and webhook channels use http:// addresses. Off: https only, so messages and their signatures cannot be read on the way."),
		config.IsDangerous())
	setSendRate = config.NewInt("notify.api.rate.max", 30,
		config.Desc("Custom notifications per window", "How many notifications one person or token may send through POST /v1/projects/{id}/notifications per window."),
		config.Range(1, 100_000))
	setSendWindow = config.NewDuration("notify.api.rate.window", time.Minute,
		config.Desc("Custom notification rate window", "The window notify.api.rate.max counts over."),
		config.UnitOf("ms"), config.Range(1000, 24*3_600_000))

	setColorInfo     = config.NewColor("notify.color.info", "#0a84ff", config.Desc("Info colour", "Accent of info notifications in Slack, Discord and email."))
	setColorWarning  = config.NewColor("notify.color.warning", "#ff9f0a", config.Desc("Warning colour", "Accent of warning notifications in Slack, Discord and email."))
	setColorCritical = config.NewColor("notify.color.critical", "#ff453a", config.Desc("Critical colour", "Accent of critical notifications in Slack, Discord and email."))
	setSenderName    = config.NewString("notify.sender_name", "Kild",
		config.Desc("Sender name", "Shown as the bot name in Slack and Discord and in the email footer."))

	setSMTPHost = config.NewString("notify.smtp.host", "",
		config.Desc("SMTP server", "Host name of the mail server that sends notification emails, e.g. smtp.postmarkapp.com. Empty: email channels cannot deliver."))
	setSMTPPort = config.NewInt("notify.smtp.port", 587,
		config.Desc("SMTP port", "587 for STARTTLS (most providers), 465 for implicit TLS, 25 for plain relays."), config.Range(1, 65535))
	setSMTPUser = config.NewString("notify.smtp.username", "",
		config.Desc("SMTP username", "Empty: send without signing in (open relays on a trusted network)."))
	setSMTPPassword = config.NewString("notify.smtp.password", "",
		config.Desc("SMTP password", "Password or API key for the mail server."), config.IsSecret())
	setSMTPFrom = config.NewString("notify.smtp.from", "",
		config.Desc("From address", `Sender of notification emails, e.g. "Kild <kild@example.com>". The mail server must allow sending as it.`))
	setSMTPTLS = config.NewEnum("notify.smtp.tls", "starttls", []string{"starttls", "tls", "none"},
		config.Desc("SMTP encryption", "starttls: plain connection upgraded with STARTTLS (port 587; refused if the server does not offer it). tls: TLS from the first byte (port 465). none: unencrypted (trusted local relays only)."))
	setSMTPTimeout = config.NewDuration("notify.smtp.timeout", 20*time.Second,
		config.Desc("SMTP timeout", "How long connecting to and talking with the mail server may take, per email."),
		config.UnitOf("ms"), config.Range(1000, 300_000))
	setSMTPHelo = config.NewString("notify.smtp.helo", "",
		config.Desc("SMTP HELO name", "The name this server introduces itself with. Empty: the host name of server.public_url, else localhost."), config.IsAdvanced())
)

func severityColor(cfg *config.Resolver, s Severity) string {
	switch s {
	case Critical:
		return setColorCritical.Get(cfg, config.Instance)
	case Warning:
		return setColorWarning.Get(cfg, config.Instance)
	}
	return setColorInfo.Get(cfg, config.Instance)
}

// DashboardURL is the dashboard's public base address, without a trailing
// slash: server.public_url, else build.public_url, else "" (links stay relative).
func DashboardURL(cfg *config.Resolver) string {
	for _, key := range []string{"server.public_url", "build.public_url"} {
		if _, ok := config.Lookup(key); !ok {
			continue // registered by cmd/kild or core/api; absent in unit tests
		}
		if v, _ := cfg.Resolve(key, config.Instance).Value.(string); strings.TrimSpace(v) != "" {
			return strings.TrimSuffix(strings.TrimSpace(v), "/")
		}
	}
	return ""
}

// SendLimit is the rate limit for custom notifications sent through the API.
func SendLimit(cfg *config.Resolver) (max int, window time.Duration) {
	return setSendRate.Get(cfg, config.Instance), setSendWindow.Get(cfg, config.Instance)
}
