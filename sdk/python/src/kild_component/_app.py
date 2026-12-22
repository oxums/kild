"""The ASGI application: the token, health, kild.component.v1 from the component's methods, and the author's services."""

import asyncio
import contextlib
import hmac
import inspect
import json
import logging
import time
from collections.abc import AsyncIterator, Callable, Iterator
from concurrent.futures import ThreadPoolExecutor
from types import SimpleNamespace
from typing import Any

from connectrpc._codegen import method_local_name
from connectrpc.code import Code
from connectrpc.errors import ConnectError
from connectrpc.server import ConnectASGIApplication

from ._h2 import CONSUMED
from .component import Component, Service
from .gen.kild.component.v1 import component_pb as pb
from .gen.kild.component.v1.component_connect import ComponentService
from .schema import Issue, check

HEALTH = "/grpc.health.v1.Health/Check"
HOOK_THREADS = 16  # apart from the handlers' threads, so that they never keep health waiting
_END: Any = object()


class App:
    def __init__(self, component: Component, token: str, log: logging.Logger) -> None:
        self.component, self.log = component, log
        self.authorization = b"Bearer " + token.encode()
        self.running: set[asyncio.Task[Any]] = set()  # the calls a stop waits for
        self.hooks = ThreadPoolExecutor(HOOK_THREADS, "hook")
        self.handlers = ThreadPoolExecutor(component.threads, "handler")
        self.contract = _Contract(self)
        self.routes: dict[str, ConnectASGIApplication[Any]] = {}
        for service in (self.contract, *component.services()):
            desc = service.desc()
            app = ConnectASGIApplication(service=self._with_threads(service), desc=desc, read_max_bytes=None, compressions=())
            self.routes |= {f"/{desc.type_name}/{m.name}": app for m in desc.methods}

    async def __call__(self, scope: Any, receive: Any, send: Any, sync_spawn: Any = None, call_soon: Any = None) -> None:
        if scope["type"] != "http":
            return
        given = next((value for name, value in scope["headers"] if name == b"authorization"), b"")
        if not hmac.compare_digest(given, self.authorization):
            await _answer(send, 401, b"text/plain", b"missing or wrong component token")
            return
        consumed = scope["state"].get(CONSUMED)  # HTTP/1.1 has none

        async def read() -> Any:
            message = await receive()
            if consumed and (body := message.get("body")):
                await consumed(len(body))
            return message

        path = scope["path"]
        task = asyncio.current_task()
        assert task
        self.running.add(task)
        try:
            if path == HEALTH:
                while (await read()).get("more_body"):
                    pass
                await _answer(send, 200, b"application/proto", b"\x08\x01" if await self.contract.healthy() else b"\x08\x02")  # HealthCheckResponse.status
            elif app := self.routes.get(path):
                await app(scope, read, send)
            else:
                error = {"code": "unimplemented", "message": f"{path} is not implemented by {self.component.info.id}"}
                await _answer(send, 404, b"application/json", json.dumps(error).encode())
        except ConnectError:
            pass  # the caller went away before its answer
        except (Exception, SystemExit):  # sys.exit in a handler ends the call, not the component
            self.log.error("handler failed", exc_info=True, extra={"method": path})
        finally:
            self.running.discard(task)

    async def hook(self, method: Callable[..., Any], *args: Any) -> Any:
        """Runs one of the component's own methods, whichever way it was written."""
        try:
            if inspect.iscoroutinefunction(method):
                return await method(*args)
            result = await _in_thread(self.hooks, method, *args)
            return await result if inspect.isawaitable(result) else result
        except SystemExit as e:  # it would end the event loop, and the component with it
            raise RuntimeError(f"sys.exit was called: {e}") from e

    def _with_threads(self, service: Service) -> Any:
        """An async service as it is; a Sync one with every method in a thread of its own."""
        desc = service.desc()
        if not any(c.__name__ == desc.name + "Sync" for c in type(service).__mro__):
            return service
        methods = SimpleNamespace()
        for m in desc.methods:
            name = method_local_name(m)
            method = getattr(service, name)
            if inspect.iscoroutinefunction(method) or inspect.isasyncgenfunction(method):
                raise TypeError(f"{type(service).__name__}.{name} is `async def` in a {desc.name}Sync: inherit from {desc.name}, or write `def`")
            setattr(methods, name, (self._stream if m.method_kind in ("server_streaming", "bidi_streaming") else self._single)(method))
        return methods

    def _single(self, method: Callable[..., Any]) -> Callable[..., Any]:
        async def call(request: Any, ctx: Any) -> Any:
            async with _blocking(request) as r:
                return await _in_thread(self.handlers, method, r, ctx)

        return call

    def _stream(self, method: Callable[..., Any]) -> Callable[..., Any]:
        async def call(request: Any, ctx: Any) -> AsyncIterator[Any]:
            async with _blocking(request) as r:
                answers = iter(await _in_thread(self.handlers, method, r, ctx))
                try:
                    while (message := await _in_thread(self.handlers, next, answers, _END)) is not _END:
                        yield message
                finally:
                    self.handlers.submit(self._finish, answers)

        return call

    def _finish(self, answers: Iterator[Any]) -> None:
        try:
            if close := getattr(answers, "close", None):
                close()  # runs the generator's `finally` now
        except ValueError:
            pass  # still in a step, in another thread: it is closed when that step ends
        except (Exception, SystemExit):
            self.log.exception("handler failed after its call ended")


