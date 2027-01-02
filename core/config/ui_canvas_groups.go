package config

import "time"

// Canvas groups (D152): coloured boxes that gather cards on the canvas. After
// changing this file run `bun run gen:settings` in web/.

var (
	UIGroupColors     = NewString("ui.canvas.group.colors", "Blue #6E8BFF, Violet #A78BFA, Pink #F472B6, Red #FF6B6B, Orange #FF9F43, Amber #FFC94D, Green #4ADE80, Teal #2DD4BF, Sky #4CC2FF, Grey #9CA3AF", ui(Desc("Group colours", "Swatches in a group's Colour menu, as \"Name #hex\" separated by commas. The first is the colour of a new group."), IsAdvanced())...)
	UIGroupFill       = NewFloat("ui.canvas.group.fill_opacity", 0.15, ui(Desc("Group colour strength", "How much of its colour fills a group's folder."), Range(0, 0.6), StepOf(0.01), IsAdvanced())...)
	UIGroupHover      = NewFloat("ui.canvas.group.hover_opacity", 0.19, ui(Desc("Group colour strength under the pointer", ""), Range(0, 0.8), StepOf(0.01), IsAdvanced())...)
	UIGroupActive     = NewFloat("ui.canvas.group.active_opacity", 0.28, ui(Desc("Group colour strength while used", "A group that is selected, resized, or about to take a dragged card."), Range(0, 0.8), StepOf(0.01), IsAdvanced())...)
	UIGroupDropScale  = NewFloat("ui.canvas.group.drop_scale", 1.015, ui(Desc("Group swell", "How much a group grows while a dragged card is over it. 1 turns it off."), Range(1, 1.1), StepOf(0.005), UnitOf("×"), IsAdvanced())...)
	UIGroupMaxDots    = NewInt("ui.canvas.group.max_dots", 8, ui(Desc("State dots on a group", "One per service. With more services, those in trouble are shown first and the rest counted."), Range(0, 40), IsAdvanced())...)
	UIGroupMaxTiles   = NewInt("ui.canvas.group.max_tiles", 8, ui(Desc("Services shown in a closed group", "With more, those in trouble are shown first and the rest counted."), Range(1, 40), IsAdvanced())...)
	UIGroupTile       = NewInt("ui.canvas.group.tile_size", 44, ui(Desc("Size of a service in a closed group", ""), Range(28, 96), UnitOf("px"), IsAdvanced())...)
	UIGroupColumns    = NewInt("ui.canvas.group.tile_columns", 4, ui(Desc("Services in a row of a closed group", ""), Range(1, 12), IsAdvanced())...)
	UIGroupTitleGrow  = NewFloat("ui.canvas.group.title_grow", 2, ui(Desc("Group names when zoomed out", "A group's tab keeps its size on screen until it is this many times as large as the folder would have it."), Range(1, 6), StepOf(0.25), UnitOf("×"), IsAdvanced())...)
	UIGroupFoldTime   = NewDuration("ui.canvas.group.fold_time", 260*time.Millisecond, ui(Desc("Closing a group", "How long its cards fly into the folder. 0 turns the flight off."), Range(0, 2000), StepOf(20), UnitOf("ms"), IsAdvanced())...)
	UIMinimapGroups   = NewFloat("ui.canvas.minimap.group_opacity", 0.35, ui(Desc("Groups on the minimap", "How strong their colour is there. 0 hides them."), Range(0, 1), StepOf(0.05), IsAdvanced())...)
	UIGroupWidth      = NewInt("ui.canvas.group.width", 560, ui(Desc("New group width", "Size of an empty group added from the canvas menu. Drag an edge or corner to resize it."), Range(160, 4000), UnitOf("px"))...)
	UIGroupHeight     = NewInt("ui.canvas.group.height", 360, ui(Desc("New group height", ""), Range(100, 4000), UnitOf("px"))...)
	UIGroupMinWidth   = NewInt("ui.canvas.group.min_width", 200, ui(Desc("Smallest group width", "Resizing stops here."), Range(80, 2000), UnitOf("px"), IsAdvanced())...)
	UIGroupMinHeight  = NewInt("ui.canvas.group.min_height", 120, ui(Desc("Smallest group height", ""), Range(60, 2000), UnitOf("px"), IsAdvanced())...)
	UIGroupPadding    = NewInt("ui.canvas.group.padding", 12, ui(Desc("Group padding", "Space around the cards when a group is fitted to a selection. The header adds its height on top."), Range(0, 400), UnitOf("px"))...)
	UIGroupHug        = NewInt("ui.canvas.group.hug", 100, ui(Desc("Even group margins", "An edge of a group that is off from an even margin around its cards by this much or less stands at the padding. 0 keeps every box exactly as it was drawn."), Range(0, 1000), UnitOf("px"))...)
	UIGroupHeader     = NewInt("ui.canvas.group.header_height", 30, ui(Desc("Group tab height", "The tab with a group's name, on top of the padding."), Range(24, 120), UnitOf("px"), IsAdvanced())...)
	UIGroupHandle     = NewInt("ui.canvas.group.handle_size", 10, ui(Desc("Group resize edge", "How far from a group's edge, on screen, a drag resizes it."), Range(4, 32), UnitOf("px"), IsAdvanced())...)
	UIGroupDragBody   = NewBool("ui.canvas.group.drag_body", true, ui(Desc("Drag groups by their body", "A drag anywhere in a group moves it with its cards. Off: only the header moves it, and dragging inside the box pans or selects like the empty canvas."))...)
	UIGroupKeyGroup   = NewString("ui.canvas.keys.group", "mod+g", ui(Desc("Group selection shortcut", "Puts the selected cards in a new group fitted around them. Empty turns it off."), IsAdvanced())...)
	UIGroupKeyFold    = NewString("ui.canvas.keys.fold_group", "shift+f", ui(Desc("Close or open group shortcut", "Makes the selected group a small folder, and back. Empty turns it off."), IsAdvanced())...)
	UIGroupKeyUngroup = NewString("ui.canvas.keys.ungroup", "mod+shift+g", ui(Desc("Ungroup shortcut", "Removes the selected group's box and selects its cards. Empty turns it off."), IsAdvanced())...)
)
