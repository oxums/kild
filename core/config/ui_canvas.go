package config

import "time"

// Canvas settings (agent CV). The base ui.canvas.* keys (grid, zoom, wire
// physics, sparklines, bubble) live in ui.go. After changing this file run
// `bun run gen:settings` in web/.

var (
	UICanvasNodeWidth    = NewInt("ui.canvas.node.width", 216, ui(Desc("Node width", "Width of a service card on the canvas."), Range(160, 400), UnitOf("px"))...)
	UICanvasNodeHeight   = NewInt("ui.canvas.node.height", 108, ui(Desc("Node height", "Height of a service card, without its volume tab."), Range(80, 240), UnitOf("px"))...)
	UICanvasVolumeHeight = NewInt("ui.canvas.node.volume_height", 26, ui(Desc("Volume tab height", "Height of each volume tab under a service card. A card grows by one tab per attached volume."), Range(18, 48), UnitOf("px"), IsAdvanced())...)
	UICanvasSparkPoints  = NewInt("ui.canvas.sparkline_points", 28, ui(Desc("Sparkline detail", "Points per sparkline. Fewer points draw calmer curves."), Range(6, 200), IsAdvanced())...)
	UICanvasSparkSlide   = NewDuration("ui.canvas.sparkline_slide", time.Second, ui(Desc("Sparkline scroll", "How long a sparkline takes to scroll left when a new sample arrives. Matching the sample interval (1 s) gives a steady ticker. 0 jumps."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UICanvasSparkRescale = NewDuration("ui.canvas.sparkline_rescale", 500*time.Millisecond, ui(Desc("Sparkline rescale", "How long a sparkline takes to ease to a new scale when a new high or low arrives or the window changes. 0 snaps."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UICanvasSaveDelay    = NewDuration("ui.canvas.save_delay", 400*time.Millisecond, ui(Desc("Position save delay", "Wait after a drag ends before node positions are saved."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UICanvasViewDelay    = NewDuration("ui.canvas.viewport_delay", 250*time.Millisecond, ui(Desc("View link delay", "Wait after panning or zooming before the address bar is updated."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UICanvasZoomDuration = NewDuration("ui.canvas.zoom_duration", 260*time.Millisecond, ui(Desc("Zoom animation", "Duration of zoom and fit animations from the buttons. 0 jumps."), Range(0, 2000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UICanvasAttachMax    = NewInt("ui.canvas.attach.max_tabs", 4, ui(Desc("Attachment tabs shown", "Volumes and mounted files under a card, one row each. Past this many rows the rest collapse into one +N row."), Range(1, 12), IsAdvanced())...)
	UICanvasMountPath    = NewString("ui.canvas.attach.mount_path", "/data", ui(Desc("Default mount path", "Where a newly attached volume is mounted. A number is added when the service already uses it."), IsAdvanced())...)
	UICanvasWireFade     = NewDuration("ui.canvas.wire.fade", 900*time.Millisecond, ui(Desc("Expired wire fade", "How long a traffic wire takes to fade out when the services stop talking."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UICanvasLayoutGapX   = NewInt("ui.canvas.layout.gap_x", 140, ui(Desc("Auto-layout column gap", "Horizontal space between columns when tidying the canvas."), Range(20, 600), UnitOf("px"), IsAdvanced())...)
	UICanvasLayoutGapY   = NewInt("ui.canvas.layout.gap_y", 72, ui(Desc("Auto-layout row gap", "Vertical space between services in a column."), Range(10, 400), UnitOf("px"), IsAdvanced())...)
	UICanvasUnstack      = NewInt("ui.canvas.unstack_within", 12, ui(Desc("Unstack cards", "Two services this close (in px, both axes) count as stacked on top of each other: the later one is pushed aside by a card width plus the column gap, and saved there. 0 turns it off."), Range(0, 200), UnitOf("px"), IsAdvanced())...)
	UICanvasNudge        = NewInt("ui.canvas.nudge", 8, ui(Desc("Arrow-key nudge", "How far the arrow keys move selected services. Shift moves ten times as far."), Range(1, 100), UnitOf("px"), IsAdvanced())...)
	UICanvasDupOffset    = NewInt("ui.canvas.duplicate_offset", 32, ui(Desc("Duplicate offset", "Where a duplicated or pasted service lands relative to the original."), Range(0, 400), UnitOf("px"), IsAdvanced())...)

	// The security and right-sizing icons of the cards. The *_hidden lists are written by Hide in an icon's menu.
	UICanvasIconSecurity       = NewBool("ui.canvas.icons.security", true, ui(Desc("Security icons", "A shield on the card of a service whose image has vulnerabilities. The findings themselves stay in the deployment's Security tab."))...)
	UICanvasIconSecurityHidden = NewString("ui.canvas.icons.security_hidden", "", ui(Desc("Services without a security icon", "Ids of the services whose icon you hid, separated by commas. Reset shows them all again."))...)
	UICanvasIconSizing         = NewBool("ui.canvas.icons.sizing", true, ui(Desc("Right-sizing icons", "A gauge on the card of a service that has a suggestion for its memory or CPU. The suggestions themselves stay in Metrics."))...)
	UICanvasIconSizingHidden   = NewString("ui.canvas.icons.sizing_hidden", "", ui(Desc("Services without a right-sizing icon", "Ids of the services whose icon you hid, separated by commas. Reset shows them all again."))...)

	UICanvasDots          = NewBool("ui.canvas.state_dots", true, ui(Desc("Dots show state changes", "When a service changes state, the dots of the grid around its card take the new colour for a moment. Off with reduced motion."))...)
	UICanvasDotsReach     = NewInt("ui.canvas.state_dots.reach", 60, ui(Desc("State dots: reach", "How far from the card dots take its colour. The closest ones always do."), Range(8, 400), UnitOf("px"), IsAdvanced())...)
	UICanvasDotsVary      = NewFloat("ui.canvas.state_dots.vary", 0.7, ui(Desc("State dots: uneven edge", "How much the reach differs from one direction to the next, in a new shape each time. 0 is the same all around."), Range(0, 1), StepOf(0.05), IsAdvanced())...)
	UICanvasDotsGrow      = NewDuration("ui.canvas.state_dots.grow", 200*time.Millisecond, ui(Desc("State dots: spread", "How long the old colour takes to spread from the card to the dots."), Range(0, 5000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UICanvasDotsSwap      = NewDuration("ui.canvas.state_dots.swap", 100*time.Millisecond, ui(Desc("State dots: change", "How long one dot takes to change to the new colour."), Range(0, 5000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UICanvasDotsSwapDelay = NewDuration("ui.canvas.state_dots.swap_delay", 500*time.Millisecond, ui(Desc("State dots: change apart", "The dots change one by one, each at a random moment within this time."), Range(0, 5000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UICanvasDotsHold      = NewDuration("ui.canvas.state_dots.hold", 2*time.Second, ui(Desc("State dots: stay", "How long the dots keep the new colour once all have it."), Range(0, 60_000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UICanvasDotsFade      = NewDuration("ui.canvas.state_dots.fade", 300*time.Millisecond, ui(Desc("State dots: fade", "How long one dot takes to fade out."), Range(0, 5000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UICanvasDotsFadeDelay = NewDuration("ui.canvas.state_dots.fade_delay", time.Second, ui(Desc("State dots: fade apart", "The dots fade one by one, each starting at a random moment within this time."), Range(0, 10_000), StepOf(10), UnitOf("ms"), IsAdvanced())...)

	UINodeStatusRing = NewFloat("ui.canvas.node.status_ring", 2, ui(Desc("Status border width", "Width of the coloured border a card gets while building, restarting, queued or crashed."), Range(0, 6), StepOf(0.5), UnitOf("px"))...)
	UIWireHitWidth   = NewFloat("ui.canvas.wire.hit_width", 32, ui(Desc("Wire hover width", "Width of the invisible area around a wire that shows its traffic bubble."), Range(4, 60), StepOf(1), UnitOf("px"), IsAdvanced())...)
	UIWireTint       = NewFloat("ui.canvas.wire.tint", 0.5, ui(Desc("Wire colour strength", "How much of each service's colour a wire takes. 0 is grey, 1 is full colour."), Range(0, 1), StepOf(0.05))...)
	UIWireSleepFrame = NewInt("ui.canvas.wire.sleep_frames", 20, ui(Desc("Wire settle frames", "Frames a wire must stay still before it stops simulating."), Range(1, 240), IsAdvanced())...)
	UIWireMinLength  = NewFloat("ui.canvas.wire.min_length", 60, ui(Desc("Wire minimum length", "Rope length used when two services sit very close together."), Range(0, 400), StepOf(5), UnitOf("px"), IsAdvanced())...)
	UIWireSnapKick   = NewFloat("ui.canvas.wire.snap_kick", 260, ui(Desc("New wire bounce", "Downward kick given to a wire that just appeared, so it drops and swings into place."), Range(0, 2000), StepOf(10), UnitOf("px/s"), IsAdvanced())...)

	// ---- engine: input (Figma-style by default: wheel pans, Ctrl/⌘+wheel and pinch zoom) ----
	UICanvasWheel       = NewEnum("ui.canvas.input.wheel", "pan", []string{"pan", "zoom"}, ui(Desc("Scroll wheel", "What the wheel and two-finger scroll do. The other one is on Ctrl/⌘ + wheel. Pinch always zooms."))...)
	UICanvasLeftDrag    = NewEnum("ui.canvas.input.left_drag", "pan", []string{"pan", "select"}, ui(Desc("Drag on empty canvas", "Move the view (hold Shift to draw a selection box instead), or draw a selection box (hold Space to move the view)."))...)
	UICanvasSpacePan    = NewBool("ui.canvas.input.space_pan", true, ui(Desc("Space + drag pans", "Hold Space and drag to move the view."))...)
	UICanvasMiddlePan   = NewBool("ui.canvas.input.middle_pan", true, ui(Desc("Middle-button drag pans", ""))...)
	UICanvasPinchSpeed  = NewFloat("ui.canvas.input.pinch_speed", 0.01, ui(Desc("Pinch zoom speed", "How fast trackpad pinch and smooth Ctrl+scroll zoom."), Range(0.001, 0.05), StepOf(0.001), IsAdvanced())...)
	UICanvasSmoothWheel = NewBool("ui.canvas.input.smooth_wheel", true, ui(Desc("Smooth mouse wheel", "Glide between mouse-wheel notches instead of jumping."))...)
	UICanvasSmoothK     = NewFloat("ui.canvas.input.smooth_follow", 0.28, ui(Desc("Wheel glide speed", "How quickly the view catches up with mouse-wheel notches. 1 is instant."), Range(0.05, 1), StepOf(0.01), IsAdvanced())...)
	UICanvasInertia     = NewBool("ui.canvas.pan.inertia", true, ui(Desc("Pan momentum", "The view keeps gliding after a fast drag. Off with reduced motion."))...)
	UICanvasFriction    = NewFloat("ui.canvas.pan.friction", 0.92, ui(Desc("Momentum friction", "Speed kept per frame while gliding. Higher glides further."), Range(0.5, 0.99), StepOf(0.01), IsAdvanced())...)
	UICanvasInertiaMin  = NewFloat("ui.canvas.pan.inertia_min", 0.25, ui(Desc("Momentum start speed", "A drag must end faster than this to glide."), Range(0, 5), StepOf(0.05), UnitOf("px/ms"), IsAdvanced())...)

	// ---- engine: nodes ----
	UICanvasDragThreshold = NewInt("ui.canvas.drag.threshold", 3, ui(Desc("Drag threshold", "How far the pointer must move before a click becomes a drag."), Range(0, 20), UnitOf("px"), IsAdvanced())...)
	UICanvasDragStiff     = NewFloat("ui.canvas.drag.stiffness", 900, ui(Desc("Drop spring stiffness", "Spring that settles dragged services onto guides, the grid and their drop spot."), Range(50, 4000), StepOf(50), IsAdvanced())...)
	UICanvasDragDamp      = NewFloat("ui.canvas.drag.damping", 0.62, ui(Desc("Drop spring damping", "1 settles without overshoot; lower bounces more."), Range(0.1, 1.5), StepOf(0.01), IsAdvanced())...)
	UICanvasGuides        = NewBool("ui.canvas.guides", true, ui(Desc("Smart guides", "Dragged services snap to the edges and centres of others, with a guide line."))...)
	UICanvasGuideDist     = NewInt("ui.canvas.guides.threshold", 6, ui(Desc("Guide snap distance", "How close an edge must come to snap to a guide."), Range(1, 30), UnitOf("px"), IsAdvanced())...)
	UICanvasMarquee       = NewEnum("ui.canvas.marquee.mode", "touch", []string{"touch", "enclose"}, ui(Desc("Selection box picks", "Services the box touches, or only those wholly inside it."))...)
	UICanvasCullMargin    = NewInt("ui.canvas.cull_margin", 240, ui(Desc("Off-screen render margin", "Services this far outside the view stay rendered, so panning never shows a blank card."), Range(0, 2000), UnitOf("px"), IsAdvanced())...)
	UICanvasGridMin       = NewInt("ui.canvas.grid_min_px", 12, ui(Desc("Grid density limit", "Zoomed out, grid dots closer than this merge into a coarser grid."), Range(4, 64), UnitOf("px"), IsAdvanced())...)
	UICanvasFitMax        = NewFloat("ui.canvas.fit_max_zoom", 1, ui(Desc("Fit zoom limit", "Zoom to fit never zooms in past this."), Range(0.25, 4), StepOf(0.05), UnitOf("×"), IsAdvanced())...)
	UICanvasFitSelMax     = NewFloat("ui.canvas.fit_selection_max_zoom", 1.25, ui(Desc("Zoom to selection limit", ""), Range(0.25, 8), StepOf(0.05), UnitOf("×"), IsAdvanced())...)
	UICanvasMinimapW      = NewInt("ui.canvas.minimap.width", 200, ui(Desc("Minimap width", ""), Range(100, 480), UnitOf("px"), IsAdvanced())...)
	UICanvasMinimapH      = NewInt("ui.canvas.minimap.height", 136, ui(Desc("Minimap height", ""), Range(60, 360), UnitOf("px"), IsAdvanced())...)
	UICanvasMinimapSens   = NewFloat("ui.canvas.minimap.sensitivity", 0.5, ui(Desc("Minimap drag sensitivity", "How far the view moves when you drag in the minimap: 1 follows the pointer exactly, lower moves it less for finer control."), Range(0.1, 2), StepOf(0.05), UnitOf("×"), IsAdvanced())...)

	// ---- engine: keys (bindings like "alt+arrowleft"; empty turns one off) ----
	UICanvasKeyLeft  = NewString("ui.canvas.keys.focus_left", "alt+arrowleft", ui(Desc("Focus service to the left", "Moves focus and selection to the nearest service in that direction."), IsAdvanced())...)
	UICanvasKeyRight = NewString("ui.canvas.keys.focus_right", "alt+arrowright", ui(Desc("Focus service to the right", ""), IsAdvanced())...)
	UICanvasKeyUp    = NewString("ui.canvas.keys.focus_up", "alt+arrowup", ui(Desc("Focus service above", ""), IsAdvanced())...)
	UICanvasKeyDown  = NewString("ui.canvas.keys.focus_down", "alt+arrowdown", ui(Desc("Focus service below", ""), IsAdvanced())...)

	// ---- engine: wires ----
	UIWireSettleBudget   = NewFloat("ui.canvas.wire.settle_budget", 8, ui(Desc("Wire pre-settle budget", "Time per frame spent laying out new wires at rest. Wires beyond it settle on screen instead."), Range(0, 100), StepOf(1), UnitOf("ms"), IsAdvanced())...)
	UIBubbleSideDeadzone = NewFloat("ui.canvas.bubble.side_deadzone", 12, ui(Desc("Bubble side switch margin", "Each value sits on the side of the bubble facing the service it flows to. On a near-vertical wire the sides swap only after the services are this far apart horizontally."), Range(0, 200), StepOf(1), UnitOf("px"), IsAdvanced())...)
	UIWireEndHysteresis  = NewFloat("ui.canvas.bubble.end_hysteresis", 0.08, ui(Desc("Bubble end switch margin", "The bubble reports traffic relative to the nearer service; it switches only this far past the middle, so it doesn't flicker."), Range(0, 0.4), StepOf(0.01), IsAdvanced())...)
	UICanvasAutopan      = NewBool("ui.canvas.autopan", true, ui(Desc("Pan at the edges", "Dragging a service or a selection box near the canvas edge moves the view."))...)
	UICanvasAutopanEdge  = NewInt("ui.canvas.autopan.edge", 40, ui(Desc("Edge pan zone", "How close to the edge the pointer must be to start panning."), Range(8, 160), UnitOf("px"), IsAdvanced())...)
	UICanvasAutopanSpeed = NewFloat("ui.canvas.autopan.speed", 14, ui(Desc("Edge pan speed", "Fastest edge pan, at the very edge."), Range(1, 60), StepOf(1), UnitOf("px/frame"), IsAdvanced())...)
)
