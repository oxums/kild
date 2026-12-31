package api

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings for the GitHub source screens: the repo picker in Add → GitHub
// repository (web/src/sources/RepoPicker.tsx) and Settings → GitHub. After
// changing this file run `bun run gen:settings` in web/.

func sourcesUI(o ...config.Option) []config.Option {
	return append([]config.Option{config.ClientVisible(), config.In(config.ScopeUser), config.GroupOf("sources.github")}, o...)
}

// The server never reads these: they are client settings, registered here next to the feature.
var (
	_ = config.NewDuration("ui.sources.refresh_interval", 10*time.Second, sourcesUI(
		config.Desc("Repository list refresh", "While the repository picker is open, re-read the repositories this often, so ones granted on GitHub show up without reopening it. 0 turns it off."),
		config.Range(0, 300000), config.StepOf(1000), config.UnitOf("ms"))...)
	_ = config.NewInt("ui.sources.picker_rows", 5, sourcesUI(
		config.Desc("Repository picker rows", "How many repositories the picker shows before it scrolls."),
		config.Range(3, 15))...)
	_ = config.NewInt("ui.sources.virtualize_after", 60, sourcesUI(
		config.Desc("Virtualise long repository lists", "Above this many repositories the picker only draws the rows in view, so thousands of repositories stay fast."),
		config.Range(10, 2000), config.IsAdvanced())...)
	_ = config.NewBool("ui.sources.yours_first", true, sourcesUI(
		config.Desc("Your repositories first", "When you've connected your GitHub account, repositories you can push to are listed before the rest."))...)
	_ = config.NewInt("ui.sources.avatar_size", 18, sourcesUI(
		config.Desc("Owner avatar size", "Size of the account pictures in the repository picker and the installation list."),
		config.Range(12, 32), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.sources.access_prompt_snooze", 24*time.Hour, sourcesUI(
		config.Desc("Permission prompt: hide for", "“Hide for now” on the approve-from-GitHub permission prompt hides it this long; it comes back sooner when the permission's state changes."),
		config.Range(60_000, 30*24*3_600_000), config.StepOf(60_000), config.UnitOf("ms"))...)
	_ = config.NewString("ui.sources.access_prompt_hidden", "", sourcesUI(
		config.Desc("Permission prompt: hidden", "Which approve-from-GitHub permission prompts you hid, and until when (JSON, written by “Hide for now”). Reset it to show them again at once."),
		config.IsAdvanced())...)
	_ = config.NewDuration("ui.sources.address_check_delay", 350*time.Millisecond, sourcesUI(
		config.Desc("Address check delay", "While you type a callback or webhook address in Create GitHub App or Update URLs, wait this long after the last key before showing the URLs GitHub will be given."),
		config.Range(0, 3000), config.StepOf(50), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.sources.branch_search_delay", 250*time.Millisecond, sourcesUI(
		config.Desc("Branch search delay", "In a branch picker, how long after you stop typing the forge is asked for more branches with that name."),
		config.Range(0, 3000), config.StepOf(50), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.sources.urls_recheck", 5*time.Minute, sourcesUI(
		config.Desc("App URLs recheck", "How long Settings › GitHub trusts what it last read of a GitHub App's webhook URL and homepage before asking GitHub again (to show “URLs differ”). Update URLs always reads them fresh."),
		config.Range(0, 3_600_000), config.StepOf(10_000), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.sources.highlight_duration", 1600*time.Millisecond, sourcesUI(
		config.Desc("Deep-link highlight", "How long a Settings section opened from a link (e.g. /settings?section=sources.github) stays highlighted."),
		config.Range(0, 10000), config.StepOf(100), config.UnitOf("ms"), config.IsAdvanced())...)
)
