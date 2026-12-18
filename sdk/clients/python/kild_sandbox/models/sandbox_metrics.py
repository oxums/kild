from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast






T = TypeVar("T", bound="SandboxMetrics")



@_attrs_define
class SandboxMetrics:
    """ 
        Attributes:
            cpu (list[float] | None): Cores in use.
            io_read (list[int] | None): Disk bytes/s read.
            io_write (list[int] | None): Disk bytes/s written.
            live (bool): It reported stats within telemetry.live.max_age.
            mem (list[int] | None): Memory in use, bytes.
            mem_limit (int): Its memory limit, bytes (0: not reported yet).
            pids (list[int] | None): Processes and threads.
            rx (list[int] | None): Network bytes/s received.
            t (list[int] | None): Sample times, ms since epoch (120 over the range).
            tx (list[int] | None): Network bytes/s sent.
            reason (str | Unset): Why there is no history, and what to do.
     """

    cpu: list[float] | None
    io_read: list[int] | None
    io_write: list[int] | None
    live: bool
    mem: list[int] | None
    mem_limit: int
    pids: list[int] | None
    rx: list[int] | None
    t: list[int] | None
    tx: list[int] | None
    reason: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        cpu: list[float] | None
        if isinstance(self.cpu, list):
            cpu = self.cpu


        else:
            cpu = self.cpu

        io_read: list[int] | None
        if isinstance(self.io_read, list):
            io_read = self.io_read


        else:
            io_read = self.io_read

        io_write: list[int] | None
        if isinstance(self.io_write, list):
            io_write = self.io_write


        else:
            io_write = self.io_write

        live = self.live

        mem: list[int] | None
        if isinstance(self.mem, list):
            mem = self.mem


        else:
            mem = self.mem

        mem_limit = self.mem_limit

        pids: list[int] | None
        if isinstance(self.pids, list):
            pids = self.pids


        else:
            pids = self.pids

        rx: list[int] | None
        if isinstance(self.rx, list):
            rx = self.rx


        else:
            rx = self.rx

        t: list[int] | None
        if isinstance(self.t, list):
            t = self.t


        else:
            t = self.t

        tx: list[int] | None
        if isinstance(self.tx, list):
            tx = self.tx


        else:
            tx = self.tx

        reason = self.reason


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "cpu": cpu,
            "ioRead": io_read,
            "ioWrite": io_write,
            "live": live,
            "mem": mem,
            "memLimit": mem_limit,
            "pids": pids,
            "rx": rx,
            "t": t,
            "tx": tx,
        })
        if reason is not UNSET:
            field_dict["reason"] = reason

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        def _parse_cpu(data: object) -> list[float] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                cpu_type_0 = cast(list[float], data)

                return cpu_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[float] | None, data)

        cpu = _parse_cpu(d.pop("cpu"))


        def _parse_io_read(data: object) -> list[int] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                io_read_type_0 = cast(list[int], data)

                return io_read_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[int] | None, data)

        io_read = _parse_io_read(d.pop("ioRead"))


        def _parse_io_write(data: object) -> list[int] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                io_write_type_0 = cast(list[int], data)

                return io_write_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[int] | None, data)

        io_write = _parse_io_write(d.pop("ioWrite"))


        live = d.pop("live")

        def _parse_mem(data: object) -> list[int] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                mem_type_0 = cast(list[int], data)

                return mem_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[int] | None, data)

        mem = _parse_mem(d.pop("mem"))


        mem_limit = d.pop("memLimit")

        def _parse_pids(data: object) -> list[int] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                pids_type_0 = cast(list[int], data)

                return pids_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[int] | None, data)

        pids = _parse_pids(d.pop("pids"))


        def _parse_rx(data: object) -> list[int] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                rx_type_0 = cast(list[int], data)

                return rx_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[int] | None, data)

        rx = _parse_rx(d.pop("rx"))


        def _parse_t(data: object) -> list[int] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                t_type_0 = cast(list[int], data)

                return t_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[int] | None, data)

        t = _parse_t(d.pop("t"))


        def _parse_tx(data: object) -> list[int] | None:
            if data is None:
                return data
            try:
                if not isinstance(data, list):
                    raise TypeError()
                tx_type_0 = cast(list[int], data)

                return tx_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(list[int] | None, data)

        tx = _parse_tx(d.pop("tx"))


        reason = d.pop("reason", UNSET)

        sandbox_metrics = cls(
            cpu=cpu,
            io_read=io_read,
            io_write=io_write,
            live=live,
            mem=mem,
            mem_limit=mem_limit,
            pids=pids,
            rx=rx,
            t=t,
            tx=tx,
            reason=reason,
        )

        return sandbox_metrics