async def _in_thread(pool: ThreadPoolExecutor, f: Callable[..., Any], *args: Any) -> Any:
    def call() -> Any:
        try:
            return f(*args)
        except StopIteration as e:  # a future cannot carry it: the call would hang
            raise RuntimeError("StopIteration: next() found nothing. Give it a default, or catch this") from e

    return await asyncio.get_running_loop().run_in_executor(pool, call)


@contextlib.asynccontextmanager
async def _blocking(request: Any) -> AsyncIterator[Any]:
    """A stream of requests as an iterator for a thread; a single request as it is."""
    if not hasattr(request, "__aiter__"):
        yield request
        return
    loop = asyncio.get_running_loop()
    reads: set[asyncio.Task[Any]] = set()
    over = False

    async def read() -> Any:
        # An error, not the end: a handler must not take half an upload for a whole one.
        gone = ConnectError(Code.CANCELED, "the call ended before its last message")
        if over:
            raise gone
        task = asyncio.current_task()
        assert task
        reads.add(task)
        try:
            return await anext(request, _END)
        except asyncio.CancelledError:
            raise gone from None
        finally:
            reads.discard(task)

    def messages() -> Iterator[Any]:
        while (message := asyncio.run_coroutine_threadsafe(read(), loop).result()) is not _END:
            yield message

    try:
        yield messages()
    finally:  # a thread may still wait for a message: end that, or the stream cannot be closed
        over = True
        for task in list(reads):
            task.cancel()
            await asyncio.wait({task})


async def _answer(send: Any, status: int, content_type: bytes, body: bytes) -> None:
    await send({"type": "http.response.start", "status": status, "headers": [(b"content-type", content_type)]})
    await send({"type": "http.response.body", "body": body})


def _parse(raw: bytes, empty: Any) -> Any:
    def refuse(constant: str) -> Any:
        raise ValueError(f"{constant} is not JSON")

    return json.loads(raw, parse_constant=refuse) if raw.strip() else empty


def _text(issues: list[Issue]) -> str:
    return "; ".join(f"{i.path} {i.message}".strip() for i in issues)


