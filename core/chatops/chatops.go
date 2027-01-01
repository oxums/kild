// Package chatops is the core's side of chat platforms (chat/*, D209,
// D259 to D262): Kild in Discord and Slack. A platform component verifies
// and translates; everything that decides lives here.
//
//   - Commands (status, deploy, rollback, logs, sleep, wake, approve, reject,
//     ask, link, unlink, whoami, help; each one of its own on the platform,
//     D398) run as the Kild user the chat user
//     linked (record chat.identity), through the same API handlers a person
//     calls, so a chat user can do exactly what their account may do, no
//     more. Approve and Reject buttons check at the press, not at the send.
//   - A chat user links once: the link command answers privately with a one-time
//     link (record chat.linkreq, hashed) to a confirmation page in the
//     dashboard, in the style of the CLI device approval page (D180).
//   - While someone fills in a command, Discord asks for suggestions: the
//     services, environments and open requests their account can see
//     (suggest.go), answered at once and never remembered.
//   - Every instance is a notification channel (core/notify type chat): a
//     project's chat subscriptions are its notify channels of that type, so
//     event filters, severity, health and Test come from core/notify. A
//     subscription decides what is announced in a channel, never what a
//     user may do.
//   - A deployment is one message edited in place from its start to its end
//     (record chat.message), with Approve, Reject, Roll back and View logs.
//
// Interactions are deduplicated on the platform's id (platforms retry),
// answered within the platform's deadline by the component's deferred
// acknowledgement, and remembered (record chat.pending) until answered, so
// a restart answers "interrupted, run it again" instead of leaving silence.
// Sending goes through one queue per channel that waits out 429s and
// collapses superseded edits of one message into the newest.
//
// Sources: Discord, Receiving and Responding to Interactions
// (https://docs.discord.com/developers/interactions/receiving-and-responding);
// Slack, Verifying requests (https://docs.slack.dev/authentication/verifying-requests-from-slack),
// Handling user interaction (https://docs.slack.dev/interactivity/handling-user-interaction),
// Rate limits (https://docs.slack.dev/apis/web-api/rate-limits); RFC 8628
// and D178 to D180 for the link confirmation.
package chatops

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
)

// Kind is the component kind of chat platforms.
const Kind = "chat"

// Record kinds (store.Record).
const (
	KindIdentity = "chat.identity" // id: instance|chat user id; scope "user" (the Kild user)
	KindLinkReq  = "chat.linkreq"  // id: sha256 of the one-time link token
	KindMessage  = "chat.message"  // id: instance|channel|deployment id → the message showing it; scope "open" (the deployment) until that is over
	KindPending  = "chat.pending"  // id: instance|interaction id, until answered
	KindConfirm  = "chat.confirm"  // id: the nonce of a dangerous command's confirmation
	KindBroken   = "chat.broken"   // id: instance|channel the bot cannot post in
)

var grp = config.GroupOf("Chat")

var (
	Flag = flags.Define("chat", true, flags.Beta, "Chat operations",
		"Run Kild from Discord and Slack with commands for status, deploy, rollback, logs, approve, ask and more, as the Kild user each chat user linked, and announce deployments and notifications in chat channels.")

	SetConfirmLifetime = config.NewDuration("chat.confirm.lifetime", 5*time.Minute, config.UnitOf("ms"), config.Range(10_000, 3_600_000), grp,
		config.Desc("Confirmation lifetime", "How long the confirm button of a dangerous command (a production rollback, deploy or sleep) works before the command must be run again."))
	SetLinkLifetime = config.NewDuration("chat.link.lifetime", 10*time.Minute, config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), grp,
		config.Desc("Link lifetime", "How long the one-time link of the link command (/link on Discord, /kild-link on Slack) works."))
	SetLogsPrivate = config.NewBool("chat.logs.private", true, grp,
		config.Desc("Log excerpts are private", "Only the person who ran the logs command sees the excerpt. Off: the whole channel sees it (secrets are always masked)."))
	SetLogsMaxLines = config.NewInt("chat.logs.max_lines", 30, config.Range(1, 500), grp,
		config.Desc("Log excerpt lines", "The most log lines the logs command and View logs show; the message links to the full logs."))
	SetSendQueue = config.NewInt("chat.send.queue", 100, config.Range(1, 10_000), grp, config.IsAdvanced(),
		config.Desc("Send queue per channel", "Messages waiting for one chat channel (during a platform rate limit). Edits of one message collapse into the newest; past this, new messages are refused and retried by their notification."))
	SetDedupeWindow = config.NewDuration("chat.dedupe.window", time.Hour, config.UnitOf("ms"), config.Range(60_000, 7*24*3_600_000), grp, config.IsAdvanced(),
		config.Desc("Duplicate window", "An interaction the platform delivers again within this time runs once."))
	SetProductionConfirm = config.NewBool("chat.production.confirm", true, grp,
		config.Desc("Confirm production commands", "Deploy, rollback and sleep on a protected environment ask again with a button that expires (chat.confirm.lifetime)."))
	SetSignatureWindow = config.NewDuration("chat.signature.window", 5*time.Minute, config.UnitOf("ms"), config.Range(30_000, 15*60_000), grp, config.IsAdvanced(),
		config.Desc("Signature window", "How far a signed request's timestamp may be from this server's clock; older requests are refused as replays (Slack recommends five minutes)."))
	SetMaxBody = config.NewInt("chat.ingest.max_bytes", 256<<10, config.UnitOf("B"), config.Range(4<<10, 16<<20), grp, config.IsAdvanced(),
		config.Desc("Largest interaction", "Interaction requests bigger than this are refused before anything reads them."))
	SetSendRetries = config.NewInt("chat.send.attempts", 6, config.Range(1, 50), grp, config.IsAdvanced(),
		config.Desc("Send attempts", "How often one message is tried when the platform rate-limits or cannot be reached, waiting what it asks between tries."))
	SetSendMaxWait = config.NewDuration("chat.send.max_wait", 2*time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000), grp, config.IsAdvanced(),
		config.Desc("Longest rate-limit wait", "The longest Kild waits between two tries of one message, whatever the platform's Retry-After says."))
	SetCallTimeout = config.NewDuration("chat.call.timeout", 15*time.Second, config.UnitOf("ms"), config.Range(1000, 120_000), grp, config.IsAdvanced(),
		config.Desc("Platform call timeout", "How long one call to Discord or Slack may take."))
	SetSuggestWait = config.NewDuration("chat.suggest.wait", 2*time.Second, config.UnitOf("ms"), config.Range(100, 2800), grp, config.IsAdvanced(),
		config.Desc("Suggestion wait", "How long Kild may look for suggestions while someone fills in a Discord command; after it none are shown, and typing a name still works. Discord itself waits three seconds."))
	SetCommandTimeout = config.NewDuration("chat.command.timeout", 2*time.Minute, config.UnitOf("ms"), config.Range(5000, 15*60_000), grp, config.IsAdvanced(),
		config.Desc("Command timeout", "How long one chat command may run before Kild answers that it took too long (ask the assistant takes the longest)."))
)

