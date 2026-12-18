package config

import "time"

// The VS Code editor for functions (D122, web/src/functions/workcopy.ts).
// The server's settings are functions.editor.* in core/fneditor. After
// changing this file run `bun run gen:settings` in web/.

var (
	UIFunctionsSyncDelay = NewDuration("ui.functions.workcopy.sync_delay", 500*time.Millisecond, ui(Desc("Sync the Code tab with VS Code after", "The Code tab saves your edits to your working copy (what the VS Code editor shows) once you stop typing for this long."), Range(100, 10000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIFunctionsEditorTab = NewBool("ui.functions.vscode.new_tab", true, ui(Desc("Open VS Code in a new tab", "Open in VS Code opens the editor in a new browser tab. Off opens it in this tab (Back to Kild returns)."))...)
)
