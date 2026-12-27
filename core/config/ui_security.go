package config

import "time"

// Settings for the security UI (agent UI-B): the recovery-key view shown at
// setup and in Settings › Security, and the "component in use" reason when a
// default instance can't be disabled. After changing this file run
// `bun run gen:settings` in web/.

var (
	UISecurityCodeColumns    = NewInt("ui.security.code_columns", 5, ui(Desc("Recovery code columns", "Groups of four characters per row when the recovery key is shown."), Range(1, 13), IsAdvanced())...)
	UISecurityCodeStagger    = NewDuration("ui.security.code_stagger", 18*time.Millisecond, ui(Desc("Recovery code reveal", "Delay between groups as the recovery key appears. 0 shows it at once."), Range(0, 120), StepOf(2), UnitOf("ms"), IsAdvanced())...)
	UIComponentsAgentPoll    = NewDuration("ui.components.agent_poll", 1500*time.Millisecond, ui(Desc("Agent component refresh", "Components the kild agent runs send no live updates, so while one is starting or backing off its page and lists ask again this often, until it settles."), Range(250, 60_000), UnitOf("ms"), IsAdvanced())...)
	UIComponentsSettingsRows = NewInt("ui.components.settings_rows", 5, ui(Desc("Components listed in Settings", "How many components Settings shows, one of each type. The Components page has them all."), Range(1, 50), IsAdvanced())...)
	UIComponentsUsagePreview = NewInt("ui.components.usage_preview", 3, ui(Desc("Names in “in use” reasons", "How many resources are named when a component can't be disabled because they use it; the rest are counted."), Range(1, 20), IsAdvanced())...)
)
