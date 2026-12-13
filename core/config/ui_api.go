package config

import "time"

// Settings for the REST seam's UI (agent W): setup-token check, inline
// validation, copy feedback and draft presence. After changing this file run
// `bun run gen:settings` in web/.

var (
	UISetupTokenCheckDelay = NewDuration("ui.setup.token_check_delay", 400*time.Millisecond, ui(Desc("Setup token check delay", "The setup screen checks the token once you pause typing for this long."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIFormsErrorDelay      = NewDuration("ui.forms.error_delay", 700*time.Millisecond, ui(Desc("Typing grace before errors", "While you type, a mistake you may still be fixing (like a trailing “-”) is shown only after you pause this long. Valid input is confirmed at once."), Range(0, 3000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIFeedbackCopied       = NewDuration("ui.feedback.copied_duration", 1500*time.Millisecond, ui(Desc("Copied confirmation", "How long a copy button shows its check mark."), Range(300, 10000), StepOf(100), UnitOf("ms"))...)
	UIDraftsPresence       = NewBool("ui.drafts.presence", true, ui(Desc("Show teammates' drafts", "The canvas bar shows who else has staged changes in this environment."))...)
)
