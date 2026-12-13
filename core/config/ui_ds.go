package config

import "time"

// Design-system settings (agent DS: web/src/ui). Same conventions as ui.go.
// After changing this file run `bun run gen:settings` in web/.
var (
	UIMenuTypeahead    = NewDuration("ui.menu.typeahead", 500*time.Millisecond, ui(Desc("Menu type-to-select window", "Typing letters in an open menu jumps to the matching entry; letters typed within this window form one search."), Range(100, 2000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIMenuFlash        = NewBool("ui.menu.flash", true, ui(Desc("Blink the chosen entry", "The entry you pick blinks once before the menu closes, like macOS, so you see what you chose."))...)
	UIMenuNativeEscape = NewBool("ui.menu.native_escape", true, ui(Desc("Shift+right-click opens the browser menu", "Right-click always opens Kild's menu. Hold Shift while right-clicking to get the browser's own menu instead (spelling, Inspect…)."))...)
	UIMenuNativeHint   = NewBool("ui.menu.native_hint", false, ui(Desc("Show the Shift+right-click hint", "A quiet line at the bottom of context menus reminds you how to reach the browser menu."))...)

	UIToastPosition = NewEnum("ui.feedback.toast_position", "bottom-right", []string{"bottom-right", "bottom-center", "top-right", "top-center"}, ui(Desc("Toast position", "Where notifications appear."))...)
	UIToastExpand   = NewBool("ui.feedback.toast_expand", false, ui(Desc("Always expand toasts", "Show every toast in full instead of a stack that expands on hover."))...)
	UIToastSwipe    = NewInt("ui.feedback.toast_swipe", 45, ui(Desc("Swipe distance to dismiss", "How far a toast must be dragged to dismiss it (a fast flick also works)."), Range(10, 200), UnitOf("px"), IsAdvanced())...)
	UIToastGap      = NewInt("ui.feedback.toast_gap", 8, ui(Desc("Toast spacing", "Space between expanded toasts."), Range(0, 32), UnitOf("px"), IsAdvanced())...)
)
