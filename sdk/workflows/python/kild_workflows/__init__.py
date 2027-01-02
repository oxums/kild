"""Durable workflows for Kild. A workflow is a function of your app. The result of each step is stored by Kild, so
after a crash, a deploy or a week of waiting it goes on after the last finished step.

    from kild_workflows import serve, workflow

    @workflow("signup", on={"event": "user.created"})
    async def signup(ctx):
        user = await ctx.step.run("create user", lambda: db.create_user(ctx.event.data))
        await ctx.step.sleep("wait a day", "1d")
        reply = await ctx.step.wait_for_event("reply", "mail.replied", match=user["id"], timeout="3d")
        if reply is None:
            await ctx.step.run("remind", lambda s: mail.remind(user, idempotency_key=s.key))

    app.add_middleware(serve([signup]).asgi)            # FastAPI, Starlette
    app.wsgi_app = serve([signup]).wsgi(app.wsgi_app)   # Flask

With a plain `def` the same calls block, and need no `await`. Steps side by side need `async def`.

The function runs from its start again after every step, and the steps that are done give their stored result at once.
So whatever is not the same every time (the clock, chance, a database, a request) belongs into a step, and a step may
run a second time if its answer gets lost: give its `key` to services that know idempotency keys.

Standard library only, Python 3.10 and newer. This file is all there is, so it can be copied into an app. The protocol:
https://github.com/oxums/kild/blob/master/sdk/workflows/PROTOCOL.md
"""
from __future__ import annotations

import asyncio
import base64
import concurrent.futures
import contextvars
import dataclasses
import datetime as _dt
import decimal
import enum
import functools
import hashlib
import hmac
import http
import inspect
import json
import math
import os
import queue
import random
import re
import threading
import time
import traceback
import urllib.error
import urllib.request
import uuid
import weakref
from http.client import HTTPException
from typing import Any, Awaitable, Callable, Iterable, Mapping, Sequence, Union

__all__ = [
    "workflow", "serve", "start", "send", "astart", "asend", "Workflow", "Workflows", "Context", "PlainContext", "Event", "Run", "Step", "PlainStep",
    "StepContext", "UndoContext", "Failure", "Limit", "Rate", "NoRetryError", "RetryAfterError", "StepError", "WorkflowError", "PATH", "VERSION",
]

VERSION = "0.1.0"
_PROTOCOL = 1
PATH = "/.kild/workflows"  # where Kild asks

# Seconds, a timedelta, or "500ms", "30s", "5m", "2h", "1d", "2w" and sums like "1h 30m".
Duration = Union[int, float, str, _dt.timedelta]


# ---- errors ----

class NoRetryError(Exception):
    """Raise it in a step or a workflow when trying again does not help."""


class RetryAfterError(Exception):
    """Raise it to say when to try again."""

    def __init__(self, message: str, after: Duration):
        super().__init__(message)
        self.after = _ms(after)


@dataclasses.dataclass(frozen=True)
class Failure:
    """What is known of an error of a step or a run."""
    message: str
    name: str = ""
    code: str = ""
    stack: str = ""


class StepError(Exception):
    """What a step raises in the workflow after its last try. `error` is what the step raised."""

    def __init__(self, step: str, error: Failure):
        super().__init__(error.message)
        self.step, self.error, self.code = step, error, error.code


class WorkflowError(Exception):
    """`start` or `send` was refused by Kild. `status` is 0 when it could not be reached."""

    def __init__(self, message: str, status: int = 0, code: str = ""):
        super().__init__(message)
        self.status, self.code = status, code


class _Suspended(BaseException):
    """Ends the thread of a plain workflow function when Kild has its answer."""


def _wire_error(e: BaseException) -> dict:
    """Only these fields: others of an error may hold a request with its passwords."""
    at = _step_error(e)
    if isinstance(e, StepError):
        return _some(name=e.error.name or "Error", message=e.error.message, code=e.error.code, stack=e.error.stack, step=e.step)
    code = getattr(e, "code", None)
    try:
        message = str(e)
    except Exception:  # noqa: BLE001 - an error that cannot even say what it is
        message = ""
    return _some(name=type(e).__name__, message=(message or type(e).__name__)[:65536], code=str(code)[:65536] if isinstance(code, (str, int)) else "",
                 stack="".join(traceback.format_exception(type(e), e, e.__traceback__))[-65536:], step=at and at.step)


def _inside(e: BaseException) -> tuple[BaseException, ...]:
    """The errors of a TaskGroup, which raises them as one."""
    return getattr(e, "exceptions", ()) if any(t.__name__ == "BaseExceptionGroup" for t in type(e).__mro__) else ()  # Python 3.10 has none of its own


def _find(e: BaseException | None, kind: type, causes: bool = False, depth: int = 10) -> Any:
    """This error or one inside of it, whichever is of this kind. causes: also one that it was raised `from`."""
    if e is None or isinstance(e, kind) or not depth:
        return e if isinstance(e, kind) else None
    below = (_find(x, kind, causes, depth - 1) for x in (*_inside(e), *((e.__cause__,) if causes else ())))
    return next((x for x in below if x is not None), None)


def _step_error(e: BaseException) -> StepError | None:
    """The step whose failure an error is about."""
    return _find(e, StepError, causes=True)


def _failed(e: BaseException) -> dict:
    while len(_inside(e)) == 1:
        e = _inside(e)[0]  # the group itself only says that there was one
    return _some(error=_wire_error(e), retryAfterMs=getattr(_find(e, RetryAfterError), "after", None))


def _some(**fields: Any) -> dict:
    return {k: v for k, v in fields.items() if v is not None and v != ""}


# ---- values ----

_UNITS = {"ms": 1, "s": 1000, "m": 60_000, "h": 3_600_000, "d": 86_400_000, "w": 604_800_000}
_MOST = 2 ** 53 - 1


def _show(v: Any) -> str:
    return json.dumps(v, ensure_ascii=False)[:200] if isinstance(v, str) else repr(v)[:200]


def _ms(time_: Duration) -> int:
    n = math.nan
    if isinstance(time_, _dt.timedelta):
        n = time_.total_seconds() * 1000
    elif isinstance(time_, (int, float)) and not isinstance(time_, bool):
        n = time_ * 1000
    elif isinstance(time_, str) and re.fullmatch(r"(\s*\d+(\.\d+)?\s*(ms|[smhdw]))+\s*", time_, re.ASCII):
        n = sum(float(x) * _UNITS[u] for x, u in re.findall(r"(\d+(?:\.\d+)?)\s*(ms|[smhdw])", time_))
    if 0 <= n <= _MOST:
        return round(n)
    raise NoRetryError(f'{_show(time_)} is no length of time. Write seconds, or "30s", "5m", "2h", "1d"')


def _limit(time_: Duration | None) -> int | None:
    """The time for a step or a wait. Kild takes 0 for "none was given"."""
    return None if time_ is None else max(1, _ms(time_))


def _tries(n: Any) -> int | None:
    if n is None:
        return None
    if n == math.inf or isinstance(n, int) and not isinstance(n, bool) and n >= 0:
        return int(min(n, 100))
    raise NoRetryError(f"retries is {_show(n)}, and has to be a whole number from 0 to 100")


def _text(v: Any, what: str) -> str | None:
    """What Kild compares as text. Empty would mean that there is none, and then a wait hears every event."""
    if v is None or isinstance(v, str) and v:
        return v
    if isinstance(v, uuid.UUID) or isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v):
        return str(int(v) if isinstance(v, float) and v.is_integer() else v)
    raise NoRetryError(f"{what} is {'empty' if v == '' else _show(v)}, and has to be text or a number")


