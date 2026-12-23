"""The process: how it starts, where it listens and how it stops (sdk/BEHAVIOUR.md)."""

import asyncio
import logging
import os
import signal
import socket
import sys
import tempfile
import time
from collections.abc import Callable
from contextlib import suppress
from pathlib import Path
from queue import SimpleQueue
from threading import Thread
from typing import NoReturn

from hypercorn.asyncio.run import worker_serve
from hypercorn.config import Sockets

from . import _h2, _log
from ._app import App
from .component import Component, Env

MAGIC = "6f1d3c2e-kild-component-v1"
PROTOCOL = 1
CLOSE_SECONDS = 1.0  # what `close` gets on top of the grace time


def serve(factory: Callable[[Env], Component]) -> NoReturn:
    """Runs the component; call it once, last. factory is your class, or a function that makes your component."""
    env = {k: os.environ.get("KILD_COMPONENT_" + k, "") for k in ("MAGIC", "PROTOCOL", "TOKEN", "TRANSPORT", "SOCKET", "INSTANCE", "STATE_DIR", "LOG_LEVEL")}
    if env["MAGIC"] != MAGIC:
        # The whole path: another Python would not find the libraries of this one.
        sys.exit(f"This is a Kild component. It is started by kild, not by hand.\nTo test it, run:  kild conformance {sys.executable} {sys.argv[0]}")
    if env["PROTOCOL"] and str(PROTOCOL) not in [v.strip() for v in env["PROTOCOL"].split(",")]:
        sys.exit(f'kild host speaks protocol "{env["PROTOCOL"]}"; this component speaks {PROTOCOL}. Update one of them.')
    log = _log.setup(env["LOG_LEVEL"])

    def refuse(why: str) -> NoReturn:
        log.error("start failed", extra={"err": why})
        _exit(1)

    if not env["TOKEN"]:
        refuse(
            "KILD_COMPONENT_TOKEN is empty: the host gives every component a token, and this one does not serve without it. "
            "Start it through kild, or test it with `kild conformance`"
        )
    try:
        component = factory(Env(env["INSTANCE"], Path(env["STATE_DIR"]) if env["STATE_DIR"] else None, log))
        app = App(component, env["TOKEN"], log)
    except Exception:
        log.exception("start failed")
        _exit(1)
    try:
        listener, address = _listen(env["TRANSPORT"], env["SOCKET"], log)
    except OSError as e:
        refuse(str(e))

    # Commands the component starts would inherit the host's pipe, and hang on it on Windows: keep it for ourselves.
    host = os.dup(0)
    os.dup2(os.open(os.devnull, os.O_RDONLY), 0)
    stop: SimpleQueue[None] = SimpleQueue()  # a signal handler may put into it at any moment

    def wait_for_host() -> None:
        with suppress(OSError):
            while os.read(host, 65536):
                pass
        stop.put(None)

    for s in (signal.SIGTERM, signal.SIGINT):
        signal.signal(s, lambda *_: stop.put(None))
    Thread(target=wait_for_host, daemon=True).start()
    sys.stdout.write(f"kild|{PROTOCOL}|{address}\n")
    asyncio.run(_run(app, listener, stop))
    _exit(0)  # not reached: _run ends the process


def _listen(transport: str, path: str, log: logging.Logger) -> tuple[socket.socket, str]:
    if transport != "tcp":
        path = path or str(Path(tempfile.gettempdir()) / f"kild-c-{os.getpid()}.sock")
        try:
            return _bind_unix(path), f"unix|{path}"
        except OSError as e:
            size = len(os.fsencode(path))
            why = f"{e} (the path is {size} bytes long; Linux allows 107, macOS 103)" if size > 103 else str(e)
            if transport == "unix":
                fix = "Set component.socket.dir to a short folder this user can write to, or component.transport to auto or tcp"
                raise OSError(f"cannot listen on the unix socket {path}: {why}. {fix}") from e
            # Where Python has no unix sockets at all, this is no news.
            log.log(logging.WARNING if hasattr(socket, "AF_UNIX") else logging.DEBUG, "no unix socket; using loopback TCP", extra={"socket": path, "err": why})
    s = socket.create_server(("127.0.0.1", 0))
    return s, f"tcp|127.0.0.1:{s.getsockname()[1]}"


def _bind_unix(path: str) -> socket.socket:
    if sys.platform == "win32":
        raise OSError("Python has no unix sockets on Windows")
    with suppress(FileNotFoundError):
        os.remove(path)  # a stale one from a run that crashed
    s = socket.socket(socket.AF_UNIX)
    try:
        s.bind(path)
        s.listen()
    except OSError:
        s.close()
        raise
    return s


async def _run(app: App, listener: socket.socket, stop: SimpleQueue[None]) -> NoReturn:
    loop, stopping = asyncio.get_running_loop(), asyncio.Event()
    component, log, address = app.component, app.log, listener.getsockname()

    def remove_socket() -> None:
        if isinstance(address, str):
            with suppress(OSError):
                os.remove(address)

    def watchdog() -> None:
        stop.get()
        loop.call_soon_threadsafe(stopping.set)
        time.sleep(component.grace + CLOSE_SECONDS)
        # In a thread of its own: whatever is stuck may hold the log.
        late = Thread(target=log.warning, args=("the stop took longer than the grace time and one second for close; exiting",), daemon=True)
        late.start()
        late.join(0.1)
        remove_socket()
        os._exit(0)

    Thread(target=watchdog, daemon=True).start()
    config = _h2.config(component.grace)
    server = asyncio.create_task(worker_serve(app, config, sockets=Sockets([], [listener], []), shutdown_trigger=stopping.wait))
    await asyncio.wait({server, asyncio.create_task(stopping.wait())}, return_when=asyncio.FIRST_COMPLETED)
    if not stopping.is_set():
        log.error("serve failed", exc_info=server.exception())
        remove_socket()
        _exit(1)
    if app.running:
        await asyncio.wait(app.running, timeout=component.grace)
        for task in list(app.running):
            task.cancel()
    await asyncio.wait({server}, timeout=0.25)  # the last answers leave; from Python 3.12 on it may wait for connections for ever
    try:
        await app.hook(component.close)
    except Exception:
        log.exception("close failed")
    remove_socket()
    _exit(0)


def _exit(code: int) -> NoReturn:
    """Without waiting for threads: one may be stuck in the author's code."""
    sys.stdout.flush()
    sys.stderr.flush()
    os._exit(code)
