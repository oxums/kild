package termshare

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

const group = "Shared terminals"

var scopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

const (
	minuteMs = 60_000
	dayMs    = 86_400_000
)

var (
	SetEnabled = config.NewBool("terminal.share.enabled", true,
		config.Desc("Share terminal", "Let people who may open a shell invite a guest into one. Off: no new links, existing links stop working and guests are disconnected."),
		scopes, config.GroupOf(group))
	SetEveryone = config.NewBool("terminal.share.everyone", true,
		config.Desc("Links for everyone", "Allow terminal links that work without an account. Off: only members of the workspace can be invited, and links for everyone stop working."),
		scopes, config.GroupOf(group))
	SetAudience = config.NewEnum("terminal.share.default_audience", Workspace, []string{Workspace, Everyone},
		config.Desc("Default audience", "Who a new terminal link is for when its maker does not say: members of the workspace, or everyone who has the link."),
		scopes, config.GroupOf(group))
	SetUses = config.NewInt("terminal.share.default_uses", 1,
		config.Desc("Default uses", "How many sessions a new terminal link gives when its maker does not say."),
		config.Range(1, 1000), scopes, config.GroupOf(group))
	SetMaxUses = config.NewInt("terminal.share.max_uses", 50,
		config.Desc("Most uses", "The most sessions one terminal link may give."),
		config.Range(1, 1000), scopes, config.GroupOf(group))
	SetLifetime = config.NewDuration("terminal.share.default_lifetime", time.Hour,
		config.Desc("Default time to join", "How long a new terminal link can be used when its maker does not say."),
		config.UnitOf("ms"), config.Range(minuteMs, 365*dayMs), scopes, config.GroupOf(group))
	SetMaxLifetime = config.NewDuration("terminal.share.max_lifetime", 7*24*time.Hour,
		config.Desc("Longest time to join", "The longest a terminal link may wait to be used."),
		config.UnitOf("ms"), config.Range(minuteMs, 365*dayMs), scopes, config.GroupOf(group))
	SetSession = config.NewDuration("terminal.share.default_session_lifetime", time.Hour,
		config.Desc("Default session length", "How long a guest's session lasts when the link's maker does not say."),
		config.UnitOf("ms"), config.Range(minuteMs, 30*dayMs), scopes, config.GroupOf(group))
	SetMaxSession = config.NewDuration("terminal.share.max_session_lifetime", 12*time.Hour,
		config.Desc("Longest session", "The longest a guest's session may last. terminal.max_duration ends it earlier when that is shorter."),
		config.UnitOf("ms"), config.Range(minuteMs, 30*dayMs), scopes, config.GroupOf(group))
	SetMaxPerEnv = config.NewInt("terminal.share.max_per_environment", 50,
		config.Desc("Links per environment", "How many terminal links of one environment may wait to be used at once."),
		config.Range(1, 10_000), scopes, config.GroupOf(group))
	SetMaxSessions = config.NewInt("terminal.share.max_sessions", 20,
		config.Desc("Guests per environment", "How many guests may be in the terminals of one environment at once."),
		config.Range(1, 1000), scopes, config.GroupOf(group))

	setRateCount = config.NewInt("terminal.share.rate.count", 30,
		config.Desc("Failed links per address", "How often one address (one /64 network for IPv6) may fail within terminal.share.rate.window: with tokens that do not exist, and with each real link that opens nothing right now. Others at the same address still get in with a link that works."),
		config.Range(1, 100_000), config.GroupOf(group), config.IsAdvanced())
	setRateWindow = config.NewDuration("terminal.share.rate.window", time.Minute,
		config.Desc("Failed link window", "The window for terminal.share.rate.count."),
		config.UnitOf("ms"), config.Range(1000, dayMs), config.GroupOf(group), config.IsAdvanced())
	setCheck = config.NewDuration("terminal.share.check_interval", 10*time.Second,
		config.Desc("Access check interval", "How often running guest sessions are checked again: whether the link's maker and the guest still have access, and whether shells and sharing are still on."),
		config.UnitOf("ms"), config.Range(100, 3_600_000), config.GroupOf(group), config.IsAdvanced())
	setPresence = config.NewDuration("terminal.share.presence_interval", time.Second,
		config.Desc("Guest presence updates", "Open lists of shared terminals hear at most this often that the same guest connected or disconnected."),
		config.UnitOf("ms"), config.Range(0, 60_000), config.GroupOf(group), config.IsAdvanced())
	setIdleAfter = config.NewDuration("terminal.share.idle_after", time.Minute,
		config.Desc("Shown as idle after", "A guest who typed nothing for this long is shown as idle."),
		config.UnitOf("ms"), config.Range(1000, dayMs), config.GroupOf(group), config.IsAdvanced())
	setKeep = config.NewDuration("terminal.share.keep_ended", 7*24*time.Hour,
		config.Desc("Keep ended links", "How long ended terminal links and sessions are remembered: for the list, and to tell somebody with an old link what happened to it."),
		config.UnitOf("ms"), config.Range(0, 365*dayMs), config.GroupOf(group), config.IsAdvanced())
	setPruneEvery = config.NewDuration("terminal.share.prune_interval", time.Hour,
		config.Desc("Ended link cleanup interval", "How often terminal links and sessions that ended longer ago than terminal.share.keep_ended are removed."),
		config.UnitOf("ms"), config.Range(minuteMs, 7*dayMs), config.GroupOf(group), config.IsAdvanced())
	setAuthWait = config.NewDuration("terminal.share.auth_timeout", 10*time.Second,
		config.Desc("Guest connection timeout", "A guest's connection that does not present its session token within this time is closed."),
		config.UnitOf("ms"), config.Range(1000, 300_000), config.GroupOf(group), config.IsAdvanced())
	setWarn = config.NewDuration("terminal.share.warn_before", 5*time.Minute,
		config.Desc("Warn guests before the end", "Guests are told this long before their session's time is up. 0: no warning."),
		config.UnitOf("ms"), config.Range(0, dayMs), config.GroupOf(group), config.IsAdvanced())
)
