"""What test/sdkcheck does not reach: handlers that misbehave, on one connection like the host's."""

import asyncio
import logging
import os
import subprocess
import sys
import threading
import time
from collections.abc import AsyncIterator, Callable, Iterable, Iterator
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from typing import Any, Literal

import pytest
from connectrpc._client_sync import ConnectClientSync
from connectrpc._server_shared import method_info
from pyqwest import HTTPVersion, SyncClient, SyncHTTPTransport

from kild_component import Code, Component, ConnectError, Env, Info, Oneof, RequestContext, serve
from kild_component._app import App, _blocking, _in_thread
from kild_component.gen.kild.buildcache.v1.buildcache_connect import BuildCacheServiceSync
from kild_component.gen.kild.buildcache.v1.buildcache_pb import BlobGetRequest, BlobGetResponse, BlobInfo, BlobKey, BlobPutRequest, BlobPutResponse

CHUNK = b"x" * 65536


def put(data: bytes) -> BlobPutRequest:
    return BlobPutRequest(part=Oneof[Literal["chunk"], bytes]("chunk", data))


class Odd(BuildCacheServiceSync):
    go = threading.Event()  # what the slow handlers wait for
    made = 0  # messages of the long answer
    ended = False

    def long_answer(self) -> Iterator[BlobGetResponse]:
        try:
            for self.made in range(1, 401):
                yield BlobGetResponse(part=Oneof[Literal["chunk"], bytes]("chunk", CHUNK))
        finally:
            self.ended = True

    def blob_put(self, request: Iterator[BlobPutRequest], ctx: RequestContext[BlobPutRequest, BlobPutResponse], /) -> BlobPutResponse:
        first = next(request).part
        match first and first.value:
            case b"early":
                raise ConnectError(Code.INVALID_ARGUMENT, "no more of this")
            case b"slow":
                assert self.go.wait(60)
            case b"go":
                self.go.set()
            case b"exit":
                sys.exit("a library gave up")
            case b"made":
                return BlobPutResponse(info=BlobInfo(size=self.made))
            case b"ended":
                return BlobPutResponse(info=BlobInfo(size=int(self.ended)))
            case b"empty":
                next(iter(()))
        return BlobPutResponse(info=BlobInfo(size=sum(len(m.part.value) for m in request if m.part and m.part.field == "chunk")))

    def blob_get(self, request: BlobGetRequest, ctx: RequestContext[BlobGetRequest, BlobGetResponse], /) -> Iterator[BlobGetResponse]:
        if request.key and request.key.key == "long":
            self.made, self.ended = 0, False
            yield from self.long_answer()
            return
        # A command that reads its input to the end must find one, and not the host's pipe.
        subprocess.run([sys.executable, "-c", "import sys; sys.stdin.read()"], check=True, timeout=20)
        yield BlobGetResponse(part=Oneof[Literal["chunk"], bytes]("chunk", b"done"))


class OddComponent(Component):
    info = Info(id="b/odd", kind="buildcache", version="1", contracts={"buildcache": ["1.0"]})

    def services(self) -> list[Any]:
        return [Odd()]


class Client:
    def __init__(self, address: str) -> None:
        self.url = f"http://{address}"
        self.headers = {"authorization": "Bearer secret"}
        self.http = SyncClient(SyncHTTPTransport(http_version=HTTPVersion.HTTP2))
        self.connect = ConnectClientSync(self.url, http_client=self.http, send_compression=None, accept_compression=())
        self.methods = {m.name: method_info(m) for m in BuildCacheServiceSync.desc().methods}

    def put(self, messages: Iterable[bytes]) -> int:
        answer = self.connect.execute_client_stream(request=map(put, messages), method=self.methods["BlobPut"], headers=self.headers)
        return int(answer.info.size)

    def get(self, key: str) -> Iterator[BlobGetResponse]:
        return iter(self.connect.execute_server_stream(request=BlobGetRequest(key=BlobKey(key=key)), method=self.methods["BlobGet"], headers=self.headers))

    def healthy_in(self) -> float:
        start = time.monotonic()
        headers = self.headers | {"content-type": "application/proto"}
        assert self.http.post(self.url + "/grpc.health.v1.Health/Check", headers=headers, content=b"").status == 200
        return time.monotonic() - start


@pytest.fixture(scope="module")
def client() -> Iterator[Client]:
    env = os.environ | {
        "KILD_COMPONENT_MAGIC": "6f1d3c2e-kild-component-v1",
        "KILD_COMPONENT_PROTOCOL": "1",
        "KILD_COMPONENT_TOKEN": "secret",
        "KILD_COMPONENT_TRANSPORT": "tcp",
    }
    with subprocess.Popen([sys.executable, __file__], env=env, stdin=-1, stdout=-1, stderr=-1) as p:
        assert p.stdin and p.stdout and p.stderr
        logs: list[bytes] = []
        threading.Thread(target=lambda: logs.extend(p.stderr or ()), daemon=True).start()
        line = p.stdout.readline().decode()
        assert line.startswith("kild|1|tcp|"), (line, logs)
        yield Client(line.strip().rpartition("|")[2])
        p.stdin.close()
        assert p.wait(10) == 0, logs


