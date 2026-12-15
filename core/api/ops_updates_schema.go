package api

// The Updates group of the service and database settings forms (core/autoupdate's
// Settings). "Project default" values inherit autoupdate.default.* (config, per
// project or environment), the way Renovate's packageRules layer over defaults.

import "encoding/json"

var updatesGroup = x{"icon": "refresh-ccw-dot", "description": "Pick up new versions of the image or template: notify, stage for review or apply, with a window, a backup first and rollback.", "docs": docs + "#image-updates", "order": 9}

var updatesOn = x{"imageUpdates": []string{"default", "notify", "stage", "auto"}}

var updatesProps = map[string]any{
	"imageUpdates": x{"x-kild-impact": "none", "type": "string", "title": "Updates", "enum": []string{"default", "off", "notify", "stage", "auto"}, "default": "default", "x-ui": x{"widget": "richselect", "group": "Updates", "order": 1, "options": []x{
		opt("default", "Project default", "Use the project's setting (autoupdate.default.mode; off unless changed).", "Default", "accent", docs+"#image-updates", "folder-cog"),
		opt("off", "Off", "Keep the version it was deployed with until you change it.", "", "", docs+"#image-updates", "circle-off"),
		opt("notify", "Notify", "Say when a new version is out.", "", "", docs+"#image-updates", "bell"),
		opt("stage", "Stage for review", "Stage the new version as a changeset (or pull a new digest ahead) for one-click apply.", "", "", docs+"#image-updates", "package-check"),
		opt("auto", "Apply automatically", "Apply new versions, watch them through a soak period, roll back if they fail.", "", "", docs+"#image-updates", "rocket"),
	}}},
	"imageUpdateSource": x{"x-kild-impact": "none", "type": "string", "title": "Source", "enum": []string{"image", "template"}, "default": "image", "x-ui": x{"widget": "segmented", "group": "Updates", "order": 2, "showIf": updatesOn,
		"help": "Image: the registry's tags. Template: the version Kild's template recommends now (services added from a template)."}},
	"imageUpdateTrack": x{"x-kild-impact": "none", "type": "string", "title": "Track", "enum": []string{"default", "digest", "patch", "minor", "major", "pattern"}, "default": "default", "x-ui": x{"widget": "richselect", "group": "Updates", "order": 3, "showIf": updatesOn, "options": []x{
		opt("default", "Project default", "autoupdate.default.track (digest unless changed).", "Default", "accent"),
		opt("digest", "Digest", "Same tag, a rebuilt image behind it (latest, 17)."),
		opt("patch", "Patch", "1.2.3 → 1.2.9. Keeps the tag's precision and suffix (-alpine)."),
		opt("minor", "Minor", "1.2.3 → 1.9.0."),
		opt("major", "Major", "Any newer version.", "", "warn"),
		opt("pattern", "Tag pattern", "The newest tag matching a regular expression."),
	}}},
	"imageUpdatePattern": x{"x-kild-impact": "none", "type": "string", "title": "Tag pattern", "maxLength": 500, "x-ui": x{"widget": "code", "placeholder": `^main-(?P<version>\d+)$`, "group": "Updates", "order": 4, "showIf": x{"imageUpdateTrack": "pattern"},
		"help": "A regular expression; a (?P<version>…) group picks the part to compare, numbers numerically."}},
	"imageUpdateSchedule":     x{"x-kild-impact": "none", "type": "string", "title": "Check schedule", "description": "When to check (UTC). Empty: every autoupdate.interval (6 h).", "x-ui": x{"widget": "cron", "placeholder": "0 4 * * *", "group": "Updates", "order": 5, "showIf": updatesOn}},
	"imageUpdateWindow":       x{"x-kild-impact": "none", "type": "string", "title": "Maintenance window", "description": "When the window opens (UTC). Automatic updates deploy only inside it. Empty: the project default (autoupdate.default.window), else any time.", "x-ui": x{"widget": "cron", "placeholder": "0 3 * * 0", "group": "Updates", "order": 6, "showIf": x{"imageUpdates": []string{"default", "auto"}}}},
	"imageUpdateWindowLength": x{"x-kild-impact": "none", "type": "integer", "title": "Window length", "minimum": 0, "maximum": 10080, "x-ui": x{"unit": "min", "placeholder": "120", "group": "Updates", "order": 7, "showIf": x{"imageUpdateWindow": true}, "help": "Empty: autoupdate.default.window_length (2 hours)."}},
	"imageUpdateBefore": x{"x-kild-impact": "none", "type": "string", "title": "Before updating", "enum": []string{"default", "none", "snapshot", "backup", "both"}, "default": "default", "x-ui": x{"widget": "richselect", "group": "Updates", "order": 8, "showIf": updatesOn, "options": []x{
		opt("default", "Project default", "autoupdate.default.before (nothing unless changed).", "Default", "accent"),
		opt("none", "Nothing", "Update straight away."),
		opt("snapshot", "Volume snapshot", "Instant, copy-on-write (needs v/btrfs or v/zfs)."),
		opt("backup", "Backup", "A full backup to the backup destination; the update waits for it."),
		opt("both", "Both", "Snapshot and backup.", "Safest", "live"),
	}}},
	"imageUpdateSoak":     x{"x-kild-impact": "none", "type": "integer", "title": "Soak time", "description": "How long a new version must stay healthy before the update counts. 0: autoupdate.soak.", "default": 300, "minimum": 0, "maximum": 86400, "x-ui": x{"unit": "s", "group": "Updates", "order": 9, "showIf": updatesOn}},
	"imageUpdateRollback": x{"x-kild-impact": "none", "type": "boolean", "title": "Roll back on failure", "description": "If the new version crashes during the soak time, redeploy the previous one and skip that version.", "default": true, "x-ui": x{"group": "Updates", "order": 10, "showIf": updatesOn}},
	"imageUpdateRestore":  x{"x-kild-impact": "none", "type": "boolean", "title": "Also restore the data", "description": "On failure, also restore what was saved before updating: backups restore through the backup pipeline (you swap them in); snapshots wait for you on the Updates screen.", "default": false, "x-ui": x{"group": "Updates", "order": 11, "showIf": x{"imageUpdateRollback": true}}},
	"imageUpdateSkip":     x{"x-kild-impact": "none", "type": "string", "title": "Skip versions", "maxLength": 2000, "x-ui": x{"placeholder": "2.*, 1.27.0, *-rc*", "group": "Updates", "order": 12, "showIf": updatesOn, "help": "Never applied automatically. Comma separated; globs work. The project's autoupdate.default.skip adds to it."}},
}

// withUpdates adds the Updates group and properties to a kind's schema.
func withUpdates(raw json.RawMessage) json.RawMessage {
	var sc map[string]any
	if err := json.Unmarshal(raw, &sc); err != nil {
		panic(err)
	}
	ui, _ := sc["x-ui"].(map[string]any)
	groups, _ := ui["groups"].(map[string]any)
	groups["Updates"] = updatesGroup
	props, _ := sc["properties"].(map[string]any)
	for k, v := range updatesProps {
		props[k] = v
	}
	return mustJSON(sc)
}

// Runs after the package's variables: the schemas exist by then.
func init() {
	serviceSchema = withUpdates(serviceSchema)
	databaseSchema = withUpdates(databaseSchema)
}
