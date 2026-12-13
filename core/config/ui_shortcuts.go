package config

import "time"

// Configurable key bindings and the global undo stack (agent U2). A binding is
// a string like "mod+shift+z" ("mod" is ⌘ on macOS, Ctrl elsewhere); empty
// turns the shortcut off. Read in the web app with bindingOf (lib/binding.ts).
// After changing this file run `bun run gen:settings` in web/.

var (
	UIUndoDepth  = NewInt("ui.undo.depth", 50, ui(Desc("Undo history", "How many actions ⌘Z can step back through."), Range(1, 500), IsAdvanced())...)
	UIKeyUndo    = NewString("ui.shortcuts.undo", "mod+z", ui(Desc("Undo shortcut", "Undoes the most recent undoable action. Empty turns it off."))...)
	UIKeyRedo    = NewString("ui.shortcuts.redo", "mod+shift+z", ui(Desc("Redo shortcut", "Redoes the last undone action, when it supports redo. Empty turns it off."))...)
	UIKeyRedoAlt = NewString("ui.shortcuts.redo_alt", "ctrl+y", ui(Desc("Second redo shortcut", "The classic Windows redo, alongside the one above. Windows and Linux only (on macOS Ctrl+Y is left alone). Empty turns it off."))...)
	UIUndoToast  = NewDuration("ui.undo.toast_duration", 2500*time.Millisecond, ui(Desc("Undo confirmation length", "How long the small \"Undid …\" notice stays after ⌘Z or redo."), Range(500, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)

	// Service panel tabs, in panel order. Alt+digit matches the physical key, so
	// it works on macOS too (where Option+1 types ¡).
	UIKeyPanelTab1 = NewString("ui.shortcuts.panel_tab_1", "alt+1", ui(Desc("Deployments tab shortcut", "Shows the open service's Deployments tab. Empty turns it off."))...)
	UIKeyPanelTab2 = NewString("ui.shortcuts.panel_tab_2", "alt+2", ui(Desc("Variables tab shortcut", "Shows the open service's Variables tab. Empty turns it off."))...)
	UIKeyPanelTab3 = NewString("ui.shortcuts.panel_tab_3", "alt+3", ui(Desc("Metrics tab shortcut", "Shows the open service's Metrics tab. Empty turns it off."))...)
	UIKeyPanelTab4 = NewString("ui.shortcuts.panel_tab_4", "alt+4", ui(Desc("Shell tab shortcut", "Shows the open service's Shell tab. Empty turns it off."))...)
	UIKeyPanelTab5 = NewString("ui.shortcuts.panel_tab_5", "alt+5", ui(Desc("Settings tab shortcut", "Shows the open service's Settings tab. Empty turns it off."))...)
)
