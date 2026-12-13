package config

// Wire and brand colour settings (agent U2 sub-agent). A service's brand colour
// is taken from its icon (emoji pixels, known SVGL brand, uploaded image) and
// colours the ends of its wires. After changing this file run
// `bun run gen:settings` in web/.

var (
	UIWireColourMode = NewEnum("ui.canvas.wire.colour_mode", "brand", []string{"brand", "neutral"}, ui(Desc("Wire colours", "Brand fades each wire between its services' icon colours. Neutral keeps every wire grey."))...)

	UIBrandMinLight  = NewFloat("ui.canvas.brand.min_lightness", 0.62, ui(Desc("Brand colour minimum lightness", "Darker brand colours are lifted to this OKLCH lightness so they read on the dark canvas."), Range(0, 1), StepOf(0.01), IsAdvanced())...)
	UIBrandMaxLight  = NewFloat("ui.canvas.brand.max_lightness", 0.86, ui(Desc("Brand colour maximum lightness", "Lighter brand colours are dimmed to this OKLCH lightness so they don't glare."), Range(0, 1), StepOf(0.01), IsAdvanced())...)
	UIBrandMaxChroma = NewFloat("ui.canvas.brand.max_chroma", 0.19, ui(Desc("Brand colour maximum vividness", "OKLCH chroma cap for brand colours. Lower is calmer."), Range(0, 0.37), StepOf(0.01), IsAdvanced())...)
	UIBrandSample    = NewInt("ui.canvas.brand.sample_size", 32, ui(Desc("Icon colour sample size", "Size an emoji or uploaded image is drawn at to find its colour. Larger is slower and rarely better."), Range(8, 128), UnitOf("px"), IsAdvanced())...)
	UIBrandPresets   = NewString("ui.canvas.brand.presets", "Red #FF6B6B, Orange #FF9F43, Amber #FFC94D, Lime #A3E35F, Green #4ADE80, Teal #2DD4BF, Sky #4CC2FF, Blue #6E8BFF, Violet #A78BFA, Pink #F472B6", ui(Desc("Colour presets", "Swatches in a service's Colour menu, as \"Name #hex\" separated by commas."), IsAdvanced())...)
)