def refused(call: Callable[[], object]) -> ConnectError:
    with pytest.raises(ConnectError) as e:
        call()
    return e.value


def test_an_error_before_the_caller_sent_all(client: Client) -> None:
    for _ in range(20):
        assert refused(lambda: client.put([b"early", *[CHUNK] * 200])).message == "no more of this"
    assert client.put([b"", *[CHUNK] * 200]) == 200 * len(CHUNK)  # the connection is in order


def test_a_handler_that_does_not_read_blocks_no_other(client: Client) -> None:
    sent = 0

    def messages() -> Iterator[bytes]:
        nonlocal sent
        yield b"slow"
        for _ in range(200):
            sent += 1
            yield CHUNK

    with ThreadPoolExecutor() as pool:
        slow = [pool.submit(client.put, messages()) for _ in range(4)]
        time.sleep(0.5)
        assert max(client.healthy_in() for _ in range(10)) < 1
        assert client.put([b"", *[CHUNK] * 200]) == 200 * len(CHUNK)
        assert sent < 400 and not any(s.done() for s in slow)  # what it does not read waits at the caller, not in our memory
        client.put([b"go"])
        assert [s.result(60) for s in slow] == [200 * len(CHUNK)] * 4


def test_an_answer_that_nobody_reads_waits_in_the_handler(client: Client) -> None:
    answers = client.get("long")
    next(answers)
    time.sleep(1)
    made = client.put([b"made"])
    assert made < 200  # what the caller has not asked for is not made, and not kept in our memory
    assert client.healthy_in() < 1
    assert client.put([b"", *[CHUNK] * 50]) == 50 * len(CHUNK)
    assert 1 + sum(1 for _ in answers) == 400


def test_a_caller_that_goes_away_ends_the_handler(client: Client) -> None:
    answers = client.get("long")
    next(answers)
    time.sleep(0.5)
    assert not client.put([b"ended"])
    answers.close()  # type: ignore[attr-defined]
    del answers
    end = time.monotonic() + 5
    while not client.put([b"ended"]):
        assert time.monotonic() < end, "the handler still waits to send"
        time.sleep(0.05)


def test_exit_in_a_method_of_the_component_is_an_error(tmp_path: Path) -> None:
    app = App(OddComponent(Env("", tmp_path, logging.getLogger())), "t", logging.getLogger())

    async def gives_up() -> None:
        sys.exit("no such file")

    for method in (gives_up, lambda: sys.exit("no such file")):
        with pytest.raises(RuntimeError, match=r"sys\.exit was called: no such file"):
            asyncio.run(app.hook(method))


def test_exit_and_stop_iteration_end_the_call_only(client: Client) -> None:
    assert refused(lambda: client.put([b"exit"])).code
    assert "StopIteration" in refused(lambda: client.put([b"empty"])).message
    client.healthy_in()


def test_a_command_the_handler_starts_does_not_get_the_hosts_pipe(client: Client) -> None:
    assert [a.part.value for a in client.get("k") if a.part] == [b"done"]


def test_a_call_that_ended_is_an_error_for_the_handler_not_the_end_of_its_messages() -> None:
    async def endless() -> AsyncIterator[int]:
        yield 1
        await asyncio.sleep(60)

    async def run(waiting: bool) -> Any:
        reached, go = threading.Event(), threading.Event()
        seen: list[int] = []

        def handler(messages: Iterator[int]) -> None:
            for m in messages:
                seen.append(m)
                reached.set()
                if not waiting:
                    go.wait(10)

        with ThreadPoolExecutor() as pool:
            thread: Any = None

            async def call() -> None:
                nonlocal thread
                async with _blocking(endless()) as r:
                    thread = pool.submit(handler, r)
                    await asyncio.sleep(60)

            task = asyncio.create_task(call())
            await _in_thread(pool, reached.wait, 10)
            await asyncio.sleep(0.1)
            task.cancel()
            await asyncio.wait({task})
            go.set()
            return seen, await asyncio.to_thread(thread.exception, 10)

    for waiting in (True, False):  # cancelled while the thread waits for a message, and while it works on one
        seen, error = asyncio.run(run(waiting))
        assert seen == [1] and isinstance(error, ConnectError) and error.code is Code.CANCELED


def test_a_sync_service_with_an_async_method_is_refused(tmp_path: Path) -> None:
    class Mixed(BuildCacheServiceSync):
        async def blob_get(self, request: Any, ctx: Any, /) -> Any: ...  # type: ignore[override]

    class Bad(OddComponent):
        def services(self) -> list[Any]:
            return [Mixed()]

    with pytest.raises(TypeError, match=r"Mixed\.blob_get is `async def`"):
        App(Bad(Env("", tmp_path, logging.getLogger())), "t", logging.getLogger())


if __name__ == "__main__":
    serve(OddComponent)
