package config

import "time"

// Project webhooks screen (web/src/notify/webhooks). The server's own webhook
// settings (retries, overlap, limits) are webhooks.* with core/webhooks.
// After changing this file run `bun run gen:settings` in web/.

var (
	UIWebhooksDots         = NewInt("ui.webhooks.health_dots", 20, ui(Desc("Health dots per webhook", "How many of a webhook's latest deliveries the list draws as dots; the server keeps a fixed number, so fewer may show."), Range(5, 50))...)
	UIWebhooksPageSize     = NewInt("ui.webhooks.page_size", 50, ui(Desc("Deliveries per page", "How many deliveries the delivery log asks for at a time; scrolling to the end loads the next page."), Range(10, 200))...)
	UIWebhooksResendPreset = NewString("ui.webhooks.resend_presets", "1h, 6h, 24h, 72h, 168h", ui(Desc("Resend failed: time presets", "The choices under Resend failed since…, as Go durations separated by commas (1h, 24h, 168h)."), IsAdvanced())...)
	UIWebhooksMockEvery    = NewDuration("ui.webhooks.mock_interval", 20*time.Second, ui(Desc("Demo delivery interval", "With ?mock=1, a made-up delivery goes out to every active webhook this often. 0 turns them off."), Range(0, 600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
)
