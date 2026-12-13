package config

// The "Add" picker on the canvas (web/src/canvas/AddServiceDialog.tsx and
// web/src/canvas/add/). After changing this file run `bun run gen:settings` in web/.

var (
	UIAddWidth      = NewInt("ui.add.width", 600, ui(Desc("Add dialog width", "Width of the Add picker."), Range(440, 960), UnitOf("px"), IsAdvanced())...)
	UIAddHeight     = NewInt("ui.add.height", 420, ui(Desc("Add dialog height", "Fixed height of the Add picker's body, so moving between steps never resizes it."), Range(300, 800), UnitOf("px"), IsAdvanced())...)
	UIAddPasteJump  = NewBool("ui.add.paste_jump", true, ui(Desc("Jump on paste", "Pasting a repository URL, an image, a docker run command or Compose YAML into the Add picker opens the matching form, filled in."))...)
	UIAddRemember   = NewBool("ui.add.remember_last", true, ui(Desc("Remember the last type", "The Add picker starts on the type you used last."))...)
	UIAddOpenAfter  = NewBool("ui.add.open_after", false, ui(Desc("Open after adding", "Open the service panel of a service you just added."))...)
	UIAddBranch     = NewString("ui.add.default_branch", "main", ui(Desc("Default branch", "Branch filled in for a repository when its URL doesn't name one."))...)
	UIAddTag        = NewString("ui.add.default_tag", "latest", ui(Desc("Default image tag", "Tag used for an image when none is given."))...)
	UIAddMaxCompose = NewInt("ui.add.compose_max_services", 40, ui(Desc("Compose import limit", "Most services one Compose import may add at once."), Range(1, 200), IsAdvanced())...)

	UIAddPostgres = NewString("ui.add.versions.postgres", "17, 16, 15, 14", ui(Desc("PostgreSQL versions", "Versions offered when adding PostgreSQL, newest first; the first is the default."), IsAdvanced())...)
	UIAddRedis    = NewString("ui.add.versions.redis", "8, 7.4, 7.2", ui(Desc("Redis versions", "Versions offered when adding Redis, newest first; the first is the default."), IsAdvanced())...)
	UIAddMySQL    = NewString("ui.add.versions.mysql", "8.4, 8.0, 9", ui(Desc("MySQL versions", "Versions offered when adding MySQL; the first is the default."), IsAdvanced())...)
	UIAddMariaDB  = NewString("ui.add.versions.mariadb", "11.8, 11.4, 10.11", ui(Desc("MariaDB versions", "Versions offered when adding MariaDB, newest first; the first is the default."), IsAdvanced())...)
	UIAddVolSizes = NewString("ui.add.volume_sizes", "1, 5, 10, 25, 50, 100", ui(Desc("Volume sizes", "Sizes offered when adding or growing a volume, in GiB."), IsAdvanced())...)
	UIAddVolSize  = NewFloat("ui.add.volume_size", 5, ui(Desc("New volume size", "Size of a new volume until you pick another."), Range(0.25, 2048), StepOf(0.25), UnitOf("GiB"))...)
	UIAddMongo    = NewString("ui.add.versions.mongo", "8.0, 7.0, 6.0", ui(Desc("MongoDB versions", "Versions offered when adding MongoDB, newest first; the first is the default."), IsAdvanced())...)
)