def _word(v: Any, what: str) -> str:
    if isinstance(v, str) and v:
        return v
    raise NoRetryError(f"{what} is {'empty' if v == '' else _show(v)}, and has to be a text")


def _when(s: str) -> _dt.datetime:
    """RFC 3339. Python before 3.11 knows neither Z nor nine digits."""
    m = re.fullmatch(r"(.{19})(?:\.(\d+))?(Z|[+-]\d\d:\d\d)", s)
    if not m:
        raise ValueError(f"no time: {s}")
    return _dt.datetime.fromisoformat(f"{m[1]}.{(m[2] or '')[:6]:0<6}{'+00:00' if m[3] == 'Z' else m[3]}")


def _iso(t: _dt.datetime) -> str:
    """One without a time zone is in that of the server, as everywhere in Python."""
    return t.astimezone(_dt.timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


class _NoJSON(Exception):
    pass


def _plain(v: Any) -> Any:
    """What json does not know by itself."""
    if isinstance(v, _dt.datetime):
        return _iso(v)
    if isinstance(v, (_dt.date, _dt.time)):
        return v.isoformat()
    if isinstance(v, (uuid.UUID, decimal.Decimal, os.PathLike)):
        return str(v)
    if isinstance(v, _dt.timedelta):
        return v.total_seconds()
    if isinstance(v, enum.Enum):
        return v.value
    if isinstance(v, (bytes, bytearray, memoryview)):
        raise _NoJSON("bytes, which JSON does not know. Write them as base64 text, or store them in a bucket and use the name")
    if dataclasses.is_dataclass(v) and not isinstance(v, type):
        return {f.name: getattr(v, f.name) for f in dataclasses.fields(v)}
    if callable(getattr(v, "model_dump", None)):  # pydantic
        return v.model_dump(mode="json")
    if isinstance(v, (set, frozenset, Mapping)) or type(v).__name__ in ("dict_keys", "dict_values", "map", "filter", "generator"):
        return dict(v) if isinstance(v, Mapping) else list(v)
    raise TypeError(f"{type(v).__name__} is nothing that JSON knows")


def _whole(digits: str) -> int:
    n = int(digits)  # one that survives a reader with only doubles is fine, in full or in the short form that JavaScript writes
    if abs(n) > _MOST and (abs(n) > 1 << 1000 or n not in (int(float(n)), int(decimal.Decimal(repr(float(n)))))):
        raise _NoJSON(f"the whole number {digits[:40]}, which readers of JSON round, because it is beyond 2^53. Write it as text")
    return n


def _size(n: int) -> str:
    return f"{n / (1 << 20):.1f} MiB".replace(".0", "") if n >= 1 << 20 else f"{n / 1024:.1f} KiB".replace(".0", "") if n >= 1024 else f"{n} bytes"


def _json(value: Any, what: str, most: int) -> str | None:
    """Writes a value for Kild. What cannot be written fails for good: the code ran, and would only run again."""
    if value is None:
        return None
    try:
        s = json.dumps(value, ensure_ascii=False, separators=(",", ":"), allow_nan=False, default=_plain)
        if re.search(r"\d{16}", s, re.ASCII):
            json.loads(s, parse_int=_whole)
    except _NoJSON as e:
        raise NoRetryError(f"{what} has {e}") from None
    except ValueError as e:
        if "JSON compliant" in str(e):
            raise NoRetryError(f"{what} has a number that JSON does not know: NaN or Infinity. Give null or a text instead") from None
        raise NoRetryError(f"{what} cannot be stored as JSON: {e}") from None
    except (TypeError, RecursionError) as e:
        raise NoRetryError(f"{what} cannot be stored as JSON: {e}") from None
    try:
        n = len(s) if s.isascii() else len(s.encode())
    except UnicodeEncodeError:  # half a character, which JSON can only write as its number
        s = json.dumps(json.loads(s), separators=(",", ":"))
        n = len(s)
    if n > most:
        raise NoRetryError(f"{what} has {_size(n)}, and {_size(most)} is the most (workflows.step.max_result). Store the data in a bucket and use its name")
    return s


# ---- what a workflow gets ----

@dataclasses.dataclass
class Event:
    """What started a run, or what a step waited for."""
    name: str
    """start, schedule, queue, webhook, or the name the event was sent with."""
    data: Any
    at: _dt.datetime
    id: str = ""
    match: str = ""
    queue: str = ""
    """Where a message came from."""
    headers: Mapping[str, str] = dataclasses.field(default_factory=dict)
    """Of a call of the webhook, with lower-case names and without those that hold a password or the signature."""


def _event(e: Mapping[str, Any]) -> Event:
    return Event(e["name"], e.get("data"), _when(e["at"]), e.get("id") or "", e.get("match") or "", e.get("queue") or "", e.get("headers") or {})


@dataclasses.dataclass(frozen=True)
class Run:
    id: str
    started_at: _dt.datetime
    parent: str = ""


@dataclasses.dataclass
class StepContext:
    """What the function of a step gets, if it takes an argument."""
    key: str
    """The same on every try of this step, and no other step has it: an idempotency key for the services you call."""
    attempt: int
    """1 is the first try."""
    last_try: bool
    """No try comes after this one."""
    expired: threading.Event
    """Set when the step's time is over. An `async def` is cancelled then, a plain function cannot be: it has to look."""


@dataclasses.dataclass
class UndoContext(StepContext):
    """What an undo function gets."""
    result: Any = None
    """What the step gave. None when `uncertain`."""
    uncertain: bool = False
    """The step failed, or its answer got lost: it may have done all, a part or nothing. Look before you take something back."""
    error: Failure | None = None
    """Why the run failed. None: somebody cancelled it."""


@dataclasses.dataclass
class Context:
    """What the function of a workflow gets that is an `async def`."""
    event: Event
    step: Step
    run: Run


@dataclasses.dataclass
class PlainContext:
    """What the function of a workflow gets that is a plain `def`."""
    event: Event
    step: PlainStep
    run: Run


class Step:
    """The steps of an `async def` workflow. Each call asks for its step at once. Await it now, or several together with asyncio.gather."""

    def __init__(self, play: _Play):
        self._play = play

    def run(self, name: str, fn: Callable[..., Any], *, retries: int | None = None, timeout: Duration | None = None, undo: Callable[..., Any] | None = None) -> Awaitable[Any]:
        """Runs the function once and stores what it returns, as JSON. One that raises is tried again, then it raises a StepError here.

        A plain function runs in a thread, an `async def` in the loop. It gets a StepContext if it takes an argument.
        retries: tries after the first, at most 100. Default: the workflow's, else the setting workflows.step.retries.
        timeout: how long one try may take. Default: the workflow's, else workflows.step.timeout.
        undo: takes back what the step did. Kild calls it with an UndoContext when the run has failed for good, or was cancelled with
        undo: for the last step first. It is tried again like a step (workflows.undo.retries), so it has to cope with being called twice."""
        if not callable(fn):
            raise NoRetryError(f'step.run("{name}") needs a function: step.run("{name}", lambda: …)' + (". Give the function itself and do not call it" if inspect.isawaitable(fn) else ""))
        if undo is not None and not callable(undo):
            raise NoRetryError(f'the undo of step.run("{name}") is {_show(undo)}, and has to be a function: undo=lambda u: …')
        return self._play.ask("run", name, _some(retries=_tries(retries), timeoutMs=_limit(timeout), undo=True if undo else None), fn=fn, undo=undo)

    def sleep(self, name: str, time: Duration) -> Awaitable[None]:
        """Waits without using anything: the service may sleep, restart or be deployed meanwhile."""
        return self._play.ask("sleep", name, {"ms": _ms(time)})

    def sleep_until(self, name: str, time: _dt.datetime | str) -> Awaitable[None]:
        """A datetime without a time zone is in that of the server."""
        try:
            t = time if isinstance(time, _dt.datetime) else _when(time)
            until = _iso(t)
        except (TypeError, ValueError, OverflowError):
            raise NoRetryError(f'step.sleep_until("{name}"): {_show(time)} is no time. Give a datetime, or a text like "2026-12-31T09:00:00Z"') from None
        return self._play.ask("sleep", name, {"until": until})

    def wait_for_event(self, name: str, event: str, *, match: Any = None, timeout: Duration | None = None) -> Awaitable[Event | None]:
        """Waits for an event sent after this run began. One that came before this step counts too, once. None: it did not come in time."""
        return self._play.ask("wait", name, _some(event=_word(event, "the event"), match=_text(match, "match"), timeoutMs=_limit(timeout)))

    def start(self, name: str, workflow: str | Workflow, data: Any = None, *, service: str | None = None, key: Any = None) -> Awaitable[str]:
        """Starts another workflow and goes on. Gives the id of its run."""
        return self._play.ask("start", name, _some(**_whom(workflow, service), key=_text(key, "key")), data=self._data(name, data))

    def call(self, name: str, workflow: str | Workflow, data: Any = None, *, service: str | None = None) -> Awaitable[Any]:
        """Starts another workflow, waits for it and gives its result. Raises a StepError if it fails."""
        return self._play.ask("call", name, _whom(workflow, service), data=self._data(name, data))

    def send(self, name: str, event: str, data: Any = None, *, match: Any = None, id: Any = None) -> Awaitable[str]:
        """Sends an event, exactly once. Gives its id."""
        return self._play.ask("send", name, _some(event=_word(event, "the event"), match=_text(match, "match"), key=_text(id, "id")), data=self._data(name, data))

    def _data(self, name: str, data: Any) -> str | None:
        return _json(data, f'The data of step "{name}"', self._play.req["maxBytes"])


class PlainStep:
    """The steps of a plain `def` workflow: the same calls as those of Step, and each one waits for its step."""

    def __init__(self, play: _Play):
        self._play = play

    def run(self, name: str, fn: Callable[..., Any], *, retries: int | None = None, timeout: Duration | None = None, undo: Callable[..., Any] | None = None) -> Any:
        return self._play.block(lambda s: s.run(name, fn, retries=retries, timeout=timeout, undo=undo))

    def sleep(self, name: str, time: Duration) -> None:
        return self._play.block(lambda s: s.sleep(name, time))

    def sleep_until(self, name: str, time: _dt.datetime | str) -> None:
        return self._play.block(lambda s: s.sleep_until(name, time))

    def wait_for_event(self, name: str, event: str, *, match: Any = None, timeout: Duration | None = None) -> Event | None:
        return self._play.block(lambda s: s.wait_for_event(name, event, match=match, timeout=timeout))

    def start(self, name: str, workflow: str | Workflow, data: Any = None, *, service: str | None = None, key: Any = None) -> str:
        return self._play.block(lambda s: s.start(name, workflow, data, service=service, key=key))

    def call(self, name: str, workflow: str | Workflow, data: Any = None, *, service: str | None = None) -> Any:
        return self._play.block(lambda s: s.call(name, workflow, data, service=service))

    def send(self, name: str, event: str, data: Any = None, *, match: Any = None, id: Any = None) -> str:
        return self._play.block(lambda s: s.send(name, event, data, match=match, id=id))


def _whom(to: str | Workflow, service: str | None) -> dict:
    return _some(workflow=_word(to.name if isinstance(to, Workflow) else to, "the workflow"), service=None if service is None else _word(service, "service"))


# ---- what a workflow is ----

_PER = re.compile(r"event\.(name|match|data(\.[\w$-]{1,100}){0,10})")


@dataclasses.dataclass(frozen=True)
class Limit:
    """How many runs of a workflow are worked on at once. A run that sleeps or waits for something else does not count."""
    at_once: int | None = None
    """Runs at once, for each value of `per`."""
    total: int | None = None
    """Runs at once over all values of `per`, which take turns."""
    per: str | None = None
    """Counted for each value of something in the event, like "event.data.customer". Without it: all runs together."""
    when_full: str | None = None
    """wait: for its turn. replace: the oldest run is cancelled for the new one. drop: the new one is cancelled. The last two count a run until it is over."""


@dataclasses.dataclass(frozen=True)
class Rate:
    """How many runs of a workflow begin in a time."""
    starts: int
    every: Duration
    """In this time: "1m", "1h"."""
    per: str | None = None
    when_full: str | None = None
    """wait or drop."""


class Workflow:
    """Made by `workflow`. Calling it calls the function."""

    def __init__(self, name: str, fn: Callable[[Any], Any], on: Mapping[str, str] | Sequence[Mapping[str, str]] | None = None, retries: int | None = None,
                 timeout: Duration | None = None, limit: Limit | None = None, rate: Rate | None = None):
        def no(why: str) -> None:
            raise TypeError(f'The workflow "{name}" {why}')

        if not isinstance(name, str) or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,99}", name):
            raise TypeError(f"{_show(name)} is no usable name for a workflow: letters, digits, dots, dashes and underscores, at most 100")
        if not callable(fn):
            no(f'has no function. Write @workflow("{name}") above it')
        self.name, self.fn = name, fn
        self.plain = not inspect.iscoroutinefunction(inspect.unwrap(fn)) and not inspect.iscoroutinefunction(getattr(fn, "__call__", None))
        on = [] if on is None else [on] if isinstance(on, Mapping) else list(on)
        for t in on:  # Kild checks all of this too. Here a mistake shows when the app starts
            kinds = [k for k in ("event", "cron", "queue", "webhook") if k in t]
            if len(kinds) != 1 or not all(isinstance(v, str) for v in t.values()) or set(t) - {kinds[0], "timezone" if kinds == ["cron"] else kinds[0]}:
                no('has a trigger that is neither {"event": "…"}, {"cron": "…", "timezone": "…"}, {"queue": "…"} nor {"webhook": "…"}')
            if t.get("webhook", "open") not in ("github", "stripe", "standard", "secret", "open"):
                no(f'has a webhook that is checked as {_show(t["webhook"])}, and it can be "github", "stripe", "standard", "secret" or "open"')
        for x in (limit, rate):
            if x is not None and x.per is not None and not (isinstance(x.per, str) and _PER.fullmatch(x.per)):
                no(f'counts per {_show(x.per)}. Write where the value is in the event, like "event.data.customer"')

        def whole(n: Any) -> bool:
            return isinstance(n, int) and not isinstance(n, bool) and 0 < n <= 1_000_000

        self.wire = _some(name=name, on=[dict(t) for t in on] or None, retries=_tries(retries), timeoutMs=_limit(timeout))
        if limit is not None:
            if limit.at_once is None and limit.total is None or not all(n is None or whole(n) for n in (limit.at_once, limit.total)):
                no("has a limit without a number: Limit(at_once=10) or Limit(total=50), from 1 to 1000000")
            if limit.when_full not in (None, "wait", "replace", "drop"):
                no(f'has a limit with when_full={_show(limit.when_full)}, and it can be "wait", "replace" or "drop"')
            if limit.total is not None and limit.when_full not in (None, "wait"):
                no('has a limit with a total, which only goes with when_full="wait"')
            self.wire["limit"] = _some(atOnce=limit.at_once, total=limit.total, per=limit.per, whenFull=limit.when_full)
        if rate is not None:
            if not whole(rate.starts):
                no('has a rate without a number: Rate(starts=100, every="1h"), from 1 to 1000000')
            if not 1000 <= _ms(rate.every) <= 30 * _UNITS["d"]:
                no(f'has a rate for {_show(rate.every)}, and it can be from "1s" to "30d"')
            if rate.when_full not in (None, "wait", "drop"):
                no(f'has a rate with when_full={_show(rate.when_full)}, and it can be "wait" or "drop"')
            self.wire["rate"] = _some(starts=rate.starts, everyMs=_ms(rate.every), per=rate.per, whenFull=rate.when_full)
        functools.update_wrapper(self, fn, updated=())

    def __call__(self, *args: Any, **kwargs: Any) -> Any:
        return self.fn(*args, **kwargs)


