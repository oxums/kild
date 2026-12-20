package api

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings for the key-value card, panel and dialogs (web/src/kv, D207). The
// server's kv settings live with core/kvs. After changing this file run
// `bun run gen:settings` in web/.

func kvUI(o ...config.Option) []config.Option {
	return append([]config.Option{config.ClientVisible(), config.In(config.ScopeUser)}, o...)
}

// The server never reads these: they are client settings, registered here next to the feature.
var (
	_ = config.NewInt("ui.kv.page_size", 100, kvUI(
		config.Desc("Keys per page", "How many keys the Keys tab loads at a time; scrolling near the end loads the next page (the server caps a page at kv.list.max)."),
		config.Range(10, 1000))...)
	_ = config.NewInt("ui.kv.preview_chars", 80, kvUI(
		config.Desc("Value preview length", "How many characters of a text or JSON value its row in the Keys tab shows."),
		config.Range(10, 1000), config.IsAdvanced())...)
	_ = config.NewDuration("ui.kv.expiry_tick", time.Second, kvUI(
		config.Desc("Expiry countdown tick", "How often the Expires column counts down. One shared timer drives every row."),
		config.Range(250, 60000), config.StepOf(250), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.kv.expiry_soon", time.Minute, kvUI(
		config.Desc("Expiring soon", "A key's expiry turns orange when less than this is left. 0 turns the colour off."),
		config.Range(0, 7*24*3_600_000), config.StepOf(1000), config.UnitOf("ms"))...)
	_ = config.NewInt("ui.kv.row_height", 32, kvUI(
		config.Desc("Key row height", "Height of each row in the Keys table."),
		config.Range(24, 64), config.UnitOf("px"), config.IsAdvanced())...)
	_ = config.NewInt("ui.kv.overscan", 12, kvUI(
		config.Desc("Rows drawn off screen", "How many rows the Keys table keeps drawn above and below the visible ones, so fast scrolling never shows blanks."),
		config.Range(0, 100), config.IsAdvanced())...)
	_ = config.NewDuration("ui.kv.filter_debounce", 200*time.Millisecond, kvUI(
		config.Desc("Prefix filter delay", "How long the Keys tab waits after you stop typing a prefix before asking the server."),
		config.Range(0, 2000), config.StepOf(50), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewDuration("ui.kv.refresh", 30*time.Second, kvUI(
		config.Desc("Key-value refresh", "How often an open key-value panel re-reads its namespaces and key counts. Totals also arrive live; 0 means only live updates."),
		config.Range(0, 600000), config.StepOf(1000), config.UnitOf("ms"), config.IsAdvanced())...)
	_ = config.NewInt("ui.kv.editor_max_bytes", 256<<10, kvUI(
		config.Desc("Largest editable value", "Values up to this size open in the editor as text or JSON; bigger ones open read only, with Copy value and Download."),
		config.Range(1<<10, 16<<20), config.UnitOf("bytes"), config.IsAdvanced())...)
	_ = config.NewInt("ui.kv.hex_max_bytes", 64<<10, kvUI(
		config.Desc("Largest hex view", "Most bytes of a binary value the editor shows as hex; Copy value still copies all of it (as base64)."),
		config.Range(256, 16<<20), config.UnitOf("bytes"), config.IsAdvanced())...)
	_ = config.NewString("ui.kv.expire_presets", "1m,10m,1h,1d,7d,30d", kvUI(
		config.Desc("Expiry presets", "The choices in Set expiry, comma separated: a number with s, m, h or d."))...)
	_ = config.NewEnum("ui.kv.new_content_type", "application/json", []string{"application/json", "text/plain"}, kvUI(
		config.Desc("New key type", "The content type New key starts with."))...)
	_ = config.NewInt("ui.kv.import_skipped_shown", 20, kvUI(
		config.Desc("Skipped lines shown", "How many skipped lines the import result lists (the server reports at most 100)."),
		config.Range(1, 100), config.IsAdvanced())...)
	_ = config.NewString("ui.kv.shortcut.edit", "enter", kvUI(
		config.Desc("Edit key shortcut", "Opens the focused key in the editor. Empty turns it off."))...)
	_ = config.NewString("ui.kv.shortcut.delete", "delete", kvUI(
		config.Desc("Delete key shortcut", "Deletes the focused key, or the selected ones, after a confirmation. Empty turns it off."))...)
	_ = config.NewString("ui.kv.shortcut.copy_key", "mod+c", kvUI(
		config.Desc("Copy key shortcut", "Copies the focused key's name. Empty turns it off."))...)
	_ = config.NewString("ui.kv.shortcut.copy_value", "mod+shift+c", kvUI(
		config.Desc("Copy value shortcut", "Copies the focused key's value. Empty turns it off."))...)
	_ = config.NewString("ui.kv.shortcut.expire", "t", kvUI(
		config.Desc("Set expiry shortcut", "Opens Set expiry for the focused key. Empty turns it off."))...)
	_ = config.NewDuration("ui.mock.kv_interval", 15*time.Second, kvUI(
		config.Desc("Demo data: key-value samples", "How often the in-browser demo backend writes a few keys and publishes a key-value store's live totals (the server uses kv.metrics.interval)."),
		config.Range(1000, 600000), config.StepOf(1000), config.UnitOf("ms"), config.IsAdvanced())...)
)
