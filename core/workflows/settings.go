package workflows

import (
	"time"

	"github.com/oxums/kild/core/config"
)

const (
	second = 1000 // ms
	minute = 60 * second
	hour   = 60 * minute
	day    = 24 * hour
)

var (
	section = config.GroupOf("Workflows")
	inst    = config.In(config.ScopeInstance)
	scoped  = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

	SetEnabled = config.NewBool("workflows.enabled", true, inst, section, config.ClientVisible(),
		config.Desc("Durable workflows", "Lets services and functions turn on Workflows. Off: nothing starts and nothing goes on; runs in progress wait until it is on again."))
	SetWorkers = config.NewInt("workflows.workers", 100, inst, section, config.Range(1, 4096),
		config.Desc("Workflow requests at once", "How many steps and functions Kild asks apps for at the same time, over all projects. Projects take turns, and one that has few goes first."))
	SetReserve = config.NewInt("workflows.workers.reserve", 20, inst, section, config.IsAdvanced(), config.Range(0, 90), config.UnitOf("%"), config.ZeroMeans("Nothing"),
		config.Desc("Kept for projects that have none", "This share of the requests at once is only for projects of which nothing runs, so that the long steps of one never hold up the first step of another."))
	SetMemory = config.NewInt("workflows.memory", 256<<20, inst, section, config.IsAdvanced(), config.Range(16<<20, 64<<30), config.UnitOf("bytes"),
		config.Desc("Memory for workflow requests", "The results of a run are in memory until its app has taken the request. Past this many bytes for all runs together, the next request waits. A quarter is kept for small ones."))
	SetConcurrency = config.NewInt("workflows.service.concurrency", 10, scoped, section, config.Range(1, 1024),
		config.Desc("Workflow requests per service", "How many steps and functions of one service run at the same time. Lower it when workflows take the place of visitors. A version that was replaced and is kept for its runs has as many again, in a process of its own."))
	SetTimeout = config.NewDuration("workflows.step.timeout", 5*time.Minute, scoped, section, config.Range(second, day), config.UnitOf("ms"),
		config.Desc("Time for a step", "A step that takes longer counts as failed and is tried again. A workflow or a step can ask for another time in the code, up to workflows.step.max_timeout."))
	SetMaxTimeout = config.NewDuration("workflows.step.max_timeout", time.Hour, scoped, section, config.Range(second, 7*day), config.UnitOf("ms"),
		config.Desc("Longest time a step may ask for", "Code that asks for more gets this much. A function gets at most what its runner allows (maxTimeoutMs in the runner's settings, 5 minutes for Deno and workerd)."))
	SetRetries = config.NewInt("workflows.step.retries", 5, scoped, section, config.Range(0, 100), config.ZeroMeans("Never"),
		config.Desc("Tries after the first", "How often a failed step is tried again before it fails for good. A workflow or a step can say otherwise in the code."))
	SetBackoff = config.NewDuration("workflows.step.backoff", 5*time.Second, scoped, section, config.Range(100, hour), config.UnitOf("ms"),
		config.Desc("Wait before the second try", "Doubled for every further try, with some chance so that failed steps do not come back together. With 5 tries after the first that covers about two minutes."))
	SetBackoffMax = config.NewDuration("workflows.step.backoff_max", time.Hour, scoped, section, config.IsAdvanced(), config.Range(second, 7*day), config.UnitOf("ms"),
		config.Desc("Longest wait between tries", "The doubling stops here."))
	SetMaxResult = config.NewInt("workflows.step.max_result", 1<<20, scoped, section, config.Range(1<<10, 64<<20), config.UnitOf("bytes"),
		config.Desc("Largest result", "For the result of a step or a workflow, and for the data of an event or a start. Larger things belong into a bucket, with their name as the result."))
	SetMaxError = config.NewInt("workflows.step.max_error", 16<<10, inst, section, config.IsAdvanced(), config.Range(256, 1<<20), config.UnitOf("bytes"),
		config.Desc("Text kept of an error", "Longer messages and stack traces are cut. The whole ones are in the logs."))
	SetKeepTries = config.NewInt("workflows.step.keep_tries", 20, inst, section, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Failed tries shown", "How many of a step's newest failed tries keep their time and error."))
	SetHeartbeat = config.NewDuration("workflows.step.heartbeat", 5*time.Second, inst, section, config.IsAdvanced(), config.Range(500, 5*minute), config.UnitOf("ms"),
		config.Desc("Sign of life of a long step", "The app sends one space this often while a step runs, so that nothing on the way closes a quiet connection. Bun does after 10 seconds."))
	SetListTimeout = config.NewDuration("workflows.list.timeout", 30*time.Second, inst, section, config.IsAdvanced(), config.Range(second, 10*minute), config.UnitOf("ms"),
		config.Desc("Time to list the workflows", "After a deployment Kild asks the app which workflows it has. No code of a workflow runs for that."))
	SetListTries = config.NewInt("workflows.list.tries", 14, inst, section, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Tries to list the workflows", "An app that does not answer yet is asked again, a second later at first and a minute later at most. 14 times take about ten minutes."))
	SetMaxWorkflows = config.NewInt("workflows.list.max", 500, inst, section, config.IsAdvanced(), config.Range(1, 10_000),
		config.Desc("Workflows per service", "An app that lists more keeps the ones it had before, and its page says why."))
	SetUndoRetries = config.NewInt("workflows.undo.retries", 10, scoped, section, config.Range(0, 100),
		config.Desc("Tries to undo a step", "After the first one, when a run is undone. After the last one the run stops, and a person has to look at it."))
	SetQueueBatch = config.NewInt("workflows.queue.batch", 10, scoped, section, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Messages taken at once", "From a queue that starts workflows. Their runs are stored together, and only then the messages leave the queue."))
	SetHookBody = config.NewInt("workflows.webhook.max_body", 1<<20, inst, section, config.Range(1<<10, 64<<20), config.UnitOf("bytes"),
		config.Desc("Largest webhook call", "With its headers. What is larger is refused. workflows.step.max_result holds too: the body is the data of the run."))
	SetHookRate = config.NewInt("workflows.webhook.rate", 50, scoped, section, config.Range(1, 100_000), config.UnitOf("/s"),
		config.Desc("Webhook calls per second", "For one address. Who sends more is told to come back in a moment."))
	SetHookOnce = config.NewInt("workflows.webhook.at_once", 64, inst, section, config.IsAdvanced(), config.Range(4, 10_000),
		config.Desc("Webhook calls at the same time", "Of all addresses together, and a quarter of it of one address: their bodies are in memory until their runs are stored. More of them wait, for workflows.webhook.read_timeout at most."))
	SetHookRead = config.NewDuration("workflows.webhook.read_timeout", 30*time.Second, inst, section, config.IsAdvanced(), config.Range(second, hour), config.UnitOf("ms"),
		config.Desc("Time for a webhook call to arrive", "A call that has not arrived as a whole within this time is refused, so that slow ones do not pile up."))
	SetHookTolerance = config.NewDuration("workflows.webhook.tolerance", 5*time.Minute, scoped, section, config.IsAdvanced(), config.Range(second, day), config.UnitOf("ms"),
		config.Desc("Age of a webhook call", "Stripe and Standard Webhooks sign the time too. A call that was signed longer ago than this, or as far in the future, is refused: somebody may have recorded it."))
	SetHookOverlap = config.NewDuration("workflows.webhook.secret_overlap", day*time.Millisecond, scoped, section, config.Range(0, 30*day), config.UnitOf("ms"), config.ZeroMeans("Not at all"),
		config.Desc("Keep the old webhook secret for", "After a new one is made, calls with the old one are still taken for this long, so that you can change it at the sender without losing any."))
	SetHookCalls = config.NewInt("workflows.webhook.calls_kept", 20, inst, section, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Last webhook calls shown", "For each address, since Kild was started. Only when a call came, how large it was and what became of it, never what was in it."))
	SetMaxTriggers = config.NewInt("workflows.list.max_triggers", 20, inst, section, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Triggers per workflow", "Events, schedules and queues that start one workflow."))
	SetConnect = config.NewDuration("workflows.connect.timeout", 10*time.Second, inst, section, config.IsAdvanced(), config.Range(100, 5*minute), config.UnitOf("ms"),
		config.Desc("Time to connect to an app", "An app that does not take the connection within this time cannot be reached right now. The same goes for a function whose slots are all taken for this long. It uses up no tries."))
	SetSend = config.NewDuration("workflows.send.timeout", time.Minute, inst, section, config.IsAdvanced(), config.Range(second, hour), config.UnitOf("ms"),
		config.Desc("Time to take a request", "An app that has not read the whole request within this time cannot be reached right now. It uses up no tries."))
	SetPatience = config.NewDuration("workflows.replay.patience", 5*time.Second, scoped, section, config.IsAdvanced(), config.Range(100, 10*minute), config.UnitOf("ms"),
		config.Desc("Wait for a known step", "When a workflow goes on, its code has to ask for the steps it already did. If one is not asked for within this time, the code has changed and the run stops. Raise it when code between the steps is slow."))
	SetMaxState = config.NewInt("workflows.run.max_state", 32<<20, scoped, section, config.Range(1<<20, 1<<30), config.UnitOf("bytes"),
		config.Desc("Largest run", "All results of one run together. They are sent with every request of the run."))
	SetMaxSteps = config.NewInt("workflows.run.max_steps", 1000, scoped, section, config.Range(1, 100_000),
		config.Desc("Steps per run", "A run that asks for more fails. Start other workflows from it for more."))
	SetMaxSleep = config.NewDuration("workflows.sleep.max", 365*24*time.Hour, scoped, section, config.Range(minute, 3650*day), config.UnitOf("ms"),
		config.Desc("Longest sleep", "Also the longest time to wait for an event."))
	SetMaxWaiting = config.NewInt("workflows.limit.max_waiting", 10_000, scoped, section, config.Range(1, 1_000_000),
		config.Desc("Runs waiting for their turn", "Per workflow with a limit. When so many wait, no new one starts from outside: who asks for it is told to come back later. Runs in progress can still start others. When so many runs of an app have not begun, its queues keep their messages."))
	SetKeysShown = config.NewInt("workflows.limit.keys_shown", 50, inst, section, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Keys shown in a line", "Who waits for whom is listed for this many values, such as customers, those with the most waiting runs first."))
	SetMaxDepth = config.NewInt("workflows.depth.max", 20, inst, section, config.IsAdvanced(), config.Range(1, 1000),
		config.Desc("Workflows started by workflows", "How long a chain of runs may get in which each started the next. It ends a workflow that starts itself."))
	SetOnGone = config.NewEnum("workflows.versions.on_gone", "stop", []string{"stop", "move"}, scoped, section, config.ClientVisible(),
		config.Desc("When a run's version is gone", "stop: the run stops and you decide. move: it goes on in the current version, and stops there only if its steps are not the same any more. A service with a volume always moves, because two versions of it cannot run at once. A new deployment of the same image, such as a rollback or a changed variable, is no other version."))
	SetVersionAge = config.NewDuration("workflows.versions.max_age", 3*24*time.Hour, scoped, section, config.ClientVisible(), config.Range(hour, 365*day), config.UnitOf("ms"),
		config.Desc("Keep an old version for runs that wait for you", "A version that was replaced sleeps until the last run that began in it is done. If all that is left are runs that are paused or stopped, it ends this long after the last of them changed. They can still be moved to the current version then. When the file with the runs was found damaged, all old versions stay this long, in case somebody brings it back."))
	SetKeepWaiting = config.NewBool("workflows.versions.keep_waiting", true, scoped, section, config.ClientVisible(),
		config.Desc("Keep an old version while its runs sleep", "On: also a run that sleeps, or waits for an event or another run, keeps the version it began in, however long that takes. Off: such a version ends too after workflows.versions.max_age, and workflows.versions.on_gone says what becomes of the run when it goes on."))
	SetRetention = config.NewDuration("workflows.retention", 30*24*time.Hour, scoped, section, config.Range(hour, 3650*day), config.UnitOf("ms"),
		config.Desc("Keep ended runs for", "Then a run is deleted with its input and results, sooner only when the file is nearly full (workflows.store.refuse_at). Runs in progress are never deleted, and the events that came since they began stay for this time too."))
	SetSweep = config.NewDuration("workflows.sweep.interval", 10*time.Minute, inst, section, config.IsAdvanced(), config.Range(minute, day), config.UnitOf("ms"),
		config.Desc("Look for old runs every", "At most this often runs are deleted that ended longer ago than workflows.retention, and events that nobody can wait for any more."))
	SetLook = config.NewDuration("workflows.clock.interval", time.Minute, inst, section, config.IsAdvanced(), config.Range(second, hour), config.UnitOf("ms"),
		config.Desc("Look at the clock every", "Until the next thing is due, Kild looks at the clock this often: it may have been set meanwhile."))
	SetClockWait = config.NewDuration("workflows.clock.wait", 5*time.Minute, inst, section, config.IsAdvanced(), config.Range(0, day), config.UnitOf("ms"), config.ZeroMeans("Not at all"),
		config.Desc("Wait for the right time after a start", "Some machines start with a time from the past, until they have asked for the right one. While the clock is behind the last thing the workflows of an environment did, they wait this long for it. Then Kild believes the clock."))
	SetSpread = config.NewDuration("workflows.catch_up.spread", 30*time.Second, inst, section, config.Range(0, hour), config.UnitOf("ms"),
		config.Desc("Spread after a break", "When many runs are due at once, after Kild was off or an environment was paused, they go on over this much time."))
	SetTraces = config.NewBool("workflows.traces", true, scoped, section,
		config.Desc("Trace runs", "Every run is a trace, with a span for each step and each try of it. The app gets the trace's id with each request, so that its own spans and log lines belong to it."))
	SetTraceSample = config.NewInt("workflows.traces.sample", 100, scoped, section, config.IsAdvanced(), config.Range(0, 100), config.UnitOf("%"), config.ZeroMeans("None"),
		config.Desc("Runs that are traced", "This share of the runs gets a trace, picked by the run's id. Lower it when very many runs fill the trace store. Queries count every run all the same."))
	SetTraceSteps = config.NewInt("workflows.traces.max_steps", 300, scoped, section, config.IsAdvanced(), config.Range(1, 100_000),
		config.Desc("Steps in a trace", "The first steps of a run each have a span. After this many only those that failed at least once do, so that one run with a thousand steps does not hide other traces."))
	SetCounts = config.NewBool("workflows.metrics", true, scoped, section,
		config.Desc("Workflows in queries", "Keeps what happened to runs and steps with the telemetry, so that queries, dashboards and monitors can count and time them: runs, failed_workflows, running_steps."))
	SetCountEvery = config.NewDuration("workflows.metrics.interval", 15*time.Second, inst, section, config.IsAdvanced(), config.Range(second, hour), config.UnitOf("ms"),
		config.Desc("Count what is in progress every", "Running, sleeping and waiting runs are written this often. A run or a step that begins and ends in between counts all the same."))
	SetCountSteps = config.NewInt("workflows.metrics.max_steps", 50, scoped, section, config.IsAdvanced(), config.Range(1, 10_000),
		config.Desc("Step names counted per workflow", "running_steps by step has a line for this many names of a workflow in an hour. The others share the line (other): code that makes up a name for each item would fill the metric store."))
	SetTolerance = config.NewDuration("workflows.signature.tolerance", 5*time.Minute, inst, section, config.IsAdvanced(), config.Range(second, day), config.UnitOf("ms"),
		config.Desc("Age of a signed request", "An app refuses a request that was signed longer ago than this, or as far in the future."))
	SetEventKeep = config.NewDuration("workflows.event.keep", 5*time.Minute, scoped, section, config.Range(0, 30*day), config.UnitOf("ms"),
		config.Desc("Keep every event for", "An event with the same name and id is taken once in this time. An event stays longer, up to workflows.retention, while a run is in progress that began before it: the run may wait for it later."))
	SetRefuseAt = config.NewInt("workflows.store.refuse_at", 90, inst, section, config.IsAdvanced(), config.Range(10, 100), config.UnitOf("%"),
		config.Desc("Refuse new runs at", "When the workflow file of an environment is this full (projdb.file.max_bytes), the oldest ended runs and events are deleted before their time. When that would not be enough, no new run starts and no event from outside is kept for later, so that the runs in progress have room to finish."))
	SetShutdown = config.NewDuration("workflows.shutdown.timeout", 10*time.Second, inst, section, config.IsAdvanced(), config.Range(0, 10*minute), config.UnitOf("ms"),
		config.Desc("Wait for steps when Kild stops", "Steps that take longer are asked for again after the start. An app that is still running gives the result it has instead of working twice."))
	SetMaxCoolDown = config.NewDuration("workflows.unreachable.max_wait", time.Minute, inst, section, config.IsAdvanced(), config.Range(second, hour), config.UnitOf("ms"),
		config.Desc("Ask an unreachable app again after", "The wait doubles up to this. It uses up no tries, and a new deployment ends it at once."))
	SetStuckAfter = config.NewDuration("workflows.stuck.after", time.Hour, inst, section, config.Range(minute, 30*day), config.UnitOf("ms"),
		config.Desc("Say that workflows are stuck after", "How long an app may be unreachable for its workflows before you are told. A version that was replaced and does not start any more for this long stops the runs that wait for it."))
	SetNotifyEvery = config.NewDuration("workflows.notify.interval", 10*time.Minute, inst, section, config.Range(0, 7*day), config.UnitOf("ms"),
		config.Desc("Time between two notices", "Per workflow. Runs that fail in between are counted in the next one."))
	SetLive = config.NewDuration("workflows.live.interval", 250*time.Millisecond, inst, section, config.IsAdvanced(), config.Range(50, minute), config.UnitOf("ms"),
		config.Desc("Tell open pages at most every", "Changes in between are sent together. An app that does a step for longer than this says which one it is."))
	SetPreview = config.NewInt("workflows.show.max_bytes", 4<<10, inst, section, config.IsAdvanced(), config.Range(128, 1<<20), config.UnitOf("bytes"),
		config.Desc("Result shown in the list of steps", "Longer ones are loaded when you open them."))
	SetPageSize = config.NewInt("workflows.page.size", 50, inst, section, config.IsAdvanced(), config.Range(1, 200),
		config.Desc("Runs per page", "How many runs a list loads at once, unless the request asks for another number."))
	SetGlance = config.NewInt("workflows.overview.runs", 14, inst, section, config.IsAdvanced(), config.Range(1, 200),
		config.Desc("Newest runs per workflow", "How many of its runs a workflow shows at a glance. The page has room for 14."))
	SetBulkMax = config.NewInt("workflows.bulk.max", 10_000, inst, section, config.IsAdvanced(), config.Range(1, 1_000_000),
		config.Desc("Runs per action", "The most runs one action on a filter changes."))
)
