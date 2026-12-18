from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset







T = TypeVar("T", bound="ListeningPort")



@_attrs_define
class ListeningPort:
    """ 
        Attributes:
            exposed (bool):
            loopback (bool): Only on 127.0.0.1 or ::1: the router cannot reach it. Make the app listen on 0.0.0.0 (e.g.
                --host 0.0.0.0).
            port (int):
     """

    exposed: bool
    loopback: bool
    port: int





    def to_dict(self) -> dict[str, Any]:
        exposed = self.exposed

        loopback = self.loopback

        port = self.port


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "exposed": exposed,
            "loopback": loopback,
            "port": port,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        exposed = d.pop("exposed")

        loopback = d.pop("loopback")

        port = d.pop("port")

        listening_port = cls(
            exposed=exposed,
            loopback=loopback,
            port=port,
        )

        return listening_port