def workflow(name: str, *, on: Mapping[str, str] | Sequence[Mapping[str, str]] | None = None, retries: int | None = None, timeout: Duration | None = None,
             limit: Limit | None = None, rate: Rate | None = None) -> Callable[[Callable[[Any], Any]], Workflow]:
    """Makes a workflow of the function below it.

    on: what starts it, besides `start` and the Run button: {"event": "…"}, {"cron": "0 3 * * *", "timezone": "Europe/Berlin"}, {"queue": "…"},
    {"webhook": "github"}, or a list of them. A webhook is checked as github, stripe, standard (Standard Webhooks, Svix) by its signature, secret
    (a header has it), or open: not at all, so anyone with the address can start the workflow.
    retries, timeout: for its steps, unless they say their own."""
    return lambda fn: Workflow(name, fn, on, retries, timeout, limit, rate)


# ---- one pass through a workflow's function ----

@dataclasses.dataclass(frozen=True)
class _Scope:
    run: str
    step: str | None = None


_scope: contextvars.ContextVar[_Scope | None] = contextvars.ContextVar("kild_workflow", default=None)


class _Asked(asyncio.Future):
    """A future that knows whether anybody waits for it."""
    wanted = False

    def __await__(self):  # type: ignore[override]
        self.wanted = True
        return super().__await__()

    __iter__ = __await__

    def add_done_callback(self, fn, *, context=None):  # type: ignore[override]
        self.wanted = True
        super().add_done_callback(fn, context=context)


