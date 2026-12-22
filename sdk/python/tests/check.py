"""The Python SDK's component for test/sdkcheck. What it does is written down in sdk/BEHAVIOUR.md
("The component the test drives"): the other SDKs have the same one."""

import asyncio
import json
import os
import time
from collections.abc import AsyncIterator, Iterator
from typing import Any, Literal

from kild_component import (
    Code,
    Component,
    ConnectError,
    Info,
    Issue,
    Oneof,
    Option,
    RequestContext,
    ResolveOptionsRequest,
    TestConfigResponse,
    TestStep,
    serve,
)
from kild_component.gen.kild.buildcache.v1.buildcache_connect import BuildCacheServiceSync
from kild_component.gen.kild.buildcache.v1.buildcache_pb import BlobGetRequest, BlobGetResponse, BlobInfo, BlobPutRequest, BlobPutResponse
from kild_component.gen.kild.egress.v1.egress_connect import EgressServiceSync
from kild_component.gen.kild.egress.v1.egress_pb import EnsureRequest, EnsureResponse
from kild_component.gen.kild.function.v1.function_connect import FunctionService
from kild_component.gen.kild.function.v1.function_pb import SocketRequest, SocketResponse


class Check(Component):
    info = Info(
        id="e/sdk-check",
        kind="egress",
        version="0.1.0",
        display_name="SDK check",
        config_version=2,
        live_reload=True,
        contracts={"egress": [os.environ.get("SDK_CHECK_CONTRACT") or "1.0"]},
        instance_schema={
            "type": "object",
            "additionalProperties": False,
            "required": ["name"],
            "properties": {
                "name": {"type": "string", "minLength": 2, "maxLength": 20, "default": "check"},
                "port": {"type": "integer", "minimum": 1, "maximum": 65535, "default": 1},
                "mode": {"type": "string", "enum": ["a", "b"], "default": "a"},
                "tags": {"type": "array", "maxItems": 2, "items": {"type": "string"}, "default": []},
                "sub": {"type": "object", "required": ["q"], "properties": {"q": {"type": "string", "default": ""}}},
            },
        },
    )
    config: dict[str, Any] = {}  # noqa: RUF012 (replaced, never changed)

    def configure(self, config: dict[str, Any]) -> None:
        self.env.log.debug("configuring")
        if config["name"] == "reject":
            raise ValueError("the name reject is reserved")
        self.config = config
        self.env.log.info("configured", extra={"name": config["name"]})

    async def validate(self, config: dict[str, Any], binding: bool) -> list[Issue]:
        return [Issue("/name", "is taken", "unavailable")] if config.get("name") == "taken" else []

    def test(self, config: dict[str, Any]) -> TestConfigResponse:
        ok = config["name"] != "offline"
        message = "reached" if ok else "cannot reach it"
        return TestConfigResponse(ok=ok, message=message, steps=[TestStep(name="Reach it", ok=ok, message=message)])

    async def resolve_options(self, request: ResolveOptionsRequest) -> list[Option]:
        return [Option(value=request.query, label=request.query)]

    def migrate(self, from_version: int, config: dict[str, Any]) -> tuple[dict[str, Any], list[str]]:
        return {"name": "migrated"}, ["renamed"]

    def reconcile(self, desired: Any) -> list[str]:
        return [f"saw {0 if desired is None else len(json.dumps(desired, separators=(',', ':')))} bytes"]

    def health(self) -> None:
        if self.config.get("port") == 13:
            raise RuntimeError("port 13 is unlucky")

    def close(self) -> None:
        self.env.log.info("closing")
        if self.env.state_dir:
            (self.env.state_dir / "closed").touch()
        if os.environ.get("SDK_CHECK_CLOSE") == "hang":
            time.sleep(60)

    def services(self) -> list[Any]:
        return [Egress(self), Cache(), Function()]


class Egress(EgressServiceSync):
    def __init__(self, check: Check) -> None:
        self.check = check

    def ensure(self, request: EnsureRequest, ctx: RequestContext[EnsureRequest, EnsureResponse], /) -> EnsureResponse:
        what, _, arg = request.project_id.partition(":")
        answer = str(len(request.project_id))
        match what:
            case "panic":
                raise RuntimeError("the handler crashed on purpose")
            case "missing":
                raise ConnectError(Code.NOT_FOUND, "no such project")
            case "block" | "wait":  # a thread that sleeps blocks nothing
                time.sleep(int(arg) / 1000)
            case "print":
                print("noise from a handler")
            case "size":
                answer = "x" * int(arg)
            case "name":
                answer = self.check.config["name"]
        return EnsureResponse(public_address=answer)


class Cache(BuildCacheServiceSync):
    def blob_get(self, request: BlobGetRequest, ctx: RequestContext[BlobGetRequest, BlobGetResponse], /) -> Iterator[BlobGetResponse]:
        yield BlobGetResponse(part=Oneof[Literal["info"], BlobInfo]("info", BlobInfo()))
        key = request.key.key if request.key else ""
        if key == "panic":
            raise RuntimeError("the stream crashed on purpose")
        while key == "endless":
            yield BlobGetResponse(part=Oneof[Literal["chunk"], bytes]("chunk", b"x"))
            time.sleep(0.05)
        for i in range(int(key)):
            yield BlobGetResponse(part=Oneof[Literal["chunk"], bytes]("chunk", str(i).encode()))

    def blob_put(self, request: Iterator[BlobPutRequest], ctx: RequestContext[BlobPutRequest, BlobPutResponse], /) -> BlobPutResponse:
        return BlobPutResponse(info=BlobInfo(size=sum(len(m.part.value) for m in request if m.part and m.part.field == "chunk")))


class Function(FunctionService):
    async def socket(self, request: AsyncIterator[SocketRequest], ctx: RequestContext[SocketRequest, SocketResponse], /) -> AsyncIterator[SocketResponse]:
        async for message in request:
            if message.msg and message.msg.field == "frame":
                yield SocketResponse(msg=message.msg)
                await asyncio.sleep(0)


match os.environ.get("SDK_CHECK_NOISE"):
    case "line":
        print("hello from the component")
    case "partial":
        print("hello", end="", flush=True)
if __name__ == "__main__":
    serve(Check)
