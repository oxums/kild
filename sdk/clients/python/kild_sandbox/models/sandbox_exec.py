from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.sandbox_exec_env import SandboxExecEnv





T = TypeVar("T", bound="SandboxExec")



@_attrs_define
class SandboxExec:
    """ 
        Attributes:
            args (list[str] | None | Unset): Or the program and its arguments, run directly (no shell).
            command (str | Unset): A shell command line, run with /bin/sh -c.
            cwd (str | Unset): Working directory. Default: the image's.
            env (SandboxExecEnv | Unset):
            stdin (str | Unset): Sent to its standard input, which is then closed.
            timeout_ms (int | Unset): Stop waiting after this long (exit code 124). Default: sandbox.exec.timeout.
     """

    args: list[str] | None | Unset = UNSET
    command: str | Unset = UNSET
    cwd: str | Unset = UNSET
    env: SandboxExecEnv | Unset = UNSET
    stdin: str | Unset = UNSET
    timeout_ms: int | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.sandbox_exec_env import SandboxExecEnv
        args: list[str] | None | Unset
        if isinstance(self.args, Unset):
            args = UNSET
        elif isinstance(self.args, list):
            args = self.args


        else:
            args = self.args

        command = self.command

        cwd = self.cwd

        env: dict[str, Any] | Unset = UNSET
        if not isinstance(self.env, Unset):
            env = self.env.to_dict()

        stdin = self.stdin

        timeout_ms = self.timeout_ms


        field_dict: dict[str, Any] = {}

        field_dict.update({
        })
        if args is not UNSET:
            field_dict["args"] = args
        if command is not UNSET:
            field_dict["command"] = command
        if cwd is not UNSET:
            field_dict["cwd"] = cwd
        if env is not UNSET:
            field_dict["env"] = env
        if stdin is not UNSET:
            field_dict["stdin"] = stdin
        if timeout_ms is not UNSET:
            field_dict["timeoutMs"] = timeout_ms

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.sandbox_exec_env import SandboxExecEnv
        d = dict(src_dict)
        def _parse_args(data: object) -> list[str] | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                args_type_0 = cast(list[str], data)

                return args_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[str] | None | Unset, data)

        args = _parse_args(d.pop("args", UNSET))


        command = d.pop("command", UNSET)

        cwd = d.pop("cwd", UNSET)

        _env = d.pop("env", UNSET)
        env: SandboxExecEnv | Unset
        if isinstance(_env,  Unset):
            env = UNSET
        else:
            env = SandboxExecEnv.from_dict(_env)




        stdin = d.pop("stdin", UNSET)

        timeout_ms = d.pop("timeoutMs", UNSET)

        sandbox_exec = cls(
            args=args,
            command=command,
            cwd=cwd,
            env=env,
            stdin=stdin,
            timeout_ms=timeout_ms,
        )

        return sandbox_exec