@dataclasses.dataclass
class _Wanted:
    id: str
    kind: str
    wire: dict
    future: _Asked | None = None
    data: str | None = None  # JSON that is written already
    fn: Callable[..., Any] | None = None
    undo: Callable[..., Any] | None = None
    context: Callable[[StepContext], StepContext] | None = None  # makes of it what an undo gets

    def named(self) -> dict:
        return {"id": self.id, "kind": self.kind, "state": "new", **self.wire, "_data": self.data}


_TICKS = 1000  # rounds of the loop that the code between two steps gets before it counts as one that waits
# shortcut: uvloop does not show what is about to run, so there the order is only certain for up to 15 tasks inside each other
_TICKS_BLIND = 32
_GRACE = 0.01  # seconds that other branches get to name a step, when nothing would ask them again for long
_UNDO = "#undo"  # behind the id of a step: the step that takes it back


class _Play:
    def __init__(self, flow: Workflow, req: dict):
        self.flow, self.req, self.loop = flow, req, asyncio.get_running_loop()
        self.steps: list[dict] = req.get("steps") or []
        self.stored = {s["id"]: s for s in self.steps}
        self.asked: dict[str, _Wanted] = {}
        self.fresh: list[_Wanted] = []
        self.seen = 0  # seq of the last result that was handed out, and of the last one there is
        self.last = max((s.get("seq") or 0 for s in self.steps), default=0)
        self.counts: dict[str, int] = {}
        self.moves = 0
        self.over = False
        self.end: tuple[bool, Any] | None = None
        self.doing: dict[str, Any] | None = None  # the step that is done right away, so that Kild can show it while it runs
        self.wake: asyncio.Future | None = None
        self.task: asyncio.Task | None = None
        self.thread: threading.Thread | None = None
        self.step = Step(self)
        self.scope = _Scope(req["run"]["id"])

    def moved(self) -> None:
        self.moves += 1
        if self.wake is not None and not self.wake.done():
            self.wake.set_result(None)

    async def move(self, seconds: float) -> None:
        """Waits for the function to do something, at most this long."""
        if seconds <= 0:
            return
        self.wake = self.loop.create_future()
        await asyncio.wait({self.wake}, timeout=seconds)
        self.wake = None

    async def rest(self) -> None:
        """Lets everything run that can run now. A plain function has one thread, which says itself when it goes on."""
        if self.flow.plain:
            return
        ready = getattr(self.loop, "_ready", None)
        for _ in range(_TICKS_BLIND if ready is None else _TICKS):
            await asyncio.sleep(0)
            # Whatever else the app does at the same time has another context.
            if ready is not None and not any(h._context.get(_scope) is self.scope for h in ready.copy()):
                return

    def ask(self, kind: str, name: str, wire: dict, *, data: str | None = None, fn: Callable[..., Any] | None = None, undo: Callable[..., Any] | None = None) -> _Asked:
        inside = _scope.get()
        if inside is not None and inside.step is not None:
            raise NoRetryError(f'step "{name}" was asked for inside of step "{inside.step}". Steps cannot be nested: call it in the workflow, before or after that step')
        if not isinstance(name, str) or not 0 < len(name) <= 200:
            raise NoRetryError("a step needs a name of 1 to 200 characters as its first argument")
        if "#" in name:
            raise NoRetryError(f'the step name "{name}" has a #, which Kild uses to count steps of the same name')
        n = self.counts[name] = self.counts.get(name, 0) + 1
        id_ = name if n == 1 else f"{name}#{n}"
        w = _Wanted(id_, kind, {**wire, "seen": self.seen} if self.seen < self.last else wire, _Asked(loop=self.loop), data, fn, undo)
        if self.over:  # Kild has its answer, and asks again
            w.future.cancel()
            return w.future
        self.asked[id_] = w
        if id_ not in self.stored:
            self.fresh.append(w)
        self.moved()
        return w.future

    def block(self, ask: Callable[[Step], _Asked]) -> Any:
        """Asks for a step from the thread of a plain function, and waits for it."""
        inside = _scope.get()
        if threading.current_thread() is not self.thread and (inside is None or inside.step is None):
            raise NoRetryError("a step was asked for in another thread than that of the workflow. Write the workflow as `async def` and use asyncio.gather for steps side by side")
        box: queue.SimpleQueue = queue.SimpleQueue()

        def begin() -> None:
            try:
                future = ask(self.step)
            except BaseException as e:  # noqa: BLE001 - it belongs to the code of the workflow
                return box.put((False, e))
            future.add_done_callback(done)

        def done(f: _Asked) -> None:
            e = _Suspended() if f.cancelled() else f.exception()
            box.put((True, f.result()) if e is None else (False, e))

        try:
            self.loop.call_soon_threadsafe(begin, context=contextvars.copy_context())
        except RuntimeError:  # the server is going down
            raise _Suspended from None
        ok, value = box.get()
        if ok:
            return value
        raise value

    def begin(self) -> None:
        """Starts the function."""
        run = self.req["run"]
        event, about = _event(self.req["event"]), Run(run["id"], _when(run["startedAt"]), run.get("parent") or "")
        c = PlainContext(event, PlainStep(self), about) if self.flow.plain else Context(event, self.step, about)
        own = contextvars.copy_context()
        own.run(_scope.set, self.scope)

        def ended(ok: bool, value: Any) -> None:
            self.end = (ok, value)
            self.moved()

        if self.flow.plain:
            def work() -> None:
                try:
                    value = own.run(self.flow.fn, c)
                    if inspect.iscoroutine(value):
                        value.close()
                        raise TypeError(f'The function of the workflow "{self.flow.name}" gave a coroutine and was not written as `async def`')
                    out = (True, value)
                except _Suspended:
                    return
                except BaseException as e:  # noqa: BLE001 - also SystemExit: it ends this run and not the app
                    out = (False, e)
                _tell(self.loop, ended, *out)

            self.thread = threading.Thread(target=work, name=f"kild-workflow-{self.flow.name}", daemon=True)
            self.thread.start()
            return

        async def main() -> tuple[bool, Any]:
            try:
                return True, await self.flow.fn(c)
            except asyncio.CancelledError:
                raise
            except BaseException as e:  # noqa: BLE001 - see above
                return False, e

        def done(t: asyncio.Task) -> None:
            _keep.discard(t)
            ended(*((False, RuntimeError("The workflow was cancelled by its own code")) if t.cancelled() else t.result()))

        self.task = own.run(self.loop.create_task, main())
        _keep.add(self.task)
        self.task.add_done_callback(done, context=own)  # rest() waits for what has this context

    def stop(self) -> None:
        """The answer is there. The function ends where it waits; what it opened `with` is closed."""
        self.over = True
        if self.task is not None and not self.task.done():
            self.task.cancel()
        for w in self.asked.values():
            if not w.future.done():
                w.future.cancel()

    def give(self, s: dict, w: _Wanted) -> None:
        """Gives a step the result that is stored."""
        if w.future.done():
            return  # the code cancelled it
        if s["state"] == "failed":
            e = s.get("error") or {"message": "The step failed"}
            w.future.set_exception(StepError(s["id"], _failure(e)))
            w.future.exception()  # an error nobody waits for is no news for the log
            return
        r = s.get("result")
        w.future.set_result(None if s["kind"] == "sleep" else _event(r) if s["kind"] == "wait" and r else r["id"] if s["kind"] in ("start", "send") else r)


