package config

import "time"

// The "Add" picker on the canvas (web/src/canvas/AddServiceDialog.tsx and
// web/src/canvas/add/). After changing this file run `bun run gen:settings` in web/.

var (
	UIAddWidth      = NewInt("ui.add.width", 600, ui(Desc("Add dialog width", "Width of the Add picker."), Range(440, 960), UnitOf("px"), IsAdvanced())...)
	UIAddHeight     = NewInt("ui.add.height", 420, ui(Desc("Add dialog height", "Fixed height of the Add picker's body, so moving between steps never resizes it."), Range(300, 800), UnitOf("px"), IsAdvanced())...)
	UIAddPasteJump  = NewBool("ui.add.paste_jump", true, ui(Desc("Jump on paste", "Pasting a repository URL, an image, a docker run command or Compose YAML into the Add picker opens the matching form, filled in."))...)
	UIAddRemember   = NewBool("ui.add.remember_last", true, ui(Desc("Remember the last type", "The Add picker starts on the type you used last."))...)
	UIAddOpenAfter  = NewBool("ui.add.open_after", false, ui(Desc("Open after adding", "Open the service panel of a service you just added."))...)
	UIAddOpenCode   = NewBool("ui.add.open_function", true, ui(Desc("Open a new function's code", "Open the Code tab of a function you just added, also when Open after adding is off: writing it is what comes next."))...)
	UIAddBranch     = NewString("ui.add.default_branch", "", ui(Desc("Default branch", "Branch filled in for a repository when its URL doesn't name one. Empty: the repository's own default branch (its HEAD), looked up at each build."))...)
	UIAddPlanDelay  = NewDuration("ui.add.plan_delay", 600*time.Millisecond, ui(Desc("Build plan delay", "After you stop typing a repository, wait this long before detecting its build plan (it clones the repository)."), Range(0, 5000), StepOf(50), UnitOf("ms"), IsAdvanced())...)
	UIAddTag        = NewString("ui.add.default_tag", "latest", ui(Desc("Default image tag", "Tag used for an image when none is given."))...)
	UIUploadIgnore  = NewString("ui.upload.always_ignore", ".git, node_modules, .kild", ui(Desc("Always left out of uploads", "Folders never packed when you deploy a folder from the browser, at any depth, besides what .gitignore and .kildignore leave out. Comma-separated, as kild up."), IsAdvanced())...)
	UIAddMaxCompose = NewInt("ui.add.compose_max_services", 40, ui(Desc("Compose import limit", "Most services one Compose import may add at once."), Range(1, 200), IsAdvanced())...)

	UIAddPostgres = NewString("ui.add.versions.postgres", "17, 16, 15, 14", ui(Desc("PostgreSQL versions", "Versions offered when adding PostgreSQL, newest first; the first is the default."), IsAdvanced())...)
	UIAddRedis    = NewString("ui.add.versions.redis", "8, 7.4, 7.2", ui(Desc("Redis versions", "Versions offered when adding Redis, newest first; the first is the default."), IsAdvanced())...)
	UIAddMySQL    = NewString("ui.add.versions.mysql", "8.4, 8.0, 9", ui(Desc("MySQL versions", "Versions offered when adding MySQL; the first is the default."), IsAdvanced())...)
	UIAddMariaDB  = NewString("ui.add.versions.mariadb", "12.3, 11.8, 11.4, 10.11", ui(Desc("MariaDB versions", "Versions offered when adding MariaDB, newest first; the first is the default (12.3 and 11.8 are long-term support)."), IsAdvanced())...)
	UIAddVolSizes = NewString("ui.add.volume_sizes", "1, 5, 10, 25, 50, 100", ui(Desc("Volume sizes", "Sizes offered when adding or growing a volume, in GiB."), IsAdvanced())...)
	UIAddVolSize  = NewFloat("ui.add.volume_size", 5, ui(Desc("New volume size", "Size of a new volume until you pick another."), Range(0.25, 2048), StepOf(0.25), UnitOf("GiB"))...)
	UIAddGroupMax = NewFloat("ui.add.size_group_max", 50, ui(Desc("New size group max", "Max size of a new size group until you type another."), Range(0.25, 1<<20), StepOf(0.25), UnitOf("GiB"))...)
	UIAddVolMin   = NewFloat("ui.add.volume_size_min", 0.25, ui(Desc("Smallest custom volume size", "The least a custom volume size or a size group's max can be."), Range(0.01, 1024), StepOf(0.01), UnitOf("GiB"), IsAdvanced())...)
	UIAddVolMax   = NewFloat("ui.add.volume_size_max", 4096, ui(Desc("Largest custom volume size", "The most a custom volume size or a size group's max can be."), Range(1, 1<<20), StepOf(1), UnitOf("GiB"), IsAdvanced())...)
	UIAddMongo    = NewString("ui.add.versions.mongo", "9.0, 8.0, 7.0", ui(Desc("MongoDB versions", "Versions offered when adding MongoDB; the first is the default."), IsAdvanced())...)

	// Image tags as each project publishes them (Dragonfly and Qdrant prefix a v).
	UIAddCouchDB   = NewString("ui.add.versions.couchdb", "3.5, 3.4", ui(Desc("CouchDB versions", "couchdb image tags offered when adding CouchDB, newest first; the first is the default."), IsAdvanced())...)
	UIAddDragonfly = NewString("ui.add.versions.dragonfly", "v2.2.0, v2.0.9", ui(Desc("Dragonfly versions", "Dragonfly image tags offered when adding Dragonfly, newest first; the first is the default."), IsAdvanced())...)
	UIAddScyllaDB  = NewString("ui.add.versions.scylladb", "2026.1, 2026.4, 2025.1", ui(Desc("ScyllaDB versions", "scylladb/scylla tags offered when adding ScyllaDB; the first is the default (x.1 releases are long-term support)."), IsAdvanced())...)
	UIAddQdrant    = NewString("ui.add.versions.qdrant", "v1.20.3, v1.19.2", ui(Desc("Qdrant versions", "qdrant/qdrant tags offered when adding Qdrant, newest first; the first is the default."), IsAdvanced())...)
)
