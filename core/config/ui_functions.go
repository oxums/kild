package config

import "time"

// Function editor (web/src/functions). The server's function settings are
// functions.* in core/functions. After changing this file run
// `bun run gen:settings` in web/.

var (
	UIFunctionsFontSize   = NewInt("ui.functions.editor.font_size", 13, ui(Desc("Editor font size", "Text size in the function code editor."), Range(9, 24), UnitOf("px"))...)
	UIFunctionsTabSize    = NewInt("ui.functions.editor.tab_size", 2, ui(Desc("Editor indent width", "Spaces per indent level (Python files always use 4)."), Range(1, 8))...)
	UIFunctionsWrap       = NewBool("ui.functions.editor.wrap", false, ui(Desc("Wrap long code lines", "Off keeps each line on one row and scrolls sideways."))...)
	UIFunctionsCheckDelay = NewDuration("ui.functions.check_delay", 700*time.Millisecond, ui(Desc("Check code after typing", "The editor asks the runner to check the code (bundling, imports, the build plan) once you stop typing for this long. 0 checks only on save."), Range(0, 10000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIFunctionsHeight     = NewInt("ui.functions.editor.height", 360, ui(Desc("Editor height", "Starting height of the code editor in the panel; drag its bottom edge to resize it for the session."), Range(160, 1600), UnitOf("px"))...)
	UIFunctionsInvPage    = NewInt("ui.functions.invocations.page", 50, ui(Desc("Invocations per page", "How many invocations the list loads at a time."), Range(10, 500), IsAdvanced())...)
)