_keep: set[asyncio.Task] = set()  # the loop itself has only weak references


def _failure(e: Mapping[str, Any]) -> Failure:
    return Failure(e.get("message") or "", e.get("name") or "", e.get("code") or "", e.get("stack") or "")


def _tell(loop: asyncio.AbstractEventLoop, fn: Callable[..., Any], *args: Any) -> None:
    try:
        loop.call_soon_threadsafe(fn, *args)
    except RuntimeError:
        pass  # the server is going down


async def _play(p: _Play) -> dict:
    flow, req = p.flow, p.req
    finished = sorted((s for s in p.steps if s.get("seq")), key=lambda s: s["seq"])
    until = time.monotonic() + req["timeoutMs"] / 1000
    patience = req["patienceMs"] / 1000
    step = req.get("step") or None
    # The step that this request is about: the function runs as far as there.
    aim = step[:-len(_UNDO)] if step and req["type"] == "undo" else step
    given, seen, last, waited = 0, -1, time.monotonic(), False
    try:
        p.begin()
        while True:
            if p.moves != seen:
                seen, last = p.moves, time.monotonic()
                await p.rest()
                continue  # until it has come to rest
            target = p.asked.get(aim) if aim else None
            if target:
                if target.kind != "run":
                    return _mismatch(p, p.stored[target.id], target)
                do = _take_back if req["type"] == "undo" else _work
                return {"status": 206, "steps": [await do(target, req, until - time.monotonic())]}
            if p.end:
                break
            # The results in the order in which the steps finished, one after the other: so branches that run side by
            # side meet their results, and name new steps, in the same order every time.
            next_ = finished[given] if given < len(finished) else None
            w = p.asked.get(next_["id"]) if next_ else None
            if next_ and w:
                if next_["kind"] != w.kind:
                    return _mismatch(p, next_, w)
                given += 1
                p.seen = next_["seq"]
                p.give(next_, w)
                seen = -1
                continue
            missing = next_ or next((s for s in p.steps if s["id"] not in p.asked or p.asked[s["id"]].kind != s["kind"]), None)
            open_ = [s for s in p.steps if s["state"] == "open" and s["id"] in p.asked]
            if not missing and not step and (p.fresh or open_):
                if not waited and not any(k == "run" for k in [*(f.kind for f in p.fresh), *(s["kind"] for s in open_)]):  # nothing that would soon bring the next request
                    waited = True
                    await p.move(_GRACE)
                    continue
                return await _name(p, bool(open_), until)
            # Something the function did before does not come. As long as it waits for nothing of Kild's, it is busy
            # with something else, and has the whole time for it.
            stuck, now = bool(p.fresh or open_), time.monotonic()
            if stuck and now - last >= patience:
                return _mismatch(p, missing or p.stored[aim], missing and p.asked.get(missing["id"]))
            if now >= until:
                return {"status": 500, "error": {"name": "TimeoutError", "message": f"The code between the steps took longer than {req['timeoutMs'] / 1000:g} s, or waits for something that never comes. Put what takes time into a step"}}
            await p.move(min(until - now, patience - (now - last)) if stuck else until - now)
        ok, value = p.end
        if not ok:
            return _failure_answer(value)
        missing = next((s for s in p.steps if s["id"] not in p.asked), None)
        if missing:
            return _mismatch(p, missing)
        if step:
            return _mismatch(p, p.stored[aim])
        # Steps nobody waits for: the code forgot an await. They are done all the same.
        left = [w for w in p.asked.values() if not w.future.wanted]
        if any(f in left for f in p.fresh):
            return {"status": 206, "steps": [f.named() for f in p.fresh if f in left]}
        if any(w.kind == "run" and p.stored.get(w.id, {}).get("state") == "open" for w in left):
            return {"status": 206}
        return {"status": 200, "_result": _json(value, f'The result of the workflow "{flow.name}"', req["maxBytes"])}
    except Exception as e:  # noqa: BLE001 - the run fails, and not the app
        return _failure_answer(e)
    finally:
        p.stop()


def _failure_answer(e: BaseException) -> dict:
    return {"status": 422 if _find(e, NoRetryError) or _step_error(e) else 500, **_failed(e)}


def _mismatch(p: _Play, was: dict, is_: _Wanted | None = None) -> dict:
    other = is_ or (p.fresh[0] if p.fresh else None)
    kinds = other is not None and other.id == was["id"]

    def label(id_: str, kind: str) -> str:
        return f"{id_} ({kind})" if kinds else id_

    return {"status": 409, "mismatch": _some(position=was["position"], was=label(was["id"], was["kind"]), **({"is": label(other.id, other.kind)} if other else {}))}


