# kild-workflows

Functions that go on where they were: after a crash, after a deploy, after a week of waiting. [Kild](https://github.com/oxums/kild) stores the result of each step and calls your app again when there is something to do. Standard library only, Python 3.10 or newer.

```sh
pip install kild-workflows
```

What a workflow is, its two rules, failures, undo and new versions are in the [README for all languages](https://github.com/oxums/kild/tree/master/sdk/workflows#readme). This is how it is written in Python.

```python
from kild_workflows import serve, workflow

@workflow("signup", on={"event": "user.created"})
async def signup(ctx):
    user = await ctx.step.run("create user", lambda: db.create_user(ctx.event.data))
    await ctx.step.sleep("wait a day", "1d")
    reply = await ctx.step.wait_for_event("reply", "mail.replied", match=user["id"], timeout="3d")
    if reply is None:
        await ctx.step.run("remind", lambda s: mail.remind(user, idempotency_key=s.key))
```

For types, write `ctx: Context`, or `ctx: PlainContext` at a plain `def`.

Write it with a plain `def` and the same calls wait by themselves, without `await`. Use that where the rest of your app is not async. Steps side by side need `async def`:

```python
mail, sms = await asyncio.gather(
    ctx.step.run("mail", lambda: send_mail(user)),
    ctx.step.run("sms", lambda: send_sms(user)),
)
```

For branches with several steps, give `asyncio.gather` or a `TaskGroup` an `async def` of your own for each. A `TaskGroup` does not take `ctx.step.run(…)` itself, which is a future and no coroutine.

**What runs at every wait.** When a step has no result yet, the function ends there, and starts again when Kild has it. So `finally`, the end of a `with`, and `except BaseException` run each time the workflow waits, and not only at its end. Put what happens once, like deleting a file or sending a mail, into a step. `except Exception` does not see it.

## Answer Kild

| | |
|---|---|
| FastAPI, Starlette | `app.add_middleware(serve([signup]).asgi)`, added last, so that it comes first |
| Quart | `app.asgi_app = serve([signup]).asgi(app.asgi_app)` |
| Litestar, Django with ASGI | `application = serve([signup]).asgi(app)`, and let the server start `application` |
| Flask | `app.wsgi_app = serve([signup]).wsgi(app.wsgi_app)` |
| Django with WSGI, Bottle, Pyramid | `application = serve([signup]).wsgi(application)` |

Every other request goes on to your app. Put it around the whole app, before anything that reads the body or asks for a sign-in.

- **gunicorn:** its default worker does one request at a time and is killed after 30 seconds, also in the middle of a step. Use `--worker-class gthread --threads 16`, or uvicorn's worker for ASGI.
- **uvloop** (`uvicorn[standard]` uses it on Linux) does not show what is about to run. With 16 tasks or more inside each other, add `--loop asyncio`, or the order of the steps may differ from one time to the next.
- **Several processes:** a step that is asked for again after a lost answer may come to another process and run a second time there. That is the second of the [two rules](https://github.com/oxums/kild/tree/master/sdk/workflows#the-two-rules): use its `key`.

## Steps

| | |
|---|---|
| `step.run(name, fn, retries=, timeout=, undo=)` | `fn` is a function or an `async def`. If it takes an argument, it gets a `StepContext`: `key`, `attempt`, `last_try`, `expired` |
| `step.sleep(name, "2h")`, `step.sleep_until(name, datetime)` | |
| `step.wait_for_event(name, event, match=, timeout=)` | An `Event`, or `None` when it did not come in time |
| `step.start(name, workflow, data, service=, key=)` | The id of the run |
| `step.call(name, workflow, data, service=)` | Its result |
| `step.send(name, event, data, match=, id=)` | The id of the event |

Lengths of time are seconds, a `timedelta`, or `"30s"`, `"5m"`, `"2h"`, `"1d"`. Results are JSON: a `datetime`, a dataclass and a pydantic model are written as text and objects, and come back as that. `NaN`, bytes, and whole numbers that a double cannot hold fail the step with the reason.

A `lambda` runs in a thread, where there is no event loop. What needs one, like `asyncio.gather`, goes into an `async def`.

A step that is longer than its `timeout` has failed. An `async def` is cancelled then. A plain function cannot be: it runs in a thread of its own and has to look at `expired`.

```python
@workflow("sync", on=[{"queue": "customers"}, {"cron": "0 3 * * *", "timezone": "Europe/Berlin"}], retries=3, timeout="2m",
          limit=Limit(at_once=2, total=50, per="event.data.customer"), rate=Rate(100, "1h"))
```

## Failures

`StepError` is what a step raises in the workflow after its last try: `step`, `code`, and `error` with `name` and `message`. In a step, `raise NoRetryError("…")` when trying again does not help, and `raise RetryAfterError("…", "10m")` to say when.

The undo of a step gets an `UndoContext`: a `StepContext` with `result`, `uncertain` and `error`.

```python
async def take_back(u: UndoContext):
    if charge := await cards.find(order):  # it may have failed before the card was charged
        await cards.refund(charge, key=u.key)

await ctx.step.run("charge the card", lambda s: cards.charge(card, key=s.key), undo=take_back)
```

## From anywhere in the app

`start("signup", data, key="ada")` and `send("user.created", data)` wait for Kild. In an `async def` use `astart` and `asend`. They raise a `WorkflowError` with what to do.
