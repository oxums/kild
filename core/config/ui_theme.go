package config

import "time"

// Themes, canvas notes and architecture export (P2b, agent ui). After changing
// this file run `bun run gen:settings` in web/.
//
// Themes follow the no-flash pattern (an inline head script applies the cached
// choice before first paint; see web/index.html) and the View Transitions
// circular reveal for switching (see web/src/theme/theme.ts).

var (
	// ---- theme ----
	UIThemeMode           = NewEnum("ui.theme.mode", "dark", []string{"system", "dark", "light", "hc"}, ui(Desc("Theme", "Dark, light or high contrast, or follow the system's appearance."))...)
	UIThemeDark           = NewEnum("ui.theme.dark", "kild", []string{"kild", "oled", "nord", "dracula", "tokyo-night", "catppuccin-mocha", "catppuccin-macchiato", "catppuccin-frappe", "gruvbox-dark", "rose-pine", "solarized-dark", "one-dark", "everforest-dark", "kanagawa", "espresso"}, ui(Desc("Dark theme", "The palette of the dark appearance, also the one \"Match system\" uses when the system is dark. Kild is tinted by the theme colour; the others are open palettes (web/src/styles/palettes.css)."))...)
	UIThemeLight          = NewEnum("ui.theme.light", "kild", []string{"kild", "paper", "crema", "catppuccin-latte", "gruvbox-light", "rose-pine-dawn", "solarized-light", "everforest-light"}, ui(Desc("Light theme", "The palette of the light appearance, also the one \"Match system\" uses when the system is light."))...)
	UIThemeColor          = NewEnum("ui.theme.color", "grey", []string{"grey", "blue", "aqua", "green", "viridian", "citron", "orange", "apricot", "rose", "pink", "fuchsia", "violet", "custom"}, ui(Desc("Theme colour", "Tints surfaces, lines and the accent of the Kild palette from one colour, in dark and light, like Chrome's colour themes. Grey is the untinted look. Named palettes bring their own colours."))...)
	UIThemeCustomColor    = NewColor("ui.theme.custom_color", "#4d94f5", ui(Desc("Custom theme colour", "The colour the Kild palette is tinted from when the theme colour is Custom."))...)
	UIThemeSystemContrast = NewBool("ui.theme.system_contrast", true, ui(Desc("Follow the system's contrast setting", "With the theme set to match the system, an \"Increase contrast\" system setting picks the high-contrast theme."))...)
	UIThemeTransition     = NewEnum("ui.theme.transition", "reveal", []string{"reveal", "fade", "none"}, ui(Desc("Theme switch animation", "Reveal grows the new theme in a circle from where you switched it; fade crossfades; none switches at once. Reduced motion always switches at once."), IsAdvanced())...)
	UIThemeDuration       = NewDuration("ui.theme.transition_duration", 480*time.Millisecond, ui(Desc("Theme switch duration", ""), Range(0, 3000), StepOf(10), UnitOf("ms"), IsAdvanced())...)
	UIThemeLightStateMix  = NewFloat("ui.theme.light.color_strength", 0.72, ui(Desc("Light theme colour depth", "Metric and state colours are darkened for the light theme so they read on white: 1 keeps your colour as it is, lower is darker."), Range(0.3, 1), StepOf(0.01), IsAdvanced())...)
	UIThemeHCFocusColor   = NewColor("ui.theme.hc.focus_color", "#ffd60a", ui(Desc("High-contrast focus ring", "Colour of the keyboard focus ring in the high-contrast theme."))...)
	UIThemeHCFocusWidth   = NewFloat("ui.theme.hc.focus_width", 3, ui(Desc("High-contrast focus ring width", ""), Range(1, 6), StepOf(0.5), UnitOf("px"), IsAdvanced())...)
	UIBrandLightMinLight  = NewFloat("ui.canvas.brand.light_min_lightness", 0.42, ui(Desc("Brand colour minimum lightness (light theme)", "On the light canvas brand colours are kept between these OKLCH lightnesses so they read on white."), Range(0, 1), StepOf(0.01), IsAdvanced())...)
	UIBrandLightMaxLight  = NewFloat("ui.canvas.brand.light_max_lightness", 0.62, ui(Desc("Brand colour maximum lightness (light theme)", ""), Range(0, 1), StepOf(0.01), IsAdvanced())...)

	// ---- canvas notes ----
	UINoteWidth     = NewInt("ui.canvas.note.width", 220, ui(Desc("New note width", "Size of a note added to the canvas. Drag its corner to resize it."), Range(80, 1200), UnitOf("px"))...)
	UINoteHeight    = NewInt("ui.canvas.note.height", 150, ui(Desc("New note height", ""), Range(60, 1200), UnitOf("px"))...)
	UINoteMinWidth  = NewInt("ui.canvas.note.min_width", 120, ui(Desc("Smallest note width", "Resizing stops here."), Range(40, 600), UnitOf("px"), IsAdvanced())...)
	UINoteMinHeight = NewInt("ui.canvas.note.min_height", 64, ui(Desc("Smallest note height", ""), Range(32, 600), UnitOf("px"), IsAdvanced())...)
	UINoteColor     = NewEnum("ui.canvas.note.color", "yellow", []string{"yellow", "orange", "pink", "violet", "blue", "green", "grey"}, ui(Desc("New note colour", "Colours come from the theme's palette, so notes read in every theme."))...)
	UINoteFontSize  = NewFloat("ui.canvas.note.font_size", 13, ui(Desc("Note text size", ""), Range(9, 32), StepOf(0.5), UnitOf("px"))...)
	UINoteTilt      = NewFloat("ui.canvas.note.tilt", 0, ui(Desc("Note tilt", "A slight paper-like rotation for unselected notes, in degrees (each note leans its own way). 0 keeps them straight."), Range(0, 4), StepOf(0.1), UnitOf("°"))...)

	// ---- architecture export ----
	UIExportFormat   = NewEnum("ui.export.format", "png", []string{"png", "svg", "mermaid", "json"}, ui(Desc("Export format", "Default format in the Export architecture dialog."))...)
	UIExportTheme    = NewEnum("ui.export.theme", "current", []string{"current", "dark", "light", "hc"}, ui(Desc("Export theme", "Colours of exported images: the theme you use now, or a fixed one."))...)
	UIExportScale    = NewFloat("ui.export.scale", 2, ui(Desc("PNG scale", "Pixels per canvas unit in PNG exports. 2 is sharp on high-density screens."), Range(0.5, 6), StepOf(0.5), UnitOf("×"))...)
	UIExportPadding  = NewInt("ui.export.padding", 48, ui(Desc("Export margin", "Space around the diagram in exported images."), Range(0, 400), UnitOf("px"))...)
	UIExportBg       = NewBool("ui.export.background", true, ui(Desc("Export background", "Fill the image with the canvas colour. Off gives a transparent image."))...)
	UIExportNotes    = NewBool("ui.export.include_notes", true, ui(Desc("Include notes", "Notes on the canvas appear in exports."))...)
	UIExportPorts    = NewBool("ui.export.include_ports", true, ui(Desc("Include ports and URLs", "Each service shows its public address and its private one with the port."))...)
	UIExportVolumes  = NewBool("ui.export.include_volumes", true, ui(Desc("Include volumes", "Each service lists its volumes with their size."))...)
	UIExportPrivate  = NewBool("ui.export.include_private", true, ui(Desc("Include private wires", "Wires between services on the private network."))...)
	UIExportPublic   = NewBool("ui.export.include_public", true, ui(Desc("Include public entry", "An Internet node with an arrow to each service that has a public URL."))...)
	UIExportGrid     = NewBool("ui.export.grid", false, ui(Desc("Export grid", "Draw the canvas dot grid behind the diagram."))...)
	UIExportFetch    = NewDuration("ui.export.fetch_timeout", 8*time.Second, ui(Desc("Export icon wait", "How long an export waits for an icon or a font. An icon that does not come becomes a coloured tile with a letter."), Range(500, 60_000), StepOf(500), UnitOf("ms"), IsAdvanced())...)
	UIExportFontNote = NewString("ui.export.font", "Inter Variable, ui-sans-serif, system-ui, sans-serif", ui(Desc("Export font", "Font families of exported images, the first one available wins. Fonts of the dashboard are put into the file, so it looks the same everywhere."), IsAdvanced())...)
)