async def _name(p: _Play, open_: bool, until: float) -> dict:
    """Names the new steps. A single one that nothing runs beside is done right away."""
    req, left = p.req, until - time.monotonic()
    one = p.fresh[0] if len(p.fresh) == 1 else None
    own = one.wire.get("timeoutMs") if one else None
    done = None
    if one and one.kind == "run" and not open_ and not req.get("announce") and (own is None or own / 1000 <= left):
        p.doing = {"doing": one.id, **({"undo": True} if one.wire.get("undo") else {})}
        done = await _work(one, req, left if own is None else own / 1000)
    # Kild reads a limited answer. What does not fit is named the next time.
    steps, room = [], req["maxBytes"] * 2
    for w in p.fresh:
        if steps and room <= 0:
            break
        steps.append({**w.named(), **(done if done and w is one else {})})  # others may have been named while it was done
        room -= len(w.data or "")
    return {"status": 206, "steps": steps}


def _encode(answer: dict) -> bytes:
    def put(o: dict) -> str:
        """Results, data and steps are JSON already."""
        raw = {k: o.pop("_" + k, None) for k in ("result", "data", "steps")}
        s = json.dumps(o, ensure_ascii=False, separators=(",", ":"))
        for k, v in raw.items():
            if v is not None:
                s = f'{s[:-1]}{"," if len(s) > 2 else ""}"{k}":{v}}}'
        return s

    answer = dict(answer)
    steps = answer.pop("steps", None)
    if steps is not None:
        answer["_steps"] = "[" + ",".join(put(dict(s)) for s in steps) + "]"
    s = put(answer)
    return s.encode("utf-8", "replace")


# ---- doing a step ----

@dataclasses.dataclass
class _Memo:
    task: asyncio.Task
    asked: int | None
    retried_at: str | None
    done: bool = False
    size: int = 0
    at: float = 0


# Steps that run, and results Kild may not have yet. If Kild restarts or an answer gets lost, it asks again and the step does not run twice.
_memories: weakref.WeakKeyDictionary[asyncio.AbstractEventLoop, dict[str, _Memo]] = weakref.WeakKeyDictionary()
_KEEP_TIME, _KEEP_BYTES, _KEEP_COUNT = 600, 16 << 20, 1000


def _memory() -> dict[str, _Memo]:
    return _memories.setdefault(asyncio.get_running_loop(), {})


def _forget(req: dict) -> None:
    memory = _memory()
    for s in req.get("steps") or []:
        if s["state"] != "open":
            memory.pop(f"{req['run']['id']}/{s['id']}", None)
    done = [(k, m) for k, m in memory.items() if m.done]  # the oldest first
    count, size = len(done), sum(m.size for _, m in done)
    for k, m in done:
        if count <= _KEEP_COUNT and size <= _KEEP_BYTES and time.monotonic() - m.at < _KEEP_TIME:
            continue
        del memory[k]
        count, size = count - 1, size - m.size


async def _work(w: _Wanted, req: dict, seconds: float) -> dict:
    key, memory = f"{req['run']['id']}/{w.id}", _memory()
    have, asked, retried = memory.get(key), req.get("asked"), req["run"].get("retriedAt")
    # Retry takes steps back, and then what is known of one with this name is over. Kild says when it asked for the
    # step, unless that was done right away in a request of the function: then only the time of the last Retry tells.
    if have and (have.retried_at == retried if have.asked is None else have.asked == asked):
        return await asyncio.shield(have.task)
    m = memory[key] = _Memo(asyncio.get_running_loop().create_task(_do(w, req, key, max(seconds, 0.001))), asked, retried)
    done = await asyncio.shield(m.task)
    if done["state"] == "done":
        m.done, m.size, m.at = True, len(done.get("_result") or ""), time.monotonic()
    elif memory.get(key) is m:
        del memory[key]  # the next try runs it again
    return done


async def _take_back(w: _Wanted, req: dict, seconds: float) -> dict:
    """Undoes a step. If it still runs in this process, it gets to its end first, and then it is known what it did."""
    id_, u = w.id + _UNDO, req.get("undo") or {}
    if w.undo is None:
        return {"id": id_, "kind": "undo", "state": "failed", "final": True, "error": {"message": f'The code of this version has no undo for step "{w.id}"'}}
    until = time.monotonic() + seconds
    result, uncertain = u.get("result"), bool(u.get("uncertain"))
    memo = _memory().get(f"{req['run']['id']}/{w.id}") if uncertain else None
    if memo:
        first = await asyncio.shield(memo.task)  # it ends by itself, at the latest after its time
        if first["state"] == "done":
            result, uncertain = json.loads(first.get("_result") or "null"), False
    error = _failure(u["error"]) if u.get("error") else None
    back = _Wanted(id_, "undo", {}, fn=w.undo, context=lambda c: UndoContext(c.key, c.attempt, c.last_try, c.expired, result, uncertain, error))
    return await _work(back, req, until - time.monotonic())


def _takes_argument(fn: Callable[..., Any]) -> bool:
    """lambda x=x: … is how a loop binds its variable, and wants nothing."""
    try:
        return any(p.kind is p.VAR_POSITIONAL or p.kind in (p.POSITIONAL_ONLY, p.POSITIONAL_OR_KEYWORD) and p.default is p.empty for p in inspect.signature(fn).parameters.values())
    except (TypeError, ValueError):
        return False


async def _do(w: _Wanted, req: dict, key: str, seconds: float) -> dict:
    attempt = req["attempt"] if req.get("step") else 1
    retries = w.wire.get("retries", req.get("retries") or 0)
    c = StepContext(key, attempt, attempt > retries, threading.Event())
    if w.context:
        c = w.context(c)
    loop = asyncio.get_running_loop()
    own = contextvars.copy_context()
    own.run(_scope.set, _Scope(req["run"]["id"], w.id))
    args = (c,) if _takes_argument(w.fn) else ()

    async def job() -> tuple[bool, Any]:
        try:
            return await act()
        except asyncio.CancelledError:
            raise
        except BaseException as e:  # noqa: BLE001 - also SystemExit: it ends this step and not the app
            return False, e

    async def act() -> tuple[bool, Any]:
        if inspect.iscoroutinefunction(w.fn) or inspect.iscoroutinefunction(getattr(w.fn, "__call__", None)):
            return True, await w.fn(*args)
        # In a thread of its own, and not in one of the loop's few: one that hangs must not hold up the others.
        out: asyncio.Future = loop.create_future()

        def put(ok: bool, value: Any) -> None:
            if not out.done():
                out.set_result((ok, value))

        def work() -> None:
            try:
                r = (True, own.run(w.fn, *args))
            except BaseException as e:  # noqa: BLE001
                r = (False, e)
            _tell(loop, put, *r)

        threading.Thread(target=work, name=f"kild-step-{w.id}", daemon=True).start()
        ok, value = await out
        return ok, await value if ok and inspect.isawaitable(value) else value

    try:
        task = own.run(loop.create_task, job())
        if not (await asyncio.wait({task}, timeout=seconds))[0]:
            c.expired.set()
            task.cancel()
            _keep.add(task)
            task.add_done_callback(lambda t: (_keep.discard(t), t.cancelled() or t.exception()))
            raise TimeoutError(f"The step took longer than {seconds:.1f} s (workflows.step.timeout, or timeout in the code)".replace(".0 s", " s"))
        if task.cancelled():
            raise RuntimeError("The step was cancelled by its own code")
        ok, value = task.result()
        if not ok:
            return _step_failed(w, value)
        if w.kind == "undo":  # what it returns may be anything
            return {"id": w.id, "kind": w.kind, "state": "done"}
        return {"id": w.id, "kind": w.kind, "state": "done", "_result": _json(value, f'The result of step "{w.id}"', req["maxBytes"])}
    except Exception as e:  # noqa: BLE001
        return _step_failed(w, e)