class _Contract(ComponentService):
    """kild.component.v1."""

    def __init__(self, app: App) -> None:
        self.app, self.component, self.info = app, app.component, app.component.info
        self.configured = False
        self.one_at_a_time = asyncio.Lock()

    async def healthy(self) -> bool:
        if not self.configured:
            return False
        try:
            await self.app.hook(self.component.health)
        except Exception as e:
            self.app.log.warning("unhealthy", extra={"err": str(e) or repr(e)})
            return False
        return True

    async def _validate(self, raw: bytes, binding: bool = False) -> list[Issue]:
        try:
            config = _parse(raw, {})
        except ValueError as e:
            return [Issue("", f"config is not valid JSON: {e}", "json")]
        schema = self.info.binding_schema if binding else self.info.instance_schema
        issues = check(schema or {"type": "object"}, config)
        return issues or list(await self.app.hook(self.component.validate, config, binding))

    async def get_info(self, request: pb.GetInfoRequest, ctx: Any, /) -> pb.GetInfoResponse:
        i = self.info
        return pb.GetInfoResponse(
            id=i.id,
            kind=i.kind,
            role=i.role,
            version=i.version,
            display_name=i.display_name,
            description=i.description,
            icon=i.icon,
            docs_url=i.docs_url,
            contracts=[pb.ContractVersion(name=n, versions=list(v)) for n, v in {"component": ["1.0"], **i.contracts}.items()],
            instance_schema=json.dumps(i.instance_schema).encode(),
            binding_schema=json.dumps(i.binding_schema).encode() if i.binding_schema else b"",
            config_version=i.config_version,
            config_reload=pb.ConfigReload.LIVE if i.live_reload else pb.ConfigReload.RESTART,
            provides=list(i.provides),
            stability=i.stability,
        )

    async def validate_config(self, request: pb.ValidateConfigRequest, ctx: Any, /) -> pb.ValidateConfigResponse:
        issues = await self._validate(request.config, request.binding)
        errors = [pb.FieldError(path=i.path, message=i.message, code=i.code) for i in issues]
        return pb.ValidateConfigResponse(diagnostics=pb.Diagnostics(errors=errors))

    async def configure(self, request: pb.ConfigureRequest, ctx: Any, /) -> pb.ConfigureResponse:
        # Shielded: when the host gives up waiting, a `def configure` goes on in its thread, and the next one must wait for it.
        await asyncio.shield(self._configure(request))
        return pb.ConfigureResponse()

    async def _configure(self, request: pb.ConfigureRequest) -> None:
        async with self.one_at_a_time:
            if request.config_version not in (0, self.info.config_version):
                raise ConnectError(Code.FAILED_PRECONDITION, f"config version {request.config_version}, want {self.info.config_version}: migrate first")
            if issues := await self._validate(request.config):
                raise ConnectError(Code.INVALID_ARGUMENT, _text(issues))
            try:
                await self.app.hook(self.component.configure, _parse(request.config, {}))
            except Exception as e:
                self.app.log.warning("configure failed", exc_info=True)
                raise ConnectError(Code.FAILED_PRECONDITION, str(e) or repr(e)) from e
            self.configured = True

    async def test_config(self, request: pb.TestConfigRequest, ctx: Any, /) -> pb.TestConfigResponse:
        start = time.monotonic()
        issues = await self._validate(request.config)
        first = pb.TestStep(name="Config is valid", ok=not issues, message=_text(issues), duration_ms=int((time.monotonic() - start) * 1000))
        if issues:
            return pb.TestConfigResponse(ok=False, message=first.message, steps=[first])
        result: pb.TestConfigResponse = await self.app.hook(self.component.test, _parse(request.config, {}))
        return pb.TestConfigResponse(ok=result.ok, message=result.message, steps=[first, *result.steps])

    async def resolve_options(self, request: pb.ResolveOptionsRequest, ctx: Any, /) -> pb.ResolveOptionsResponse:
        return pb.ResolveOptionsResponse(options=list(await self.app.hook(self.component.resolve_options, request)))

    async def migrate_config(self, request: pb.MigrateConfigRequest, ctx: Any, /) -> pb.MigrateConfigResponse:
        now, before = self.info.config_version, request.from_version
        if before == now:
            return pb.MigrateConfigResponse(config=request.config, config_version=now)
        if before > now:
            raise ConnectError(Code.FAILED_PRECONDITION, f"config version {before} is newer than this component ({now})")
        try:
            config, notes = await self.app.hook(self.component.migrate, before, _parse(request.config, {}))
        except Exception as e:
            if isinstance(e, ConnectError) and e.code is Code.UNIMPLEMENTED:
                raise
            self.app.log.warning("migrate failed", exc_info=True)
            raise ConnectError(Code.FAILED_PRECONDITION, str(e) or repr(e)) from e
        return pb.MigrateConfigResponse(config=json.dumps(config).encode(), config_version=now, notes=list(notes))

    async def reconcile(self, request: pb.ReconcileRequest, ctx: Any, /) -> pb.ReconcileResponse:
        return pb.ReconcileResponse(actions=list(await self.app.hook(self.component.reconcile, _parse(request.desired, None))))
