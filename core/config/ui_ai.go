package config

import "time"

// UI settings of the assistant panel and the coding view (web/src/assistant,
// web/src/coding; ai agent). Run `bun run gen:settings` in web/ after changes.

var (
	UIAssistantWidth       = NewInt("ui.assistant.width", 400, ui(Desc("Assistant panel width", "Width of the assistant panel docked at the right."), Range(320, 720), StepOf(10), UnitOf("px"))...)
	UIAssistantEnter       = NewBool("ui.assistant.enter_sends", true, ui(Desc("Enter sends", "Enter sends the message and Shift+Enter starts a new line. Off: ⌘/Ctrl+Enter sends."))...)
	UIAssistantToolPreview = NewInt("ui.assistant.tool_preview_chars", 140, ui(Desc("Tool result preview", "Characters of a tool result shown before you expand it."), Range(40, 2000), StepOf(10), IsAdvanced())...)
	UIAssistantSuggestions = NewString("ui.assistant.suggestions", "Add a Postgres database|Why did the last deploy fail?|What is using the most memory?|Add Redis and connect it to the web service",
		ui(Desc("Suggested questions", "Shown in an empty conversation, separated by |."))...)
	UICodingTranscriptMax = NewInt("ui.coding.transcript_rows", 300, ui(Desc("Transcript rows", "Most recent agent events a coding task shows."), Range(20, 5000), StepOf(10), IsAdvanced())...)
	UICodingSlowAfter     = NewDuration("ui.coding.slow_after", 2*time.Minute, ui(Desc("Quiet task hint", "A working task that said nothing for this long shows a hint that it may be stuck."), Range(10_000, 3_600_000), StepOf(10_000), UnitOf("ms"), IsAdvanced())...)
)
