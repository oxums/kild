package config

// Canvas groups (D152): coloured boxes that gather cards on the canvas. After
// changing this file run `bun run gen:settings` in web/.

var (
	UIGroupColors     = NewString("ui.canvas.group.colors", "Blue #6E8BFF, Violet #A78BFA, Pink #F472B6, Red #FF6B6B, Orange #FF9F43, Amber #FFC94D, Green #4ADE80, Teal #2DD4BF, Sky #4CC2FF, Grey #9CA3AF", ui(Desc("Group colours", "Swatches in a group's Colour menu, as \"Name #hex\" separated by commas. The first is the colour of a new group."), IsAdvanced())...)
	UIGroupFill       = NewFloat("ui.canvas.group.fill_opacity", 0.02, ui(Desc("Group fill strength", "How much of the group's colour fills the box. Cards and wires stay readable above it."), Range(0, 0.5), StepOf(0.01), IsAdvanced())...)
	UIGroupBorder     = NewFloat("ui.canvas.group.border_opacity", 0.18, ui(Desc("Group border strength", "How much of the group's colour the outline takes."), Range(0, 1), StepOf(0.01), IsAdvanced())...)
	UIGroupWidth      = NewInt("ui.canvas.group.width", 560, ui(Desc("New group width", "Size of an empty group added from the canvas menu. Drag an edge or corner to resize it."), Range(160, 4000), UnitOf("px"))...)
	UIGroupHeight     = NewInt("ui.canvas.group.height", 360, ui(Desc("New group height", ""), Range(100, 4000), UnitOf("px"))...)
	UIGroupMinWidth   = NewInt("ui.canvas.group.min_width", 200, ui(Desc("Smallest group width", "Resizing stops here."), Range(80, 2000), UnitOf("px"), IsAdvanced())...)
	UIGroupMinHeight  = NewInt("ui.canvas.group.min_height", 120, ui(Desc("Smallest group height", ""), Range(60, 2000), UnitOf("px"), IsAdvanced())...)
	UIGroupPadding    = NewInt("ui.canvas.group.padding", 20, ui(Desc("Group padding", "Space around the cards when a group is fitted to a selection. The header adds its height on top."), Range(0, 400), UnitOf("px"))...)
	UIGroupHug        = NewInt("ui.canvas.group.hug", 100, ui(Desc("Even group margins", "An edge of a group that is off from an even margin around its cards by this much or less stands at the padding. 0 keeps every box exactly as it was drawn."), Range(0, 1000), UnitOf("px"))...)
	UIGroupHeader     = NewInt("ui.canvas.group.header_height", 28, ui(Desc("Group header height", "Space for a group's title when it is fitted to its cards, on top of the padding."), Range(24, 120), UnitOf("px"), IsAdvanced())...)
	UIGroupHandle     = NewInt("ui.canvas.group.handle_size", 10, ui(Desc("Group resize edge", "How far from a group's edge, on screen, a drag resizes it."), Range(4, 32), UnitOf("px"), IsAdvanced())...)
	UIGroupDragBody   = NewBool("ui.canvas.group.drag_body", true, ui(Desc("Drag groups by their body", "A drag anywhere in a group moves it with its cards. Off: only the header moves it, and dragging inside the box pans or selects like the empty canvas."))...)
	UIGroupKeyGroup   = NewString("ui.canvas.keys.group", "mod+g", ui(Desc("Group selection shortcut", "Puts the selected cards in a new group fitted around them. Empty turns it off."), IsAdvanced())...)
	UIGroupKeyUngroup = NewString("ui.canvas.keys.ungroup", "mod+shift+g", ui(Desc("Ungroup shortcut", "Removes the selected group's box and selects its cards. Empty turns it off."), IsAdvanced())...)
)
