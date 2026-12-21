package api

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings for the Webhooks tab and the capture URLs page (web/src/inspector,
// D210). The server's inspector settings live with core/inspector. After
// changing this file run `bun run gen:settings` in web/.

func inspectorUI(o ...config.Option) []config.Option {
	return append([]config.Option{config.ClientVisible(), config.In(config.ScopeUser)}, o...)
}

// The server never reads these: they are client settings, registered here next to the feature.
var (
	_ = config.NewInt("ui.inspector.page_size", 50, inspectorUI(
		config.Desc("Recordings per page", "How many recorded requests the Webhooks tab loads at a time; scrolling to the end loads the next page (the server caps a page at 200)."),
		config.Range(10, 200))...)
	_ = config.NewInt("ui.inspector.list_width", 320, inspectorUI(
		config.Desc("Webhook list width", "Width of the list of recorded requests when it sits beside the request and its answer (ui.inspector.split_min_width)."),
		config.Range(220, 640), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewInt("ui.inspector.split_min_width", 720, inspectorUI(
		config.Desc("Webhook side-by-side width", "From this much room the Webhooks tab and the capture URLs page show the list and the picked request side by side; with less, a request opens over the list and Back returns to it."),
		config.Range(480, 2000), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.inspector.new_highlight", 1600*time.Millisecond, inspectorUI(
		config.Desc("New request highlight", "How long a request that just arrived stays highlighted in the list. 0 turns the highlight off."),
		config.Range(0, 10_000), config.StepOf(100), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.inspector.filter_debounce", 250*time.Millisecond, inspectorUI(
		config.Desc("Path filter delay", "How long the Webhooks tab waits after you stop typing in the path filter before asking the server."),
		config.Range(0, 2000), config.StepOf(50), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewInt("ui.inspector.body_max_chars", 200_000, inspectorUI(
		config.Desc("Longest body shown", "Most characters of a request or answer body the Webhooks tab draws; Copy body still copies all of it."),
		config.Range(1_000, 5_000_000), config.IsAdvanced())...)
)
