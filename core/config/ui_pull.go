package config

import "time"

// The image pull card under a starting deployment's logs (D83). After
// changing this file run `bun run gen:settings` in web/.

var (
	UIPullLinger     = NewDuration("ui.pull.linger", 2500*time.Millisecond, ui(Desc("Finished pull stays", "After an image pull succeeds, its card under the deploy logs stays this long before it folds away. A failed pull stays until you close the deployment."), Range(0, 60000), StepOf(100), UnitOf("ms"))...)
	UIPullLayersOpen = NewBool("ui.pull.layers_open", false, ui(Desc("Show pull layers", "Open the per-layer list of an image pull card by default."))...)
	// D150: the trace spinner of a booting sandbox fills as its image downloads.
	UIPullBarGlide = NewDuration("ui.pull.bar_glide", 500*time.Millisecond, ui(Desc("Pull bar glide", "How long a booting sandbox's progress square takes to glide to each new pull reading, at a steady pace so it keeps moving between readings. Best near sandbox.pull.publish_interval."), Range(0, 10000), StepOf(50), UnitOf("ms"))...)
)
