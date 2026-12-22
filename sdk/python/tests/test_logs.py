import json
import subprocess
import sys
from pathlib import Path
from typing import Any

SETUP = "import logging, os, sys; from kild_component import _log; log = _log.setup({!r}); "


def run(code: str, level: str = "") -> tuple[int, str, list[dict[str, Any]]]:
    p = subprocess.run([sys.executable, "-c", SETUP.format(level) + code], capture_output=True, encoding="utf-8", timeout=30)
    return p.returncode, p.stdout, [json.loads(line) for line in p.stderr.splitlines()]


def test_attributes_and_levels() -> None:
    _, _, lines = run(
        "log.debug('no'); log.info('a %s', 'b', extra={'name': 'x', 'msg': 'y', 'n': 1, 'p': os}); logging.getLogger('lib').warning('w', extra={'k': 2})"
    )
    assert [(entry["level"], entry["msg"]) for entry in lines] == [("INFO", "a b"), ("WARN", "w")]
    assert lines[0]["name"] == "x" and lines[0]["n"] == 1 and "module" in lines[0]["p"] and lines[1]["k"] == 2


def test_an_error_is_one_line() -> None:
    _, _, lines = run("\ntry: 1 / 0\nexcept Exception: log.exception('broke')")
    assert len(lines) == 1 and lines[0]["level"] == "ERROR" and "ZeroDivisionError" in lines[0]["err"]


def test_the_token_is_never_logged() -> None:
    _, _, lines = run("logging.getLogger('hpack.hpack').debug('authorization: Bearer x'); logging.getLogger('hypercorn').debug('shown')", "debug")
    assert [entry["msg"] for entry in lines] == ["shown"]


def test_nothing_fails_when_the_host_is_gone(tmp_path: Path) -> None:
    # The process stands in for the host: it closes its ends of both pipes, then lets the component write.
    code = SETUP.format("") + "sys.stdin.read(); print('x' * 100000); log.info('y' * 100000); open(sys.argv[1], 'w').close()"
    reached = tmp_path / "reached"
    with subprocess.Popen([sys.executable, "-c", code, str(reached)], stdin=-1, stdout=-1, stderr=-1) as p:
        assert p.stdin and p.stdout and p.stderr
        p.stdout.close()
        p.stderr.close()
        p.stdin.close()
        assert p.wait(30) == 0 and reached.exists()