def _step_failed(w: _Wanted, e: BaseException) -> dict:
    return {"id": w.id, "kind": w.kind, "state": "failed", **_failed(e), **({"final": True} if _find(e, NoRetryError) else {})}


# ---- the handlers ----

@dataclasses.dataclass
class _Pending:
    """An answer on its way."""
    answer: asyncio.Task  # → (status, body)
    wait: float = 0  # seconds until Kild wants to hear something
    beat: float = 0  # and after that
    play: _Play | None = None
    named: bool = False

    def sign(self) -> bytes:
        """What is sent while the answer is not there: which step runs, once, and then a space now and then."""
        if self.named or self.play is None or self.play.doing is None:
            return b" "
        self.named = True
        return json.dumps(self.play.doing).encode() + b"\n"


_HEADERS = [("kild-workflows", str(_PROTOCOL)), ("content-type", "application/json"), ("cache-control", "no-store")]
_READ = "something in the app read the body before the workflow handler. Put the handler around the whole app"


class Workflows:
    """Answers Kild's requests for some workflows. Made by `serve`."""

    def __init__(self, workflows: Iterable[Workflow], key: str | None = None):
        self.key = key
        self.flows: dict[str, Workflow] = {}
        for w in workflows:
            if not isinstance(w, Workflow):
                raise TypeError(f'{_show(w)} is no workflow. Write @workflow("name") above the function')
            if w.name in self.flows:
                raise TypeError(f'Two workflows are named "{w.name}". Give one of them another name')
            self.flows[w.name] = w

    def _answer(self, headers: Mapping[str, str], body: bytes | None) -> tuple[dict | None, dict | None]:
        """An answer, or the request that needs work."""
        def no(status: int, code: str, message: str) -> tuple[dict, None]:
            return {"status": status, "error": {"code": code, "message": message}}, None

        key = self.key or os.environ.get("KILD_WORKFLOW_KEY")
        if not key:
            return no(401, "no_key", "KILD_WORKFLOW_KEY is not set")
        id_, at, signature = (headers.get(h) for h in ("webhook-id", "webhook-timestamp", "webhook-signature"))
        if not id_ or not at or not signature:
            return no(401, "signature", "the request is not signed")
        if body is None:
            return no(401, "body", _READ)
        if not _verify(key, id_, at, body, signature):
            return no(401, "signature", "the signature does not fit the request")
        req = json.loads(body)
        now = time.time()
        if not abs(now - int(at)) * 1000 <= req["validMs"]:
            there, here = (_iso(_dt.datetime.fromtimestamp(t, _dt.timezone.utc)) for t in (int(at), now))
            return no(401, "too_old", f"it was signed at {there}, and here it is {here}")
        if req["protocol"] != _PROTOCOL:
            return no(400, "protocol", f"Kild asked in version {req['protocol']} of the protocol, and kild-workflows {VERSION} speaks version {_PROTOCOL}.")
        if req["type"] == "describe":
            return {"status": 200, "sdk": f"python/{VERSION}", "workflows": [w.wire for w in self.flows.values()]}, None
        if req["workflow"] not in self.flows:
            return {"status": 404, "workflows": [{"name": n} for n in self.flows]}, None
        return None, req

    async def _take(self, headers: Mapping[str, str], body: bytes | None) -> _Pending:
        p: _Play | None = None
        try:
            quick, req = self._answer(headers, body)
            if req is not None:
                _forget(req)
                p = _Play(self.flows[req["workflow"]], req)
        except Exception as e:  # noqa: BLE001 - a request that is signed and makes no sense
            quick = _failure_answer(e)

        async def work() -> tuple[int, bytes]:
            a = quick if p is None else await _play(p)
            return a["status"], _encode(a)

        # A task of its own: a connection that closes ends no step.
        task = asyncio.get_running_loop().create_task(work())
        _keep.add(task)
        task.add_done_callback(_keep.discard)
        if p is None:
            return _Pending(task)
        beat = p.req["beatMs"] / 1000
        return _Pending(task, min(p.req.get("nameMs") or p.req["beatMs"], p.req["beatMs"]) / 1000, beat, p)

    def asgi(self, app: Any = None) -> Callable[..., Awaitable[None]]:
        """An ASGI app that answers Kild, and gives every other request to `app`: FastAPI, Starlette, Quart, Django, Litestar."""
        async def handler(scope: Any, receive: Any, send: Any) -> None:
            http_ = scope["type"] == "http"
            headers = {k.decode("latin-1").lower(): v.decode("latin-1") for k, v in scope.get("headers") or []} if http_ else {}
            # With an app behind it only what is for Kild: others sign their webhooks with the same header.
            mine = http_ and (PATH in (scope["path"], scope["path"].removeprefix(scope.get("root_path") or "")) or app is None and "webhook-signature" in headers)
            if not mine:
                if app is not None:
                    return await app(scope, receive, send)
                if scope["type"] == "lifespan":
                    while (m := await receive())["type"] != "lifespan.shutdown":
                        await send({"type": m["type"] + ".complete"})
                    return await send({"type": "lifespan.shutdown.complete"})
                if not http_:
                    return None

            async def begin(status: int, h: list[tuple[str, str]]) -> None:
                await send({"type": "http.response.start", "status": status, "headers": [(k.encode(), v.encode()) for k, v in h]})

            refused = _refuse(scope["method"], mine)
            if refused:
                await begin(refused[0], [("content-type", "text/plain")])
                return await send({"type": "http.response.body", "body": refused[1]})
            parts: list[bytes] = []
            while True:
                m = await receive()
                if m["type"] != "http.request":
                    parts = []
                    break
                parts.append(m.get("body") or b"")
                if not m.get("more_body"):
                    break
            p = await self._take(headers, b"".join(parts) or None)
            await asyncio.wait({p.answer}, timeout=p.wait or None)
            if p.answer.done():
                status, out = p.answer.result()
                await begin(status, [*_HEADERS, ("content-length", str(len(out)))])
                return await send({"type": "http.response.body", "body": out})
            # A space now and then keeps the connection: some servers and proxies close a silent one.
            await begin(202, _HEADERS)
            while not p.answer.done():
                await send({"type": "http.response.body", "body": p.sign(), "more_body": True})
                await asyncio.wait({p.answer}, timeout=p.beat)
            await send({"type": "http.response.body", "body": p.answer.result()[1]})

        return handler

    def wsgi(self, app: Any = None) -> Callable[..., Iterable[bytes]]:
        """A WSGI app that answers Kild, and gives every other request to `app`: Flask, Django, Bottle, Pyramid.

        The workflows run in a thread of their own, with one event loop for the process."""
        def handler(environ: dict, start_response: Any) -> Iterable[bytes]:
            path = environ.get("PATH_INFO") or "/"
            headers = {k[5:].replace("_", "-").lower(): v for k, v in environ.items() if k.startswith("HTTP_")}
            mine = PATH in (path, environ.get("SCRIPT_NAME", "") + path) or app is None and "webhook-signature" in headers
            if not mine and app is not None:
                return app(environ, start_response)
            refused = _refuse(environ["REQUEST_METHOD"], mine)
            if refused:
                start_response(_status(refused[0]), [("content-type", "text/plain")])
                return [refused[1]]
            length, stream = environ.get("CONTENT_LENGTH"), environ["wsgi.input"]
            body = stream.read(int(length)) if length else stream.read() if environ.get("wsgi.input_terminated") else b""
            if not body or length and len(body) < int(length):
                body = None
            loop = _background()
            p = asyncio.run_coroutine_threadsafe(self._take(headers, body), loop).result()

            async def answered() -> tuple[int, bytes]:
                return await asyncio.shield(p.answer)

            answer = asyncio.run_coroutine_threadsafe(answered(), loop)
            try:
                status, out = answer.result(p.wait or None)
            except concurrent.futures.TimeoutError:
                start_response(_status(202), list(_HEADERS))
                return _beats(p, answer)
            start_response(_status(status), [*_HEADERS, ("content-length", str(len(out)))])
            return [out]

        return handler


