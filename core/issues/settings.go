package issues

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// onByDefault is the owner's question Q8 (docs/36): errors are grouped from
// the start, because it needs no setup, sends nothing anywhere and reads only
// lines Kild already keeps. This one line turns that around.
const onByDefault = true

var (
	section = config.GroupOf("Errors")
	inst    = config.In(config.ScopeInstance)

	SetEnabled = config.NewBool("issues.enabled", onByDefault, inst, section,
		config.Desc("Group errors", "Find stack traces and errors in the logs, group the same ones into one entry on the Errors page and count them. Off: no log line is looked at, and what was found stays until you delete it."))
	SetProject = config.NewBool("issues.project", true, config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), section,
		config.Desc("Group errors of this project", "Off for a project or an environment: its errors are not grouped. Needs issues.enabled."))
	SetQueue = config.NewInt("issues.queue.max", 20_000, inst, section, config.IsAdvanced(), config.Range(100, 1_000_000), config.UnitOf("lines"),
		config.Desc("Lines waiting to be read for errors", "Reading for errors never holds up the logs: lines wait here, and when it is full the oldest are skipped and counted on the Errors page. The log itself always keeps them."))
	SetQueueBytes = config.NewInt("issues.queue.max_bytes", 32<<20, inst, section, config.IsAdvanced(), config.Range(1<<20, 1<<30), config.UnitOf("bytes"),
		config.Desc("Memory for lines waiting to be read", "The most the waiting lines may hold, and the most all unfinished stack traces may hold together."))
	SetWait = config.NewDuration("issues.join.wait", 2*time.Second, inst, section, config.IsAdvanced(), config.Range(200, 60_000), config.UnitOf("ms"),
		config.Desc("Wait for the rest of a stack trace", "A stack trace is complete when its stream printed nothing more for this long, or printed a line that does not belong to it."))
	SetJoinLines = config.NewInt("issues.join.max_lines", 500, inst, section, config.IsAdvanced(), config.Range(20, 10_000), config.UnitOf("lines"),
		config.Desc("Longest stack trace", "Of a longer one the first three quarters and the last lines are kept, and the middle is left out."))
	SetJoinBytes = config.NewInt("issues.join.max_bytes", 64<<10, inst, section, config.IsAdvanced(), config.Range(4<<10, 4<<20), config.UnitOf("bytes"),
		config.Desc("Largest stack trace", "The same limit in bytes."))
	SetMessageLines = config.NewInt("issues.join.message_lines", 25, inst, section, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("lines"),
		config.Desc("Lines of an error message", "How many lines may stand between the first line of an error and its first stack frame. Longer messages lose their stack trace."))
	SetFrames = config.NewInt("issues.frames", 5, inst, section, config.IsAdvanced(), config.Range(1, 50),
		config.Desc("Stack frames that tell errors apart", "Errors of one type whose topmost frames in your own code are the same are one entry. More frames: more, finer entries. Changing it makes new entries for errors seen from then on."))
	SetExclude = config.NewString("issues.in_app.exclude", "", config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject), section,
		config.Desc("Code that is not yours", "Parts of file paths or function names, separated by commas, * for anything: for example src/generated/, com.acme.shared. Such frames are folded and do not tell errors apart. Dependencies and language runtimes are known already."))
	SetInclude = config.NewString("issues.in_app.include", "", config.ClientVisible(), config.In(config.ScopeWorkspace, config.ScopeProject), section,
		config.Desc("Code that is yours after all", "The same, for frames Kild takes for a library: for example node_modules/@acme/. Wins over the setting above."))
	SetLevels = config.NewString("issues.levels", "error,fatal", inst, section,
		config.Desc("Levels of messages that count", "Log messages without a stack trace count as errors when they state one of these levels: fatal, error, warn (separated by commas). Errors with a stack trace always count. Empty: only those."),
		config.CheckedBy(func(s string) error { _, err := parseLevels(s); return err }))
	SetNewMax = config.NewInt("issues.new.max_per_hour", 100, inst, section, config.Range(1, 10_000),
		config.Desc("New errors per service and hour", "Past this, new kinds of errors are counted in one entry called Other errors, so that messages that never repeat cannot fill the list."))
	SetKeep = config.NewInt("issues.events.keep", 50, inst, section, config.Range(1, 1000),
		config.Desc("Occurrences kept per error", "How many of the newest occurrences keep their text. All of them are counted."))
	SetEventBytes = config.NewInt("issues.events.max_bytes", 16<<10, inst, section, config.IsAdvanced(), config.Range(1<<10, 1<<20), config.UnitOf("bytes"),
		config.Desc("Text kept per occurrence", "A longer stack trace is cut in the middle. The whole one is in the logs."))
	SetRetention = config.NewDuration("issues.retention", 90*24*time.Hour, inst, section, config.Range(3_600_000, 3650*24*3_600_000), config.UnitOf("ms"),
		config.Desc("Keep errors for", "An error that was not seen for this long is deleted with its occurrences."))
	SetFlush = config.NewDuration("issues.flush.interval", 5*time.Second, inst, section, config.IsAdvanced(), config.Range(200, 600_000), config.UnitOf("ms"),
		config.Desc("Save errors every", "What was found is written in one go this often. A crash of Kild loses at most this much counting."))
	SetSpikeMin = config.NewInt("issues.spike.min", 50, inst, section, config.Range(1, 1_000_000),
		config.Desc("Suddenly frequent: at least", "An error is suddenly frequent when it occurs at least this often in ten minutes…"))
	SetSpikeFactor = config.NewInt("issues.spike.factor", 10, inst, section, config.Range(2, 10_000),
		config.Desc("Suddenly frequent: times the usual", "…and this many times as often as in its usual hour, over the last seven days."))
	SetSpikeAgain = config.NewDuration("issues.spike.again", 24*time.Hour, inst, section, config.IsAdvanced(), config.Range(600_000, 30*24*3_600_000), config.UnitOf("ms"),
		config.Desc("Say again after", "An error that stays frequent is not announced again before this time has passed."))
	SetMax = config.NewInt("issues.max", 5000, inst, section, config.IsAdvanced(), config.Range(100, 1_000_000),
		config.Desc("Errors per project", "The most entries a project keeps. Past it the resolved ones go first, then those not seen for the longest time."))
	SetAlerts = config.NewInt("issues.alerts.max_per_hour", 20, inst, section, config.Range(1, 1000),
		config.Desc("Notifications per service and hour", "Past this, new and returning errors of a service are listed but no longer announced until the hour is over."))
)

// batchMax bounds what waits in memory for the next save: past it, it is saved at once.
const (
	batchMax      = 1000
	batchBytesMax = 16 << 20
)

// saveTimeout ends a save that hangs. Tests have more: with the race detector on a busy machine 1000 errors take longer.
var saveTimeout = 30 * time.Second
