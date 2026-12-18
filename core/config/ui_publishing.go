package config

import "time"

// Settings for Settings › Networking › Publishing (D126). After changing this
// file run `bun run gen:settings` in web/.

var (
	UIPublishingCheckStagger = NewDuration("ui.publishing.check_stagger", 40*time.Millisecond, ui(Desc("Check rows stagger", "Delay between one row springing in and the next in Settings › Networking › Publishing: the checks, problems and the Move generated domains list. 0 shows them at once."), Range(0, 300), StepOf(5), UnitOf("ms"), IsAdvanced())...)
	// D137: how often the card asks again while a DNS-free tunnel's * record is not verified yet.
	UIPublishingRecordPoll = NewDuration("ui.publishing.record_poll", 10*time.Second, ui(Desc("DNS-free record recheck", "While a DNS-free Cloudflare Tunnel's * record is missing or points elsewhere, how often Settings › Networking › Publishing asks again, so it turns Verified soon after you create it. The tunnel itself looks every \"Retry after a failure\" (n/cf retrySeconds). 0: only when you press Check."), Range(0, 300000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
)
