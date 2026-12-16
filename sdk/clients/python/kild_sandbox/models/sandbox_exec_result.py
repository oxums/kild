from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="SandboxExecResult")



@_attrs_define
class SandboxExecResult:
    """ 
        Attributes:
            duration_ms (int):
            exit_code (int):
            stderr (str):
            stdout (str):
            timed_out (bool | Unset): It ran past its timeout; the exit code is 124.
            truncated (bool | Unset): Output passed sandbox.exec.max_output_bytes and was cut.
     """

    duration_ms: int
    exit_code: int
    stderr: str
    stdout: str
    timed_out: bool | Unset = UNSET
    truncated: bool | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        duration_ms = self.duration_ms

        exit_code = self.exit_code

        stderr = self.stderr

        stdout = self.stdout

        timed_out = self.timed_out

        truncated = self.truncated


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "durationMs": duration_ms,
            "exitCode": exit_code,
            "stderr": stderr,
            "stdout": stdout,
        })
        if timed_out is not UNSET:
            field_dict["timedOut"] = timed_out
        if truncated is not UNSET:
            field_dict["truncated"] = truncated

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        duration_ms = d.pop("durationMs")

        exit_code = d.pop("exitCode")

        stderr = d.pop("stderr")

        stdout = d.pop("stdout")

        timed_out = d.pop("timedOut", UNSET)

        truncated = d.pop("truncated", UNSET)

        sandbox_exec_result = cls(
            duration_ms=duration_ms,
            exit_code=exit_code,
            stderr=stderr,
            stdout=stdout,
            timed_out=timed_out,
            truncated=truncated,
        )

        return sandbox_exec_result

