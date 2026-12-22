"""Standard output and the log: one JSON object per line on standard error, which the host shows in the component's log view."""

import io
import json
import logging
import sys
from datetime import UTC, datetime
from typing import Any


class _Pipe(io.FileIO):
    """When the host died its pipes are broken: what is written then goes nowhere, and `close` still runs."""

    def write(self, b: Any, /) -> int:
        try:
            return super().write(b)
        except OSError:
            return len(memoryview(b))


def _stream(fd: int) -> io.TextIOWrapper:
    return io.TextIOWrapper(io.BufferedWriter(_Pipe(fd, "w", closefd=False)), "utf-8", "backslashreplace", newline="\n", line_buffering=True)


class _Logger(logging.Logger):
    """A plain Logger refuses `extra={"name": ...}` and other keys it uses itself."""

    def makeRecord(
        self, name: Any, level: Any, fn: Any, lno: Any, msg: Any, args: Any, exc_info: Any, func: Any = None, extra: Any = None, sinfo: Any = None
    ) -> logging.LogRecord:
        record = super().makeRecord(name, level, fn, lno, msg, args, exc_info, func, None, sinfo)
        record.kild_attrs = dict(extra or {})
        return record


_standard = {*vars(logging.LogRecord("", 0, "", 0, "", (), None)), "message", "asctime", "taskName", "kild_attrs"}


class _JSON(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        level = next((name for n, name in ((40, "ERROR"), (30, "WARN"), (20, "INFO")) if record.levelno >= n), "DEBUG")
        core = {"time": datetime.fromtimestamp(record.created, UTC).isoformat(), "level": level, "msg": record.getMessage()}
        attrs = {k: v for k, v in vars(record).items() if k not in _standard} | getattr(record, "kild_attrs", {})
        if record.exc_info and record.exc_info[0]:
            attrs["err"] = self.formatException(record.exc_info)
        return json.dumps(core | attrs | core, default=str)


def setup(level: str) -> logging.Logger:
    """Takes over both streams and the root logger, and returns the component's own logger."""
    for old in (sys.stdout, sys.stderr):
        old.flush()
    sys.stdout, sys.stderr = _stream(1), _stream(2)
    handler = logging.StreamHandler(sys.stderr)
    handler.setFormatter(_JSON())
    levels = {"debug": logging.DEBUG, "warn": logging.WARNING, "error": logging.ERROR}
    logging.basicConfig(handlers=[handler], level=levels.get(level.lower(), logging.INFO), force=True)
    logging.getLogger("hpack").setLevel(logging.INFO)  # its debug lines hold every header, the token too
    log = _Logger("component")
    log.parent = logging.getLogger()
    return log
