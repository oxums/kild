package config

import "time"

// UI settings. Owned by the web app (agent U). Every value the dashboard would
// otherwise hard-code lives here so it is served to the client, overridable per
// user, and editable on the Settings screen. After changing this file run
// `bun run gen:settings` in web/ to refresh web/src/settings/defs.gen.ts.
//
// Keys are ui.<area>.<name>. All are ClientVisible; most are user-scoped.

func ui(o ...Option) []Option { return append([]Option{ClientVisible(), In(ScopeUser)}, o...) }

var (
	// ---- motion ----
	UIMotionSpeed      = NewFloat("ui.motion.speed", 1, ui(Desc("Animation speed", "Multiplies every animation's speed. 2 is twice as fast; 0.5 is slow motion for checking details."), Range(0.25, 4), StepOf(0.05), UnitOf("×"))...)
	UIMotionOpenScale  = NewFloat("ui.motion.app_open_scale", 0.2, ui(Desc("Popup open size", "How small the assistant and notification popups start when they grow out of their button, like an app opening on macOS. 1 turns the effect off."), Range(0.05, 1), StepOf(0.05), UnitOf("×"))...)
	UIDeployGlowMotion = NewBool("ui.deployments.glow_motion", true, ui(Desc("Moving deployment glow", "The glow along the bottom of active deployment cards drifts slowly like smoke. Off keeps it still."))...)
	UIMotionReduce     = NewEnum("ui.motion.reduce", "system", []string{"system", "always", "never"}, ui(Desc("Reduce motion", "Follow the system setting, always use gentle fades, or always use full motion."))...)

	UISpringSnappyDuration = NewFloat("ui.motion.snappy.duration", 0.3, ui(Desc("Snappy spring duration", "Perceived duration of the snappy spring used by buttons, tabs and menus."), Range(0.05, 2), StepOf(0.01), UnitOf("s"), IsAdvanced())...)
	UISpringSnappyBounce   = NewFloat("ui.motion.snappy.bounce", 0.15, ui(Desc("Snappy spring bounce", "0 is no overshoot, 1 is very bouncy."), Range(0, 0.9), StepOf(0.01), IsAdvanced())...)
	UISpringBouncyDuration = NewFloat("ui.motion.bouncy.duration", 0.45, ui(Desc("Bouncy spring duration", "Perceived duration of the playful spring used by popovers, the canvas bar and toasts."), Range(0.05, 2), StepOf(0.01), UnitOf("s"), IsAdvanced())...)
	UISpringBouncyBounce   = NewFloat("ui.motion.bouncy.bounce", 0.3, ui(Desc("Bouncy spring bounce", "0 is no overshoot, 1 is very bouncy."), Range(0, 0.9), StepOf(0.01), IsAdvanced())...)
	UISpringGentleDuration = NewFloat("ui.motion.gentle.duration", 0.6, ui(Desc("Gentle spring duration", "Perceived duration of the gentle spring used by panels and sheets."), Range(0.05, 2), StepOf(0.01), UnitOf("s"), IsAdvanced())...)
	UISpringGentleBounce   = NewFloat("ui.motion.gentle.bounce", 0.08, ui(Desc("Gentle spring bounce", "0 is no overshoot, 1 is very bouncy."), Range(0, 0.9), StepOf(0.01), IsAdvanced())...)

	// ---- feedback ----
	UISpinnerDelay   = NewDuration("ui.feedback.spinner_delay", 300*time.Millisecond, ui(Desc("Button spinner delay", "A button shows its spinner only when the request takes longer than this, so fast actions never flicker."), Range(0, 2000), StepOf(50), UnitOf("ms"))...)
	UIOrderWait      = NewDuration("ui.feedback.order_wait", 2500*time.Millisecond, ui(Desc("Wait for what is above", "While a card still loads, what lies under it waits for it at most this long, so that nothing moves while you look at it. 0 shows everything at once."), Range(0, 30_000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UIResultHold     = NewDuration("ui.feedback.result_duration", 1800*time.Millisecond, ui(Desc("Check result", "How long a check button (Check, Test connection) shows its tick or cross before going back to its icon."), Range(300, 10_000), StepOf(100), UnitOf("ms"))...)
	UIToastDuration  = NewDuration("ui.feedback.toast_duration", 4*time.Second, ui(Desc("Toast duration", "How long a toast stays before it leaves. Hovering pauses it."), Range(1000, 30000), StepOf(500), UnitOf("ms"))...)
	UIUndoDuration   = NewDuration("ui.feedback.undo_duration", 8*time.Second, ui(Desc("Undo window", "How long a toast with an Undo button stays."), Range(2000, 60000), StepOf(500), UnitOf("ms"))...)
	UIToastMax       = NewInt("ui.feedback.toast_max", 3, ui(Desc("Visible toasts", "Toasts beyond this number stack behind the newest."), Range(1, 10))...)
	UITooltipDelay   = NewDuration("ui.feedback.tooltip_delay", 450*time.Millisecond, ui(Desc("Tooltip delay", "Hover time before the first tooltip opens. Neighbouring tooltips then open instantly."), Range(0, 2000), StepOf(25), UnitOf("ms"))...)
	UITooltipSkip    = NewDuration("ui.feedback.tooltip_skip", 400*time.Millisecond, ui(Desc("Tooltip grace period", "After a tooltip closes, others open without delay for this long."), Range(0, 2000), StepOf(25), UnitOf("ms"), IsAdvanced())...)
	UIHintCloseDelay = NewDuration("ui.feedback.hint_close_delay", 300*time.Millisecond, ui(Desc("Setting tip stays", "How long the explanation behind a setting's name stays open after the pointer left, so that you can reach a link in it."), Range(0, 5000), StepOf(25), UnitOf("ms"), IsAdvanced())...)
	UIHoldConfirm    = NewDuration("ui.feedback.hold_confirm", 1200*time.Millisecond, ui(Desc("Hold to confirm", "How long to hold a dangerous button before it fires."), Range(300, 5000), StepOf(100), UnitOf("ms"))...)
	UITypedConfirm   = NewBool("ui.feedback.typed_confirm", true, ui(Desc("Type the name to delete", "Deleting a service, volume or environment asks you to type its name."))...)

	// ---- menus ----
	UIMenuSubmenuDelay = NewDuration("ui.menu.submenu_delay", 80*time.Millisecond, ui(Desc("Submenu open delay", "Hover time before a submenu opens."), Range(0, 1000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UIMenuSafeTriangle = NewBool("ui.menu.safe_triangle", true, ui(Desc("Submenu safe triangle", "Keeps a submenu open while the pointer moves diagonally towards it."), IsAdvanced())...)
	UIMenuSafeTimeout  = NewDuration("ui.menu.safe_timeout", 350*time.Millisecond, ui(Desc("Safe triangle timeout", "If the pointer rests inside the safe triangle this long, the hovered item wins."), Range(50, 2000), StepOf(25), UnitOf("ms"), IsAdvanced())...)
	UIMenuDensity      = NewEnum("ui.menu.density", "compact", []string{"compact", "comfortable"}, ui(Desc("Menu density", "Row height in context menus and dropdowns."))...)

	// ---- canvas ----
	UICanvasGridGap     = NewInt("ui.canvas.grid_gap", 24, ui(Desc("Grid spacing", "Distance between the dots of the canvas grid."), Range(8, 96), UnitOf("px"))...)
	UICanvasGridDot     = NewFloat("ui.canvas.grid_dot", 1.4, ui(Desc("Grid dot size", ""), Range(0.5, 4), StepOf(0.1), UnitOf("px"))...)
	UICanvasSnap        = NewBool("ui.canvas.snap", false, ui(Desc("Snap to grid", "Nodes snap to the grid while dragged."))...)
	UICanvasGroupParts  = NewBool("ui.canvas.group_parts", false, ui(Desc("Show parts of groups", "Show the members, voters, proxies and volumes of a high-availability database as cards of their own. Off: a group is one card."))...)
	UICanvasMinimap     = NewBool("ui.canvas.minimap", false, ui(Desc("Minimap", "Show a minimap in the corner of the canvas."))...)
	UICanvasZoomMin     = NewFloat("ui.canvas.zoom_min", 0.25, ui(Desc("Minimum zoom", ""), Range(0.05, 1), StepOf(0.05), UnitOf("×"), IsAdvanced())...)
	UICanvasZoomMax     = NewFloat("ui.canvas.zoom_max", 2, ui(Desc("Maximum zoom", ""), Range(1, 8), StepOf(0.25), UnitOf("×"), IsAdvanced())...)
	UICanvasZoomStep    = NewFloat("ui.canvas.zoom_step", 1.2, ui(Desc("Zoom step", "Factor applied by the zoom buttons and shortcuts."), Range(1.05, 2), StepOf(0.05), UnitOf("×"), IsAdvanced())...)
	UICanvasFitPad      = NewFloat("ui.canvas.fit_padding", 0.25, ui(Desc("Fit padding", "Space left around the nodes when the view is reset."), Range(0, 1), StepOf(0.05), IsAdvanced())...)
	UICanvasViewportURL = NewBool("ui.canvas.viewport_in_url", true, ui(Desc("Viewport in the link", "Keep the zoom and position in the address bar, so a shared link opens the same view."))...)

	UISparkWindow = NewDuration("ui.canvas.sparkline_window", time.Minute, ui(Desc("Sparkline window", "How much history the node sparklines show."), Range(30000, 3600000), StepOf(30000), UnitOf("ms"))...)
	UISparkStroke = NewFloat("ui.canvas.sparkline_stroke", 1.6, ui(Desc("Sparkline line width", ""), Range(0.5, 4), StepOf(0.1), UnitOf("px"))...)
	UISparkSmooth = NewBool("ui.canvas.sparkline_smooth", true, ui(Desc("Smooth sparklines", "Draw sparklines as curves instead of straight segments."))...)

	UIWireWidth     = NewFloat("ui.canvas.wire.width", 4, ui(Desc("Wire width", ""), Range(1, 12), StepOf(0.5), UnitOf("px"))...)
	UIWirePhysics   = NewBool("ui.canvas.wire.physics", true, ui(Desc("Wire physics", "Wires behave like slack ropes. Off draws a static curve."))...)
	UIWireSlack     = NewFloat("ui.canvas.wire.slack", 1.12, ui(Desc("Wire slack", "Rope length relative to the distance between its ends."), Range(1, 2), StepOf(0.01), UnitOf("×"))...)
	UIWireGravity   = NewFloat("ui.canvas.wire.gravity", 900, ui(Desc("Wire gravity", "How strongly wires sag."), Range(0, 4000), StepOf(50), UnitOf("px/s²"), IsAdvanced())...)
	UIWireDamping   = NewFloat("ui.canvas.wire.damping", 0.06, ui(Desc("Wire damping", "Energy lost per step. Higher settles faster with less swing."), Range(0, 0.5), StepOf(0.005), IsAdvanced())...)
	UIWireStiffness = NewInt("ui.canvas.wire.stiffness", 12, ui(Desc("Wire stiffness", "Constraint iterations per step. Higher is less stretchy."), Range(1, 60), IsAdvanced())...)
	UIWireSegments  = NewInt("ui.canvas.wire.segments", 18, ui(Desc("Wire segments", "Points per rope."), Range(4, 64), IsAdvanced())...)
	UIWireSleep     = NewFloat("ui.canvas.wire.sleep", 0.02, ui(Desc("Wire sleep threshold", "Below this movement per frame a wire stops simulating."), Range(0.001, 1), StepOf(0.001), UnitOf("px"), IsAdvanced())...)
	UIBubbleRefresh = NewDuration("ui.canvas.bubble.refresh", time.Second, ui(Desc("Traffic bubble refresh", "How often the wire hover bubble updates its numbers."), Range(250, 10000), StepOf(250), UnitOf("ms"))...)
	UIBubbleFollow  = NewFloat("ui.canvas.bubble.follow", 0.2, ui(Desc("Traffic bubble smoothing", "How quickly the bubble catches up with the cursor. 1 is instant."), Range(0.02, 1), StepOf(0.01), IsAdvanced())...)

	// ---- layout ----
	UIPanelWidth = NewInt("ui.layout.panel_width", 440, ui(Desc("Service panel width", ""), Range(320, 900), UnitOf("px"))...)
	UIUIScale    = NewFloat("ui.layout.scale", 1, ui(Desc("Interface scale", "Scales text and controls."), Range(0.8, 1.4), StepOf(0.05), UnitOf("×"))...)
	UIRadius     = NewFloat("ui.layout.radius", 1, ui(Desc("Corner roundness", "Multiplies every corner radius."), Range(0, 2), StepOf(0.05), UnitOf("×"))...)

	// ---- colours (dark theme) ----
	UIColorNetIn      = NewColor("ui.color.net_in", "#b5e461", ui(Desc("Network in", "Sparklines, wire bubble and charts."))...)
	UIColorNetOut     = NewColor("ui.color.net_out", "#f2a65a", ui(Desc("Network out", ""))...)
	UIColorRAM        = NewColor("ui.color.ram", "#a372f6", ui(Desc("Memory", ""))...)
	UIColorSwap       = NewColor("ui.color.swap", "#2fae94", ui(Desc("Swap", "Memory that was moved to disk, on top of the memory in its chart."))...)
	UIColorCPU        = NewColor("ui.color.cpu", "#4d94f5", ui(Desc("CPU", ""))...)
	UIColorGPU        = NewColor("ui.color.gpu", "#f065c0", ui(Desc("GPU", "How busy a GPU is and how much of its memory is used."))...)
	UIColorCalls      = NewColor("ui.color.invocations", "#5ed37f", ui(Desc("Invocations", "Function invocation charts."))...)
	UIColorRequests   = NewColor("ui.color.requests", "#ffd43b", ui(Desc("Requests", "HTTP requests per second on function cards."))...)
	UIColorCallErrors = NewColor("ui.color.invocation_errors", "#f26b6b", ui(Desc("Failed invocations", ""))...)
	UIColorPreviewReq = NewColor("ui.color.preview_requests", "#b197fc", ui(Desc("Preview requests", "Requests to a static site's deployment previews, on its Metrics tab."))...)
	UIColorDiskRead   = NewColor("ui.color.disk_read", "#5ec8d8", ui(Desc("Disk read", "Disk I/O charts (sandboxes)."))...)
	UIColorDiskWrite  = NewColor("ui.color.disk_write", "#e879a6", ui(Desc("Disk write", ""))...)
	UIColorLive       = NewColor("ui.color.live", "#5ed37f", ui(Desc("Live / built", ""))...)
	UIColorBuilding   = NewColor("ui.color.building", "#8f86f7", ui(Desc("Building", ""))...)
	UIColorRestarting = NewColor("ui.color.restarting", "#f5c451", ui(Desc("Restarting", "A running service being restarted."))...)
	UIColorPaused     = NewColor("ui.color.paused", "#f5c451", ui(Desc("Paused", "A deployment stopped by hand until Resume."))...)
	UIColorQueued     = NewColor("ui.color.queued", "#ededed", ui(Desc("Queued", "A deployment waiting for its turn."))...)
	UIColorCrashed    = NewColor("ui.color.crashed", "#f26b6b", ui(Desc("Crashed / failed", ""))...)
	UIColorOld        = NewColor("ui.color.old", "#8b8b90", ui(Desc("Old / inactive", ""))...)
	UIColorSelected   = NewColor("ui.color.selected", "#ffffff", ui(Desc("Selected", ""))...)
	UIColorStaged     = NewColor("ui.color.staged", "#f5c451", ui(Desc("Staged change", "Highlight for resources with changes not yet deployed."))...)
	UIColorAccent     = NewColor("ui.color.accent", "#4d94f5", ui(Desc("Accent", "Focus rings, primary buttons and links."))...)

	// ---- live data ----
	UILiveReconnectMin = NewDuration("ui.live.reconnect_min", 500*time.Millisecond, ui(Desc("Reconnect first delay", "Wait before the first reconnect attempt; it doubles each time."), Range(100, 10000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UILiveReconnectMax = NewDuration("ui.live.reconnect_max", 15*time.Second, ui(Desc("Reconnect longest delay", ""), Range(1000, 120000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UILivePillDelay    = NewDuration("ui.live.pill_delay", 1200*time.Millisecond, ui(Desc("Reconnecting notice delay", "Short blips are hidden; the Reconnecting pill appears after this long."), Range(0, 10000), StepOf(100), UnitOf("ms"))...)
	UILiveLogBuffer    = NewInt("ui.live.log_buffer", 10000, ui(Desc("Log lines kept", "Per resource, in memory. Older lines are dropped."), Range(500, 200000), IsAdvanced())...)
	UILiveFlush        = NewEnum("ui.live.flush", "frame", []string{"frame", "100ms", "250ms"}, ui(Desc("Live update batching", "How often incoming events are applied to the screen."), IsAdvanced())...)

	// ---- metrics ----
	UIMetricsRange = NewEnum("ui.metrics.default_range", "1h", []string{"15m", "1h", "6h", "24h", "7d"}, ui(Desc("Default chart range", ""))...)

	// ---- palette and shortcuts ----
	UIPaletteSettings = NewInt("ui.palette.settings_limit", 12, ui(Desc("Settings in search", "How many matching settings the palette lists; the Settings screen's search shows them all."), Range(1, 100))...)
	UIPaletteRecent   = NewInt("ui.palette.recent", 6, ui(Desc("Recent commands", "How many recent commands the palette lists first."), Range(0, 20))...)
	UISequenceWindow  = NewDuration("ui.shortcuts.sequence_window", 1200*time.Millisecond, ui(Desc("Two-key shortcut window", "Time allowed between the keys of a two-key shortcut like G then C."), Range(300, 5000), StepOf(100), UnitOf("ms"), IsAdvanced())...)
	UIShortcutsOn     = NewBool("ui.shortcuts.enabled", true, ui(Desc("Single-key shortcuts", "Shortcuts without a modifier (like R to redeploy) and double taps (like Alt Alt). Turn off if they get in your way."))...)

	// ---- dangerous ----
	UIConfirmSkip = NewBool("ui.danger.skip_confirm", false, ui(Desc("Skip confirmations", "Dangerous actions run without asking. Not recommended."), IsDangerous())...)
)
