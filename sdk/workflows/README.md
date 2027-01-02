# Kild Workflows

Functions that go on where they were: after a crash, after a deploy, after a week of waiting. You write one function. Kild stores the result of each step and calls your app again when there is something to do. While a workflow waits, nothing of it runs, and the service may sleep.

| Language | Path | Needs |
|---|---|---|
| TypeScript | `sdk/workflows/ts/` (`@kild/workflows`) | Node 20+, Bun, Deno or Workers. No dependencies. |
| [Python](python/README.md) | `sdk/workflows/python/` | Python 3.10+, with ASGI or WSGI. No dependencies. |
| [Go](go/README.md) | `sdk/workflows/go/` | Go 1.25+. No dependencies. |

None of them is in a registry yet. Each is one file: copy it into your app. For TypeScript that is [`ts/src/index.ts`](ts/src/index.ts), for example as `kild-workflows.ts`. Node 22.18 and newer, Bun and Deno run it as it is.

The code below is TypeScript. Python and Go have the same steps and do the same with them, and their pages show how it is written there.

Another language: [PROTOCOL.md](PROTOCOL.md) is everything an SDK has to do, and [`conversations`](conversations) tests it.

The pages, the settings and every message with its fix are in the guide [Workflows](../../site/src/content/docs/guides/workflows.mdx).

## Start

1. Write a workflow.

   ```ts
   // workflows.ts
   import { serve, workflow } from "@kild/workflows";

   export const signup = workflow("signup", { on: { event: "user.created" } }, async ({ event, step }) => {
     const user = await step.run("create user", () => db.users.create(event.data));
     await step.sleep("wait a day", "1d");
     const reply = await step.waitForEvent("reply", { event: "mail.replied", match: user.id, timeout: "3d" });
     if (!reply) await step.run("remind", ({ key }) => mail.remind(user.id, { idempotencyKey: key }));
   });

   export const workflows = serve([signup]);
   ```

