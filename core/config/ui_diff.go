package config

// Diff view settings: how staged changes render in the review sheet
// (web/src/screens/DiffView.tsx, built on @pierre/diffs). After changing this
// file run `bun run gen:settings` in web/.

var (
	UIDiffLayout      = NewEnum("ui.diff.layout", "stacked", []string{"stacked", "split"}, ui(Desc("Diff layout", "Stacked shows removed lines above the added ones; split puts old and new side by side."))...)
	UIDiffIndicators  = NewEnum("ui.diff.indicators", "bars", []string{"bars", "classic", "none"}, ui(Desc("Change markers", "A coloured bar beside changed lines, classic + and − signs, or colour alone."))...)
	UIDiffInline      = NewEnum("ui.diff.inline", "word-alt", []string{"word-alt", "word", "char", "none"}, ui(Desc("Highlight inside lines", "What is highlighted within a changed line: whole words (joined across small gaps), single words, single characters, or nothing."))...)
	UIDiffContext     = NewInt("ui.diff.context", 3, ui(Desc("Context lines", "Unchanged lines shown around each change; the rest fold away and expand on click."), Range(0, 20))...)
	UIDiffWrap        = NewBool("ui.diff.wrap", true, ui(Desc("Wrap long lines", "Long values wrap instead of scrolling sideways."))...)
	UIDiffLineNumbers = NewBool("ui.diff.line_numbers", false, ui(Desc("Line numbers", "Show line numbers beside each diff."))...)
	UIDiffHighlight   = NewBool("ui.diff.highlight", true, ui(Desc("Syntax colours", "Colour keys, strings and numbers in diffs."))...)
	UIDiffHumanUnits  = NewBool("ui.diff.human_units", true, ui(Desc("Human units", "Sizes and durations read as 1gib or 30s instead of the raw number. Copy as YAML always uses the raw values."))...)
	UIDiffTheme       = NewEnum("ui.diff.theme", "pierre-dark", []string{"pierre-dark", "github-dark", "vitesse-dark", "min-dark"}, ui(Desc("Syntax theme", "Colours for keys and values; backgrounds and change colours follow Kild's."), IsAdvanced())...)
	UIDiffFontSize    = NewInt("ui.diff.font_size", 11, ui(Desc("Diff text size", "Font size of diff lines."), Range(9, 16), UnitOf("px"), IsAdvanced())...)
	UIDiffLineHeight  = NewInt("ui.diff.line_height", 18, ui(Desc("Diff line height", "Height of one diff line."), Range(12, 28), UnitOf("px"), IsAdvanced())...)
)
