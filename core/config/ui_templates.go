package config

import "time"

// Templates in the dashboard (web/src/templates/): quick-add databases, the
// gallery, Compose and .env import, connecting a service to a database.
// After changing this file run `bun run gen:settings` in web/.

var (
	UITemplatesPreviewDebounce = NewDuration("ui.templates.preview_debounce", 350*time.Millisecond, ui(Desc("Template preview delay", "After you stop typing in a template form or a pasted Compose file, wait this long before asking the server for the preview."), Range(0, 3000), StepOf(25), UnitOf("ms"), IsAdvanced())...)
	UITemplatesCategories      = NewString("ui.templates.categories", "database, starter, tool", ui(Desc("Gallery categories", "Category chips of the template gallery, in this order. Categories not listed follow, alphabetically."), IsAdvanced())...)
	UITemplatesColumns         = NewInt("ui.templates.columns", 2, ui(Desc("Gallery columns", "Template cards per row in the gallery."), Range(1, 4), IsAdvanced())...)
	UITemplatesFormColumns     = NewInt("ui.templates.form_columns", 2, ui(Desc("Template form columns", "Short fields of a template form sit side by side in two columns; toggles, long hints and wide choices always take the full width. 1 stacks every field."), Range(1, 2), IsAdvanced())...)
	UITemplatesListStale       = NewDuration("ui.templates.list_stale", 5*time.Minute, ui(Desc("Gallery refresh", "How long the gallery is reused before it is fetched again."), Range(0, 3600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UITemplatesStarters        = NewString("ui.templates.starters", "redis, postgres", ui(Desc("Empty canvas starters", "Template ids offered as one-click buttons on an empty canvas, comma-separated."), IsAdvanced())...)
	UITemplatesConnectSelected = NewBool("ui.templates.connect_selected", true, ui(Desc("Connect to the selected service", "When adding a database with a service selected, fill that service into Connect to."), IsAdvanced())...)
	UITemplatesSecretNames     = NewString("ui.templates.secret_names", "PASSWORD, PASSWD, PASS, SECRET, TOKEN, KEY, PRIVATE, CREDENTIAL, AUTH, SALT, DSN, CERT", ui(Desc("Secret-looking names", "Words that mark a variable as secret when importing a .env: those rows start sealed. Comma-separated, matched as parts of the name."), IsAdvanced())...)
	UITemplatesEnvMaxKiB       = NewInt("ui.templates.env_max_kib", 1024, ui(Desc("Largest .env file", "Biggest .env or Compose file you can drop or paste for an import."), Range(1, 1024), UnitOf("KiB"), IsAdvanced())...)
	UITemplatesOptionsStale    = NewDuration("ui.templates.options_stale", 10*time.Minute, ui(Desc("Fetched options refresh", "How long the options a template fetches (Minecraft versions…) are reused in the form before they are asked for again. The server caches them too (templates.sources.cache_ttl)."), Range(0, 3600000), StepOf(1000), UnitOf("ms"), IsAdvanced())...)
	UITemplatesOverwrite       = NewBool("ui.templates.env_overwrite", false, ui(Desc("Overwrite on .env import", "Start the .env import with Overwrite on, replacing variables that already exist."), IsAdvanced())...)
)
