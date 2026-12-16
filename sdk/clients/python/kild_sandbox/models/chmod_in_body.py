from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset







T = TypeVar("T", bound="ChmodInBody")



@_attrs_define
class ChmodInBody:
    """ 
        Attributes:
            mode (int): Permission bits, e.g. 493 for 0o755.
            path (str):
     """

    mode: int
    path: str





    def to_dict(self) -> dict[str, Any]:
        mode = self.mode

        path = self.path


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "mode": mode,
            "path": path,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        mode = d.pop("mode")

        path = d.pop("path")

        chmod_in_body = cls(
            mode=mode,
            path=path,
        )

        return chmod_in_body