2. Answer `POST /.kild/workflows` with it. [Every framework](#frameworks) is below, for Bun it is:

   ```ts
   import { workflows } from "./workflows";
   Bun.serve({ port: process.env.PORT, routes: { "/.kild/workflows": workflows }, fetch: app });
   ```

3. Turn on **Workflows** in the service's settings and deploy. Kild asks the app which workflows it has and lists them.

4. Start one: with **Run** in Kild, with `kild workflows start signup --data '{"mail":"ada@example.com"}'`, or from your code:

   ```ts
   import { send, start } from "@kild/workflows";
   await start(signup, { mail: "ada@example.com" }, { key: "ada" });      // twice with one key is one run
   await send("user.created", { mail: "ada@example.com" });               // starts every workflow with this event
   ```

## The two rules

**Between the steps, nothing but plain code.** The function runs from its start again after every step, and each `await step…` that is done gives its stored result at once. So whatever is not the same every time belongs into a step: a database, a request, the clock, chance.

```ts
const id = await step.run("make id", () => crypto.randomUUID());   // good: made once, then always the same
const id = crypto.randomUUID();                                     // bad: another one after every step
```

**A step may run twice.** If your app dies after the work and before Kild has the answer, Kild asks again. Every try of a step gets the same `key`, and no other step has it. Give it to services that know idempotency keys, or store it beside what you write:

```ts
await step.run("charge", ({ key }) => stripe.charges.create({ amount }, { idempotencyKey: key }));
```

Results are stored as JSON: a `Date` comes back as a string, a class as a plain object. The types say so.

## Steps

| | |
|---|---|
| `step.run(name, fn, { retries, timeout, undo })` | Runs your code and stores what it returns. `fn` gets `{ key, attempt, lastTry, signal }`. [`undo`](#undo) takes it back. |
| `step.sleep(name, "2h")`, `step.sleepUntil(name, date)` | Waits. Up to `workflows.sleep.max` (365 days). |
| `step.waitForEvent(name, { event, match, timeout })` | Waits for an event sent after the run began. `null` when it did not come in time. |
| `step.start(name, workflow, data)` | Starts another workflow and goes on. |
| `step.call(name, workflow, data)` | Starts another workflow and waits for its result. |
| `step.send(name, event, data, { match })` | Sends an event, once. |

Names tell the steps apart, in the code and on the page. Inside a loop use the same name: the second one becomes `name#2`. Several at once:

```ts
const [mail, sms] = await Promise.all([
  step.run("mail", () => mail.send(user)),
  step.run("sms", () => sms.send(user)),
]);
```

Lengths of time are milliseconds or `"500ms"`, `"30s"`, `"5m"`, `"2h"`, `"1d"`, `"2w"`, also `"1h 30m"`.

What starts a workflow, besides `start` and the Run button, is its `on`, one of these or a list of them:

```ts
{ event: "user.created" }                          // sent with send or step.send
{ cron: "0 3 * * *", timezone: "Europe/Berlin" }
{ queue: "orders" }                                // each message of the queue, which is event.data
{ webhook: "github" }                              // a call from outside: its body is event.data, event.headers are there too
```

The webhook's address is on the page of the workflow. `webhook` says how its calls are checked: `"github"`, `"stripe"` and `"standard"` by the signature, `"secret"` by a secret in a header, `"open"` not at all, so that anyone with the address can start it.

`limit` is how many runs are worked on at once, and `rate` how many begin in a time, each for all runs or `per` value of something in the event:

```ts
workflow("sync-customer", {
  limit: { atOnce: 2, total: 50, per: "event.data.customer" },           // whenFull: "wait", "replace" or "drop"
  rate: { starts: 100, every: "1h", per: "event.data.customer" },        // whenFull: "wait" or "drop"
}, async ({ event, step }) => { /* … */ });
```

Runs wait for their turn, and the values take turns, so a customer with 5,000 events does not keep the others waiting. A run that sleeps or waits has no place. The [guide](../../site/src/content/docs/guides/workflows.mdx#limits) has the rest.

An event starts the workflows that Kild knows when it is sent. A new workflow is known a few seconds after its deployment is live. `match` narrows an event to the runs that wait for it with the same `match`. It is text or a number, and so is `key`.

An event that came since the run began counts too, however long before `waitForEvent` that was. Each one counts once for a run, also when it is sent again with the same name and `id`. When an earlier event must not count, as with a second approval, wait for another `match`. Kild keeps such events for up to `workflows.retention` (30 days), for a shorter time when its file is full, and not for a run that has failed.

Wait for an event in one place, and with a `timeout` instead of in a race with a sleep. A wait that has lost a race stays open and may take the event. Of several waits for it in one run, the newest gets it.

## Failures

A step that throws is tried again: up to 5 times (`workflows.step.retries`), after 5 seconds, then 10, then 20 and so on (`workflows.step.backoff`), with some chance in it so that a hundred runs do not come back at the same moment. After the last try `step.run` throws a `StepError` in your function, which you can catch:

```ts
try {
  await step.run("charge", charge);
} catch (e) {
  await step.run("give the seat back", release);
  throw e;                                              // the run fails
}
```

- `throw new NoRetryError("The card was declined.")`: trying again does not help.
- `throw new RetryAfterError("Too many requests.", "10m")`: try again then.
- A try longer than `timeout` (`workflows.step.timeout`, 5 minutes) is a failure. `signal` is aborted, so give it to `fetch`. In a Kild function a step gets at most what the runner allows: for Deno and workerd `maxTimeoutMs` in the runner's settings (5 minutes), for WebAssembly the function's own `limits.timeoutMs` (30 seconds if it has none).
- **Retry** on a failed run goes on at the step that failed, with the code that runs now: so deploy the fix first. What was done before stays done. What the function did because it saw the failure (`give the seat back`) is taken back and done again if it comes to it.
- When the app cannot be reached (it restarts, it sleeps, it is paused), nothing is lost: its runs wait, and no try is used up. The same goes for a step that Kild itself cut off, by a restart or a new version. It runs again.

### Undo

When a later step fails for good, what the earlier ones did is often wrong. Say beside the step how to take it back:

```ts
const seat = await step.run("reserve the seat", ({ key }) => seats.reserve(event.data.trip, { key }), {
  undo: ({ result, uncertain }) => seats.release(uncertain ? { trip: event.data.trip } : { hold: result.hold }),
});
await step.run("charge the card", ({ key }) => cards.charge(event.data.card, { key }), {
  undo: async ({ key }) => {
    const charge = await cards.find(event.data.order); // it may have failed before the card was charged
    if (charge) await cards.refund(charge, { key });
  },
});
```

When the run has failed for good, Kild calls these functions one after the other, for the last step first, and then the run is over. The same happens when somebody cancels the run and chooses **Undo, then cancel** (`kild workflows cancel <run> --undo`). A plain cancel undoes nothing, and neither does an error that your code catches.

An undo function gets `result`, `uncertain` and `error`, and `key`, `attempt`, `lastTry` and `signal` as a step does.

- **`uncertain` is true when nobody knows what the step did**: it failed, or its answer got lost. `result` is `undefined` then. The card may have been charged although the answer timed out, so look before you take something back, and make an undo that finds nothing to do succeed.
- `error` is why the run failed, `undefined` when somebody cancelled it.
- An undo can run twice, as a step can, when its answer gets lost. An undo is tried again like a step, up to `workflows.undo.retries` times (10). Its `key` stays the same. After the last try the run stops, and says what is not undone. Mend the cause and choose **Continue**, or cancel the run to leave the rest as it is.
- It may use what the function has up to its step: the event, and the results of the steps before. What the code sets after that step is not there.
- It runs in the version of the code that the run belongs to.
- A run that was undone cannot be retried, only run again from the start.

Not undone: steps that **Run again from here** took over from an earlier run, runs that `step.start` started, and runs of `step.call` that have ended. A run of `step.call` that is still going is undone when its caller is cancelled with undo.

## A new version of the code

A run begins on the deployment that is live, and stays with its code. When you deploy a new version, the old one stops and is kept asleep. Kild starts it when one of its runs goes on, and removes it after the last one. New runs begin in the new version. A new deployment of the same image is no new version: after a changed variable or a rollback, runs just go on.

What a run calls with `step.call` runs in the same version as itself. What it starts with `step.start` or `start()` begins in the new version, or in its own one if the new one does not have that workflow any more. All this works too when Workflows is turned off in the new version. Tries and times are those of the run's own code.

The old version is your whole app, started once more beside the new one, with the variables it had. Only a token of a key-value store or a queue that you revoked since is replaced by the new one, if the new version has that too. Nobody but Kild reaches it. What only the serving version should do, leave out there:

```ts
if (!process.env.KILD_WORKFLOWS_ONLY) {
  await migrate();
  startQueueWorker();
}
```

And a step of last week may meet the database of today: change tables in ways the old code can live with, or move its runs first.

While the service is paused or stopped, its old versions rest as well. Their runs wait, and go on when it runs again.

A service with a volume cannot run twice, so its runs go on in the new code. So does a run you move: `kild workflows move <run>`, or `kild workflows move --all --deployment <id>` for all runs of an old version. When a version is gone (all its runs were paused or stopped for longer than `workflows.versions.max_age`, 3 days), `workflows.versions.on_gone` decides: `stop` (the default) stops the run until a person decides, `move` moves it.

Moving works when the new code asks for the same steps, with the same names, up to where the run is. Kild compares them and stops the run at the first one that is different, before anything runs. New steps after that point are fine. To change something in the middle, make it a new workflow (`signup-2`) and start that one from now on.

## Frameworks

The handler takes a web `Request` and Node's `(req, res)`. It checks the signature itself, so put it **before** anything that reads the body, asks for a sign-in, or limits requests.

<details><summary>Hono</summary>

```ts
app.post("/.kild/workflows", (c) => workflows(c.req.raw, c.env));
```
</details>

<details><summary>Next.js</summary>

Folders that begin with a dot are routes too. In `app/.kild/workflows/route.ts`:

```ts
import { workflows } from "@/workflows";
export const dynamic = "force-dynamic";
export const POST = (request: Request) => workflows(request);
```

If you have a `proxy.ts` (`middleware.ts` before Next.js 16) that sends visitors to a sign-in page, leave `/.kild` out of its `matcher`.
</details>

<details><summary>Node, Express, Fastify</summary>

```ts
http.createServer((req, res) => workflows(req, res, () => app(req, res)));

app.use(workflows);              // Express: before express.json()
```

Fastify reads bodies itself, so give it the raw one:

```ts
fastify.register(async (f) => {
  f.removeAllContentTypeParsers();
  f.addContentTypeParser("*", { parseAs: "buffer" }, (_req, body, done) => done(null, body));
  f.post("/.kild/workflows", async (req, reply) => {
    reply.hijack();
    await workflows(Object.assign(req.raw, { body: req.body }), reply.raw);
  });
});
```
</details>

<details><summary>Deno, Workers, a Kild function</summary>

```ts
Deno.serve((req) => new URL(req.url).pathname === PATH ? workflows(req) : app(req));

export default {
  fetch: (req, env) => (new URL(req.url).pathname === PATH ? workflows(req, env) : app(req, env)),
};
```

`PATH` comes from `@kild/workflows`. Workers and Kild functions hand their variables to `fetch`, so pass `env` on.
</details>

## Variables

Kild sets them on a service with Workflows turned on. The SDK reads them.

| Variable | |
|---|---|
| `KILD_WORKFLOW_KEY` | Checks that a request comes from Kild. Another one for every deployment. |
| `KILD_WORKFLOW_URL`, `KILD_WORKFLOW_TOKEN` | For `start` and `send`. The token can do nothing else. `kild workflows rotate-token <service>` makes a new one. |
| `KILD_WORKFLOWS_ONLY` | `true` in an old version that was started for its runs. Else it is not set. |

Kild answers `/.kild/workflows` with 404 on the service's domains. Whatever still reaches the path is refused without the right signature.

## Errors

| | |
|---|---|
| `StepError` | In the workflow: a step failed for good. `step`, `code`, and the error in `cause`. |
| `WorkflowError` | `start` or `send` was refused. `status`, `code` and a message that says what to do. |

`start` and `send` are repeated by themselves after a lost connection, a 429 or a 5xx. They carry a key, so this does nothing twice.
