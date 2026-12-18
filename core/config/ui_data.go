package config

import "time"

// The database Data tab: explorer, query console, pooling and extensions
// (web/src/data). Server-side limits (rows per page, statement timeout) are
// db.explorer.* in core/api/ops_db.go. After changing this file run
// `bun run gen:settings` in web/.

var (
	UIDataPageSize      = NewInt("ui.data.page_size", 200, ui(Desc("Rows per page", "How many rows, documents or keys the explorer asks for at a time; Load more fetches the next page. The server caps it at db.explorer.max_rows."), Range(10, 10000))...)
	UIDataHistory       = NewInt("ui.data.history_size", 100, ui(Desc("Query history length", "How many queries the console remembers per database (in this browser). ↑ in an empty editor recalls them."), Range(0, 2000))...)
	UIDataClassifyDelay = NewDuration("ui.data.classify_debounce", 300*time.Millisecond, ui(Desc("Write check delay", "After you stop typing a query, wait this long before checking whether it reads, writes or is dangerous."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIDataRowHeight     = NewInt("ui.data.row_height", 26, ui(Desc("Result row height", "Height of one row in the results grid."), Range(18, 48), UnitOf("px"))...)
	UIDataColMin        = NewInt("ui.data.column_min_width", 56, ui(Desc("Smallest column width", "Columns can't be dragged narrower than this."), Range(24, 400), UnitOf("px"), IsAdvanced())...)
	UIDataColMax        = NewInt("ui.data.column_max_width", 320, ui(Desc("Widest automatic column", "Columns size to their content up to this width; drag the edge to widen one further."), Range(80, 1600), UnitOf("px"), IsAdvanced())...)
	UIDataObjectsWidth  = NewInt("ui.data.objects_width", 156, ui(Desc("Object list width", "Width of the tables, collections or keys list beside the results."), Range(120, 480), UnitOf("px"), IsAdvanced())...)
	UIDataKeyDelay      = NewDuration("ui.data.key_search_debounce", 250*time.Millisecond, ui(Desc("Key search delay", "After you stop typing a Redis key pattern, wait this long before scanning for matching keys."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIDataResultHeight  = NewInt("ui.data.result_height", 260, ui(Desc("Query result height", "Height of the results grid under the query console."), Range(120, 1200), UnitOf("px"))...)
	UIDataConsoleRows   = NewInt("ui.data.console_rows", 5, ui(Desc("Query editor lines", "How many lines tall the query editor is."), Range(2, 30))...)
	UIDataJSONDepth     = NewInt("ui.data.json_open_depth", 1, ui(Desc("JSON open depth", "How many levels of a document or JSON value start expanded."), Range(0, 10))...)
	UIDataNullText      = NewString("ui.data.null_text", "NULL", ui(Desc("NULL shown as", "Text shown, dimmed, for a NULL value in results."), IsAdvanced())...)
	UIDataExtFirst      = NewBool("ui.data.extensions_installed_first", true, ui(Desc("Installed extensions first", "List installed Postgres extensions above the rest."))...)
	UIDataFreshVolume   = NewBool("ui.data.fresh_volume_on_risky", true, ui(Desc("Fresh volume for risky image switches", "When a database image switch may not read the old data files (another major version or product), start on an empty volume by default and keep the old one detached with its data. The switch can still turn it off."))...)
)