func init() {
	for _, e := range []notify.EventType{
		{Name: "chat.channel_broken", Group: "Chat", Title: "Chat channel broken", Description: "Kild could not post in a chat channel: the bot was removed or lost a permission.", Severity: notify.Warning},
		{Name: "chat.linked", Group: "Chat", Title: "Chat account linked", Description: "A Discord or Slack account was linked to your Kild account.", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// Components reaches chat/* instances.
type Components interface {
	Instances(ctx context.Context, kind string) ([]*domain.ComponentInstance, error)
	Chat(id string) (chatv1connect.ChatServiceClient, error)
}

// Subs reads the chat channels of core/notify.
type Subs interface {
	ChatChannels(ctx context.Context) ([]*notify.NotificationChannel, error)
}

// API runs one API operation as a user, through the same handlers a person
// reaches (core/api). The answer is the status and the JSON body.
type API interface {
	Call(ctx context.Context, u *domain.User, method, path string, body any) (int, []byte)
}

// Service runs chat operations. Build with New, then Start.
type Service struct {
	Store      store.Store
	Config     *config.Resolver
	Components Components
	API        API
	Notify     notify.Sender // nil: nobody is told
	// Subs lists chat notification channels (core/notify): the project
	// subscriptions.
	Subs Subs
	// Redact masks a project's secrets in text (core/api's notify redactor).
	Redact func(ctx context.Context, projectID string) (func(string) string, error)
	// PublicURL is server.public_url ("" when unset): links and the
	// interactions URL need it.
	PublicURL func() string
	Log       *slog.Logger
	Now       func() time.Time

	refused  atomic.Int64 // requests refused before parsing (bad signature, old timestamp)
	locks    sync.Map     // key → *sync.Mutex (approvals, confirmations)
	outMu    sync.Mutex
	outbox   map[string]*queue // instance|channel → its queue
	broken   sync.Map          // instance|channel → true once told
	capsSeen sync.Map          // instance → capsEntry (one minute)
	ctx      context.Context
	wg       sync.WaitGroup
	calls    sync.RWMutex // held for reading by each message on its way (Settle)
	deploys  chan domain.Event
}

// New fills defaults.
func New(s *Service) *Service {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.PublicURL == nil {
		s.PublicURL = func() string { return "" }
	}
	s.Log = s.Log.With("area", "chat")
	s.outbox = map[string]*queue{}
	s.ctx = context.Background()
	s.deploys = make(chan domain.Event, 1024)
	if s.Store != nil {
		s.Store.AfterCommit(s.onCommit)
	}
	return s
}

// Start answers interactions a restart interrupted, brings the messages of
// deployments up to date and follows deployments until ctx ends.
func (s *Service) Start(ctx context.Context) {
	s.ctx = ctx
	s.loadBroken(ctx)
	s.recoverPending(ctx)
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.catchUp(ctx); s.followDeploys(ctx) }()
}

// Wait waits for background work after ctx ended (tests).
func (s *Service) Wait() { s.wg.Wait() }

// Settle waits, after ctx ended, for the message that is on its way. None goes out after it.
func (s *Service) Settle() {
	s.calls.Lock()
	defer s.calls.Unlock()
}

// Refused counts requests refused before parsing since start.
func (s *Service) Refused() int64 { return s.refused.Load() }

func (s *Service) on() bool { return Flag.On(s.Config, config.Instance) }

func (s *Service) lock(key string) func() {
	m, _ := s.locks.LoadOrStore(key, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Service) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, SetCallTimeout.Get(s.Config, config.Instance))
}

// link makes an absolute dashboard link of path ("" when no public URL).
func (s *Service) link(path string) string {
	base := s.PublicURL()
	if base == "" || path == "" {
		return ""
	}
	return base + path
}

func key(parts ...string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "|"
		}
		out += p
	}
	return out
}
