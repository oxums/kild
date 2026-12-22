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
	UIFunctionsHeight     = NewInt("ui.functions.editor.height", 360, ui(Desc("Code view height", "Height of the read-only code view for code fetched from a repository or a build. Other code is edited in VS Code."), Range(160, 1600), UnitOf("px"))...)
	UIFunctionsToolsOpen  = NewBool("ui.functions.tools_open", true, ui(Desc("Show the tools under the editor", "Test, Invocations, Logs, Connections and Triggers open below the code editor; off starts them collapsed (the chevron beside their tabs toggles them)."))...)
	UIFunctionsWSHistory  = NewInt("ui.functions.websocket.history", 20, ui(Desc("Remembered WebSocket messages", "How many sent messages the Test tab's WebSocket mode remembers per function, in this browser (its Recent menu, and ↑ in an empty composer). 0 remembers none."), Range(0, 200))...)
	UIFunctionsWSRows     = NewInt("ui.functions.websocket.transcript", 500, ui(Desc("WebSocket transcript length", "Rows kept in the Test tab's WebSocket transcript; older ones are dropped."), Range(50, 10000), IsAdvanced())...)
	UIFunctionsInvPage    = NewInt("ui.functions.invocations.page", 50, ui(Desc("Invocations per page", "How many invocations the list loads at a time."), Range(10, 500), IsAdvanced())...)
	UIFunctionsConnHeight = NewInt("ui.functions.connections.code_height", 240, ui(Desc("Connection code height", "Height of the code to copy in a function's Connections. One height for every language, so nothing moves when you switch."), Range(120, 1200), UnitOf("px"))...)
)
