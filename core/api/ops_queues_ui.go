package api

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings for the queue card, panel and dialogs (web/src/queues, D207). The
// server's queue settings live with core/queues. After changing this file run
// `bun run gen:settings` in web/.

func queuesUI(o ...config.Option) []config.Option {
	return append([]config.Option{config.ClientVisible(), config.In(config.ScopeUser)}, o...)
}

// The server never reads these: they are client settings, registered here next to the feature.
var (
	_ = config.NewInt("ui.queues.page_size", 50, queuesUI(
		config.Desc("Messages per page", "How many messages the Messages tab loads at a time; scrolling to the end loads the next page (the server caps a page at 1000)."),
		config.Range(10, 1000))...)
	_ = config.NewInt("ui.queues.spark_points", 40, queuesUI(
		config.Desc("Queue card graph points", "How many recent samples the depth graph on a queue's card draws (one sample every queue.metrics.interval)."),
		config.Range(8, 240), config.IsAdvanced())...)
	_ = config.NewDuration("ui.queues.refresh", 30*time.Second, queuesUI(
		config.Desc("Queue refresh", "How often an open queue panel re-reads consumers and push targets. Depth and rates arrive live; 0 means only live updates."),
		config.Range(0, 600000), config.StepOf(1000), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.queues.age_warn", time.Minute, queuesUI(
		config.Desc("Old message warning", "The oldest waiting message's age turns orange on the card and in the panel above this: nothing may be consuming the queue. 0 turns the warning off."),
		config.Range(0, 7*24*3_600_000), config.StepOf(1000), config.UnitOf("ms"))...)
	_ = config.NewInt("ui.queues.chart_height", 120, queuesUI(
		config.Desc("Queue chart height", "Height of each chart in a queue's Metrics tab."),
		config.Range(60, 400), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewInt("ui.queues.hex_max_bytes", 64<<10, queuesUI(
		config.Desc("Largest hex view", "Most bytes of a binary message the peek sheet shows as hex; Copy body still copies all of it."),
		config.Range(256, 16<<20), config.UnitOf("bytes"), config.IsAdvanced())...)
	_ = config.NewInt("ui.queues.preview_chars", 120, queuesUI(
		config.Desc("Message preview length", "How many characters of a message's body its row in the Messages tab shows."),
		config.Range(20, 1000), config.IsAdvanced())...)
	_ = config.NewEnum("ui.queues.send_content_type", "application/json", []string{"application/json", "text/plain", "auto"}, queuesUI(
		config.Desc("Test message type", "The content type Send a test message starts with; auto lets the server pick JSON when the body is JSON, else text."))...)
	_ = config.NewDuration("ui.mock.queue_interval", 15*time.Second, queuesUI(
		config.Desc("Demo data: queue samples", "How often the in-browser demo backend publishes a queue's live sample (the server uses queue.metrics.interval)."),
		config.Range(1000, 600000), config.StepOf(1000), config.UnitOf("ms"), config.IsAdvanced())...)
)