def _beats(p: _Pending, answer: concurrent.futures.Future) -> Iterable[bytes]:
    while True:
        yield p.sign()
        try:
            out = answer.result(p.beat)[1]
        except concurrent.futures.TimeoutError:
            continue
        yield out
        return


def _status(n: int) -> str:
    return f"{n} {http.HTTPStatus(n).phrase}"


def _refuse(method: str, mine: bool) -> tuple[int, bytes] | None:
    if mine and method == "POST":
        return None
    return 405 if mine else 404, f"Kild asks for workflows with signed POST requests to {PATH}.\n".encode()


def serve(workflows: Iterable[Workflow], *, key: str | None = None) -> Workflows:
    """Answers Kild's requests for these workflows: `serve([…]).asgi(app)` or `serve([…]).wsgi(app)`.

    key: default is the variable KILD_WORKFLOW_KEY, which Kild sets when Workflows is on for the service."""
    return Workflows(workflows, key)


_lock = threading.Lock()
_loop: asyncio.AbstractEventLoop | None = None


def _background() -> asyncio.AbstractEventLoop:
    """The event loop for WSGI servers, which have none."""
    global _loop
    with _lock:
        if _loop is None:
            _loop = asyncio.new_event_loop()
            threading.Thread(target=_loop.run_forever, name="kild-workflows", daemon=True).start()
        return _loop


def _after_fork() -> None:
    """A thread does not survive a fork, and servers like gunicorn and uWSGI may fork after the app is loaded."""
    global _loop, _lock
    _loop, _lock = None, threading.Lock()


if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=_after_fork)


def _verify(secret: str, id_: str, at: str, body: bytes, signatures: str) -> bool:
    """Standard Webhooks: HMAC-SHA256 over id, time and body."""
    try:
        key = base64.b64decode(secret.removeprefix("whsec_"), validate=True)
        int(at)
    except ValueError:
        return False
    if not key:
        return False  # anybody could sign with that
    want = base64.b64encode(hmac.new(key, f"{id_}.{at}.".encode() + body, hashlib.sha256).digest()).decode()
    fits = False
    for s in signatures.split(" "):
        version, _, sig = s.partition(",")
        fits |= version == "v1" and hmac.compare_digest(sig.encode(), want.encode())
    return fits


# ---- starting and sending from anywhere in the app ----

def start(workflow: str | Workflow, data: Any = None, *, service: str | None = None, key: Any = None) -> dict:
    """Starts a workflow: {"id": "run_…", "created": True}. Starting twice with the same key is one run, and then created is False.

    service: the one that has the workflow, by name. Default: this one, else the only one of the environment that has it.
    It waits for Kild. In an `async def`, use astart."""
    return _post("runs", {**_whom(workflow, service), "key": _text(key, "key") or str(uuid.uuid4())}, data)


def send(event: str, data: Any = None, *, match: Any = None, id: Any = None) -> dict:
    """Sends an event to all workflows of the environment: {"id": "…", "started": ["run_…"], "woken": 1}.

    match: only workflows that wait for this event with the same match hear it, and those that name none.
    id: the same event with the same id counts once (workflows.event.keep).
    It waits for Kild. In an `async def`, use asend."""
    return _post("events", _some(name=_word(event, "the event"), match=_text(match, "match"), id=_text(id, "id") or str(uuid.uuid4())), data)


async def astart(workflow: str | Workflow, data: Any = None, *, service: str | None = None, key: Any = None) -> dict:
    """start, for an `async def`."""
    return await asyncio.to_thread(start, workflow, data, service=service, key=key)


async def asend(event: str, data: Any = None, *, match: Any = None, id: Any = None) -> dict:
    """send, for an `async def`."""
    return await asyncio.to_thread(send, event, data, match=match, id=id)


class _Stay(urllib.request.HTTPRedirectHandler):
    """Following a redirect would carry the token to wherever it points."""

    def redirect_request(self, *_: object) -> None:
        return None


@functools.cache
def _opener() -> urllib.request.OpenerDirector:
    return urllib.request.build_opener(_Stay)


def _post(what: str, body: dict, data: Any) -> dict:
    url, token = os.environ.get("KILD_WORKFLOW_URL"), os.environ.get("KILD_WORKFLOW_TOKEN")
    if not url or not token:
        raise WorkflowError("KILD_WORKFLOW_URL and KILD_WORKFLOW_TOKEN are not set. Turn on Workflows for this service in Kild and deploy it", 0, "no_env")
    if not re.match(r"https?://.", url):
        raise WorkflowError(f'KILD_WORKFLOW_URL is "{url}" and names no server, because Kild does not know at which address its services reach it. '
                            "Set dataapi.public_url in Kild's settings and deploy this service again", 0, "no_address")
    scope = _scope.get()
    raw, text = json.dumps({**body, **({"from": scope.run} if scope else {})}), _json(data, "The data", _MOST)
    raw = raw if text is None else f'{raw[:-1]},"data":{text}}}'
    request = urllib.request.Request(f"{url}/{what}", data=raw.encode(), method="POST",
                                     headers={"authorization": f"Bearer {token}", "content-type": "application/json", "user-agent": f"kild-workflows-python/{VERSION}"})
    for attempt in range(5):  # it carries a key or an id, so repeating it does nothing twice
        status, problem, after, reason, to = 0, {}, 0.0, None, None
        try:
            with _opener().open(request, timeout=30) as r:
                return json.loads(r.read())
        except urllib.error.HTTPError as e:
            status, to = e.code, e.headers.get("location")
            try:
                after = float(e.headers.get("retry-after") or 0)
                problem = json.loads(e.read())
            except (ValueError, OSError, HTTPException):
                pass
        except (OSError, HTTPException, ValueError) as e:
            reason = getattr(e, "reason", e)
        if attempt == 4 or status and status != 429 and status < 500:
            break
        time.sleep(min(after, 30) if after > 0 else 0.25 * 2 ** attempt * (0.75 + random.random() / 4))
    if not status:
        raise WorkflowError(f"Kild could not be reached at {url}: {reason}", 0, "unreachable")
    problem = problem if isinstance(problem, dict) else {}
    raise WorkflowError(problem.get("detail") or problem.get("title") or f"Kild answered with status {status}" + (
        f" and points to {to}. Set dataapi.public_url in Kild's settings to the address that answers by itself, and deploy this service again" if to else ""), status, problem.get("code") or "")
