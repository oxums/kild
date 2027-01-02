# Kild Workflows: the protocol, version 1

For writing an SDK. If you want to write a workflow, read the [README](README.md).

The app holds the code, Kild the state. Kild asks the app over HTTP to run a workflow's function **from its start** and gives it the results of the steps so far. The SDK hands these results out. At the first steps without one it stops and answers with what the function asks for. Kild stores that, does what is its to do (sleep, wait, start other runs), and asks again. The app keeps nothing between two requests.

Three things follow, and an SDK's documentation has to say them:

- The function runs many times, a step's code only when it has no result yet. What is not the same every time (clock, chance, a query, a request) belongs into a step.
- A step runs **at least once**. When its answer is lost, it runs again. It always has the same key, `<run id>/<step id>`, for services that know idempotency keys.
- Results are JSON.

`core/workflows/protocol.go` is Kild's end of this, `ts/src/index.ts`, `python/kild_workflows/__init__.py` and `go/workflow.go` are the SDKs. The folder [`conversations`](conversations) has requests with their answers, and all of them are tested against it. See [Testing](#testing-an-sdk).

## Request

```
POST /.kild/workflows
content-type: application/json
webhook-id: msg_01j…
webhook-timestamp: 1798452000
webhook-signature: v1,K5oZfzN95Z9UVu1EsfQmfVNQhnkZ2pj9o9NDN/H/pI4=
```

There is one path for everything. An SDK that sits in front of a whole app takes only this path: other services sign their webhooks with the same headers. The signature covers the body and not the path, so what is asked for is in the body.

