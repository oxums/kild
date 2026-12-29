package config

import "time"

// Configurable key bindings and the global undo stack (agent U2). A binding is
// a string like "mod+shift+z" ("mod" is ⌘ on macOS, Ctrl elsewhere); the same
// modifier twice ("alt+alt") is a double tap; empty turns the shortcut off. Read in the web app with bindingOf (lib/binding.ts).
// After changing this file run `bun run gen:settings` in web/.

var (
	UIUndoDepth  = NewInt("ui.undo.depth", 50, ui(Desc("Undo history", "How many actions ⌘Z can step back through."), Range(1, 500), IsAdvanced())...)
	UIKeyUndo    = NewString("ui.shortcuts.undo", "mod+z", ui(Desc("Undo shortcut", "Undoes the most recent undoable action. Empty turns it off."))...)
	UIKeyRedo    = NewString("ui.shortcuts.redo", "mod+shift+z", ui(Desc("Redo shortcut", "Redoes the last undone action, when it supports redo. Empty turns it off."))...)
	UIKeyRedoAlt = NewString("ui.shortcuts.redo_alt", "ctrl+y", ui(Desc("Second redo shortcut", "The classic Windows redo, alongside the one above. Windows and Linux only (on macOS Ctrl+Y is left alone). Empty turns it off."))...)
	UIUndoToast  = NewDuration("ui.undo.toast_duration", 2500*time.Millisecond, ui(Desc("Undo confirmation length", "How long the small \"Undid …\" notice stays after ⌘Z or redo."), Range(500, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)

	// Moving around (D456): the top bar's tabs in their order, then projects and environments on W A S D.
	// They come beside the shortcuts these have already (G then C, Ctrl+J…).
	UIKeyCanvas        = NewString("ui.shortcuts.canvas", "alt+1", ui(Desc("Canvas shortcut", "Opens the canvas, beside G then C. Empty turns it off."))...)
	UIKeyMetrics       = NewString("ui.shortcuts.metrics", "alt+2", ui(Desc("Metrics shortcut", "Opens Metrics, beside G then M. Empty turns it off."))...)
	UIKeySandboxes     = NewString("ui.shortcuts.sandboxes", "alt+3", ui(Desc("Sandboxes shortcut", "Opens Sandboxes, beside G then X. Empty turns it off."))...)
	UIKeySettings      = NewString("ui.shortcuts.settings", "alt+4", ui(Desc("Settings shortcut", "Opens Settings, beside ⌘, or Ctrl+comma. Empty turns it off."))...)
	UIKeyAssistant     = NewString("ui.shortcuts.assistant", "alt+alt", ui(Desc("Assistant shortcut", "Opens and closes the assistant, beside ⌘J or Ctrl+J. alt+alt is Alt pressed twice. Empty turns it off."))...)
	UIKeyNotifications = NewString("ui.shortcuts.notifications", "alt+n", ui(Desc("Notifications shortcut", "Opens and closes the latest notifications, beside Shift+N. Empty turns it off."))...)
	UIKeyNextProject   = NewString("ui.shortcuts.next_project", "alt+w", ui(Desc("Next project shortcut", "Goes to the next project of the list, on the tab you are on. Empty turns it off."))...)
	UIKeyPrevProject   = NewString("ui.shortcuts.previous_project", "alt+s", ui(Desc("Previous project shortcut", "Goes to the previous project of the list, on the tab you are on. Empty turns it off."))...)
	UIKeyNextEnv       = NewString("ui.shortcuts.next_environment", "alt+d", ui(Desc("Next environment shortcut", "Goes to the project's next environment, beside Alt+]. Empty turns it off."))...)
	UIKeyPrevEnv       = NewString("ui.shortcuts.previous_environment", "alt+a", ui(Desc("Previous environment shortcut", "Goes to the project's previous environment, beside Alt+[. Empty turns it off."))...)
	UIDoubleTapWindow  = NewDuration("ui.shortcuts.double_tap_window", 400*time.Millisecond, ui(Desc("Double tap window", "Time from the first press to the second for a double tap like Alt Alt."), Range(150, 1000), StepOf(50), UnitOf("ms"))...)
	UISwitchDelay      = NewDuration("ui.shortcuts.switch_delay", 250*time.Millisecond, ui(Desc("Switch after", "How long the project and environment shortcuts wait for another press before they open the one you stopped on."), Range(0, 1500), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UISwitchLinger     = NewDuration("ui.shortcuts.switch_linger", 700*time.Millisecond, ui(Desc("Switch list length", "How long the small list of projects or environments stays after the last press."), Range(200, 5000), StepOf(100), UnitOf("ms"), IsAdvanced())...)

	// Service panel tabs, in panel order. Alt+digit alone is the top bar's.
	UIKeyPanelTab1 = NewString("ui.shortcuts.panel_tab_1", "alt+shift+1", ui(Desc("Deployments tab shortcut", "Shows the open service's Deployments tab. Empty turns it off."))...)
	UIKeyPanelTab2 = NewString("ui.shortcuts.panel_tab_2", "alt+shift+2", ui(Desc("Variables tab shortcut", "Shows the open service's Variables tab. Empty turns it off."))...)
	UIKeyPanelTab3 = NewString("ui.shortcuts.panel_tab_3", "alt+shift+3", ui(Desc("Metrics tab shortcut", "Shows the open service's Metrics tab. Empty turns it off."))...)
	UIKeyPanelTab4 = NewString("ui.shortcuts.panel_tab_4", "alt+shift+4", ui(Desc("Shell tab shortcut", "Shows the open service's Shell tab. Empty turns it off."))...)
	UIKeyPanelTab5 = NewString("ui.shortcuts.panel_tab_5", "alt+shift+5", ui(Desc("Settings tab shortcut", "Shows the open service's Settings tab. Empty turns it off."))...)
)
