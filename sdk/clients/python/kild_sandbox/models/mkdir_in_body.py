from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="MkdirInBody")



@_attrs_define
class MkdirInBody:
    """ 
        Attributes:
            path (str): The new folder's absolute path.
            parents (bool | Unset): Create missing parents too (mkdir -p).
     """

    path: str
    parents: bool | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        path = self.path

        parents = self.parents


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "path": path,
        })
        if parents is not UNSET:
            field_dict["parents"] = parents

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        path = d.pop("path")

        parents = d.pop("parents", UNSET)

        mkdir_in_body = cls(
            path=path,
            parents=parents,
        )

        return mkdir_in_body

