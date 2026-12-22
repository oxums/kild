"""What the storage conformance suite does not reach in examples/disk.py: a folder that is in use, broken, or left by a crash."""

import sqlite3
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).parents[1] / "examples"))
import disk


def test_a_folder_belongs_to_one_instance(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    first = disk.open_index(tmp_path)
    connect = sqlite3.connect
    monkeypatch.setattr(sqlite3, "connect", lambda path, check_same_thread: connect(path, timeout=0, check_same_thread=check_same_thread))
    with pytest.raises(ValueError, match="give each its own"):
        disk.open_index(tmp_path)
    first.close()
    disk.open_index(tmp_path).close()


def test_files_without_their_index_are_kept(tmp_path: Path) -> None:
    disk.open_index(tmp_path).close()
    file = tmp_path / "data" / ("a" * 32)
    file.touch()
    (tmp_path / "index.db").unlink()
    with pytest.raises(ValueError, match="Restore it from a backup"):
        disk.open_index(tmp_path)
    assert file.exists() and not (tmp_path / "index.db").exists()


def test_a_start_removes_only_what_a_crash_left(tmp_path: Path) -> None:
    storage = disk.Storage()
    storage.open(tmp_path, 1)
    storage.db.execute("INSERT INTO buckets VALUES ('b', 1, '{}')")
    storage.put("b", b"../k", storage.write([b"hello"]), "{}")
    unfinished = storage.write([b"never named"])
    foreign = tmp_path / "data" / "notes.txt"
    foreign.touch()
    storage.close()
    storage.open(tmp_path, 1)
    assert not (tmp_path / "data" / unfinished.file).exists() and foreign.exists()
    info, file = storage.read("b", "../k", "")
    with file:
        assert info.key == "../k" and file.read() == b"hello"
    storage.close()
