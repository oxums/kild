package config

import "time"

// UI settings of the assistant panel and the coding view (web/src/assistant,
// web/src/coding; ai agent). Run `bun run gen:settings` in web/ after changes.

var (
	UIAssistantWidth        = NewInt("ui.assistant.width", 420, ui(Desc("Assistant panel width", "Width of the assistant panel that opens under the agent button."), Range(320, 720), StepOf(10), UnitOf("px"))...)
	UIAssistantHeight       = NewInt("ui.assistant.height", 640, ui(Desc("Assistant panel height", "Height of the floating assistant panel; it never grows past the window."), Range(360, 1400), StepOf(10), UnitOf("px"))...)
	UIAssistantWideWidth    = NewInt("ui.assistant.expanded_width", 720, ui(Desc("Expanded panel width", "Width of the assistant panel once expanded to full height."), Range(400, 1600), StepOf(10), UnitOf("px"))...)
	UIAssistantSpringDur    = NewFloat("ui.assistant.motion.duration", 0.32, ui(Desc("Panel spring duration", "Perceived duration of the spring the assistant panel opens, resizes and pops in with (scaled by ui.motion.speed)."), Range(0.1, 1.5), StepOf(0.01), UnitOf("s"), IsAdvanced())...)
	UIAssistantSpringBounce = NewFloat("ui.assistant.motion.bounce", 0.38, ui(Desc("Panel spring bounce", "0 is no overshoot, 0.9 is very bouncy."), Range(0, 0.9), StepOf(0.01), IsAdvanced())...)
	UIAssistantEnter        = NewBool("ui.assistant.enter_sends", true, ui(Desc("Enter sends", "Enter sends the message and Shift+Enter starts a new line. Off: ⌘/Ctrl+Enter sends."))...)
	UIAssistantToolPreview  = NewInt("ui.assistant.tool_preview_chars", 140, ui(Desc("Tool result preview", "Characters of a tool result shown before you expand it."), Range(40, 2000), StepOf(10), IsAdvanced())...)
	UIAssistantSuggestions  = NewString("ui.assistant.suggestions", "Add a Postgres database|Why did the last deploy fail?|What is using the most memory?|Add Redis and connect it to the web service",
		ui(Desc("Suggested questions", "Shown in an empty conversation, separated by |."))...)
	UICodingTranscriptMax = NewInt("ui.coding.transcript_rows", 300, ui(Desc("Transcript rows", "Most recent agent events a coding task shows."), Range(20, 5000), StepOf(10), IsAdvanced())...)
	UICodingSlowAfter     = NewDuration("ui.coding.slow_after", 2*time.Minute, ui(Desc("Quiet task hint", "A working task that said nothing for this long shows a hint that it may be stuck."), Range(10_000, 3_600_000), StepOf(10_000), UnitOf("ms"), IsAdvanced())...)
)
