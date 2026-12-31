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
	UIAssistantToolSpinner  = NewDuration("ui.assistant.tool_spinner_duration", 800*time.Millisecond, ui(Desc("Tool spinner", "When the assistant starts a tool, its Thinking spinner flips to that tool's kind (staging, listing, variables, logs, metrics) for this long; a newer tool call restarts it. 0 keeps the Thinking spinner."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIAssistantMentionWait  = NewDuration("ui.assistant.mentions.debounce", 150*time.Millisecond, ui(Desc("Mention search delay", "After @ in the assistant's composer, the server is asked for matching variables, errors, dashboards and so on once you stop typing for this long."), Range(0, 2000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UIAssistantSuggestions  = NewString("ui.assistant.suggestions", "Add a Postgres database|Why did the last deploy fail?|What is using the most memory?|Add Redis and connect it to the web service",
		ui(Desc("Suggested questions", "Shown in an empty conversation, separated by |."))...)
	UIAssistantImageMaxPx   = NewInt("ui.assistant.attachments.image_max_px", 2048, ui(Desc("Attached image size", "Photos and screenshots larger than this (longer side) are scaled down in the browser before upload. Providers scale them down anyway (Claude to 2576 px, OpenAI's high detail to 2048 px), so this only saves upload time and storage. GIFs are sent as they are."), Range(256, 8000), StepOf(16), UnitOf("px"), IsAdvanced())...)
	UIAssistantImageQuality = NewFloat("ui.assistant.attachments.image_quality", 0.9, ui(Desc("Attached image quality", "JPEG and WebP quality of an image scaled down before upload (1 is best)."), Range(0.5, 1), StepOf(0.01), IsAdvanced())...)
	UICodingTranscriptMax   = NewInt("ui.coding.transcript_rows", 2000, ui(Desc("Transcript rows", "Events of a coding task the page holds at most. Of a longer one the oldest tool calls go first."), Range(20, 5000), StepOf(10), IsAdvanced())...)
	UICodingWidth           = NewInt("ui.coding.width", 720, ui(Desc("Conversation width", "Width of the column a coding task's conversation and its message field stand in."), Range(480, 1600), StepOf(20), UnitOf("px"))...)
	UICodingSteps           = NewInt("ui.coding.steps_shown", 4, ui(Desc("Steps shown while it works", "The agent's newest steps (commands, edits, files it read) on a coding task's page. Earlier ones fold into one line."), Range(1, 50))...)
	UICodingFold            = NewBool("ui.coding.fold_work", true, ui(Desc("Fold finished work", "Once the agent has answered, all it did for that folds into one line (Worked for 48s) that opens again. Off: the steps stay where they are."))...)
	UICodingMessageLines    = NewInt("ui.coding.message_lines", 12, ui(Desc("Long messages", "Lines of your own message shown before Show more."), Range(2, 500), IsAdvanced())...)
	UICodingAnswerDelay     = NewDuration("ui.coding.answer_delay", 500*time.Millisecond, ui(Desc("New question rests", "When a coding task asks for a host, Allow and Don't allow take no click for this long, so one that was meant for something else does not answer it."), Range(0, 5000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UICodingSlowAfter       = NewDuration("ui.coding.slow_after", 2*time.Minute, ui(Desc("Quiet task hint", "A working task that said nothing for this long shows a hint that it may be stuck."), Range(10_000, 3_600_000), StepOf(10_000), UnitOf("ms"), IsAdvanced())...)
)
