package config

import "time"

// The Team page (web/src/team) and the audit log (web/src/audit), OXU-640.
// Server-side limits are teams.*, quota.*, sso.* and audit.* settings.
// After changing this file run `bun run gen:settings` in web/.

var (
	UITeamInvitePresets = NewString("ui.team.invite_presets", "1d, 3d, 7d, 30d", ui(Desc("Invite expiry presets", "Lifetimes offered when creating an invite, separated by commas (h, d, w). The server caps them at teams.invite.max_ttl."))...)
	UITeamQuotaWarn     = NewInt("ui.team.quota_warn", 80, ui(Desc("Quota warning", "A quota meter turns to the warning colour at this share of its limit."), Range(50, 100), UnitOf("%"))...)
	UITeamListStagger   = NewDuration("ui.team.list_stagger", 30*time.Millisecond, ui(Desc("Team list reveal", "Delay between rows as member, invite and user lists appear. 0 shows them at once."), Range(0, 120), StepOf(2), UnitOf("ms"), IsAdvanced())...)

	UIAuditRowHeight    = NewInt("ui.audit.row_height", 40, ui(Desc("Audit row height", "Height of one audit log row."), Range(32, 64), UnitOf("px"), IsAdvanced())...)
	UIAuditPageSize     = NewInt("ui.audit.page_size", 100, ui(Desc("Audit page size", "Entries loaded at a time as you scroll the audit log."), Range(20, 1000), IsAdvanced())...)
	UIAuditTypeDebounce = NewDuration("ui.audit.type_debounce", 300*time.Millisecond, ui(Desc("Audit filter delay", "How long after you stop typing a text filter applies."), Range(0, 2000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIAuditPrefetchRows = NewInt("ui.audit.prefetch_rows", 20, ui(Desc("Audit prefetch", "Rows from the end of the list at which the next page starts loading."), Range(1, 200), IsAdvanced())...)
	UIAuditTick         = NewDuration("ui.audit.tick", 30*time.Second, ui(Desc("Audit time refresh", "How often relative times (\"3 min ago\") update."), Range(1000, 300000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
)
