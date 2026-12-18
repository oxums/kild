package config

import "time"

// Settings for Settings › Networking › Publishing (D126). After changing this
// file run `bun run gen:settings` in web/.

var (
	UIPublishingCheckStagger = NewDuration("ui.publishing.check_stagger", 40*time.Millisecond, ui(Desc("Check rows stagger", "Delay between one row springing in and the next in Settings › Networking › Publishing: the checks, problems and the Move generated domains list. 0 shows them at once."), Range(0, 300), StepOf(5), UnitOf("ms"), IsAdvanced())...)
)
