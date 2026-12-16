from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="Replica")



@_attrs_define
class Replica:
    """ 
        Attributes:
            handle (str): The container backend's handle.
            healthy (bool):
            index (int): 0-based replica number.
            started_ms (int | Unset):
     """

    handle: str
    healthy: bool
    index: int
    started_ms: int | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        handle = self.handle

        healthy = self.healthy

        index = self.index

        started_ms = self.started_ms


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "handle": handle,
            "healthy": healthy,
            "index": index,
        })
        if started_ms is not UNSET:
            field_dict["startedMs"] = started_ms

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        handle = d.pop("handle")

        healthy = d.pop("healthy")

        index = d.pop("index")

        started_ms = d.pop("startedMs", UNSET)

        replica = cls(
            handle=handle,
            healthy=healthy,
            index=index,
            started_ms=started_ms,
        )

        return replica

