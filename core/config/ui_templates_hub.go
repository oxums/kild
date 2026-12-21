package config

import "time"

// The template hub (/templates) and Save as template (web/src/templates/hub,
// web/src/templates/export). After changing this file run `bun run gen:settings` in web/.

var (
	UITemplatesHubCardWidth  = NewInt("ui.templates.hub_card_width", 248, ui(Desc("Hub card width", "Smallest width of a template card in the hub; the grid fits as many columns as there is room for."), Range(180, 480), UnitOf("px"), IsAdvanced())...)
	UITemplatesHubSearchMax  = NewInt("ui.templates.hub_close_matches", 3, ui(Desc("Close matches", "How many similar templates a link to an unknown template suggests."), Range(0, 10), IsAdvanced())...)
	UITemplatesHubReportURL  = NewString("ui.templates.report_url", "https://github.com/oxums/kild/issues/new", ui(Desc("Report a broken template", "Where Report broken on a template card opens; the template's id, title and error are added as the issue's title and body."), IsAdvanced())...)
	UITemplatesExportPreview = NewDuration("ui.templates.export_preview_debounce", 250*time.Millisecond, ui(Desc("Export preview delay", "In Save as template, wait this long after a change before asking the server for the new preview."), Range(0, 3000), StepOf(25), UnitOf("ms"), IsAdvanced())...)
)
