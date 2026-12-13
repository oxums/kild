// The bucket and snapshot UI's settings (ui.buckets.*, ui.snapshots.undo_window)
// are declared in Go (core/config/ui_buckets.go) and read through the settings
// store like every other ui.* value; these names just keep call sites short.
export { getSetting as bucketSetting, useSetting as useBucketSetting } from "@/settings/store";
