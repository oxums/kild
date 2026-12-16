from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="Mount")



@_attrs_define
class Mount:
    """ 
        Attributes:
            kind (str): volume or file
            name (str):
            path (str):
            volume_id (str | Unset): The volume resource's id.
     """

    kind: str
    name: str
    path: str
    volume_id: str | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        kind = self.kind

        name = self.name

        path = self.path

        volume_id = self.volume_id


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "kind": kind,
            "name": name,
            "path": path,
        })
        if volume_id is not UNSET:
            field_dict["volumeId"] = volume_id

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        kind = d.pop("kind")

        name = d.pop("name")

        path = d.pop("path")

        volume_id = d.pop("volumeId", UNSET)

        mount = cls(
            kind=kind,
            name=name,
            path=path,
            volume_id=volume_id,
        )

        return mount