| Field | In | |
|---|---|---|
| `protocol` | all | `1`. Another number: answer 400. |
| `type` | all | `describe`, `run`, `step` or `undo`, see below. |
| `validMs` | all | How far `webhook-timestamp` may be from now. |
| `workflow` | run, step, undo | Name of the workflow. |
| `run` | run, step, undo | `{ "id", "startedAt", "parent"?, "retriedAt"? }`. `retriedAt`: when somebody last tried the run again after it had failed. |
| `event` | run, step, undo | What started the run: `{ "name", "data", "id"?, "match"?, "queue"?, "headers"?, "at" }`. `name` is `start`, `schedule`, `queue`, `webhook` or the name of an event. The data of a schedule is `{ "cron", "at" }` with the time it was planned for. The data of a queue's message and of a webhook's call is its body, as JSON if it is that, else as text. `queue` is the name of the queue. `headers` are those of the call with lower-case names. |
| `steps` | run, step, undo | The steps the run has, in the order the code first asked for them. |
| `step` | step, undo | The id of the step to do. To undo `charge`, it is `charge#undo`. |
| `undo` | undo | What is known of the step to undo: `{ "result"?, "uncertain"?, "error"? }`. See [Undo](#undo). |
| `asked` | step, undo | When Kild learned of this step, in milliseconds since 1970. See rule 8. |
| `announce` | run | Name a new step, do not do it yet. |
| `attempt` | run, step, undo | `1` is the first try of the function or the step. |
| `retries` | run, step, undo | Tries after the first. `attempt > retries`: it is the last one. |
| `timeoutMs` | all | Answer within this time. |
| `patienceMs` | run, step, undo | See rule 6. |
| `beatMs`, `nameMs` | all | See [slow answers](#slow-answers). |
| `maxBytes` | run, step, undo | Largest result and largest `data`. |

`describe` asks which workflows the app has. `run` runs the function as far as it goes. `step` runs it as far as one step and does that step. `undo` runs it as far as one step and takes that step back.

One of `steps`:

| Field | |
|---|---|
| `position` | `1` is the first the code asked for. A `step` request carries only the steps it needs, so positions may be missing. |
| `id`, `kind` | |
| `state` | `open`, `done` or `failed`. |
| `seq` | The how-manieth step to finish. Missing while it is open. |
| `result` | Any JSON. Missing: the step gave nothing, or a wait ended without its event. |
| `error` | `{ "name"?, "message", "code"?, "stack"? }` |

## Signature

[Standard Webhooks](https://www.standardwebhooks.com). The variable `KILD_WORKFLOW_KEY` is `whsec_` and the key in base64. The signature is HMAC-SHA256 over `<webhook-id>.<webhook-timestamp>.<body>` with the raw bytes of the body, in base64 after `v1,`. There may be several with spaces between them; one that fits is enough.

Check it before anything else, over the bytes as they came, with a comparison that takes the same time for every wrong one. Refuse a request that is unsigned, signed with another key, or whose time is further than `validMs` from now. The path is reachable for everything in the app's network, and Kild closes it to the internet, but the signature is what protects it.

Kild makes a key per deployment, so it changes with every deploy. A run stays in the deployment it began in: Kild starts an old one again for its runs, with its own key, and there `KILD_WORKFLOWS_ONLY` is `true`.

## Answer

Every answer has the header `kild-workflows: 1`. Without it Kild takes the answer for one of the framework, a proxy or a catch-all page, and says so to the user.

The body is JSON with `status`, the same number as the HTTP status except for [slow answers](#slow-answers).

| `status` | Meaning | Fields | What Kild does |
|---|---|---|---|
| 200 | The function ended. | `result`? | The run is done. |
| 206 | It goes on. | `steps` | Stores the steps and does what comes next. |
| 400 | Another version of the protocol. | `error` | The run stops until a person continues it. |
| 401 | Refused. | `error` with `code` `no_key`, `signature`, `too_old` or `body` | Nothing ran, so it costs no try. The service's runs wait, and the page says why. |
| 404 | No workflow of this name. | `workflows`: `[{ "name" }]` | The run stops. |
| 409 | The code asks for other steps than the ones the run has. | `mismatch`: `{ "position", "was", "is"? }` | The run stops, with the position. |
| 422 | The function failed for good. | `error` | The run has failed. |
| 500 | The function failed, and trying again may help. | `error`, `retryAfterMs`? | Asks again later, `retries` times. |

`describe` is answered with 200 and `sdk` (name and version, like `ts/0.1.0`) and `workflows`: `[{ "name", "on"?, "retries"?, "timeoutMs"?, "limit"?, "rate"? }]`. One of `on` is `{ "event" }`, `{ "cron", "timezone"? }`, `{ "queue" }` or `{ "webhook" }`, which says how a call is checked: `github`, `stripe`, `standard`, `secret` or `open`. Of webhooks a workflow has at most one. `limit` is `{ "atOnce"?, "total"?, "per"?, "whenFull"? }` with at least one of the numbers, `rate` is `{ "starts", "everyMs", "per"?, "whenFull"? }`. `per` is a path in the event: `event.name`, `event.match`, `event.data` or `event.data.` and keys with dots between them. `whenFull` is `wait` (the same as none), `drop`, and for a limit also `replace`. Kild does the counting, and an older one ignores both. The name of a workflow has 1 to 100 letters, digits, dots, dashes and underscores.

An `error` is `{ "name"?, "message", "code"?, "stack"?, "step"? }` and nothing else: other fields of an error may hold a request with its passwords. `step` is the step whose failure ended the function, also when the code wrapped its error in another one.

When the function failed because of a step, the answer is 422: the step had its tries. An error of the code between the steps is 500, unless the code says that it is final.

### Slow answers

Something on the way may close a connection that is silent. Bun's server does after ten seconds, also while the handler works. And people want to see which step runs, which Kild does not know when the app does a new one right away (rule 5).

If there is no answer after `nameMs`, send HTTP status 202 with the usual headers. Then, if a `run` request does a step, send `{"doing":"<step id>"}` (with `"undo":true` if the code can take it back) and a line break, else one space. Send a space every `beatMs`, and the name once when it comes later. At the end send the JSON. Its `status` counts. Without `nameMs`, begin after `beatMs`. An SDK that cannot send an answer in parts sends only the JSON at the end.

Closing the connection does not end the step.

## Steps

One of `steps` in an answer has `id`, `kind`, `state`, `seen`? and the fields of its kind.

| `kind` | What it is | Fields | Its result later |
|---|---|---|---|
| `run` | The app's own code | `retries`?, `timeoutMs`?, `undo`? (`true`: the code can take it back) | What the code gave |
| `sleep` | Wait for a time | `ms`, or `until` (RFC 3339) | None |
| `wait` | Wait for an event. One that came since the run began counts too, each once | `event`, `match`?, `timeoutMs`? | The event `{ "id", "name", "data", "match"?, "at" }`, or none when the time ran out |
| `start` | Start another workflow. It begins in the version that serves, or in that of the run if only that one has it | `workflow`, `service`?, `key`?, `data`? | `{ "id" }` of the run |
| `call` | Start another workflow in the version of the run, and wait for its end | `workflow`, `service`?, `data`? | Its result |
| `send` | Send an event | `event`, `match`?, `key`? (the event's id), `data`? | `{ "id" }` of the event |

`state` is `new` for a step that is only named. A step of the kind `run` that was done has `done` with `result`, or `failed` with `error`, `final`? (trying again does not help) and `retryAfterMs`?.

`id` is the name the code gave. The second step with the same name is `name#2`, the third `name#3`. A name has 1 to 200 characters and no `#`.

`seen` is the `seq` of the last result that was handed out before the code asked for the step, `0` for none. Leave it out when that is the last one of the request, as it is when one step follows the other. A request may carry several new results, and then Kild has to know which one a step came after: of two waits for the same event the later one hears it, because the earlier one may have lost its race, and Retry takes back what was asked for after the failure.

### Undo

A step of the kind `run` may come with a function that takes it back. The SDK says so with `undo: true` when it names the step. When the run has failed for good, or a person cancels it and asks for that, Kild undoes its steps one by one, the last one first: those that are done, and those that failed or got no answer and so may have done something. The run is over after that.

Each one is a request of the type `undo`. Its `step` is the id of the step with `#undo` behind it, which no name can be. Hand out the results as for `step`, and when the code asks for the step, do not run its code but its undo function, with:

- `result`: what the step gave. None when it is uncertain.
- `uncertain`: `true` when nobody knows whether the step did all, a part or nothing. If the step still runs in this process, or its end is remembered there (rule 8), wait for that and take what it says.
- `error`: why the run failed. None: a person cancelled it.
- the key `<run id>/<step id>#undo`, the try and the time, as a step gets them.

Answer 206 with one step: the id of the request, `kind` `undo`, and `state` `done` or `failed` with the fields of a failed step. What the function returns is not sent. If the code has no undo function for the step, that is a failure that is `final`. When an undo fails for good, Kild stops the run and undoes nothing more until a person decides.

Steps of the request that are `open` are those that are not to be handed out. The step to undo is always one of them.

## Rules for the SDK

1. **Run the function from its start** with the event and the run of the request.
2. **Hand out results in the order of `seq`, one at a time.** After each one let everything run that can run now, then hand out the next. Code with branches side by side then meets its results in the same order every time and names new steps in the same order.
3. A step that is `failed` throws its error in the function. The function can catch it.
4. A step that is `open` gives nothing yet.
5. **When every step of the request was asked for and nothing moves any more**, answer 206 with the new steps, in the order in which the code asked for them, with `seen`. If there is exactly one new step, it is of the kind `run`, no step is open, and `announce` is not set, do it now and answer with what came of it. This saves a request for each step of a plain workflow. Several steps are only named: Kild asks for each one by itself, several at once.
6. **Check that the code still fits.** If a step of the request is asked for with another `kind`, answer 409, also when it is the `step` to do. If one was not asked for, wait: the code between the steps may take its time. Answer 409 when the function has ended without it, or when it waits for new or open steps and has not moved for `patienceMs`. `is` is the step the code asked for instead.
7. **`step`**: hand out results as for `run`, and do the step as soon as the code asks for it. Answer 206 with this one step. If the function ends without asking for it, answer 409.
8. **Remember the steps that run in this process, by `<run id>/<step id>`.** If Kild asks for one that still runs, wait for it instead of starting it again. Keep the result of one that finished until a request shows that Kild has it, or for some minutes: if Kild restarted meanwhile, it asks again and gets it. With several copies of an app, Kild asks the same one again as long as none is added or removed. But when somebody tries a failed run again, Kild takes steps back and asks for others with the same names. So remember with each step the `asked` of its request, and for one that was done in a `run` request, which has none, `retriedAt`. If that is another one now, run the step.
9. End a step after its `timeoutMs` with a failure, and give its code a way to notice (an `AbortSignal` in TypeScript). `timeoutMs` of a `step` request is the step's own time.
10. A result that is no JSON or larger than `maxBytes` is a step that failed for good. The code ran, and would only run again. That also holds for what some writers of JSON change without a word: `NaN`, and a whole number that a double cannot hold (`9007199254740993`), because other readers round it. [`values.json`](conversations/values.json) has the texts.
11. If the function ends while steps it asked for are not finished and nobody waits for their result, the code forgot to wait (`await`). Answer 206 with them. Steps that somebody did wait for, like the slower one of a race, are left out.
12. A step inside of a step is an error for good.
13. **Check what the code gives you**, and fail for good with the reason: a value of the wrong type makes the whole answer unreadable. `match`, `key` and the id of an event are texts, so write numbers as their digits, and refuse an empty one, which means "none". `retries` is a whole number from 0 to 100. Lengths of time are whole milliseconds up to 2^53, and 0 is no `timeoutMs`. Dates end with the year 9999.

## Starting and sending from the app

With `KILD_WORKFLOW_URL` and `KILD_WORKFLOW_TOKEN`, from anywhere in the app:

```
POST $KILD_WORKFLOW_URL/runs
authorization: Bearer $KILD_WORKFLOW_TOKEN

{ "workflow": "signup", "service"?: "shop", "data"?: …, "key"?: "order-1", "from"?: "run_…" }
→ 201 { "id": "run_…", "created": true }        200 with "created": false when the key was used before
```

```
POST $KILD_WORKFLOW_URL/events

{ "name": "mail.replied", "data"?: …, "match"?: "7", "id"?: "evt_1", "from"?: "run_…" }
→ 200 { "id": "evt_1", "started": ["run_…"], "woken": 1, "again"?: true }
```

Make a `key` or an `id` when the caller gives none, so that a request can be repeated after a lost connection, a 429 or a 5xx. `from` is the run whose code makes the call. Send it whenever the SDK knows it, or a run of an older version of the app gets `unknown_workflow` for a workflow that only its version has, and `workflows_off` when Workflows is off by now. Kild also ends workflows by it that start each other for ever. Errors are RFC 9457 problems with `code`, `title` and `detail`.

## Testing an SDK

Every file in `conversations` is one conversation:

| Field | |
|---|---|
| `about`, `code` | What it shows, and the workflow in TypeScript. Write the same one in your language. |
| `definition` | What the SDK answers to `describe` for it. |
| `event` | What starts the run. |
| `turns` | In their order: `{ "ask", "answer" }`, `{ "advance" }` (milliseconds pass) or `{ "send" }` (an event is sent). |
| `others` | Workflows that only give this result, for `start` and `call`. |
| `ends` | How the run ends. |
| `kild` | `false`: only for SDKs. Kild's own test leaves it out. |

`ask` has only what matters. Fill in the rest: `protocol` 1, `type` `run`, `workflow` and `event` of the file, a `run`, `asked` with a `step`, `steps` none, `attempt` 1, `retries` of the definition or 5, `position` by counting, the clock (it begins at 2026-12-28T10:00:00Z), and limits of your choice. `"answer": null` means that the connection breaks.

Compare the answers as JSON. Leave out `sdk` and every `stack`, and of an `error` compare only the fields that the file has.
