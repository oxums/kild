package config

import "time"

// Variable reference editor settings: the ${{ autocomplete, reference
// highlighting and previews (web/src/panel/vars). After changing this file run
// `bun run gen:settings` in web/.

var (
	UIVarsSuggest         = NewBool("ui.vars.suggest", true, ui(Desc("Reference autocomplete", "Typing ${{ in a variable value lists the services, shared variables, Kild values and functions it can reference."))...)
	UIVarsSuggestRows     = NewInt("ui.vars.suggest_rows", 9, ui(Desc("Autocomplete rows", "Rows the autocomplete shows before it scrolls."), Range(4, 20))...)
	UIVarsSuggestDeep     = NewInt("ui.vars.suggest_deep", 6, ui(Desc("Matches from inside services", "While you type, this many matching variables from inside services, Shared and This service are listed under the top level. 0 lists only top-level entries."), Range(0, 30))...)
	UIVarsSuggestPreviews = NewBool("ui.vars.suggest_previews", true, ui(Desc("Value previews in autocomplete", "Show each variable's resolved value beside it. Sealed values are always masked."))...)
	UIVarsSuggestWidth    = NewInt("ui.vars.suggest_width", 340, ui(Desc("Autocomplete width", "Width of each autocomplete panel."), Range(220, 600), UnitOf("px"), IsAdvanced())...)
	UIVarsSuggestGap      = NewInt("ui.vars.suggest_gap", 4, ui(Desc("Autocomplete gap", "Space between the line you type on and the autocomplete."), Range(0, 24), UnitOf("px"), IsAdvanced())...)
	UIVarsHighlight       = NewBool("ui.vars.highlight", true, ui(Desc("Colour references", "References are coloured with their service's colour in editors and shown as chips in values. Unknown references and cycles are underlined in red."))...)
	UIVarsPreviewDepth    = NewInt("ui.vars.preview_depth", 8, ui(Desc("Preview depth", "How many levels of nested references a preview resolves before it stops."), Range(1, 32), IsAdvanced())...)
	UIVarsCatalogStale    = NewDuration("ui.vars.catalog_stale", time.Minute, ui(Desc("Reference list freshness", "The list of referenceable values is refetched after this long, and at once whenever a service or variable changes."), Range(0, 600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
)
